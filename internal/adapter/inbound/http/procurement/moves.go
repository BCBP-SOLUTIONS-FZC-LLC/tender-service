package procurement

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
)

func (h *packageHandlers) moveRoutes() []web.Route {
	item := "/tenders/:tender_id/packages/:package_id"
	return []web.Route{
		{Method: http.MethodPost, Path: item + "/abandon", Phase: 2, Handlers: []gin.HandlerFunc{h.abandon}},
		{Method: http.MethodPost, Path: item + "/retender", Phase: 2, Handlers: []gin.HandlerFunc{h.retender}},
	}
}

type retenderBody struct {
	RecordVersion  *int64     `json:"record_version"`
	OfferDueAt     *time.Time `json:"offer_due_at"`
	FallAwayReason *string    `json:"fall_away_reason"`
}

func (h *packageHandlers) retender(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "package_id")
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
	var req retenderBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	if req.RecordVersion == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	}
	if req.FallAwayReason != nil && !procurement.ValidFallAwayReason(*req.FallAwayReason) {
		bad = append(bad, &errcode.FieldError{Field: "fall_away_reason", Message: "is not company_withdrew or vendor_withdrew"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	p, _, err := h.svc.Retender(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], procurement.Retender{
		RecordVersion: *req.RecordVersion, OfferDueAt: req.OfferDueAt, FallAwayReason: req.FallAwayReason,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, packageJSON(p, true))
}

type versionBody struct {
	RecordVersion *int64 `json:"record_version"`
}

func (h *packageHandlers) abandon(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "package_id")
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
	var req versionBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.RecordVersion == nil {
		web.AbortWithError(c, web.Fields(&errcode.FieldError{Field: "record_version", Message: "is required"}))
		return
	}
	p, _, err := h.svc.Abandon(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], *req.RecordVersion)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, packageJSON(p, true))
}
