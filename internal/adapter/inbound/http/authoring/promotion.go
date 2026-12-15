package authoring

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

type promotionHandlers struct {
	svc *svcauth.Authoring
}

func (h *promotionHandlers) routes() []web.Route {
	return []web.Route{{
		Method: http.MethodPost, Path: "/tenders/:tender_id/sections/:section_id/versions/:version_id/library-promotion",
		Phase: 2, Handlers: []gin.HandlerFunc{h.promote},
	}}
}

func (h *promotionHandlers) promote(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "section_id", "version_id")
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
		Title              *string    `json:"title"`
		OwningDepartmentID *uuid.UUID `json:"owning_department_id"`
		ValidUntil         *string    `json:"valid_until"`
		ReviewBy           *string    `json:"review_by"`
		Text               *string    `json:"text"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := []*errcode.FieldError{web.Required("title", req.Title, 300), web.Optional("text", req.Text, svcauth.MaxPromotionText),
		date("valid_until", req.ValidUntil), date("review_by", req.ReviewBy)}
	if req.OwningDepartmentID == nil {
		bad = append(bad, &errcode.FieldError{Field: "owning_department_id", Message: "is required"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	p, created, err := h.svc.PromoteToLibrary(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], ids[2], svcauth.PromotionRequest{
		Title: *req.Title, OwningDepartmentID: *req.OwningDepartmentID, ValidUntil: req.ValidUntil, ReviewBy: req.ReviewBy, Text: req.Text,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	c.JSON(status, gin.H{
		"content_version_id": p.ContentVersionID, "library_item_version_id": p.VersionID, "item_id": p.ItemID,
		"version_no": p.VersionNo, "promoted_at": p.PromotedAt.UTC().Format(time.RFC3339Nano),
	})
}

func date(field string, s *string) *errcode.FieldError {
	if s == nil {
		return nil
	}
	if _, err := time.Parse(time.DateOnly, *s); err != nil {
		return &errcode.FieldError{Field: field, Message: "is a date as YYYY-MM-DD"}
	}
	return nil
}
