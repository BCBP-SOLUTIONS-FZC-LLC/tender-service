package authoring

import (
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

// draftMaxRunes is the draft text bound of DraftPut.
const draftMaxRunes = 900000

type sectionHandlers struct {
	svc *svcauth.Authoring
}

func (h *sectionHandlers) routes() []web.Route {
	sec := "/tenders/:tender_id/sections/:section_id"
	return []web.Route{
		{Method: http.MethodGet, Path: sec + "/draft", Phase: 1, Handlers: []gin.HandlerFunc{h.draft}},
		{Method: http.MethodPut, Path: sec + "/draft", Phase: 1, Handlers: []gin.HandlerFunc{h.saveDraft}},
		{Method: http.MethodDelete, Path: sec + "/draft", Phase: 1, Handlers: []gin.HandlerFunc{h.discardDraft}},
		{Method: http.MethodPost, Path: sec + "/versions", Phase: 1, Handlers: []gin.HandlerFunc{h.submit}},
	}
}

func (h *sectionHandlers) draft(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "section_id")
	if !ok {
		return
	}
	d, err := h.svc.Draft(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	respondDraft(c, d, err)
}

func (h *sectionHandlers) saveDraft(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "section_id")
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req struct {
		Text          *string `json:"text"`
		RecordVersion *int64  `json:"record_version"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	if req.Text == nil {
		bad = append(bad, &errcode.FieldError{Field: "text", Message: "is required"})
	} else if utf8.RuneCountInString(*req.Text) > draftMaxRunes {
		web.AbortWithError(c, errcode.New(errcode.PayloadTooLarge, "text is longer than the draft bound"))
		return
	} else {
		bad = append(bad, web.CheckText("text", *req.Text, draftMaxRunes))
	}
	if req.RecordVersion == nil || *req.RecordVersion < 0 {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	d, err := h.svc.SaveDraft(c.Request.Context(), web.Caller(c), ids[0], ids[1], *req.Text, *req.RecordVersion)
	respondDraft(c, d, err)
}

func respondDraft(c *gin.Context, d svcauth.DraftView, err error) {
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{
		"section_id": d.SectionID, "text": d.Text, "record_version": d.RecordVersion, "saved_by_subject_id": d.SavedBy,
		"updated_at": d.UpdatedAt.UTC().Format(time.RFC3339Nano), "section_state": d.SectionState, "deliverable_state": d.DeliverableState,
	})
}

func (h *sectionHandlers) discardDraft(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "section_id")
	if !ok {
		return
	}
	rv, err := strconv.ParseInt(c.Query("record_version"), 10, 64)
	if err != nil || rv < 1 {
		web.AbortWithError(c, web.Validation("record_version", "is required"))
		return
	}
	if err := h.svc.DiscardDraft(c.Request.Context(), web.Caller(c), ids[0], ids[1], rv); err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *sectionHandlers) submit(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "section_id")
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	key, err := web.IdempotencyKey(c, body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req struct {
		Source                   *string    `json:"source"`
		SectionRecordVersion     *int64     `json:"section_record_version"`
		DraftRecordVersion       *int64     `json:"draft_record_version"`
		GenerationID             *string    `json:"generation_id"`
		GenerationSectionVersion *string    `json:"generation_section_version"`
		KTIVersionID             *uuid.UUID `json:"kti_version_id"`
		CausedByCommentID        *uuid.UUID `json:"caused_by_comment_id"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	if req.SectionRecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "section_record_version", Message: "is required"})
	}
	switch {
	case req.Source == nil || (*req.Source != "draft" && *req.Source != "generation"):
		bad = append(bad, &errcode.FieldError{Field: "source", Message: "is draft or generation"})
	case *req.Source == "draft" && req.DraftRecordVersion == nil:
		bad = append(bad, &errcode.FieldError{Field: "draft_record_version", Message: "is required with source draft"})
	case *req.Source == "generation":
		bad = append(bad, web.Required("generation_id", req.GenerationID, 64))
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	in := svcauth.Submission{
		SectionRecordVersion: *req.SectionRecordVersion, KTIVersionID: req.KTIVersionID, CausedByCommentID: req.CausedByCommentID,
		GenerationID: req.GenerationID, GenerationSectionVersion: req.GenerationSectionVersion,
	}
	var got svcauth.Submitted
	if *req.Source == "draft" {
		in.DraftRecordVersion = *req.DraftRecordVersion
		got, _, err = h.svc.SubmitDraft(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], in)
	} else {
		got, _, err = h.svc.SubmitGeneration(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], in)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, submittedJSON(got))
}

func submittedJSON(s svcauth.Submitted) gin.H {
	return gin.H{
		"content_version": versionJSON(svcauth.VersionView{ContentVersion: s.Version, SectionState: s.SectionState, DeliverableState: s.DeliverableState}),
		"section_state":   s.SectionState, "tier_reached": s.TierReached, "deliverable_state": s.DeliverableState,
	}
}
