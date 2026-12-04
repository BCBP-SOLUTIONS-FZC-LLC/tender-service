package documents

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

type addendumHandlers struct {
	addenda *svcdoc.Addenda
}

// routes lists the addendum decision (§5.2.2.1.13).
func (h *addendumHandlers) routes() []web.Route {
	return []web.Route{{
		Method: http.MethodPost, Path: "/tenders/:tender_id/documents/:document_id/versions/:version_id/materiality", Phase: 1,
		Handlers: []gin.HandlerFunc{h.decide},
	}}
}

func (h *addendumHandlers) decide(c *gin.Context) {
	p, ok := readVersionPath(c)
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
		Material   *bool      `json:"material"`
		WorkflowID *uuid.UUID `json:"workflow_id"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.Material == nil {
		web.AbortWithError(c, web.Validation("material", "is required"))
		return
	}
	d, _, err := h.addenda.Decide(c.Request.Context(), web.Caller(c), key, p.tender, p.document, p.version, *req.Material, req.WorkflowID)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"version": versionJSON(d.Version), "stage_id": d.StageID})
}
