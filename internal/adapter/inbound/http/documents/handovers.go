package documents

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

const (
	// maxDeliveryBody is the bound of a mail delivery, whose text alone may be 2 MiB (LLD §12.10).
	maxDeliveryBody = 8 << 20
	maxLinkFiles    = 20
	maxSlotFiles    = 100
	maxNameBytes    = 255
)

// handoverHandlers serve the mail handover routes of §5.2.1.5 and §5.2.1.12, all release phase 3.
type handoverHandlers struct {
	handovers *svcdoc.Handovers
}

func (h *handoverHandlers) routes(callers Callers) web.Routes {
	base := "/handovers/:handover_id"
	link := base + "/links/:link_no"
	route := func(method, path string, fn gin.HandlerFunc) web.Route {
		return web.Route{Method: method, Path: path, Phase: 3, Handlers: []gin.HandlerFunc{fn}}
	}
	intake := func(path string, fn gin.HandlerFunc) web.Route {
		r := route(http.MethodPost, "/tenants/:tenant_id"+path, fn)
		r.Callers = []string{callers.MailIntake}
		return r
	}
	return web.Routes{
		User: []web.Route{
			route(http.MethodGet, "/handovers", h.list),
			route(http.MethodGet, base, h.detail),
			route(http.MethodPost, base+"/match", h.decide),
			route(http.MethodPost, base+"/reopen", h.reopen),
			route(http.MethodPost, link+"/upload-urls", h.linkUploadURLs),
			route(http.MethodPost, link+"/files", h.linkFiles),
			route(http.MethodPut, link+"/state", h.markLink),
		},
		Internal: []web.Route{intake("/document-handovers", h.deliver), intake("/document-upload-slots", h.uploadSlots)},
	}
}

type handoverCursorJSON struct {
	At time.Time `json:"a"`
	ID uuid.UUID `json:"i"`
}

func (h *handoverHandlers) list(c *gin.Context) {
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	status := c.DefaultQuery("status", svcdoc.HandoverListHeld)
	if status != svcdoc.HandoverListHeld && status != svcdoc.HandoverListExpired {
		bad = append(bad, &errcode.FieldError{Field: "status", Message: "is not held or expired"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var after *svcdoc.HandoverCursor
	if raw := c.Query("cursor"); raw != "" {
		b, err := base64.RawURLEncoding.DecodeString(raw)
		var cur handoverCursorJSON
		if err != nil || json.Unmarshal(b, &cur) != nil || cur.ID == uuid.Nil {
			web.AbortWithError(c, errcode.New(errcode.InvalidCursor, ""))
			return
		}
		after = &svcdoc.HandoverCursor{At: cur.At, ID: cur.ID}
	}
	page, err := h.handovers.List(c.Request.Context(), web.Caller(c), status, after, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, v := range page.Items {
		items[i] = handoverJSON(v)
	}
	var next *string
	if page.Next != nil {
		b, _ := json.Marshal(handoverCursorJSON{At: page.Next.At, ID: page.Next.ID})
		s := base64.RawURLEncoding.EncodeToString(b)
		next = &s
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *handoverHandlers) detail(c *gin.Context) {
	hid, ok := pathID(c, "handover_id", errcode.HandoverNotFound)
	if !ok {
		return
	}
	d, err := h.handovers.Detail(c.Request.Context(), web.Caller(c), hid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := handoverJSON(d.HandoverView)
	out["message_text"], out["text_truncated"] = nil, false
	var paths map[uuid.UUID][]string
	if d.Content != nil {
		out["message_text"], out["text_truncated"] = d.Content.Text, d.Content.TextTruncated
		paths = d.Content.MailPaths
	}
	out["attachments"] = attachmentsJSON(d.Attachments, paths)
	c.JSON(http.StatusOK, out)
}

func (h *handoverHandlers) decide(c *gin.Context) {
	hid, ok := pathID(c, "handover_id", errcode.HandoverNotFound)
	if !ok {
		return
	}
	var req struct {
		Decision *string    `json:"decision"`
		TenderID *uuid.UUID `json:"tender_id"`
		Title    *string    `json:"title"`
		ClientID *uuid.UUID `json:"client_id"`
		Note     *string    `json:"note"`
	}
	body, ok := decodeBody(c, &req)
	if !ok {
		return
	}
	key, err := web.IdempotencyKey(c, body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	if req.Decision == nil || !slices.Contains([]string{svcdoc.DecisionAttach, svcdoc.DecisionNewTender, svcdoc.DecisionReject}, *req.Decision) {
		bad = append(bad, &errcode.FieldError{Field: "decision", Message: "is not attach, new_tender or reject"})
	}
	for _, f := range []struct {
		name  string
		value *string
		max   int
	}{{"title", req.Title, 300}, {"note", req.Note, 2000}} {
		if f.value == nil {
			continue
		}
		if fe := web.Required(f.name, f.value, f.max); fe != nil {
			bad = append(bad, fe)
		}
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	res, _, err := h.handovers.Decide(c.Request.Context(), web.Caller(c), key, hid, svcdoc.HandoverDecision{
		Decision: *req.Decision, TenderID: req.TenderID, Title: req.Title, ClientID: req.ClientID, Note: req.Note,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"handover": handoverJSON(res.Handover), "tender_id": res.Handover.TenderID, "versions_filed": res.Filed, "versions_deleted": res.Deleted,
	})
}

func (h *handoverHandlers) reopen(c *gin.Context) {
	hid, ok := pathID(c, "handover_id", errcode.HandoverNotFound)
	if !ok {
		return
	}
	key, err := web.IdempotencyKey(c, nil)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	res, _, err := h.handovers.Reopen(c.Request.Context(), web.Caller(c), key, hid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"handover": handoverJSON(res.Handover), "versions_restored": res.Restored})
}

func linkPath(c *gin.Context) (uuid.UUID, int, bool) {
	hid, ok := pathID(c, "handover_id", errcode.HandoverNotFound)
	if !ok {
		return uuid.Nil, 0, false
	}
	no, err := strconv.Atoi(c.Param("link_no"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.HandoverLinkNotFound, ""))
		return uuid.Nil, 0, false
	}
	return hid, no, true
}

func decodeBody(c *gin.Context, dst any) ([]byte, bool) {
	body, err := web.ReadBody(c)
	if err == nil {
		err = web.DecodeJSON(body, dst)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return nil, false
	}
	return body, true
}

// The upload request names a client file id and the recording the upload id, so each refuses the other's fields as
// unknown (LLD §5.2.1.5.5, §5.2.1.5.6).
type linkUploadJSON struct {
	uploadJSON
	Kind *string `json:"kind"`
}

type linkRecordingJSON struct {
	UploadID     *uuid.UUID `json:"upload_id"`
	Name         *string    `json:"name"`
	SizeBytes    *int64     `json:"size_bytes"`
	MediaType    *string    `json:"media_type"`
	SHA256       *string    `json:"sha256"`
	Kind         *string    `json:"kind"`
	DocumentRole *string    `json:"document_role"`
}

func (f linkUploadJSON) recording(field string) (documents.Recording, []*errcode.FieldError) {
	u, bad := f.upload(field, true)
	return linkRecording(field, u, f.Name, f.Kind, bad)
}

func (f linkRecordingJSON) recording(field string) (documents.Recording, []*errcode.FieldError) {
	u, bad := uploadJSON{Name: f.Name, SizeBytes: f.SizeBytes, MediaType: f.MediaType, SHA256: f.SHA256}.upload(field, false)
	out, bad := linkRecording(field, u, f.Name, f.Kind, bad)
	if fe := web.Optional(field+"document_role", f.DocumentRole, 64); fe != nil {
		bad = append(bad, fe)
	}
	out.Role = f.DocumentRole
	if f.UploadID == nil {
		bad = append(bad, &errcode.FieldError{Field: field + "upload_id", Message: "is required"})
	} else {
		out.UploadID = *f.UploadID
	}
	return out, bad
}

// linkRecording adds what both link requests bound beyond the shared upload file.
func linkRecording(field string, u documents.Upload, name, kind *string, bad []*errcode.FieldError,
) (documents.Recording, []*errcode.FieldError) {
	add := func(f, msg string) { bad = append(bad, &errcode.FieldError{Field: field + f, Message: msg}) }
	if name != nil && len(*name) > maxNameBytes {
		add("name", "is over 255 bytes")
	}
	if kind != nil && !slices.Contains([]string{"file", "archive"}, *kind) {
		add("kind", "is not file or archive")
	}
	return documents.Recording{Upload: u, Archive: kind != nil && *kind == "archive"}, bad
}

func linkRecordings[F interface {
	recording(field string) (documents.Recording, []*errcode.FieldError)
}](files []F, field string) ([]documents.Recording, error) {
	switch {
	case len(files) == 0:
		return nil, web.Validation(field, "holds at least 1 item")
	case len(files) > maxLinkFiles:
		return nil, errcode.New(errcode.UploadBatchTooLarge, "")
	}
	out := make([]documents.Recording, len(files))
	var bad []*errcode.FieldError
	for i, f := range files {
		r, fe := f.recording(fmt.Sprintf("%s[%d].", field, i))
		out[i], bad = r, append(bad, fe...)
	}
	return out, web.Fields(bad...)
}

func (h *handoverHandlers) linkUploadURLs(c *gin.Context) {
	hid, no, ok := linkPath(c)
	if !ok {
		return
	}
	var req struct {
		Files []linkUploadJSON `json:"files"`
	}
	if _, ok := decodeBody(c, &req); !ok {
		return
	}
	files, err := linkRecordings(req.Files, "files")
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	slots, err := h.handovers.LinkUploadURLs(c.Request.Context(), web.Caller(c), hid, no, files)
	respondSlots(c, slots, err)
}

func (h *handoverHandlers) linkFiles(c *gin.Context) {
	hid, no, ok := linkPath(c)
	if !ok {
		return
	}
	var req struct {
		Items []linkRecordingJSON `json:"items"`
	}
	body, ok := decodeBody(c, &req)
	if !ok {
		return
	}
	key, err := web.IdempotencyKey(c, body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items, err := linkRecordings(req.Items, "items")
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out, _, err := h.handovers.RecordLinkFiles(c.Request.Context(), web.Caller(c), key, hid, no, items)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"versions": attachmentsJSON(out.Versions, nil), "link": linkJSON(out.Link)})
}

func (h *handoverHandlers) markLink(c *gin.Context) {
	hid, no, ok := linkPath(c)
	if !ok {
		return
	}
	var req struct {
		State string `json:"state"`
	}
	if _, ok := decodeBody(c, &req); !ok {
		return
	}
	link, err := h.handovers.MarkLink(c.Request.Context(), web.Caller(c), hid, no, svcdoc.LinkState(req.State))
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, linkJSON(link))
}

type deliveryJSON struct {
	MessageRef         *string    `json:"message_ref"`
	ReceivedAt         *time.Time `json:"received_at"`
	InternetMessageID  string     `json:"internet_message_id"`
	ThreadRefs         []string   `json:"thread_refs"`
	Sender             *string    `json:"sender"`
	SenderCheck        *string    `json:"sender_check"`
	Subject            *string    `json:"subject"`
	MessageText        *string    `json:"message_text"`
	TextTruncated      *bool      `json:"text_truncated"`
	Unreadable         *bool      `json:"unreadable"`
	MailKind           *string    `json:"mail_kind"`
	MailKindSource     *string    `json:"mail_kind_source"`
	MailKindConfidence *float64   `json:"mail_kind_confidence"`
	Attachments        []struct {
		UploadID     uuid.UUID `json:"upload_id"`
		Name         string    `json:"name"`
		SizeBytes    int64     `json:"size_bytes"`
		MediaType    string    `json:"media_type"`
		SHA256       string    `json:"sha256"`
		DocumentRole *string   `json:"document_role"`
		MailPath     []string  `json:"mail_path"`
		LinkNo       *int      `json:"link_no"`
	} `json:"attachments"`
	LeftOut []struct {
		Name   string `json:"name"`
		Reason string `json:"reason"`
	} `json:"left_out"`
	LeftOutMore *int `json:"left_out_more_count"`
	Links       []struct {
		URL    *string `json:"url"`
		Text   *string `json:"text"`
		Result string  `json:"result"`
		Reason string  `json:"reason"`
	} `json:"links"`
	LinksMore *int `json:"links_more_count"`
}

// delivery refuses a body without a required field; the values are checked by the use case.
func (r deliveryJSON) delivery() (svcdoc.Delivery, error) {
	var missing []string
	for name, absent := range map[string]bool{
		"message_ref": r.MessageRef == nil, "received_at": r.ReceivedAt == nil, "sender_check": r.SenderCheck == nil,
		"subject": r.Subject == nil, "message_text": r.MessageText == nil, "text_truncated": r.TextTruncated == nil,
		"unreadable": r.Unreadable == nil, "mail_kind": r.MailKind == nil, "mail_kind_source": r.MailKindSource == nil,
		"attachments": r.Attachments == nil, "left_out": r.LeftOut == nil, "left_out_more_count": r.LeftOutMore == nil,
		"links": r.Links == nil, "links_more_count": r.LinksMore == nil,
	} {
		if absent {
			missing = append(missing, name)
		}
	}
	// The required fields whose zero value is a valid one: an empty path and an empty link text.
	for i, a := range r.Attachments {
		if a.MailPath == nil {
			missing = append(missing, fmt.Sprintf("attachments[%d].mail_path", i))
		}
	}
	for i, l := range r.Links {
		if l.URL == nil {
			missing = append(missing, fmt.Sprintf("links[%d].url", i))
		}
		if l.Text == nil {
			missing = append(missing, fmt.Sprintf("links[%d].text", i))
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return svcdoc.Delivery{}, web.Validation(strings.Join(missing, ", "), "is required")
	}
	d := svcdoc.Delivery{
		MessageRef: *r.MessageRef, ReceivedAt: *r.ReceivedAt, InternetMessageID: r.InternetMessageID, ThreadRefs: r.ThreadRefs,
		Sender: r.Sender, SenderCheck: *r.SenderCheck, Subject: *r.Subject, MessageText: *r.MessageText, TextTruncated: *r.TextTruncated,
		Unreadable: *r.Unreadable, MailKind: *r.MailKind, MailKindSource: *r.MailKindSource, MailKindConfidence: r.MailKindConfidence,
		LeftOutMore: *r.LeftOutMore, LinksMore: *r.LinksMore,
	}
	for _, a := range r.Attachments {
		d.Attachments = append(d.Attachments, svcdoc.DeliveredFile{
			UploadID: a.UploadID, Name: a.Name, SizeBytes: a.SizeBytes, MediaType: a.MediaType, SHA256: a.SHA256,
			DocumentRole: a.DocumentRole, MailPath: a.MailPath, LinkNo: a.LinkNo,
		})
	}
	for _, f := range r.LeftOut {
		d.LeftOut = append(d.LeftOut, svcdoc.LeftOutFile{Name: f.Name, Reason: f.Reason})
	}
	for _, l := range r.Links {
		d.Links = append(d.Links, svcdoc.DeliveredLink{URL: *l.URL, Text: *l.Text, Result: l.Result, Reason: l.Reason})
	}
	return d, nil
}

func (h *handoverHandlers) deliver(c *gin.Context) {
	body, err := web.ReadBodyUpTo(c, maxDeliveryBody)
	var req deliveryJSON
	if err == nil {
		err = web.DecodeJSON(body, &req)
	}
	var d svcdoc.Delivery
	if err == nil {
		d, err = req.delivery()
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	res, err := h.handovers.Deliver(c.Request.Context(), web.Caller(c), d)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	status := http.StatusCreated
	if res.Duplicate {
		status = http.StatusOK
	}
	c.JSON(status, gin.H{
		"handover_id": res.Handover.ID, "state": res.Handover.State, "tender_id": res.Handover.TenderID,
		"matched_tender_id": res.Handover.MatchedTenderID, "duplicate": res.Duplicate,
	})
}

func (h *handoverHandlers) uploadSlots(c *gin.Context) {
	var req struct {
		Files []uploadJSON `json:"files"`
	}
	if _, ok := decodeBody(c, &req); !ok {
		return
	}
	switch {
	case len(req.Files) == 0:
		web.AbortWithError(c, web.Validation("files", "is required"))
		return
	case len(req.Files) > maxSlotFiles:
		web.AbortWithError(c, errcode.New(errcode.UploadBatchTooLarge, ""))
		return
	}
	files := make([]documents.Upload, len(req.Files))
	var bad []*errcode.FieldError
	for i, f := range req.Files {
		u, fe := f.upload(fmt.Sprintf("files[%d].", i), true)
		files[i], bad = u, append(bad, fe...)
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	slots, err := h.handovers.UploadSlots(c.Request.Context(), web.Caller(c), files)
	respondSlots(c, slots, err)
}

// handoverJSON is a HandoverSummary. A mail whose text was cleared keeps only its file links, without their addresses.
func handoverJSON(v svcdoc.HandoverView) gin.H {
	out := gin.H{
		"id": v.ID, "state": v.State, "rejection_reason": v.RejectionReason,
		"received_at": v.ReceivedAt.UTC().Format(time.RFC3339Nano), "hold_expires_at": v.HoldExpiresAt.UTC().Format(time.RFC3339Nano),
		"decided_at": web.Time(v.DecidedAt), "subject": nil, "sender": nil, "attachment_count": v.AttachmentCount,
		"mail_kind": v.MailKind, "sender_check": v.SenderCheck, "hold_reasons": nil, "left_out": []any{}, "left_out_more_count": 0,
		"links_more_count": 0, "matched_tender": nil, "tender_id": v.TenderID, "record_version": v.RecordVersion,
	}
	if len(v.HoldReasons) > 0 {
		out["hold_reasons"] = v.HoldReasons
	}
	rows := map[int]svcdoc.FileLink{}
	outstanding := 0
	for _, l := range v.Links {
		rows[l.LinkNo] = l
		if l.State == svcdoc.LinkNeedsDownload {
			outstanding++
		}
	}
	links := []gin.H{}
	if v.Content != nil {
		out["subject"], out["sender"] = v.Content.Subject, v.Content.Sender
		if v.Content.LeftOut != nil {
			out["left_out"] = v.Content.LeftOut
		}
		out["left_out_more_count"], out["links_more_count"] = v.Content.LeftOutMore, v.Content.LinksMore
		for i, mail := range v.Content.Links {
			link := gin.H{"url": mail.URL, "text": mail.Text}
			if row, ok := rows[i+1]; ok {
				addLinkRow(link, row)
			}
			links = append(links, link)
		}
	} else {
		for _, l := range v.Links {
			link := gin.H{"url": nil, "text": nil}
			addLinkRow(link, l)
			links = append(links, link)
		}
	}
	out["links"], out["outstanding_link_count"] = links, outstanding
	if t := v.Matched; t != nil {
		out["matched_tender"] = gin.H{"tender_id": t.ID, "title": t.Title, "state": strings.ToLower(string(t.State))}
	}
	return out
}

func addLinkRow(link gin.H, row svcdoc.FileLink) {
	link["link_no"], link["state"] = row.LinkNo, row.State
	if row.Reason != nil {
		link["reason"] = *row.Reason
	}
}

func linkJSON(l svcdoc.LinkView) gin.H {
	out := gin.H{"url": l.URL, "text": l.Text}
	addLinkRow(out, l.FileLink)
	return out
}

func attachmentsJSON(vs []documents.Version, paths map[uuid.UUID][]string) []gin.H {
	out := make([]gin.H, len(vs))
	for i, v := range vs {
		path := paths[v.ID]
		if path == nil {
			path = []string{}
		}
		out[i] = gin.H{
			"version_id": v.ID, "name": v.Name, "media_type": v.MediaType, "size_bytes": v.SizeBytes, "document_role": v.Role,
			"role_source": v.RoleSource, "source": v.Source, "mail_link_no": v.MailLinkNo, "uploaded_by": v.UploadedBy,
			"scan_state": v.ScanState, "quarantine_reason": v.QuarantineReason, "mail_path": path,
		}
	}
	return out
}
