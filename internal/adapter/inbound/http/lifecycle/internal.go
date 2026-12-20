package lifecycle

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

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
	TenderReporting        string
	CompanyRecords         string
}

type internalHandlers struct {
	Internal  *svclc.Internal
	Reporting *svclc.Reporting
	Register  *svclc.Register
}

func (h *internalHandlers) routes(callers Callers) []web.Route {
	return []web.Route{
		{Method: http.MethodGet, Path: "/tenants/:tenant_id/tenders/:tender_id/exists", Phase: 1,
			Callers: []string{callers.Delegation}, Handlers: []gin.HandlerFunc{h.exists}},
		{Method: http.MethodGet, Path: "/tenants/:tenant_id/tenders/:tender_id/notification-context", Phase: 1, System: identity.NotificationSystem,
			Callers: []string{callers.NotificationRouter, callers.NotificationDispatcher}, Handlers: []gin.HandlerFunc{h.notificationContext}},
		{Method: http.MethodPost, Path: `/tenants/:tenant_id/restrictions\:republish`, Phase: 1,
			Callers: []string{callers.Operator}, Handlers: []gin.HandlerFunc{h.republish}},
		{Method: http.MethodGet, Path: "/tenants/:tenant_id/reporting-export", Phase: 2,
			Callers: []string{callers.TenderReporting}, Handlers: []gin.HandlerFunc{h.reportingExport}},
		{Method: http.MethodGet, Path: "/key-destructions", Phase: 2, CrossTenant: true,
			Callers: []string{callers.CompanyRecords}, Handlers: []gin.HandlerFunc{h.keyDestructions}},
	}
}

// keyDestructions is the destruction register read of the Company Records Service (§5.2.1.12.8).
func (h *internalHandlers) keyDestructions(c *gin.Context) {
	var bad []*errcode.FieldError
	changedAfter, err := time.Parse(time.RFC3339Nano, c.Query("changed_after"))
	if err != nil {
		bad = append(bad, &errcode.FieldError{Field: "changed_after", Message: "is not an RFC 3339 date-time"})
	}
	limit := exportDefaultLimit
	if raw, ok := c.GetQuery("limit"); ok {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > exportMaxLimit {
			bad = append(bad, &errcode.FieldError{Field: "limit", Message: "is not between 1 and 500"})
		} else {
			limit = n
		}
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	after, err := web.DecodeID(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var cursorID *uuid.UUID
	if after != uuid.Nil {
		cursorID = &after
	}
	page, err := h.Register.Page(c.Request.Context(), changedAfter, cursorID, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page.Rows))
	for i, r := range page.Rows {
		state := "authorized"
		if r.DestroyedAt != nil {
			state = "destroyed"
		}
		items[i] = gin.H{
			"key_destruction_id": r.ID, "tenant_id": r.TenantID, "key_purpose": r.Purpose, "approved_at": web.Time(&r.ApprovedAt),
			"destroyed_at": web.Time(r.DestroyedAt), "state": state,
		}
	}
	var next *string
	if page.Next != nil {
		s := web.EncodeID(*page.Next)
		next = &s
	}
	c.JSON(http.StatusOK, gin.H{"as_of": page.AsOf.UTC().Format(time.RFC3339Nano), "items": items, "next_cursor": next})
}

const (
	exportDefaultLimit = 500
	exportMaxLimit     = 500
)

func (h *internalHandlers) reportingExport(c *gin.Context) {
	var bad []*errcode.FieldError
	kind := svclc.ExportKind(c.Query("kind"))
	switch kind {
	case svclc.ExportTender, svclc.ExportDeliverable, svclc.ExportSection, svclc.ExportRecord, svclc.ExportOutcome, svclc.ExportExchangeRates:
	default:
		bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is not tender, deliverable, section, record, outcome or exchange_rates"})
	}
	limit := exportDefaultLimit
	if raw, ok := c.GetQuery("limit"); ok {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > exportMaxLimit {
			bad = append(bad, &errcode.FieldError{Field: "limit", Message: "is not between 1 and 500"})
		} else {
			limit = n
		}
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	after, err := web.DecodeID(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var cursorID *uuid.UUID
	if after != uuid.Nil {
		cursorID = &after
	}
	page, err := h.Reporting.Page(c.Request.Context(), web.Caller(c), kind, cursorID, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var next *string
	if page.Next != nil {
		s := web.EncodeID(*page.Next)
		next = &s
	}
	c.JSON(http.StatusOK, gin.H{"kind": page.Kind, "as_of": page.AsOf.UTC().Format(time.RFC3339Nano), "items": exportItems(page), "next_cursor": next})
}

func exportItems(p svclc.ExportPage) []any {
	items := []any{}
	for _, r := range p.Tenders {
		items = append(items, gin.H{
			"tender_id": r.ID, "state": r.State, "held_from_state": r.HeldFromState, "client_id": r.ClientID, "sector": r.Sector,
			"region": r.Region, "estimated_value": r.EstimatedValue, "estimated_value_currency": r.EstimatedValueCurrency,
			"restricted": r.Restricted, "bd_owner_user_id": r.BDOwnerUserID, "shared_department_ids": ids(r.SharedDepartmentIDs),
			"departments_version": r.DepartmentsVersion, "received_at": web.Time(&r.ReceivedAt), "submission_deadline": web.Time(r.SubmissionDeadline),
			"state_changed_at": web.Time(&r.StateChangedAt), "terminal_at": web.Time(r.TerminalAt), "chain_seq": r.ChainSeq,
		})
	}
	for _, r := range p.Deliverables {
		items = append(items, gin.H{
			"tender_id": r.TenderID, "deliverable_id": r.ID, "stage_id": r.StageID, "package_id": r.PackageID, "deliverable_key": r.Key,
			"owning_department_id": r.OwningDepartmentID, "contributing_department_ids": ids(r.ContributingDepartmentIDs), "state": r.State,
			"prepare_node_key": r.PrepareNodeKey, "review_node_key": r.ReviewNodeKey, "approve_node_key": r.ApproveNodeKey,
			"owner_user_id": r.OwnerUserID, "due_at": web.Time(r.DueAt), "record_version": r.RecordVersion, "chain_seq": r.ChainSeq, "occurred_at": web.Time(&r.OccurredAt),
		})
	}
	for _, r := range p.Sections {
		items = append(items, gin.H{
			"tender_id": r.TenderID, "deliverable_id": r.DeliverableID, "section_id": r.ID, "section_state": r.State,
			"occurred_at": web.Time(&r.OccurredAt), "chain_seq": r.ChainSeq,
		})
	}
	for _, r := range p.Records {
		items = append(items, gin.H{
			"record_type": r.Type, "record_id": r.ID, "tender_id": r.TenderID, "deliverable_id": r.DeliverableID, "kind": r.Kind,
			"state": r.State, "occurred_at": web.Time(&r.OccurredAt), "chain_seq": r.ChainSeq,
		})
	}
	for _, r := range p.Outcomes {
		competitors := r.Competitors
		if len(competitors) == 0 {
			competitors = json.RawMessage("[]")
		}
		var byCategory any
		if r.HasBidCostCategories() {
			byCategory = r.BidCostByCategory
		}
		items = append(items, gin.H{
			"tender_id": r.TenderID, "outcome_id": r.ID, "client_id": r.ClientID, "sector": r.Sector, "region": r.Region,
			"final_state": r.FinalState, "submitted_at": web.Time(r.SubmittedAt), "closed_on": r.ClosedOn, "reason_category": r.ReasonCategory,
			"estimated_value": r.EstimatedValue, "awarded_value": r.AwardedValue, "currency": r.Currency, "bid_cost_hours": r.BidCostHours,
			"bid_cost_amount": r.BidCostAmount, "bid_cost_currency": r.BidCostCurrency, "bid_cost_by_category": byCategory,
			"withdrawn_by": r.WithdrawnBy, "competitors": competitors,
			"restricted": r.Restricted, "record_version": r.RecordVersion, "chain_seq": r.ChainSeq, "occurred_at": web.Time(&r.OccurredAt),
		})
	}
	if r := p.ExchangeRates; r != nil {
		// The rates go without their source text (§7.6.13 item 2).
		rates := make([]gin.H, 0, len(r.Rates))
		for _, x := range r.Rates {
			rates = append(rates, gin.H{"currency": x.Currency, "rate": x.Rate, "as_of": x.AsOf})
		}
		items = append(items, gin.H{"base_currency": r.BaseCurrency, "rates": rates, "settings_version": r.SettingsVersion,
			"changed_at": web.Time(r.ChangedAt)})
	}
	return items
}

// ids answers a list of ids as an array, never null.
func ids(in []uuid.UUID) []uuid.UUID {
	if in == nil {
		return []uuid.UUID{}
	}
	return in
}

func (h *internalHandlers) notificationContext(c *gin.Context) {
	tid, err := uuid.Parse(c.Param("tender_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.TenderNotFound, ""))
		return
	}
	var bad []*errcode.FieldError
	user := web.QueryUUID(c, "user_id", &bad)
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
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
