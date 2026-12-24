package lifecycle

import (
	"bytes"
	"encoding/json"
	"net/http"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

type tenderHandlers struct {
	Tenders    *svclc.Tenders
	Assignment *svclc.Assignment
}

func (h *tenderHandlers) routes() []web.Route {
	return []web.Route{
		{Method: http.MethodGet, Path: "/tenders", Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: "/tenders", Phase: 1, Handlers: []gin.HandlerFunc{h.create}},
		{Method: http.MethodGet, Path: "/tenders/:tender_id", Phase: 1, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodPatch, Path: "/tenders/:tender_id", Phase: 1, Handlers: []gin.HandlerFunc{h.edit}},
		{Method: http.MethodPut, Path: "/tenders/:tender_id/bid-cost", Phase: 1, Handlers: []gin.HandlerFunc{h.bidCost}},
		{Method: http.MethodPut, Path: "/tenders/:tender_id/classification", Phase: 1, Handlers: []gin.HandlerFunc{h.classify}},
		{Method: http.MethodPost, Path: "/tenders/:tender_id/acceptance", Phase: 1, Handlers: []gin.HandlerFunc{h.accept}},
	}
}

type tenderCreateRequest struct {
	Title                  string     `json:"title"`
	ClientID               *uuid.UUID `json:"client_id"`
	ClientReference        *string    `json:"client_reference"`
	ReissuesTenderID       *uuid.UUID `json:"reissues_tender_id"`
	ExpectedIssueDate      *string    `json:"expected_issue_date"`
	EstimatedValue         *string    `json:"estimated_value"`
	EstimatedValueCurrency *string    `json:"estimated_value_currency"`
	BDOwnerUserID          *uuid.UUID `json:"bd_owner_user_id"`
	WinProbabilityPct      *int       `json:"win_probability_pct"`
	Sector                 *string    `json:"sector"`
	Region                 *string    `json:"region"`
}

func (h *tenderHandlers) create(c *gin.Context) {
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
	var req tenderCreateRequest
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	d, _, err := h.Tenders.Create(c.Request.Context(), web.Caller(c), key, lifecycle.NewTender(req))
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.Header("Location", "/api/v1/tenders/"+d.ID.String())
	c.JSON(http.StatusCreated, detailJSON(d))
}

func (h *tenderHandlers) get(c *gin.Context) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	d, err := h.Tenders.Get(c.Request.Context(), web.Caller(c), tid)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, detailJSON(d))
}

var tenderStates = map[string]bool{
	"received": true, "assessing": true, "rejected": true, "declined": true, "active": true, "submitted": true,
	"won": true, "contracted": true, "lost": true, "lapsed": true, "withdrawn": true, "on_hold": true,
}

func (h *tenderHandlers) list(c *gin.Context) {
	f, err := listFilter(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	page, err := h.Tenders.List(c.Request.Context(), web.Caller(c), f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]map[string]any, 0, len(page.Items))
	for _, d := range page.Items {
		items = append(items, summaryJSON(d))
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": nextCursor(page.Next)})
}

func listFilter(c *gin.Context) (portlc.ListFilter, error) {
	var bad []*errcode.FieldError
	f := portlc.ListFilter{Limit: web.ParseLimit(c, &bad)}
	for _, s := range c.QueryArray("state") {
		if !tenderStates[s] {
			bad = append(bad, &errcode.FieldError{Field: "state", Message: "is not a Tender state"})
		}
		f.States = append(f.States, lifecycle.State(s))
	}
	f.ClientID = web.QueryUUID(c, "client_id", &bad)
	f.BDOwnerUserID = web.QueryUUID(c, "bd_owner_user_id", &bad)
	if q, ok := c.GetQuery("q"); ok {
		if n := utf8.RuneCountInString(q); n < 2 || n > 100 || web.CheckText("q", q, 100) != nil {
			bad = append(bad, &errcode.FieldError{Field: "q", Message: "is not 2 to 100 characters of text"})
		}
		f.TitleContains = &q
	}
	if err := web.Fields(bad...); err != nil {
		return f, err
	}
	cur, err := web.DecodeCursor(c)
	if cur != nil {
		f.AfterReceivedAt, f.AfterID = &cur.At, &cur.ID
	}
	return f, err
}

func (h *tenderHandlers) edit(c *gin.Context) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	p, err := decodePatch(body)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	d, err := h.Tenders.Edit(c.Request.Context(), web.Caller(c), tid, p)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, detailJSON(d))
}

func decodePatch(body []byte) (lifecycle.Patch, error) {
	var raw map[string]json.RawMessage
	if err := web.DecodeJSON(body, &raw); err != nil {
		return lifecycle.Patch{}, err
	}
	var p lifecycle.Patch
	var bad []*errcode.FieldError
	field := func(name string, dst any) bool {
		v, ok := raw[name]
		delete(raw, name)
		if !ok {
			return false
		}
		if err := json.Unmarshal(v, dst); err != nil {
			bad = append(bad, &errcode.FieldError{Field: name, Message: "has the wrong type"})
		}
		return true
	}
	var version *int64
	if !field("record_version", &version) || version == nil {
		bad = append(bad, &errcode.FieldError{Field: "record_version", Message: "is required"})
	} else {
		p.RecordVersion = *version
	}
	if bytes.Equal(bytes.TrimSpace(raw["title"]), []byte("null")) {
		bad = append(bad, &errcode.FieldError{Field: "title", Message: "is not nullable"})
	}
	field("title", &p.Title)
	p.ClientID.Set = field("client_id", &p.ClientID.Value)
	p.ClientReference.Set = field("client_reference", &p.ClientReference.Value)
	p.ExpectedIssueDate.Set = field("expected_issue_date", &p.ExpectedIssueDate.Value)
	p.EstimatedValue.Set = field("estimated_value", &p.EstimatedValue.Value)
	p.EstimatedValueCurrency.Set = field("estimated_value_currency", &p.EstimatedValueCurrency.Value)
	p.BDOwnerUserID.Set = field("bd_owner_user_id", &p.BDOwnerUserID.Value)
	p.WinProbabilityPct.Set = field("win_probability_pct", &p.WinProbabilityPct.Value)
	p.Sector.Set = field("sector", &p.Sector.Value)
	p.Region.Set = field("region", &p.Region.Value)
	for name := range raw {
		bad = append(bad, &errcode.FieldError{Field: name, Message: "is not a field of the request"})
	}
	return p, web.Fields(bad...)
}

type bidCostRequest struct {
	RecordVersion *int64                                `json:"record_version"`
	Hours         *string                               `json:"hours"`
	Currency      *string                               `json:"currency"`
	Categories    map[lifecycle.BidCostCategory]*string `json:"categories"`
}

func (h *tenderHandlers) bidCost(c *gin.Context) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req bidCostRequest
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.RecordVersion == nil {
		web.AbortWithError(c, web.Fields(&errcode.FieldError{Field: "record_version", Message: "is required"}))
		return
	}
	d, err := h.Tenders.SetBidCost(c.Request.Context(), web.Caller(c), tid, lifecycle.BidCost{
		RecordVersion: *req.RecordVersion, Hours: req.Hours, Currency: req.Currency, Categories: req.Categories,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, detailJSON(d))
}

func (h *tenderHandlers) classify(c *gin.Context) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	body, err := web.ReadBody(c)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var req struct {
		Regime    *string `json:"regime"`
		Structure *string `json:"structure"`
		Note      *string `json:"note"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(web.Optional("regime", req.Regime, 100), web.Optional("structure", req.Structure, 100),
		web.Optional("note", req.Note, 2000)); err != nil {
		web.AbortWithError(c, err)
		return
	}
	t, err := h.Tenders.Classify(c.Request.Context(), web.Caller(c), tid, svclc.Classification{Regime: req.Regime, Structure: req.Structure, Note: req.Note})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"regime": t.Regime, "structure": t.Structure, "record_version": t.RecordVersion})
}

type noteRequest struct {
	Note *string `json:"note"`
}

func (h *tenderHandlers) accept(c *gin.Context) {
	tid, ok := tenderID(c)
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
	var req noteRequest
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if err := web.Fields(web.Optional("note", req.Note, 2000)); err != nil {
		web.AbortWithError(c, err)
		return
	}
	d, _, err := h.Tenders.Accept(c.Request.Context(), web.Caller(c), key, tid, req.Note)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, detailJSON(d))
}

func tenderID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("tender_id"))
	if err != nil {
		web.AbortWithError(c, errcode.New(errcode.TenderNotFound, ""))
		return uuid.Nil, false
	}
	return id, true
}

// packageCount is the number of Packages whose workflow runs under a live Stage row: 1 for a package row, 0 otherwise.
func packageCount(s lifecycle.LiveStage) int {
	if s.PackageID != nil {
		return 1
	}
	return 0
}

func summaryJSON(d svclc.Detail) map[string]any {
	t := d.Tender
	return map[string]any{
		"id": t.ID, "state": t.State, "held_from_state": t.HeldFromState, "title": t.Title,
		"client_id": t.ClientID, "client_name": t.ClientName, "client_reference": t.ClientReference,
		"restricted": t.Restricted, "submission_deadline": t.SubmissionDeadline, "offer_valid_until": t.OfferValidUntil,
		"estimated_value": t.EstimatedValue, "estimated_value_currency": t.EstimatedValueCurrency,
		"bd_owner_user_id": t.BDOwnerUserID, "win_probability_pct": t.WinProbabilityPct,
		"received_at": t.ReceivedAt, "state_changed_at": t.StateChangedAt, "headline": d.Headline(),
		"record_version": t.RecordVersion, "updated_at": t.UpdatedAt,
	}
}

func detailJSON(d svclc.Detail) map[string]any {
	t := d.Tender
	out := summaryJSON(d)
	live := make([]map[string]any, 0, len(d.LiveStages))
	for _, s := range d.LiveStages {
		live = append(live, map[string]any{"stage_id": s.ID, "stage_type": s.Type, "state": s.State,
			"package_count": packageCount(s), "workflow_ended": s.WorkflowEnded})
	}
	if d.BidCostItems != nil {
		categories := make(map[string]string, len(d.BidCostItems))
		for _, it := range d.BidCostItems {
			categories[string(it.Category)] = it.Amount
		}
		out["categories"] = categories
	}
	if d.BidCostCategories != nil {
		offered := make([]map[string]any, 0, len(d.BidCostCategories))
		for _, c := range d.BidCostCategories {
			offered = append(offered, map[string]any{"key": c.Key, "label": c.Label, "standard": c.Standard, "required": c.Required, "active": c.Active})
		}
		out["bid_cost_categories"] = offered
	}
	if d.MailLinks != nil {
		mail := make([]map[string]any, len(d.MailLinks))
		for i, m := range d.MailLinks {
			mail[i] = map[string]any{"handover_id": m.HandoverID, "outstanding_link_count": m.Outstanding}
		}
		out["mail_links"] = mail
	}
	for k, v := range map[string]any{
		"reissues_tender_id": t.ReissuesTenderID, "expected_issue_date": t.ExpectedIssueDate,
		"clarification_deadline": t.ClarificationDeadline, "contract_executed_on": t.ContractExecutedOn,
		"terminal_at": t.TerminalAt, "sector": t.Sector, "region": t.Region,
		"bid_cost_hours": t.BidCostHours, "bid_cost_amount": t.BidCostAmount, "bid_cost_currency": t.BidCostCurrency,
		"regime": t.Regime, "structure": t.Structure, "departments_version": t.DepartmentsVersion,
		"live_stages": live, "created_at": t.CreatedAt,
	} {
		out[k] = v
	}
	return out
}
