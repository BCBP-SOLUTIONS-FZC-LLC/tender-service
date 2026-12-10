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

type bindingHandlers struct {
	Bindings *svclc.Bindings
}

func (h *bindingHandlers) routes() []web.Route {
	return []web.Route{
		{Method: http.MethodGet, Path: "/stage-bindings", Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPut, Path: "/stage-bindings/:workflow_id", Phase: 1, Handlers: []gin.HandlerFunc{h.put}},
		{Method: http.MethodDelete, Path: "/stage-bindings/:workflow_id", Phase: 1, Handlers: []gin.HandlerFunc{h.remove}},
	}
}

func (h *bindingHandlers) list(c *gin.Context) {
	bs, err := h.Bindings.List(c.Request.Context(), web.Caller(c))
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(bs))
	for i, b := range bs {
		items[i] = bindingJSON(b)
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (h *bindingHandlers) put(c *gin.Context) {
	wid, err := uuid.Parse(c.Param("workflow_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.WorkflowNotFound, ""))
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req struct {
		StageType  *string `json:"stage_type"`
		PerPackage bool    `json:"per_package"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.StageType == nil {
		web.AbortWithError(c, web.Validation("stage_type", "stage_type is required"))
		return
	}
	b, err := h.Bindings.Put(c.Request.Context(), web.Caller(c), lifecycle.Binding{
		WorkflowID: wid, StageType: *req.StageType, PerPackage: req.PerPackage,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, bindingJSON(b))
}

func (h *bindingHandlers) remove(c *gin.Context) {
	// A malformed id names no binding, so it removes nothing, but only after the role check (LLD §5.2.1.7.3).
	wid, err := uuid.Parse(c.Param("workflow_id"))
	if err != nil {
		wid = uuid.Nil
	}
	if err := h.Bindings.Delete(c.Request.Context(), web.Caller(c), wid); err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func bindingJSON(b lifecycle.Binding) gin.H {
	return gin.H{
		"workflow_id": b.WorkflowID, "stage_type": b.StageType, "per_package": b.PerPackage,
		"record_version": b.RecordVersion, "updated_at": b.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}
