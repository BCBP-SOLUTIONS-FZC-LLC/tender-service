package authoring

import (
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

const (
	maxNote     = 4000
	maxQuestion = 20000
	maxRef      = 200

	roundMessage = "is not a positive integer no greater than 2147483647"
)

var (
	gapStates      = []string{"open", "awaiting_external_input", "closed"}
	gapSources     = []string{"required_document", "key_information_field", "required_fact", "unsupported_statement", "insufficient_evidence"}
	gapActions     = []string{svcauth.ActionSupplied, svcauth.ActionAwaiting, svcauth.ActionNotInScope, svcauth.ActionAccepted, svcauth.ActionReopen}
	itemStates     = []string{"drafted", "issued", "responded", "accepted", "followed_up"}
	impacts        = []string{"price", "programme", "scope", "none"}
	clarifyingKind = map[string]bool{"company_question": false, "counterparty_item": true}
)

// registerHandlers serve the gaps and the Clarification Register (§7.3.20, §7.3.21).
type registerHandlers struct {
	svc *svcauth.Authoring
}

func (h *registerHandlers) routes() []web.Route {
	g := "/tenders/:tender_id/gaps"
	c := "/tenders/:tender_id/clarifications"
	item := c + "/:clarification_id"
	return []web.Route{
		{Method: http.MethodGet, Path: g, Phase: 1, Handlers: []gin.HandlerFunc{h.gaps}},
		{Method: http.MethodPost, Path: g + "/:gap_id/resolution", Phase: 1, Handlers: []gin.HandlerFunc{h.resolve}},
		{Method: http.MethodGet, Path: c, Phase: 1, Handlers: []gin.HandlerFunc{h.items}},
		{Method: http.MethodPost, Path: c, Phase: 1, Handlers: []gin.HandlerFunc{h.create}},
		{Method: http.MethodGet, Path: c + "/export", Phase: 1, Handlers: []gin.HandlerFunc{h.export}},
		{Method: http.MethodGet, Path: item, Phase: 1, Handlers: []gin.HandlerFunc{h.item}},
		{Method: http.MethodPatch, Path: item, Phase: 1, Handlers: []gin.HandlerFunc{h.patch}},
		{Method: http.MethodDelete, Path: item, Phase: 1, Handlers: []gin.HandlerFunc{h.discard}},
		{Method: http.MethodPost, Path: item + "/acceptance", Phase: 1, Handlers: []gin.HandlerFunc{h.accept}},
		{Method: http.MethodPost, Path: item + "/follow-up", Phase: 1, Handlers: []gin.HandlerFunc{h.followUp}},
		{Method: http.MethodPost, Path: item + "/issue", Phase: 1, Handlers: []gin.HandlerFunc{h.issue}},
		{Method: http.MethodPost, Path: item + "/response", Phase: 1, Handlers: []gin.HandlerFunc{h.respond}},
	}
}

func queryEnum(c *gin.Context, name string, allowed []string, bad *[]*errcode.FieldError) *string {
	raw, ok := c.GetQuery(name)
	if !ok {
		return nil
	}
	if !slices.Contains(allowed, raw) {
		*bad = append(*bad, &errcode.FieldError{Field: name, Message: "is not an allowed value"})
		return nil
	}
	return &raw
}

func queryBool(c *gin.Context, name string, bad *[]*errcode.FieldError) *bool {
	raw, ok := c.GetQuery(name)
	if !ok {
		return nil
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		*bad = append(*bad, &errcode.FieldError{Field: name, Message: "is not a boolean"})
		return nil
	}
	return &b
}

func enum(field string, v *string, allowed []string) *errcode.FieldError {
	if v != nil && !slices.Contains(allowed, *v) {
		return &errcode.FieldError{Field: field, Message: "is not an allowed value"}
	}
	return nil
}

func required(field string, present bool) *errcode.FieldError {
	if present {
		return nil
	}
	return &errcode.FieldError{Field: field, Message: "is required"}
}

func (h *registerHandlers) gaps(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := portauth.GapFilter{Limit: web.ParseLimit(c, &bad), SectionID: web.QueryUUID(c, "section_id", &bad)}
	if s := queryEnum(c, "state", gapStates, &bad); s != nil {
		st := authoring.GapState(*s)
		f.State = &st
	}
	if s := queryEnum(c, "source", gapSources, &bad); s != nil {
		src := authoring.GapSource(*s)
		f.Source = &src
	}
	if b := queryBool(c, "open_only", &bad); b != nil {
		f.OpenOnly = *b
	}
	after, err := web.DecodeID(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	f.After = after
	page, err := h.svc.Gaps(c.Request.Context(), web.Caller(c), ids[0], f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, v := range page.Items {
		items[i] = gapJSON(v)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": idCursor(page.Next)})
}

func (h *registerHandlers) resolve(c *gin.Context) {
	ids, body, key, ok := optionalKeyed(c, "tender_id", "gap_id")
	if !ok {
		return
	}
	var req struct {
		Action        *string    `json:"action"`
		RecordVersion *int64     `json:"record_version"`
		Assumption    *string    `json:"assumption"`
		Value         *string    `json:"value"`
		Note          *string    `json:"note"`
		ItemID        *uuid.UUID `json:"clarification_item_id"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(required("action", req.Action != nil), enum("action", req.Action, gapActions),
		required("record_version", req.RecordVersion != nil), web.Optional("assumption", req.Assumption, maxNote),
		web.Optional("value", req.Value, maxNote), web.Optional("note", req.Note, maxNote)); err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, err := h.svc.ResolveGap(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], svcauth.GapResolution{
		Action: *req.Action, RecordVersion: *req.RecordVersion, Assumption: req.Assumption, Value: req.Value, Note: req.Note, ItemID: req.ItemID,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gapJSON(v))
}

func gapJSON(v svcauth.GapView) gin.H {
	return gin.H{
		"id": v.ID, "source": v.Source, "subject_key": v.SubjectKey, "section_id": v.SectionID, "state": v.State,
		"resolution": v.Resolution, "clarification_item_id": v.ClarificationItemID, "closed_by_subject_id": v.ClosedBy,
		"closed_at": web.Time(v.ClosedAt), "description": v.Description, "assumption": v.Assumption,
		"record_version": v.RecordVersion, "created_at": v.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func queryRound(c *gin.Context, bad *[]*errcode.FieldError) *int {
	raw, given := c.GetQuery("round")
	if !given {
		return nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > math.MaxInt32 {
		*bad = append(*bad, &errcode.FieldError{Field: "round", Message: roundMessage})
		return nil
	}
	return &n
}

func (h *registerHandlers) export(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	in := svcauth.RegisterExport{
		PackageID: web.QueryUUID(c, "package_id", &bad), VendorID: web.QueryUUID(c, "vendor_id", &bad), Round: queryRound(c, &bad),
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	file, err := h.svc.ExportRegister(c.Request.Context(), web.Caller(c), ids[0], in)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+file.Name+`"`)
	c.Data(http.StatusOK, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", file.Body)
}

func (h *registerHandlers) items(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := portauth.ClarificationFilter{
		Limit: web.ParseLimit(c, &bad), PackageID: web.QueryUUID(c, "package_id", &bad), VendorID: web.QueryUUID(c, "vendor_id", &bad),
		FromCounterparty: queryBool(c, "from_counterparty", &bad),
	}
	if s := queryEnum(c, "state", itemStates, &bad); s != nil {
		st := authoring.ClarificationState(*s)
		f.State = &st
	}
	f.Round = queryRound(c, &bad)
	if b := queryBool(c, "open_only", &bad); b != nil {
		f.OpenOnly = *b
	}
	after, err := web.DecodeID(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	f.After = after
	page, err := h.svc.Clarifications(c.Request.Context(), web.Caller(c), ids[0], f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, v := range page.Items {
		items[i] = itemJSON(v)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": idCursor(page.Next)})
}

func (h *registerHandlers) item(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "clarification_id")
	if !ok {
		return
	}
	v, err := h.svc.Clarification(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, itemDetailJSON(v))
}

func (h *registerHandlers) create(c *gin.Context) {
	ids, body, key, ok := keyed(c, "tender_id")
	if !ok {
		return
	}
	var req struct {
		Kind            *string    `json:"kind"`
		Question        *string    `json:"question"`
		DepartmentID    *uuid.UUID `json:"raised_by_department_id"`
		PackageID       *uuid.UUID `json:"package_id"`
		VendorID        *uuid.UUID `json:"vendor_id"`
		StageID         *uuid.UUID `json:"stage_id"`
		Confidential    bool       `json:"confidential"`
		Reference       *string    `json:"reference"`
		SourceVersionID *uuid.UUID `json:"source_document_version_id"`
		Round           *int       `json:"round"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var kindBad *errcode.FieldError
	if req.Kind != nil {
		if _, known := clarifyingKind[*req.Kind]; !known {
			kindBad = &errcode.FieldError{Field: "kind", Message: "is not an allowed value"}
		}
	}
	var roundBad *errcode.FieldError
	if req.Round != nil && (*req.Round < 1 || *req.Round > math.MaxInt32) {
		roundBad = &errcode.FieldError{Field: "round", Message: roundMessage}
	}
	if err := web.Fields(required("kind", req.Kind != nil), kindBad, web.Required("question", req.Question, maxQuestion),
		web.Optional("reference", req.Reference, maxRef), roundBad); err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, err := h.svc.CreateClarification(c.Request.Context(), web.Caller(c), key, ids[0], svcauth.NewClarification{
		Counterparty: clarifyingKind[*req.Kind], Question: *req.Question, DepartmentID: req.DepartmentID, PackageID: req.PackageID,
		VendorID: req.VendorID, StageID: req.StageID, SourceVersionID: req.SourceVersionID, Confidential: req.Confidential,
		Reference: req.Reference, Round: req.Round,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, itemJSON(v))
}

func (h *registerHandlers) patch(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "clarification_id")
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req struct {
		RecordVersion *int64     `json:"record_version"`
		Question      *string    `json:"question"`
		PackageID     *uuid.UUID `json:"package_id"`
		VendorID      *uuid.UUID `json:"vendor_id"`
		StageID       *uuid.UUID `json:"stage_id"`
		Confidential  *bool      `json:"confidential"`
		Reference     *string    `json:"reference"`
		Impact        *string    `json:"impact"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(required("record_version", req.RecordVersion != nil), web.Optional("question", req.Question, maxQuestion),
		web.Optional("reference", req.Reference, maxRef), enum("impact", req.Impact, impacts)); err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, err := h.svc.PatchClarification(c.Request.Context(), web.Caller(c), ids[0], ids[1], svcauth.ClarificationPatch{
		RecordVersion: *req.RecordVersion, Question: req.Question, PackageID: req.PackageID, VendorID: req.VendorID, StageID: req.StageID,
		Confidential: req.Confidential, Reference: req.Reference, Impact: req.Impact,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, itemJSON(v))
}

func (h *registerHandlers) discard(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "clarification_id")
	if !ok {
		return
	}
	rv, err := strconv.ParseInt(c.Query("record_version"), 10, 64)
	if err != nil {
		web.AbortWithError(c, web.Validation("record_version", "is required"))
		return
	}
	if err := h.svc.DiscardClarification(c.Request.Context(), web.Caller(c), ids[0], ids[1], rv); err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *registerHandlers) accept(c *gin.Context) {
	ids, body, key, ok := optionalKeyed(c, "tender_id", "clarification_id")
	if !ok {
		return
	}
	var req struct {
		Note          *string `json:"note"`
		RecordVersion *int64  `json:"record_version"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(required("record_version", req.RecordVersion != nil), web.Optional("note", req.Note, maxNote)); err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, err := h.svc.AcceptClarification(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], req.Note, *req.RecordVersion)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, itemJSON(v))
}

func (h *registerHandlers) followUp(c *gin.Context) {
	ids, body, key, ok := keyed(c, "tender_id", "clarification_id")
	if !ok {
		return
	}
	var req struct {
		Question      *string    `json:"question"`
		DepartmentID  *uuid.UUID `json:"raised_by_department_id"`
		Confidential  *bool      `json:"confidential"`
		RecordVersion *int64     `json:"record_version"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(web.Required("question", req.Question, maxQuestion), required("raised_by_department_id", req.DepartmentID != nil),
		required("record_version", req.RecordVersion != nil)); err != nil {
		web.AbortWithError(c, err)
		return
	}
	prev, next, err := h.svc.FollowUpClarification(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], svcauth.FollowUp{
		Question: *req.Question, DepartmentID: *req.DepartmentID, Confidential: req.Confidential, RecordVersion: *req.RecordVersion,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"previous": itemJSON(prev), "follow_up": itemJSON(next)})
}

func (h *registerHandlers) issue(c *gin.Context) {
	ids, body, key, ok := keyed(c, "tender_id", "clarification_id")
	if !ok {
		return
	}
	var req struct {
		SubmissionID  *uuid.UUID `json:"submission_id"`
		RecordVersion *int64     `json:"record_version"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(required("submission_id", req.SubmissionID != nil), required("record_version", req.RecordVersion != nil)); err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, err := h.svc.IssueClarification(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], *req.SubmissionID, *req.RecordVersion)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, itemJSON(v))
}

func (h *registerHandlers) respond(c *gin.Context) {
	ids, body, key, ok := optionalKeyed(c, "tender_id", "clarification_id")
	if !ok {
		return
	}
	var req struct {
		Response      *string    `json:"response"`
		RespondedAt   *time.Time `json:"responded_at"`
		Impact        *string    `json:"impact"`
		RecordVersion *int64     `json:"record_version"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(web.Required("response", req.Response, maxQuestion), enum("impact", req.Impact, impacts),
		required("record_version", req.RecordVersion != nil)); err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, err := h.svc.RespondClarification(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], svcauth.ClarificationResponse{
		Response: *req.Response, RespondedAt: req.RespondedAt, Impact: req.Impact, RecordVersion: *req.RecordVersion,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, itemJSON(v))
}

// itemDetailJSON is the item fields with the chain, which only the single-item read gives.
func itemDetailJSON(v svcauth.ClarificationView) gin.H {
	out := itemJSON(v)
	chain := make([]gin.H, len(v.Chain))
	for i, l := range v.Chain {
		chain[i] = gin.H{"id": l.ID, "state": l.State, "round": l.Round}
	}
	out["chain"] = chain
	return out
}

func itemJSON(v svcauth.ClarificationView) gin.H {
	return gin.H{
		"id": v.ID, "stage_id": v.StageID, "package_id": v.PackageID, "vendor_id": v.VendorID, "from_counterparty": v.FromCounterparty,
		"raised_by_department_id": v.RaisedByDepartmentID, "round": v.Round, "parent_item_id": v.ParentItemID, "state": v.State,
		"reference": v.Reference, "impact": v.Impact, "confidential": v.Confidential, "late": v.Late,
		"source_document_version_id": v.SourceDocumentVersionID, "issued_in_submission_id": v.IssuedInSubmissionID,
		"issued_at": web.Time(v.IssuedAt), "responded_at": web.Time(v.RespondedAt), "accepted_at": web.Time(v.AcceptedAt),
		"question": v.Question, "response": v.Response, "acceptance_note": v.AcceptanceNote,
		"record_version": v.RecordVersion,
	}
}
