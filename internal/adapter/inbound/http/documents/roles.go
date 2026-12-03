package documents

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

type roleHandlers struct {
	roles *svcdoc.Roles
}

func (h *roleHandlers) routes() []web.Route {
	version := "/tenders/:tender_id/documents/:document_id/versions/:version_id"
	return []web.Route{
		{Method: http.MethodPut, Path: version + "/role", Phase: 1, Handlers: []gin.HandlerFunc{h.correct}},
		{Method: http.MethodPost, Path: version + "/retry", Phase: 1, Handlers: []gin.HandlerFunc{h.retry}},
	}
}

func (h *roleHandlers) correct(c *gin.Context) {
	tid, did, vid, ok := versionPath(c)
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req struct {
		Role     *string `json:"document_role"`
		Expected *int    `json:"expected_role_version"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := []*errcode.FieldError{web.Required("document_role", req.Role, 100)}
	if req.Expected == nil || *req.Expected < 1 {
		bad = append(bad, &errcode.FieldError{Field: "expected_role_version", Message: "is required"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	v, err := h.roles.Correct(c.Request.Context(), web.Caller(c), tid, did, vid, *req.Role, *req.Expected)
	respondVersion(c, v, err)
}

func (h *roleHandlers) retry(c *gin.Context) {
	tid, did, vid, ok := versionPath(c)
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
	v, err := h.roles.Retry(c.Request.Context(), web.Caller(c), key, tid, did, vid)
	respondVersion(c, v, err)
}

func respondVersion(c *gin.Context, v documents.Version, err error) {
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, versionsJSON([]documents.Version{v})[0])
}

func versionPath(c *gin.Context) (tid, did, vid uuid.UUID, ok bool) {
	if tid, ok = pathID(c, "tender_id", errcode.TenderNotFound); !ok {
		return
	}
	if did, ok = pathID(c, "document_id", errcode.DocumentVersionNotFound); !ok {
		return
	}
	vid, ok = pathID(c, "version_id", errcode.DocumentVersionNotFound)
	return
}
