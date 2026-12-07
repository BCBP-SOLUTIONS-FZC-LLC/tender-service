package lifecycle

import (
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

const maxBatch = 50

type dashboardHandlers struct {
	Dashboard *svclc.Dashboard
}

func (h *dashboardHandlers) routes() []web.Route {
	return []web.Route{{Method: http.MethodGet, Path: `/tenders\:batch`, Phase: 1, Handlers: []gin.HandlerFunc{h.batch}}}
}

func (h *dashboardHandlers) batch(c *gin.Context) {
	ids, err := batchIDs(c.Query("ids"))
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	page, err := h.Dashboard.Read(c.Request.Context(), web.Caller(c), ids)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Items))
	for i, it := range page.Items {
		live := make([]gin.H, len(it.LiveStages))
		for j, s := range it.LiveStages {
			live[j] = gin.H{"stage_id": s.ID, "stage_type": s.Type, "state": s.State, "package_count": packageCount(s), "workflow_ended": s.WorkflowEnded}
		}
		items[i] = gin.H{
			"tender_id": it.TenderID, "title": it.Title, "client_name": it.ClientName, "state": it.State, "headline": it.Headline,
			"submission_deadline": web.Time(it.SubmissionDeadline), "restricted": it.Restricted, "live_stages": live,
			"my_open_steps": it.MyOpenSteps, "my_open_steps_complete": it.StepsComplete,
		}
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "as_of": page.AsOf.UTC().Format(time.RFC3339Nano)})
}

// batchIDs reads 1 to 50 ids; duplicates and malformed ids are dropped (§7.1.4 step 1).
func batchIDs(raw string) ([]uuid.UUID, error) {
	parts := strings.Split(raw, ",")
	if raw == "" {
		return nil, web.Validation("ids", "is required")
	}
	if len(parts) > maxBatch {
		return nil, errcode.New(errcode.BatchTooLarge, "")
	}
	var out []uuid.UUID
	for _, p := range parts {
		if id, err := uuid.Parse(strings.TrimSpace(p)); err == nil && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}
