// Package documents holds the HTTP handlers of the Documents module (LLD §5.2.2).
package documents

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

type Services struct {
	Documents   *svcdoc.Documents
	Roles       *svcdoc.Roles
	Versions    *svcdoc.Versions
	Keys        *svcdoc.Keys
	Extractions *svcdoc.Extractions
	Addenda     *svcdoc.Addenda
	Handovers   *svcdoc.Handovers
	Log         errorLogger
	Callers     Callers
	// DeployedPhase gates the vendor-offer fields of a recording.
	DeployedPhase int
}

// errorLogger is the part of the service logger the handlers use.
type errorLogger interface {
	Error(msg string, fields map[string]any)
}

type handlers struct {
	docs  *svcdoc.Documents
	log   errorLogger
	phase int
}

// Routes lists the module's routes. Nil services still list them, for the spec checks.
func Routes(s Services) web.Routes {
	h := &handlers{docs: s.Documents, log: s.Log, phase: s.DeployedPhase}
	base := "/tenders/:tender_id/documents"
	version := base + "/:document_id/versions/:version_id"
	return web.Join(web.Routes{User: append(versionRoutes(s), []web.Route{
		{Method: http.MethodPost, Path: base + "/upload-urls", Phase: 1, Handlers: []gin.HandlerFunc{h.uploadURLs}},
		{Method: http.MethodPost, Path: base + "/archive-upload-urls", Phase: 1, Handlers: []gin.HandlerFunc{h.archiveURL}},
		{Method: http.MethodPost, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.record}},
		{Method: http.MethodGet, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodGet, Path: base + "/:document_id/versions", Phase: 1, Handlers: []gin.HandlerFunc{h.versions}},
		{Method: http.MethodGet, Path: version + "/content", Phase: 1, Handlers: []gin.HandlerFunc{h.content}},
	}...)}.Plus((&roleHandlers{roles: s.Roles}).routes()).Plus((&keyHandlers{keys: s.Keys, extractions: s.Extractions}).routes()).
		Plus((&addendumHandlers{addenda: s.Addenda}).routes()), (&tenantHandlers{docs: s.Documents}).routes(s.Callers),
		(&handoverHandlers{handovers: s.Handovers}).routes(s.Callers))
}

type uploadJSON struct {
	ClientFileID *string `json:"client_file_id"`
	Name         *string `json:"name"`
	SizeBytes    *int64  `json:"size_bytes"`
	MediaType    *string `json:"media_type"`
	SHA256       *string `json:"sha256"`
}

// upload validates one file of a request against the OpenAPI schema.
func (u uploadJSON) upload(field string, needClientID bool) (documents.Upload, []*errcode.FieldError) {
	var bad []*errcode.FieldError
	add := func(f, msg string) { bad = append(bad, &errcode.FieldError{Field: field + f, Message: msg}) }
	if needClientID {
		if fe := web.Required(field+"client_file_id", u.ClientFileID, 100); fe != nil {
			bad = append(bad, fe)
		}
	}
	if fe := web.Required(field+"name", u.Name, 500); fe != nil {
		bad = append(bad, fe)
	}
	if u.SizeBytes == nil || *u.SizeBytes < 1 {
		add("size_bytes", "is not a positive size")
	}
	if u.MediaType == nil || !documents.ValidMediaType(*u.MediaType) {
		add("media_type", "is not a media type")
	}
	if u.SHA256 == nil || !documents.ValidHash(*u.SHA256) {
		add("sha256", "is not a lower-case hex SHA-256")
	}
	if len(bad) > 0 {
		return documents.Upload{}, bad
	}
	out := documents.Upload{Name: *u.Name, SizeBytes: *u.SizeBytes, MediaType: *u.MediaType, SHA256: *u.SHA256}
	if u.ClientFileID != nil {
		out.ClientFileID = *u.ClientFileID
	}
	return out, nil
}

func (h *handlers) uploadURLs(c *gin.Context) {
	tid, body, ok := tenderBody(c)
	if !ok {
		return
	}
	files, err := parseFiles(body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	slots, err := h.docs.UploadURLs(c.Request.Context(), web.Caller(c), tid, files, false)
	respondSlots(c, slots, err)
}

// parseFiles reads the files of an UploadUrlRequest and checks each against the OpenAPI schema.
func parseFiles(body []byte) ([]documents.Upload, error) {
	var req struct {
		Files []uploadJSON `json:"files"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		return nil, err
	}
	if len(req.Files) == 0 {
		return nil, web.Validation("files", "is required")
	}
	if len(req.Files) > documents.MaxBatch {
		return nil, errcode.New(errcode.UploadBatchTooLarge, "")
	}
	files := make([]documents.Upload, len(req.Files))
	var bad []*errcode.FieldError
	for i, f := range req.Files {
		u, fe := f.upload(fmt.Sprintf("files[%d].", i), true)
		files[i], bad = u, append(bad, fe...)
	}
	if err := web.Fields(bad...); err != nil {
		return nil, err
	}
	return files, nil
}

func (h *handlers) archiveURL(c *gin.Context) {
	tid, body, ok := tenderBody(c)
	if !ok {
		return
	}
	var req uploadJSON
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	u, bad := req.upload("", false)
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	slots, err := h.docs.UploadURLs(c.Request.Context(), web.Caller(c), tid, []documents.Upload{u}, true)
	respondSlots(c, slots, err)
}

func respondSlots(c *gin.Context, slots []documents.Slot, err error) {
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := make([]gin.H, len(slots))
	for i, s := range slots {
		out[i] = gin.H{
			"client_file_id": s.ClientFileID, "upload_id": s.UploadID, "put_url": s.URL, "required_headers": s.Headers,
			"expires_at": s.ExpiresAt.UTC().Format(time.RFC3339), "duplicate_of_version_id": s.DuplicateOfID,
		}
	}
	c.JSON(http.StatusOK, gin.H{"slots": out})
}

func (h *handlers) record(c *gin.Context) {
	tid, body, ok := tenderBody(c)
	if !ok {
		return
	}
	key, err := web.IdempotencyKey(c, body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req struct {
		Documents []struct {
			uploadJSON
			UploadID           *uuid.UUID `json:"upload_id"`
			Kind               *string    `json:"kind"`
			DocumentRole       *string    `json:"document_role"`
			ReplacesDocumentID *uuid.UUID `json:"replaces_document_id"`
			PackageID          *uuid.UUID `json:"package_id"`
			VendorID           *uuid.UUID `json:"vendor_id"`
			PartnerID          *uuid.UUID `json:"partner_id"`
		} `json:"documents"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if len(req.Documents) == 0 {
		web.AbortWithError(c, web.Validation("documents", "holds at least 1 item"))
		return
	}
	items := make([]documents.Recording, len(req.Documents))
	var bad []*errcode.FieldError
	for i, d := range req.Documents {
		field := fmt.Sprintf("documents[%d].", i)
		u, fe := d.upload(field, false)
		bad = append(bad, fe...)
		if d.UploadID == nil {
			bad = append(bad, &errcode.FieldError{Field: field + "upload_id", Message: "is required"})
			continue
		}
		if d.Kind != nil && !slices.Contains([]string{"file", "archive"}, *d.Kind) {
			bad = append(bad, &errcode.FieldError{Field: field + "kind", Message: "is not file or archive"})
		}
		bad = append(bad, h.offerFields(field, d.PackageID, d.VendorID, d.PartnerID)...)
		if fe := web.Optional(field+"document_role", d.DocumentRole, 64); fe != nil {
			bad = append(bad, fe)
		}
		items[i] = documents.Recording{
			UploadID: *d.UploadID, Archive: d.Kind != nil && *d.Kind == "archive", Upload: u, Role: d.DocumentRole,
			ReplacesDocumentID: d.ReplacesDocumentID, PackageID: d.PackageID, VendorID: d.VendorID, PartnerID: d.PartnerID,
		}
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	versions, _, err := h.docs.Record(c.Request.Context(), web.Caller(c), key, tid, items)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := gin.H{"versions": versionsJSON(versions)}
	if expansion := archiveExpansion(versions); expansion != "" {
		out["archive_expansion"] = expansion
	}
	c.JSON(http.StatusCreated, out)
}

// offerFields checks the pair that files a document as a vendor's offer (§7.5.7): both or neither.
func (h *handlers) offerFields(field string, packageID, vendorID, partnerID *uuid.UUID) []*errcode.FieldError {
	if h.phase < 2 {
		var sent []*errcode.FieldError
		for _, f := range []struct {
			name string
			id   *uuid.UUID
		}{{"package_id", packageID}, {"vendor_id", vendorID}, {"partner_id", partnerID}} {
			if f.id != nil {
				sent = append(sent, &errcode.FieldError{Field: field + f.name, Message: "vendor offers arrive in release phase 2"})
			}
		}
		return sent
	}
	var bad []*errcode.FieldError
	switch {
	case packageID != nil && vendorID == nil:
		bad = append(bad, &errcode.FieldError{Field: field + "vendor_id", Message: "is required with package_id"})
	case vendorID != nil && packageID == nil:
		bad = append(bad, &errcode.FieldError{Field: field + "package_id", Message: "is required with vendor_id"})
	}
	if partnerID != nil && (packageID != nil || vendorID != nil) {
		bad = append(bad, &errcode.FieldError{Field: field + "partner_id", Message: "is not given with package_id or vendor_id"})
	}
	return bad
}

// archiveExpansion is pending while any recorded archive awaits its expansion and done when every recorded archive holds
// its files already (§7.2.2 step 12); it is empty when no archive was recorded.
func archiveExpansion(versions []documents.Version) string {
	out := ""
	for _, v := range versions {
		if v.ArchiveExpansion == nil {
			continue
		}
		if *v.ArchiveExpansion == "pending" {
			return "pending"
		}
		out = "done"
	}
	return out
}

func (h *handlers) list(c *gin.Context) {
	tid, ok := pathID(c, "tender_id", errcode.TenderNotFound)
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := portdoc.ListFilter{Limit: web.ParseLimit(c, &bad), View: documents.ListView(c.DefaultQuery("view", "current"))}
	if !slices.Contains([]documents.ListView{documents.ViewCurrent, documents.ViewDeleted, documents.ViewQuarantined}, f.View) {
		bad = append(bad, &errcode.FieldError{Field: "view", Message: "is not current, deleted or quarantined"})
	}
	if s, ok := c.GetQuery("ingest_state"); ok {
		st := documents.IngestState(s)
		if !slices.Contains([]documents.IngestState{documents.IngestReceived, documents.IngestClassified, documents.IngestIndexed, documents.IngestQuarantined}, st) {
			bad = append(bad, &errcode.FieldError{Field: "ingest_state", Message: "is not an ingestion state"})
		}
		f.IngestState = &st
	}
	if r, ok := c.GetQuery("document_role"); ok {
		if fe := web.CheckText("document_role", r, 64); fe != nil {
			bad = append(bad, fe)
		}
		f.Role = &r
	}
	if raw, ok := c.GetQuery("addendum_pending"); ok {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			bad = append(bad, &errcode.FieldError{Field: "addendum_pending", Message: "is not true or false"})
		}
		f.AddendumPending = v
	}
	if n, ok := c.GetQuery("name"); ok {
		if len([]rune(n)) < 2 || web.CheckText("name", n, 100) != nil {
			bad = append(bad, &errcode.FieldError{Field: "name", Message: "is not 2 to 100 characters of text"})
		}
		f.NameContains = &n
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := listCursor(c, &f); err != nil {
		web.AbortWithError(c, err)
		return
	}
	page, err := h.docs.List(c.Request.Context(), web.Caller(c), tid, f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var next *string
	if page.Next != nil {
		s := encodeListCursor(f, *page.Next)
		next = &s
	}
	c.JSON(http.StatusOK, gin.H{"items": versionsJSON(page.Items), "next_cursor": next})
}

// listCursor reads the keyset of the list's order: received time, purge time or name, then id.
type listCursorJSON struct {
	At   *time.Time `json:"a,omitempty"`
	Name *string    `json:"n,omitempty"`
	ID   uuid.UUID  `json:"i"`
}

func listCursor(c *gin.Context, f *portdoc.ListFilter) error {
	raw := c.Query("cursor")
	if raw == "" {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	var cur listCursorJSON
	if err != nil || json.Unmarshal(b, &cur) != nil || cur.ID == uuid.Nil || (cur.At == nil && cur.Name == nil) {
		return errcode.New(errcode.InvalidCursor, "")
	}
	f.AfterAt, f.AfterName, f.AfterID = cur.At, cur.Name, &cur.ID
	return nil
}

func encodeListCursor(f portdoc.ListFilter, last documents.Version) string {
	cur := listCursorJSON{ID: last.ID}
	switch {
	case f.NameContains != nil:
		n := ""
		if last.Name != nil {
			n = *last.Name
		}
		cur.Name = &n
	case f.View == documents.ViewDeleted:
		cur.At = last.PurgeDueAt
	default:
		at := last.ReceivedAt
		cur.At = &at
	}
	b, _ := json.Marshal(cur)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (h *handlers) versions(c *gin.Context) {
	tid, ok := pathID(c, "tender_id", errcode.TenderNotFound)
	if !ok {
		return
	}
	did, ok := pathID(c, "document_id", errcode.DocumentNotFound)
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	offset, err := web.DecodeOffset(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var after *int
	if offset > 0 {
		after = &offset
	}
	page, err := h.docs.Versions(c.Request.Context(), web.Caller(c), tid, did, after, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var next *string
	if page.Next != nil {
		s := web.EncodeOffset(page.Next.VersionNo)
		next = &s
	}
	c.JSON(http.StatusOK, gin.H{"items": versionsJSON(page.Items), "next_cursor": next})
}

func (h *handlers) content(c *gin.Context) {
	tid, ok := pathID(c, "tender_id", errcode.TenderNotFound)
	if !ok {
		return
	}
	did, ok := pathID(c, "document_id", errcode.DocumentVersionNotFound)
	if !ok {
		return
	}
	vid, ok := pathID(c, "version_id", errcode.DocumentVersionNotFound)
	if !ok {
		return
	}
	v, body, err := h.docs.Content(c.Request.Context(), web.Caller(c), tid, did, vid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	defer func() { _ = body.Close() }()
	name := "document"
	if v.Name != nil {
		name = *v.Name
	}
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	c.Header("Content-Length", strconv.FormatInt(v.SizeBytes, 10))
	c.Status(http.StatusOK)
	c.Header("Content-Type", v.MediaType)
	if _, err := io.Copy(c.Writer, body); err != nil && h.log != nil {
		h.log.Error("document content stream ended early", map[string]any{
			"tender_id": tid.String(), "document_id": did.String(), "version_id": vid.String(), "error": err.Error(),
		})
	}
}

func versionsJSON(vs []documents.Version) []gin.H {
	out := make([]gin.H, len(vs))
	for i, v := range vs {
		out[i] = gin.H{
			"version_id": v.ID, "document_id": v.DocumentID, "version_no": v.VersionNo, "name": v.Name, "folder_path": v.FolderPath,
			"media_type": v.MediaType, "size_bytes": v.SizeBytes, "content_hash": v.ContentHash,
			"received_at": v.ReceivedAt.UTC().Format(time.RFC3339Nano), "ingest_state": v.IngestState, "ingest_stage": v.IngestStage,
			"ingest_failure_count": v.IngestFailures, "quarantine_reason": v.QuarantineReason, "searchable": v.Searchable(),
			"scan_state":    v.ScanState,
			"document_role": v.Role, "role_source": v.RoleSource, "role_confidence": v.RoleConfidence, "role_version": v.RoleVersion,
			"role_reindex_pending":    v.RoleReindexPending(),
			"duplicate_of_version_id": v.DuplicateOfID, "handover_id": v.HandoverID, "archive_version_id": v.ArchiveVersionID,
			"source": v.Source, "mail_link_no": v.MailLinkNo, "uploaded_by": v.UploadedBy,
			"package_id": v.PackageID, "vendor_id": v.VendorID, "partner_id": v.PartnerID, "addendum_pending": v.AddendumPending(),
			"addendum_reasons": v.AddendumReasons, "addendum_material": v.AddendumMaterial, "deleted_at": web.Time(v.DeletedAt),
			"deleted_reason": v.DeletedReason, "purge_due_at": web.Time(v.PurgeDueAt), "purged": v.PurgedAt != nil,
			"record_version": v.RecordVersion,
		}
	}
	return out
}

func tenderBody(c *gin.Context) (uuid.UUID, []byte, bool) {
	tid, ok := pathID(c, "tender_id", errcode.TenderNotFound)
	if !ok {
		return uuid.Nil, nil, false
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return uuid.Nil, nil, false
	}
	return tid, body, true
}

func pathID(c *gin.Context, name string, notFound errcode.Code) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param(name))
	if err != nil {
		web.AbortWithError(c, errcode.New(notFound, ""))
		return uuid.Nil, false
	}
	return id, true
}
