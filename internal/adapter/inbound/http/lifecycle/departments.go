package lifecycle

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

type departmentHandlers struct {
	Sharing *svclc.Sharing
}

func (h *departmentHandlers) routes() []web.Route {
	shared := "/tenders/:tender_id/shared-departments/:department_id"
	return []web.Route{
		{Method: http.MethodGet, Path: "/tenders/:tender_id/departments", Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPut, Path: shared, Phase: 1, Handlers: []gin.HandlerFunc{h.share}},
		{Method: http.MethodDelete, Path: shared, Phase: 1, Handlers: []gin.HandlerFunc{h.unshare}},
	}
}

func (h *departmentHandlers) list(c *gin.Context) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	l, err := h.Sharing.List(c.Request.Context(), web.Caller(c), tid)
	respondDepartments(c, l, err)
}

func (h *departmentHandlers) share(c *gin.Context) {
	tid, did, ok := departmentPath(c)
	if !ok {
		return
	}
	l, err := h.Sharing.Share(c.Request.Context(), web.Caller(c), tid, did)
	respondDepartments(c, l, err)
}

func (h *departmentHandlers) unshare(c *gin.Context) {
	tid, did, ok := departmentPath(c)
	if !ok {
		return
	}
	l, err := h.Sharing.Unshare(c.Request.Context(), web.Caller(c), tid, did)
	respondDepartments(c, l, err)
}

func departmentPath(c *gin.Context) (uuid.UUID, uuid.UUID, bool) {
	tid, ok := tenderID(c)
	if !ok {
		return uuid.Nil, uuid.Nil, false
	}
	did, err := uuid.Parse(c.Param("department_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.DepartmentNotActive, ""))
		return uuid.Nil, uuid.Nil, false
	}
	return tid, did, true
}

func respondDepartments(c *gin.Context, l svclc.DepartmentList, err error) {
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(l.Items))
	for i, d := range l.Items {
		items[i] = gin.H{"department_id": d.ID, "name": d.Name, "relation": d.Relation}
	}
	c.JSON(http.StatusOK, gin.H{"version": l.Version, "items": items})
}
