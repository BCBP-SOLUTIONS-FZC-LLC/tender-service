package commercial

import (
	"encoding/json"
	"net/http"

	"github.com/gin-gonic/gin"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

type outcomeHandlers struct {
	svc *svccomm.Outcomes
}

func (h *outcomeHandlers) routes() []web.Route {
	return []web.Route{{Method: http.MethodGet, Path: "/tenders/:tender_id/outcome", Phase: 2, Handlers: []gin.HandlerFunc{h.get}}}
}

func (h *outcomeHandlers) get(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	o, err := h.svc.Get(c.Request.Context(), web.Caller(c), ids[0])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, outcomeJSON(o))
}

func outcomeJSON(o commercial.Outcome) gin.H {
	out := gin.H{
		"id": o.ID, "tender_id": o.TenderID, "final_state": o.FinalState, "closed_on": o.ClosedOn, "competitors": o.Competitors,
		"record_version": o.RecordVersion,
	}
	setIf(out, "client_id", o.ClientID)
	setIf(out, "sector", o.Sector)
	setIf(out, "region", o.Region)
	setIf(out, "reason_category", o.ReasonCategory)
	setIf(out, "estimated_value", o.EstimatedValue)
	setIf(out, "awarded_value", o.AwardedValue)
	setIf(out, "currency", o.Currency)
	setIf(out, "bid_cost_amount", o.BidCostAmount)
	setIf(out, "bid_cost_currency", o.BidCostCurrency)
	setIf(out, "withdrawn_by", o.WithdrawnBy)
	if o.HasBidCostCategories() {
		out["bid_cost_by_category"] = o.BidCostByCategory
	}
	if t := web.Time(o.SubmittedAt); t != nil {
		out["submitted_at"] = *t
	}
	if o.BidCostHours != nil {
		out["bid_cost_hours"] = json.Number(*o.BidCostHours)
	}
	return out
}
