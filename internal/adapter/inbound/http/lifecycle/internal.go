package lifecycle

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// Callers are the mesh principals admitted to the module's internal routes (§12.9).
type Callers struct {
	Delegation string
	Operator   string
}

type internalHandlers struct {
	Internal *svclc.Internal
}

func (h *internalHandlers) routes(callers Callers) []web.Route {
	return []web.Route{
		{Method: http.MethodGet, Path: "/tenants/:tenant_id/tenders/:tender_id/exists", Phase: 1,
			Callers: []string{callers.Delegation}, Handlers: []gin.HandlerFunc{h.exists}},
		{Method: http.MethodPost, Path: `/tenants/:tenant_id/restrictions\:republish`, Phase: 1,
			Callers: []string{callers.Operator}, Handlers: []gin.HandlerFunc{h.republish}},
	}
}

// exists answers 200 for every business answer; a malformed id is a Tender that does not exist (§7.1.31).
func (h *internalHandlers) exists(c *gin.Context) {
	tid, err := uuid.Parse(c.Param("tender_id"))
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"exists": false, "live": false})
		return
	}
	exists, live, err := h.Internal.Exists(c.Request.Context(), web.Caller(c), tid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"exists": exists, "live": live})
}

func (h *internalHandlers) republish(c *gin.Context) {
	n, err := h.Internal.Republish(c.Request.Context(), web.Caller(c))
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"tender_count": n})
}
