package lifecycle

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

type grantHandlers struct {
	Grants *svclc.Grants
}

func (h *grantHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/access-grants"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.grant}},
		{Method: http.MethodDelete, Path: base + "/:user_id", Phase: 1, Handlers: []gin.HandlerFunc{h.revoke}},
	}
}

func (h *grantHandlers) list(c *gin.Context) {
	tid, ok := tenderID(c)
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
	page, err := h.Grants.List(c.Request.Context(), web.Caller(c), tid, limit, offset)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, g := range page.Items {
		items[i] = grantJSON(g)
	}
	var next *string
	if page.NextOffset != nil {
		s := web.EncodeOffset(*page.NextOffset)
		next = &s
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *grantHandlers) grant(c *gin.Context) {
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
		UserID      *uuid.UUID `json:"user_id"`
		AccessLevel *string    `json:"access_level"`
		Reason      *string    `json:"reason"`
		ExpiresAt   *time.Time `json:"expires_at"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	var bad []*errcode.FieldError
	if req.UserID == nil {
		bad = append(bad, &errcode.FieldError{Field: "user_id", Message: "is required"})
	}
	level := access.LevelNone
	if req.AccessLevel != nil {
		level = access.ParseLevel(*req.AccessLevel)
	}
	if level == access.LevelNone {
		bad = append(bad, &errcode.FieldError{Field: "access_level", Message: "is not view, edit or approve"})
	}
	if err := web.Fields(append(bad, web.Optional("reason", req.Reason, 500))...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	g, _, err := h.Grants.Grant(c.Request.Context(), web.Caller(c), key, tid, lifecycle.AccessGrant{
		UserID: *req.UserID, Level: level, Reason: req.Reason, ExpiresAt: req.ExpiresAt,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, grantJSON(g))
}

func (h *grantHandlers) revoke(c *gin.Context) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	uid, err := uuid.Parse(c.Param("user_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.GrantNotFound, ""))
		return
	}
	key, err := web.IdempotencyKey(c, nil)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	if _, err := h.Grants.Revoke(c.Request.Context(), web.Caller(c), key, tid, uid); err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func grantJSON(g lifecycle.AccessGrant) gin.H {
	return gin.H{
		"user_id": g.UserID, "access_level": g.Level.String(), "granted_by": g.GrantedBy, "reason": g.Reason,
		"expires_at": web.Time(g.ExpiresAt), "created_at": g.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}
