package sealing

import (
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type responseHandlers struct {
	svc *svcseal.Responses
}

func (h *responseHandlers) routes() []web.Route {
	base := "/tenders/:tender_id/counterparty-responses"
	return []web.Route{
		{Method: http.MethodGet, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.list}},
		{Method: http.MethodPost, Path: base, Phase: 1, Handlers: []gin.HandlerFunc{h.record}},
		{Method: http.MethodGet, Path: base + "/:response_id", Phase: 1, Handlers: []gin.HandlerFunc{h.get}},
		{Method: http.MethodPost, Path: base + "/:response_id/correction", Phase: 1, Handlers: []gin.HandlerFunc{h.correct}},
	}
}

var (
	moneyPattern    = regexp.MustCompile(`^-?[0-9]{1,16}(\.[0-9]{1,2})?$`)
	currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)
)

func responseKind(s string) bool {
	for _, k := range sealing.ResponseKinds {
		if string(k) == s {
			return true
		}
	}
	return false
}

func (h *responseHandlers) list(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	var bad []*errcode.FieldError
	f := sealing.ResponseFilter{Limit: web.ParseLimit(c, &bad)}
	if k := c.Query("kind"); k != "" {
		if !responseKind(k) {
			bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is not a response kind"})
		}
		kind := sealing.ResponseKind(k)
		f.Kind = &kind
	}
	if v := c.Query("include_superseded"); v != "" {
		switch v {
		case "true":
			f.IncludeSuperseded = true
		case "false":
		default:
			bad = append(bad, &errcode.FieldError{Field: "include_superseded", Message: "is not a boolean"})
		}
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
		f.After = &sealing.Response{ReceivedAt: after.At, ID: after.ID}
	}
	page, more, err := h.svc.List(c.Request.Context(), web.Caller(c), ids[0], f)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	items := make([]gin.H, len(page))
	for i, r := range page {
		items[i] = responseJSON(r)
	}
	next := nextCursor(more, func() string {
		last := page[len(page)-1]
		return web.EncodeCursor(last.ReceivedAt, last.ID)
	})
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next})
}

func (h *responseHandlers) get(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "response_id")
	if !ok {
		return
	}
	r, err := h.svc.Get(c.Request.Context(), web.Caller(c), ids[0], ids[1])
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, responseJSON(r))
}

// responseBody is the body of a recording or a correction; a correction states every field but the kind and the
// favourable value, which it may repeat (§7.4.19 step 3).
type responseBody struct {
	Kind                *string              `json:"kind"`
	ReceivedAt          *time.Time           `json:"received_at"`
	SubmissionID        *uuid.UUID           `json:"submission_id"`
	DocumentVersionID   *uuid.UUID           `json:"document_version_id"`
	Favourable          *bool                `json:"favourable"`
	AwardKind           *string              `json:"award_kind"`
	AwardedOn           *string              `json:"awarded_on"`
	ContractValue       *string              `json:"contract_value"`
	Currency            *string              `json:"currency"`
	ReasonCategory      *string              `json:"reason_category"`
	Competitors         []sealing.Competitor `json:"competitors"`
	RequestedValidUntil *string              `json:"requested_valid_until"`
	CounterpartyReason  *string              `json:"counterparty_reason"`
	Notes               *string              `json:"notes"`
}

func (b responseBody) validate(withKind bool) error {
	bad := []*errcode.FieldError{web.Optional("reason_category", b.ReasonCategory, 64), web.Optional("counterparty_reason", b.CounterpartyReason, 5000),
		web.Optional("notes", b.Notes, 5000), dateField("awarded_on", b.AwardedOn), dateField("requested_valid_until", b.RequestedValidUntil),
		patternField("contract_value", b.ContractValue, moneyPattern), patternField("currency", b.Currency, currencyPattern)}
	if withKind && (b.Kind == nil || !responseKind(*b.Kind)) {
		bad = append(bad, &errcode.FieldError{Field: "kind", Message: "is not a response kind"})
	}
	if b.AwardKind != nil && !slices.Contains(sealing.AwardKinds, *b.AwardKind) {
		bad = append(bad, &errcode.FieldError{Field: "award_kind", Message: "is not an award kind"})
	}
	if b.ReceivedAt == nil {
		bad = append(bad, &errcode.FieldError{Field: "received_at", Message: "is required"})
	}
	if len(b.Competitors) > 50 {
		bad = append(bad, &errcode.FieldError{Field: "competitors", Message: "has more than 50 entries"})
	}
	for _, comp := range b.Competitors {
		bad = append(bad, web.Optional("competitors.name", &comp.Name, 200), patternField("competitors.price", comp.Price, moneyPattern),
			patternField("competitors.currency", comp.Currency, currencyPattern))
		if comp.Rank != nil && *comp.Rank < 1 {
			bad = append(bad, &errcode.FieldError{Field: "competitors.rank", Message: "is at least 1"})
		}
	}
	return web.Fields(bad...)
}

func dateField(field string, s *string) *errcode.FieldError {
	if s == nil {
		return nil
	}
	if _, err := time.Parse(time.DateOnly, *s); err != nil {
		return &errcode.FieldError{Field: field, Message: "is not a date"}
	}
	return nil
}

func patternField(field string, s *string, re *regexp.Regexp) *errcode.FieldError {
	if s != nil && !re.MatchString(*s) {
		return &errcode.FieldError{Field: field, Message: "has the wrong format"}
	}
	return nil
}

func (b responseBody) input() svcseal.ResponseInput {
	in := svcseal.ResponseInput{
		ReceivedAt: *b.ReceivedAt, SubmissionID: b.SubmissionID, DocumentVersionID: b.DocumentVersionID, Favourable: b.Favourable,
		AwardKind: b.AwardKind, AwardedOn: b.AwardedOn, ContractValue: b.ContractValue, Currency: b.Currency, ReasonCategory: b.ReasonCategory,
		Competitors: b.Competitors, RequestedValidUntil: b.RequestedValidUntil,
		Text: sealing.ResponseText{CounterpartyReason: b.CounterpartyReason, Notes: b.Notes},
	}
	if b.Kind != nil {
		in.Kind = sealing.ResponseKind(*b.Kind)
	}
	return in
}

// keyedBody is a command request: its Idempotency-Key and its decoded body.
type keyedBody struct {
	key  *write.Key
	body responseBody
}

func readResponseBody(c *gin.Context) (req keyedBody, ok bool) {
	body, err := web.ReadBody(c)
	if err == nil {
		req.key, err = web.IdempotencyKey(c, body)
	}
	if err == nil {
		err = web.DecodeJSON(body, &req.body)
	}
	if err != nil {
		web.AbortWithError(c, err)
		return req, false
	}
	return req, true
}

func (h *responseHandlers) record(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id")
	if !ok {
		return
	}
	req, ok := readResponseBody(c)
	if !ok {
		return
	}
	if err := req.body.validate(true); err != nil {
		web.AbortWithError(c, err)
		return
	}
	r, _, err := h.svc.Record(c.Request.Context(), web.Caller(c), req.key, ids[0], req.body.input())
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, responseJSON(r))
}

func (h *responseHandlers) correct(c *gin.Context) {
	ids, ok := pathIDs(c, "tender_id", "response_id")
	if !ok {
		return
	}
	req, ok := readResponseBody(c)
	if !ok {
		return
	}
	if err := req.body.validate(false); err != nil {
		web.AbortWithError(c, err)
		return
	}
	in := svcseal.CorrectInput{ResponseInput: req.body.input(), SameFavourable: req.body.Favourable}
	in.Favourable = nil
	if req.body.Kind != nil {
		kind := sealing.ResponseKind(*req.body.Kind)
		in.SameKind = &kind
	}
	r, _, err := h.svc.Correct(c.Request.Context(), web.Caller(c), req.key, ids[0], ids[1], in)
	if err != nil {
		web.AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusCreated, responseJSON(r))
}

func responseJSON(r svcseal.Response) gin.H {
	return gin.H{
		"id": r.ID, "tender_id": r.TenderID, "kind": r.Kind, "submission_id": r.SubmissionID, "document_version_id": r.DocumentVersionID,
		"received_at": r.ReceivedAt.UTC().Format(time.RFC3339Nano), "recorded_by_user_id": r.RecordedBy, "favourable": r.Favourable,
		"award_kind": r.AwardKind, "awarded_on": r.AwardedOn, "contract_value": r.ContractValue, "currency": r.Currency,
		"reason_category": r.ReasonCategory, "competitors": r.Competitors, "requested_valid_until": r.RequestedValidUntil,
		"supersedes_response_id": r.SupersedesID, "counterparty_reason": r.Text.CounterpartyReason, "notes": r.Text.Notes,
		"superseded": r.Superseded, "workflow_completion": r.WorkflowCompletion, "created_at": r.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}
