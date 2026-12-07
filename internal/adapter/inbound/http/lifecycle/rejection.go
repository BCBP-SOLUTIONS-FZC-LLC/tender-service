package lifecycle

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// RejectFunc takes the intake rejection as a sealed reject decision; the sealing module supplies it (§7.1.6).
type RejectFunc func(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, rationale string, category *string) error

type rejectionHandlers struct {
	tenders *svclc.Tenders
	reject  RejectFunc
}

func (h *rejectionHandlers) routes() []web.Route {
	return []web.Route{{Method: http.MethodPost, Path: "/tenders/:tender_id/rejection", Phase: 1, FreshAuth: true,
		Handlers: []gin.HandlerFunc{h.rejectEnquiry}}}
}

func (h *rejectionHandlers) rejectEnquiry(c *gin.Context) {
	tid, ok := tenderID(c)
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
		Rationale      *string `json:"rationale"`
		ReasonCategory *string `json:"reason_category"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(web.RequiredNonBlank("rationale", req.Rationale, 10000), web.Optional("reason_category", req.ReasonCategory, 64)); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if h.reject == nil {
		web.AbortWithError(c, errcode.New(errcode.InternalError, "no sealing module"))
		return
	}
	if err := h.reject(c.Request.Context(), web.Caller(c), key, tid, *req.Rationale, req.ReasonCategory); err != nil {
		web.AbortWithError(c, err)
		return
	}
	d, err := h.tenders.Get(c.Request.Context(), web.Caller(c), tid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, detailJSON(d))
}
