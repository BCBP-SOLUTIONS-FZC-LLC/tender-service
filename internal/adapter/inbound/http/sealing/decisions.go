package sealing

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

type decisionHandlers struct {
	svc *svcseal.Decisions
}

func (h *decisionHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/decisions"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base, Phase: 1, FreshAuth: true, Sealing: true, Handlers: []gin.HandlerFunc{h.take}},
		{Method: http.MethodGet, Path: base + "/:decision_id", Phase: 1, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodPost, Path: base + "/:decision_id/cancel", Phase: 1, Sealing: true, Handlers: []gin.HandlerFunc{h.cancel}},
		{Method: http.MethodPost, Path: base + "/:decision_id/approvals", Phase: 1, FreshAuth: true, Sealing: true,
			Handlers: []gin.HandlerFunc{h.approve}},
		{Method: http.MethodGet, Path: "/decisions/waiting-on-me", Phase: 1, Handlers: []gin.HandlerFunc{h.waiting}},
		{Method: http.MethodGet, Path: "/decisions/waiting-on-me/count", Phase: 1, Handlers: []gin.HandlerFunc{h.waitingCount}},
	}
}

var (
	kinds = map[string]bool{"reject": true, "bid": true, "no_bid": true, "withdraw": true, "eoi_response": true,
		"prequalification_pursuit": true, "strategy_approval": true, "vendor_selection": true, "price": true, "validity_extension": true,
		"revised_offer": true, "contract_acceptance": true}
	states = map[string]bool{"awaiting_approval": true, "sealed": true, "cancelled": true}
)

func (h *decisionHandlers) list(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := portseal.DecisionFilter{Limit: web.ParseLimit(c, &bad)}
	if k := c.Query("kind"); k != "" {
		if !kinds[k] {
			bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is not a decision kind"})
		}
		kind := sealing.DecisionKind(k)
		f.Kind = &kind
	}
	if s := c.Query("state"); s != "" {
		if !states[s] {
			bad = append(bad, &errcode.FieldError{Field: "state", Message: "is not a decision state"})
		}
		state := sealing.DecisionState(s)
		f.State = &state
	}
	after, err := web.DecodeCursor(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	if after != nil {
		f.After = &sealing.Decision{TakenAt: after.At, ID: after.ID}
	}
	page, more, err := h.svc.List(c.Request.Context(), web.Caller(c), ids[0], f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page))
	for i, d := range page {
		items[i] = decisionJSON(d)
	}
	next := nextCursor(more, func() string {
		last := page[len(page)-1]
		return web.EncodeCursor(last.TakenAt, last.ID)
	})
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *decisionHandlers) get(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "decision_id")
	if !ok {
		return
	}
	d, err := h.svc.Get(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, decisionJSON(d))
}

// maxInputRefs is the number of further inputs a decision may cite.
const maxInputRefs = 50

type takeBody struct {
	Kind                   *string             `json:"kind"`
	Outcome                *string             `json:"outcome"`
	Rationale              *string             `json:"rationale"`
	ReasonCategory         *string             `json:"reason_category"`
	StageID                *uuid.UUID          `json:"stage_id"`
	StepKey                *string             `json:"step_key"`
	DeliverableID          *uuid.UUID          `json:"deliverable_id"`
	PackageID              *uuid.UUID          `json:"package_id"`
	InvitationID           *uuid.UUID          `json:"invitation_id"`
	ResponseID             *uuid.UUID          `json:"response_id"`
	RiskProfileID          *uuid.UUID          `json:"risk_profile_id"`
	PriceTerms             *svcseal.PriceTerms `json:"price_terms"`
	SubmissionDeadline     *time.Time          `json:"submission_deadline"`
	ReopenedDeliverableIDs []uuid.UUID         `json:"reopened_deliverable_ids"`
	InputRefs              []svcseal.InputRef  `json:"input_refs"`
}

func (h *decisionHandlers) take(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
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
	var req takeBody
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	bad := []*errcode.FieldError{web.Required("outcome", req.Outcome, 32), web.RequiredNonBlank("rationale", req.Rationale, 10000),
		web.Optional("step_key", req.StepKey, 255)}
	if req.Kind == nil || !kinds[*req.Kind] {
		bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is not a decision kind"})
	}
	if len(req.InputRefs) > maxInputRefs {
		bad = append(bad, &errcode.FieldError{Field: "input_refs", Message: "has more than 50 entries"})
	}
	if err := web.Fields(bad...); err != nil {
		web.AbortWithError(c, err)
		return
	}
	d, _, err := h.svc.Take(c.Request.Context(), web.Caller(c), key, ids[0], svcseal.TakeInput{
		Kind: sealing.DecisionKind(*req.Kind), Outcome: *req.Outcome, Rationale: *req.Rationale, ReasonCategory: req.ReasonCategory,
		StageID: req.StageID, StepKey: req.StepKey, DeliverableID: req.DeliverableID, PackageID: req.PackageID, InvitationID: req.InvitationID,
		ResponseID: req.ResponseID, RiskProfileID: req.RiskProfileID, PriceTerms: req.PriceTerms, SubmissionDeadline: req.SubmissionDeadline,
		ReopenedDeliverableIDs: req.ReopenedDeliverableIDs, InputRefs: req.InputRefs,
	})
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, decisionJSON(d))
}

func (h *decisionHandlers) cancel(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "decision_id")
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
		RecordVersion *int64 `json:"record_version"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.RecordVersion == nil {
		web.AbortWithError(c, web.Validation("record_version", "is required"))
		return
	}
	d, _, err := h.svc.Cancel(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], *req.RecordVersion)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, decisionJSON(d))
}

func decisionJSON(d svcseal.Decision) gin.H {
	slots := make([]gin.H, len(d.Slots))
	for i, s := range d.Slots {
		warnings := s.Warnings
		if warnings == nil {
			warnings = []string{}
		}
		slots[i] = gin.H{"id": s.ID, "approver_role": s.ApproverRole, "department_id": s.DepartmentID, "role_level": s.RoleLevel,
			"approved_by_user_id": s.ApprovedBy, "approved_at": web.Time(s.ApprovedAt), "auth_time": web.Time(s.AuthTime), "warnings": warnings}
	}
	return gin.H{
		"id": d.ID, "tender_id": d.TenderID, "kind": d.Kind, "outcome": d.Outcome, "state": d.State, "stage_id": d.StageID,
		"step_key": d.StepKey, "deliverable_id": d.DeliverableID, "offer_round": d.OfferRound, "package_id": d.PackageID,
		"invitation_id": d.InvitationID, "risk_profile_id": d.RiskProfileID, "accountable_user_id": d.AccountableID,
		"taken_at": d.TakenAt.UTC().Format(time.RFC3339Nano), "auth_time": d.AuthTime.UTC().Format(time.RFC3339Nano), "rationale": d.Rationale,
		"rationale_hash": d.RationaleHash, "inputs": d.Inputs, "slots": slots, "canonical_hash": d.CanonicalHash,
		"seal_key_version": d.SealKeyVersion, "sealed_at": web.Time(d.SealedAt), "step_completed_at": web.Time(d.StepCompletedAt),
		"cancelled_at": web.Time(d.CancelledAt), "cancelled_by_user_id": d.CancelledBy, "cancel_reason": d.CancelReason,
		"record_version": d.RecordVersion,
	}
}

func (h *decisionHandlers) approve(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "decision_id")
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
		SlotID        *uuid.UUID `json:"slot_id"`
		RecordVersion *int64     `json:"record_version"`
	}
	if err := web.DecodeJSON(body, &req); err != nil {
		web.AbortWithError(c, err)
		return
	}
	if req.RecordVersion == nil {
		web.AbortWithError(c, web.Validation("record_version", "is required"))
		return
	}
	d, _, err := h.svc.Approve(c.Request.Context(), web.Caller(c), key, ids[0], ids[1], req.SlotID, *req.RecordVersion)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, decisionJSON(d))
}

func (h *decisionHandlers) waiting(c *gin.Context) {
	var bad []*errcode.FieldError
	limit := web.ParseLimit(c, &bad)
	// One page is one grant batch of at most 50 pairs (LLD §5.2.4.1.6).
	if len(bad) == 0 && limit > waitingPageMax {
		bad = append(bad, &errcode.FieldError{Field: "limit", Message: "is not between 1 and 50"})
	}
	after, err := web.DecodeCursor(c)
	if err == nil {
		err = web.Fields(bad...)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	var from *sealing.WaitingItem
	if after != nil {
		from = &sealing.WaitingItem{TakenAt: after.At, SlotID: after.ID}
	}
	items, next, err := h.svc.WaitingOnMe(c.Request.Context(), web.Caller(c), from, limit)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	out := make([]gin.H, len(items))
	for i, it := range items {
		out[i] = gin.H{
			"decision_id": it.DecisionID, "tender_id": it.TenderID, "tender_title": it.TenderTitle, "kind": it.Kind, "outcome": it.Outcome,
			"taken_at": it.TakenAt.UTC().Format(time.RFC3339Nano), "accountable_user_id": it.AccountableID, "slot_id": it.SlotID,
			"approver_role": it.ApproverRole, "department_id": it.DepartmentID, "role_level": it.RoleLevel, "estimated_value": it.EstimatedValue,
			"estimated_value_currency": it.EstimatedValueCurrency, "deliverable_id": it.DeliverableID,
			"approve_path": "/api/v1/tenders/" + it.TenderID.String() + "/decisions/" + it.DecisionID.String() + "/approvals",
		}
	}
	var cursor *string
	if next != nil {
		s := web.EncodeCursor(next.TakenAt, next.SlotID)
		cursor = &s
	}
	c.JSON(http.StatusOK, gin.H{"items": out, "next_cursor": cursor})
}

const waitingPageMax = 50

func (h *decisionHandlers) waitingCount(c *gin.Context) {
	n, err := h.svc.CountWaitingOnMe(c.Request.Context(), web.Caller(c))
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"waiting": n})
}
