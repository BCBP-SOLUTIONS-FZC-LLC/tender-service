package lifecycle

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// Callers are the mesh principals admitted to the module's internal routes (§12.9).
type Callers struct {
	Delegation             string
	Operator               string
	NotificationRouter     string
	NotificationDispatcher string
}

type internalHandlers struct {
	Internal *svclc.Internal
}

func (h *internalHandlers) routes(callers Callers) []web.Route {
	return []web.Route{
		{Method: http.MethodGet, Path: "/tenants/:tenant_id/tenders/:tender_id/exists", Phase: 1,
			Callers: []string{callers.Delegation}, Handlers: []gin.HandlerFunc{h.exists}},
		{Method: http.MethodGet, Path: "/tenants/:tenant_id/tenders/:tender_id/notification-context", Phase: 1, System: identity.NotificationSystem,
			Callers: []string{callers.NotificationRouter, callers.NotificationDispatcher}, Handlers: []gin.HandlerFunc{h.notificationContext}},
		{Method: http.MethodPost, Path: `/tenants/:tenant_id/restrictions\:republish`, Phase: 1,
			Callers: []string{callers.Operator}, Handlers: []gin.HandlerFunc{h.republish}},
	}
}

// notificationContext reads a user_id that is not a UUID as no person, so a restricted Tender withholds its details (§7.1.31 step 5).
func (h *internalHandlers) notificationContext(c *gin.Context) {
	tid, err := uuid.Parse(c.Param("tender_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.TenderNotFound, ""))
		return
	}
	var user *uuid.UUID
	if u, err := uuid.Parse(c.Query("user_id")); err == nil {
		user = &u
	}
	got, err := h.Internal.NotificationContext(c.Request.Context(), web.Caller(c), tid, user)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"tender_id": got.TenderID, "state": got.State, "restricted": got.Restricted,
		"submission_deadline": web.Time(got.SubmissionDeadline), "deep_link_path": got.DeepLinkPath,
		"details_withheld": got.DetailsWithheld, "title": got.Title, "client_name": got.ClientName,
	})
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
