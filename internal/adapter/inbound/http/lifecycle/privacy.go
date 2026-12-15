package lifecycle

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

type privacyHandlers struct {
	Privacy *svclc.Privacy
	Exports *svclc.SubjectExports
}

func (h *privacyHandlers) routes() []web.Route {
	const erasure, access = "/privacy/erasure-requests", "/privacy/subject-access-requests"
	return []web.Route{
		{Method: http.MethodPost, Path: erasure, Phase: 2, FreshAuth: true, Handlers: []gin.HandlerFunc{h.erasure}},
		{Method: http.MethodGet, Path: erasure + "/:request_id", Phase: 2, Handlers: []gin.HandlerFunc{h.get(lifecycle.PrivacyKindErasure)}},
		{Method: http.MethodPost, Path: access, Phase: 2, FreshAuth: true, Handlers: []gin.HandlerFunc{h.subjectAccess}},
		{Method: http.MethodGet, Path: access + "/:request_id", Phase: 2, Handlers: []gin.HandlerFunc{h.get(lifecycle.PrivacyKindSubjectAccess)}},
		{Method: http.MethodGet, Path: access + "/:request_id/export", Phase: 2, Handlers: []gin.HandlerFunc{h.download}},
	}
}

type erasureBody struct {
	SubjectKind           string     `json:"subject_kind"`
	UserID                *uuid.UUID `json:"user_id"`
	OwnerKind             *string    `json:"owner_kind"`
	OwnerID               *uuid.UUID `json:"owner_id"`
	EntryID               *uuid.UUID `json:"entry_id"`
	TenderID              *uuid.UUID `json:"tender_id"`
	DocumentVersionID     *uuid.UUID `json:"document_version_id"`
	LegalDeterminationRef *string    `json:"legal_determination_ref"`
	Basis                 string     `json:"basis"`
	Reference             string     `json:"reference"`
}

func (h *privacyHandlers) erasure(c *gin.Context) {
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
	var req erasureBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	got, _, err := h.Privacy.RequestErasure(c.Request.Context(), web.Caller(c), key, lifecycle.ErasureInput{
		SubjectKind: req.SubjectKind, UserID: req.UserID, OwnerKind: req.OwnerKind, OwnerID: req.OwnerID, EntryID: req.EntryID,
		TenderID: req.TenderID, DocumentVersionID: req.DocumentVersionID, LegalDeterminationRef: req.LegalDeterminationRef,
		Basis: req.Basis, Reference: req.Reference,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, privacyJSON(got))
}

func (h *privacyHandlers) subjectAccess(c *gin.Context) {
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
		UserID    uuid.UUID `json:"user_id"`
		Reference string    `json:"reference"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	got, _, err := h.Privacy.RequestSubjectAccess(c.Request.Context(), web.Caller(c), key, lifecycle.SubjectAccessInput{UserID: req.UserID, Reference: req.Reference})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, privacyJSON(got))
}

func (h *privacyHandlers) get(kind string) gin.HandlerFunc {
	return func(c *gin.Context) {
		rid, ok := requestID(c)
		if !ok {
			return
		}
		got, err := h.Privacy.Get(c.Request.Context(), web.Caller(c), kind, rid)
		if err != nil {
			web.AbortWithError(c, err)
			return
		}
		c.JSON(http.StatusOK, privacyJSON(got))
	}
}

func (h *privacyHandlers) download(c *gin.Context) {
	rid, ok := requestID(c)
	if !ok {
		return
	}
	export, err := h.Exports.Download(c.Request.Context(), web.Caller(c), rid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="subject-access-export-`+rid.String()+`.json"`)
	c.Data(http.StatusOK, "application/json", export)
}

func requestID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("request_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.PrivacyRequestNotFound, ""))
		return uuid.Nil, false
	}
	return id, true
}

func privacyJSON(r lifecycle.PrivacyRequest) gin.H {
	return gin.H{
		"id": r.ID, "kind": r.Kind, "state": r.State, "subject_kind": r.SubjectKind, "reference": r.Reference,
		"created_at": r.CreatedAt.UTC().Format(time.RFC3339Nano), "completed_at": web.Time(r.CompletedAt), "row_counts": r.RowCounts,
		"export_expires_at": web.Time(r.ExportExpiresAt),
	}
}
