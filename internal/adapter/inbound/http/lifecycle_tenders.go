package http

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// TenderHandlers serves the Tender routes of §5.2.1.1 and §5.2.1.4.1.
type TenderHandlers struct {
	Tenders *svclc.Tenders
}

func (h *TenderHandlers) routes() []Route {
	return []Route{
		{Method: http.MethodGet, Path: "/tenders", Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: "/tenders", Phase: 1, Handlers: []gin.HandlerFunc{h.create}},
		{Method: http.MethodGet, Path: "/tenders/:tender_id", Phase: 1, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodPatch, Path: "/tenders/:tender_id", Phase: 1, Handlers: []gin.HandlerFunc{h.edit}},
		{Method: http.MethodPut, Path: "/tenders/:tender_id/bid-cost", Phase: 1, Handlers: []gin.HandlerFunc{h.bidCost}},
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

func (h *TenderHandlers) create(c *gin.Context) {
	body, err := ReadBody(c)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	key, err := IdempotencyKey(c, body)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	var req tenderCreateRequest
	if err := DecodeJSON(body, &req); err != nil {
		AbortWithError(c, err)
		return
	}
	d, _, err := h.Tenders.Create(c.Request.Context(), caller(c), &write.Key{Value: key.Value, Fingerprint: key.Fingerprint}, lifecycle.NewTender(req))
	if err != nil {
		AbortWithError(c, err)
		return
	}
	c.Header("Location", "/api/v1/tenders/"+d.ID.String())
	c.JSON(http.StatusCreated, detailJSON(d))
}

func (h *TenderHandlers) get(c *gin.Context) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	d, err := h.Tenders.Get(c.Request.Context(), caller(c), tid)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, detailJSON(d))
}

var tenderStates = map[string]bool{
	"received": true, "assessing": true, "rejected": true, "declined": true, "active": true, "submitted": true,
	"won": true, "contracted": true, "lost": true, "lapsed": true, "withdrawn": true, "on_hold": true,
}

func (h *TenderHandlers) list(c *gin.Context) {
	f, err := listFilter(c)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	page, err := h.Tenders.List(c.Request.Context(), caller(c), f)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	items := make([]map[string]any, 0, len(page.Items))
	for _, d := range page.Items {
		items = append(items, summaryJSON(d))
	}
	var next *string
	if page.Next != nil {
		s := encodeCursor(page.Next.ReceivedAt, page.Next.ID)
		next = &s
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

// listFilter reads the list query: cursor, limit 1 to 100 (default 50), state
// (repeatable), client_id, bd_owner_user_id and q of 2 to 100 characters (§5.2.1.1.1, §12.10).
func listFilter(c *gin.Context) (portlc.ListFilter, error) {
	f := portlc.ListFilter{Limit: 50}
	var bad []*errcode.FieldError
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			bad = append(bad, &errcode.FieldError{Field: "limit", Message: "is not between 1 and 100"})
		}
		f.Limit = n
	}
	for _, s := range c.QueryArray("state") {
		if !tenderStates[s] {
			bad = append(bad, &errcode.FieldError{Field: "state", Message: "is not a Tender state"})
		}
		f.States = append(f.States, lifecycle.State(s))
	}
	f.ClientID = queryUUID(c, "client_id", &bad)
	f.BDOwnerUserID = queryUUID(c, "bd_owner_user_id", &bad)
	if q, ok := c.GetQuery("q"); ok {
		if n := utf8.RuneCountInString(q); n < 2 || n > 100 || CheckText("q", q, 100) != nil {
			bad = append(bad, &errcode.FieldError{Field: "q", Message: "is not 2 to 100 characters of text"})
		}
		f.TitleContains = &q
	}
	if err := Fields(bad...); err != nil {
		return f, err
	}
	if raw := c.Query("cursor"); raw != "" {
		at, id, ok := decodeCursor(raw)
		if !ok {
			return f, errcode.New(errcode.InvalidCursor, "")
		}
		f.AfterReceivedAt, f.AfterID = &at, &id
	}
	return f, nil
}

// edit reads the patch body field by field, so that a field set to null
// clears it and an absent field is left as it is (§5.2.1.1.4).
func (h *TenderHandlers) edit(c *gin.Context) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	body, err := ReadBody(c)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	p, err := decodePatch(body)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	d, err := h.Tenders.Edit(c.Request.Context(), caller(c), tid, p)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, detailJSON(d))
}

func decodePatch(body []byte) (lifecycle.Patch, error) {
	var raw map[string]json.RawMessage
	if err := DecodeJSON(body, &raw); err != nil {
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
	return p, Fields(bad...)
}

type bidCostRequest struct {
	RecordVersion *int64  `json:"record_version"`
	Hours         *string `json:"hours"`
	Amount        *string `json:"amount"`
	Currency      *string `json:"currency"`
}

func (h *TenderHandlers) bidCost(c *gin.Context) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	body, err := ReadBody(c)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	var req bidCostRequest
	if err := DecodeJSON(body, &req); err != nil {
		AbortWithError(c, err)
		return
	}
	if req.RecordVersion == nil {
		AbortWithError(c, Fields(&errcode.FieldError{Field: "record_version", Message: "is required"}))
		return
	}
	d, err := h.Tenders.SetBidCost(c.Request.Context(), caller(c), tid, lifecycle.BidCost{
		RecordVersion: *req.RecordVersion, Hours: req.Hours, Amount: req.Amount, Currency: req.Currency,
	})
	if err != nil {
		AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, detailJSON(d))
}

type noteRequest struct {
	Note *string `json:"note"`
}

func (h *TenderHandlers) accept(c *gin.Context) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	body, err := ReadBody(c)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	key, err := IdempotencyKey(c, body)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	var req noteRequest
	if err := DecodeJSON(body, &req); err != nil {
		AbortWithError(c, err)
		return
	}
	if req.Note != nil {
		if err := Fields(CheckText("note", *req.Note, 2000)); err != nil {
			AbortWithError(c, err)
			return
		}
	}
	d, _, err := h.Tenders.Accept(c.Request.Context(), caller(c), &write.Key{Value: key.Value, Fingerprint: key.Fingerprint}, tid)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, detailJSON(d))
}

func caller(c *gin.Context) identity.Identity {
	id, _ := identity.From(c.Request.Context())
	return id
}

// tenderID reads the path's Tender id. A malformed id cannot name a Tender,
// so it answers the same 404 as a missing one.
func tenderID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("tender_id"))
	if err != nil {
		AbortWithError(c, errcode.New(errcode.TenderNotFound, ""))
		return uuid.Nil, false
	}
	return id, true
}

func queryUUID(c *gin.Context, name string, bad *[]*errcode.FieldError) *uuid.UUID {
	raw, ok := c.GetQuery(name)
	if !ok {
		return nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		*bad = append(*bad, &errcode.FieldError{Field: name, Message: "is not a UUID"})
		return nil
	}
	return &id
}

type cursorJSON struct {
	ReceivedAt time.Time `json:"r"`
	ID         uuid.UUID `json:"i"`
}

func encodeCursor(at time.Time, id uuid.UUID) string {
	raw, _ := json.Marshal(cursorJSON{ReceivedAt: at, ID: id})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCursor(s string) (time.Time, uuid.UUID, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return time.Time{}, uuid.Nil, false
	}
	var cur cursorJSON
	if json.Unmarshal(raw, &cur) != nil || cur.ID == uuid.Nil || cur.ReceivedAt.IsZero() {
		return time.Time{}, uuid.Nil, false
	}
	return cur.ReceivedAt, cur.ID, true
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
			"package_count": 0, "workflow_ended": s.WorkflowEnded})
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
