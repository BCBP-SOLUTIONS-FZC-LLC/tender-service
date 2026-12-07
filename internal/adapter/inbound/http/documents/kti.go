package documents

import (
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

type keyHandlers struct {
	keys        *svcdoc.Keys
	extractions *svcdoc.Extractions
}

func (h *keyHandlers) routes() []web.Route {
	base := "/tenders/:tender_id"
	return []web.Route{
		{Method: http.MethodGet, Path: base + "/key-information", Phase: 1, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodGet, Path: base + "/key-information/versions", Phase: 1, Handlers: []gin.HandlerFunc{h.versions}},
		{Method: http.MethodPatch, Path: base + "/key-information/fields/:field_key", Phase: 1, Handlers: []gin.HandlerFunc{h.change}},
		{Method: http.MethodGet, Path: base + "/returnables", Phase: 1, Handlers: []gin.HandlerFunc{h.returnables}},
		{Method: http.MethodPut, Path: base + "/returnables/:field_key/mark", Phase: 1, Handlers: []gin.HandlerFunc{h.mark}},
		{Method: http.MethodPost, Path: base + "/extractions", Phase: 1, Handlers: []gin.HandlerFunc{h.requestExtraction}},
	}
}

func (h *keyHandlers) get(c *gin.Context) {
	tid, ok := pathID(c, "tender_id", errcode.TenderNotFound)
	if !ok {
		return
	}
	q := svcdoc.KeyQuery{Group: c.Query("group"), FieldKeys: c.QueryArray("field_key"), Compare: c.Query("compare") == "true"}
	var bad []*errcode.FieldError
	if s, ok := c.GetQuery("version_no"); ok {
		n64, err := strconv.ParseInt(s, 10, 32)
		if err != nil || n64 < 1 {
			bad = append(bad, &errcode.FieldError{Field: "version_no", Message: "is not a positive integer up to 2147483647"})
		}
		n := int(n64)
		q.VersionNo = &n
	}
	if s, ok := c.GetQuery("compare"); ok && s != "true" && s != "false" {
		bad = append(bad, &errcode.FieldError{Field: "compare", Message: "is not true or false"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	view, err := h.keys.Get(c.Request.Context(), web.Caller(c), tid, q)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := gin.H{
		"version_no": view.Version.VersionNo, "profile_version": view.Version.ProfileVersion, "evidence_grade": view.Info.EvidenceGrade,
		"source_document_version_id": view.Version.SourceDocumentVersionID, "created_at": view.Version.CreatedAt.UTC().Format(time.RFC3339Nano),
		"record_version": view.Version.RecordVersion, "is_latest": view.Latest, "fields": fieldsJSON(view.Info.Fields),
	}
	if q.Compare {
		out["changed_field_keys"] = view.Changed
	}
	c.JSON(http.StatusOK, out)
}

func (h *keyHandlers) versions(c *gin.Context) {
	tid, ok := pathID(c, "tender_id", errcode.TenderNotFound)
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	before, err := web.DecodeOffset(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var cursor *int
	if before > 0 {
		cursor = &before
	}
	vs, err := h.keys.Versions(c.Request.Context(), web.Caller(c), tid, cursor, limit+1)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var next *string
	if len(vs) > limit {
		vs = vs[:limit]
		s := web.EncodeOffset(vs[limit-1].VersionNo)
		next = &s
	}
	items := make([]gin.H, len(vs))
	for i, v := range vs {
		items[i] = gin.H{
			"version_no": v.VersionNo, "source_document_version_id": v.SourceDocumentVersionID, "profile_version": v.ProfileVersion,
			"created_at": v.CreatedAt.UTC().Format(time.RFC3339Nano),
		}
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

var fieldChanges = []string{
	documents.ChangeConfirm, documents.ChangeDispute, documents.ChangeChooseExtract, documents.ChangeCorrect, documents.ChangeSupply,
}

func (h *keyHandlers) change(c *gin.Context) {
	tid, body, ok := tenderBody(c)
	if !ok {
		return
	}
	var req struct {
		VersionNo      *int           `json:"kti_version_no"`
		Revision       *int           `json:"field_revision"`
		Change         *string        `json:"change"`
		ExtractID      *string        `json:"extract_id"`
		Interpretation map[string]any `json:"interpretation"`
		Note           *string        `json:"note"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := tokens(req.VersionNo, req.Revision, true)
	if req.Change == nil || !slices.Contains(fieldChanges, *req.Change) {
		bad = append(bad, &errcode.FieldError{Field: "change", Message: "is not a field change"})
	}
	bad = append(bad, web.Optional("extract_id", req.ExtractID, 64))
	if req.Note != nil && *req.Note == "" {
		bad = append(bad, &errcode.FieldError{Field: "note", Message: "is empty"})
	} else {
		bad = append(bad, web.Optional("note", req.Note, 2000))
	}
	if req.Change != nil && *req.Change == documents.ChangeChooseExtract && req.ExtractID == nil {
		bad = append(bad, &errcode.FieldError{Field: "extract_id", Message: "is required to choose an extract"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	ch := documents.FieldChange{Kind: *req.Change, Interpretation: req.Interpretation}
	if req.ExtractID != nil {
		ch.ExtractID = *req.ExtractID
	}
	f, err := h.keys.Change(c.Request.Context(), web.Caller(c), tid, c.Param("field_key"), svcdoc.KeyChange{
		VersionNo: *req.VersionNo, Revision: *req.Revision, Change: ch, Note: req.Note,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, fieldsJSON([]documents.KeyField{f})[0])
}

func (h *keyHandlers) returnables(c *gin.Context) {
	tid, ok := pathID(c, "tender_id", errcode.TenderNotFound)
	if !ok {
		return
	}
	v, fields, err := h.keys.Returnables(c.Request.Context(), web.Caller(c), tid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(fields))
	outstanding := 0
	for i, f := range fields {
		items[i] = returnableJSON(f)
		if f.ReturnableStatus() == documents.ReturnableOutstanding {
			outstanding++
		}
	}
	c.JSON(http.StatusOK, gin.H{"kti_version_no": v.VersionNo, "items": items, "outstanding_count": outstanding})
}

func (h *keyHandlers) mark(c *gin.Context) {
	tid, body, ok := tenderBody(c)
	if !ok {
		return
	}
	var req struct {
		VersionNo *int    `json:"kti_version_no"`
		Revision  *int    `json:"field_revision"`
		Status    *string `json:"status"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	// An addendum returnable is no field of a Key Tender Information version, so it states no version number.
	_, addendum := documents.ParseAddendumKey(c.Param("field_key"))
	bad := tokens(req.VersionNo, req.Revision, !addendum)
	statuses := []string{documents.ReturnableSupplied, documents.ReturnableNotApplicable, documents.ReturnableOutstanding}
	if req.Status == nil || !slices.Contains(statuses, *req.Status) {
		bad = append(bad, &errcode.FieldError{Field: "status", Message: "is not supplied, not_applicable or outstanding"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	versionNo := 0
	if req.VersionNo != nil {
		versionNo = *req.VersionNo
	}
	f, err := h.keys.Mark(c.Request.Context(), web.Caller(c), tid, c.Param("field_key"), versionNo, *req.Revision, *req.Status)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, returnableJSON(f))
}

func (h *keyHandlers) requestExtraction(c *gin.Context) {
	tid, ok := pathID(c, "tender_id", errcode.TenderNotFound)
	if !ok {
		return
	}
	body, err := web.ReadOptionalBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	key, err := web.IdempotencyKey(c, body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	due, err := h.extractions.Request(c.Request.Context(), web.Caller(c), key, tid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"tender_id": tid, "due_at": due.UTC().Format(time.RFC3339Nano)})
}

func tokens(versionNo, revision *int, versionRequired bool) []*errcode.FieldError {
	var bad []*errcode.FieldError
	if versionRequired && (versionNo == nil || *versionNo < 1) {
		bad = append(bad, &errcode.FieldError{Field: "kti_version_no", Message: "is required"})
	}
	if revision == nil || *revision < 0 {
		bad = append(bad, &errcode.FieldError{Field: "field_revision", Message: "is required"})
	}
	return bad
}

func returnableJSON(f documents.KeyField) gin.H {
	return gin.H{
		"field_key": f.Key, "label": nil, "status": f.ReturnableStatus(), "marked_by": f.ReturnableMarkedBy,
		"marked_at": web.Time(f.ReturnableMarkedAt), "field_revision": f.Revision,
	}
}

func fieldsJSON(fs []documents.KeyField) []gin.H {
	out := make([]gin.H, len(fs))
	for i, f := range fs {
		extracts := f.Extracts
		if extracts == nil {
			extracts = []documents.Extract{}
		}
		out[i] = gin.H{
			"field_key": f.Key, "group": f.Group, "outcome": f.Outcome, "extracts": extracts, "interpretation": f.Interpretation,
			"chosen_extract_id": f.ChosenExtractID, "provenance_kind": f.Provenance, "verification": f.Verification,
			"verified_by": f.VerifiedBy, "verified_at": web.Time(f.VerifiedAt), "returnable_mark": f.ReturnableMark,
			"returnable_marked_by": f.ReturnableMarkedBy, "returnable_marked_at": web.Time(f.ReturnableMarkedAt),
			"field_revision": f.Revision,
		}
	}
	return out
}
