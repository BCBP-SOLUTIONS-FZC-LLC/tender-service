package http

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

type BindingHandlers struct {
	Bindings *svclc.Bindings
}

func (h *BindingHandlers) routes() []Route {
	return []Route{
		{Method: http.MethodGet, Path: "/stage-bindings", Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPut, Path: "/stage-bindings/:workflow_id", Phase: 1, Handlers: []gin.HandlerFunc{h.put}},
		{Method: http.MethodDelete, Path: "/stage-bindings/:workflow_id", Phase: 1, Handlers: []gin.HandlerFunc{h.remove}},
	}
}

func (h *BindingHandlers) list(c *gin.Context) {
	bs, err := h.Bindings.List(c.Request.Context(), caller(c))
	if err != nil {
		AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(bs))
	for i, b := range bs {
		items[i] = bindingJSON(b)
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (h *BindingHandlers) put(c *gin.Context) {
	wid, err := uuid.Parse(c.Param("workflow_id"))
	if err != nil {
		AbortWithError(c, errcode.New(errcode.WorkflowNotFound, ""))
		return
	}
	body, err := ReadBody(c)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	var req struct {
		StageType  *string `json:"stage_type"`
		PerPackage bool    `json:"per_package"`
	}
	if err := DecodeJSON(body, &req); err != nil {
		AbortWithError(c, err)
		return
	}
	if req.StageType == nil {
		AbortWithError(c, validation("stage_type", "stage_type is required"))
		return
	}
	b, err := h.Bindings.Put(c.Request.Context(), caller(c), lifecycle.Binding{
		WorkflowID: wid, StageType: *req.StageType, PerPackage: req.PerPackage,
	})
	if err != nil {
		AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, bindingJSON(b))
}

func (h *BindingHandlers) remove(c *gin.Context) {
	wid, err := uuid.Parse(c.Param("workflow_id"))
	if err != nil {
		c.Status(http.StatusNoContent)
		return
	}
	if err := h.Bindings.Delete(c.Request.Context(), caller(c), wid); err != nil {
		AbortWithError(c, err)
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
