package commercial

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portcomm.OutcomeEffects = (*Outcomes)(nil)

type OutcomeDeps struct {
	Store    portcomm.OutcomeStore
	Tenders  portlc.TenderAccess
	Evidence port.EvidenceLog
	Outbox   port.Outbox
}

// Outcomes writes and reads the outcome record of a Tender that reached Won or a closed state (§7.6.12).
type Outcomes struct {
	d     OutcomeDeps
	now   func() time.Time
	newID func() uuid.UUID
}

func NewOutcomes(d OutcomeDeps) *Outcomes {
	return &Outcomes{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// Get reads the Tender's record with the caller's standing on the Tender (§5.2.6.6.1).
func (s *Outcomes) Get(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (commercial.Outcome, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return commercial.Outcome{}, err
	}
	o, err := s.d.Store.Outcome(ctx, id.TenantID, tenderID)
	if errors.Is(err, commercial.ErrNotFound) {
		return commercial.Outcome{}, errcode.New(errcode.OutcomeNotFound, "")
	}
	return o, err
}

// OnTenderOutcome inserts the record of a Tender that reached Won or a closed state, or updates the Won record of a
// Tender that reached Contracted or was withdrawn (§7.6.12 rules 1 and 10). It runs in the move's transaction.
func (s *Outcomes) OnTenderOutcome(ctx context.Context, id identity.Identity, t lifecycle.Tender, from lifecycle.State, f lifecycle.OutcomeFacts) error {
	if t.State != lifecycle.StateWon && !t.State.Closed() {
		return nil
	}
	actor := evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}
	moved := t.StateChangedAt.UTC().Format(time.DateOnly)
	if t.State == lifecycle.StateContracted || t.State == lifecycle.StateWithdrawn && from == lifecycle.StateWon {
		_, err := s.d.Store.Outcome(ctx, t.TenantID, t.ID)
		if err == nil {
			return s.write(ctx, actor, id.RequestID, t.TenantID, t.ID, string(t.State), func(seq int64) error {
				var closedOn *string
				if t.State == lifecycle.StateWithdrawn {
					closedOn = &moved
				}
				return s.d.Store.UpdateOutcomeState(ctx, t.TenantID, t.ID, string(t.State), f.WithdrawnBy, closedOn, seq)
			})
		}
		if !errors.Is(err, commercial.ErrNotFound) {
			return err
		}
	}
	return s.insert(ctx, actor, id.RequestID, t, f, moved)
}

func (s *Outcomes) insert(ctx context.Context, actor evidence.Actor, traceID string, t lifecycle.Tender, f lifecycle.OutcomeFacts, moved string) error {
	submitted, err := s.d.Store.FirstMainOfferSentAt(ctx, t.TenantID, t.ID)
	if err != nil {
		return err
	}
	o := commercial.Outcome{
		ID: s.newID(), TenantID: t.TenantID, TenderID: t.ID, ClientID: t.ClientID, Sector: t.Sector, Region: t.Region,
		FinalState: string(t.State), SubmittedAt: submitted, ClosedOn: moved, ReasonCategory: f.ReasonCategory, WithdrawnBy: f.WithdrawnBy,
		BidCostHours: t.BidCostHours, BidCostAmount: t.BidCostAmount, BidCostCurrency: t.BidCostCurrency, Restricted: t.Restricted,
	}
	var awarded, awardedCurrency *string
	competitors := []lifecycle.Competitor{}
	if f.Award != nil {
		awarded, awardedCurrency, competitors = f.Award.Value, f.Award.Currency, orEmpty(f.Award.Competitors)
		if t.State == lifecycle.StateWon {
			o.ClosedOn = f.Award.AwardedOn
		}
	}
	o.EstimatedValue, o.AwardedValue, o.Currency = commercial.Values(t.EstimatedValue, t.EstimatedValueCurrency, awarded, awardedCurrency)
	if o.Competitors, err = json.Marshal(competitors); err != nil {
		return err
	}
	// The record's state machine has no move from nothing to contracted, so a Contracted Tender with no Won record gets
	// one inserted as won and moved on in the same write.
	insertedAs := o.FinalState
	if t.State == lifecycle.StateContracted {
		o.FinalState = string(lifecycle.StateWon)
	}
	return s.write(ctx, actor, traceID, t.TenantID, t.ID, insertedAs, func(seq int64) error {
		o.ChainSeq = seq
		if err := s.d.Store.InsertOutcome(ctx, o); err != nil {
			return err
		}
		if insertedAs == o.FinalState {
			return nil
		}
		return s.d.Store.UpdateOutcomeState(ctx, t.TenantID, t.ID, insertedAs, nil, nil, seq)
	})
}

// ReadAwards updates the record from the standing awards in rank order (§7.6.12 rules 6 and 11). The close date follows
// the first award only while the record is Won or Contracted, because a closed state keeps the date of its move (rule 4).
func (s *Outcomes) ReadAwards(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID uuid.UUID,
	awards []lifecycle.AwardFacts,
) error {
	if len(awards) == 0 {
		return nil
	}
	o, err := s.d.Store.Outcome(ctx, tenantID, tenderID)
	if errors.Is(err, commercial.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	estimate, estimateCurrency, err := s.d.Store.TenderEstimate(ctx, tenantID, tenderID)
	if err != nil {
		return err
	}
	facts := firstStated(awards)
	upd := commercial.OutcomeAward{ReasonCategory: facts.ReasonCategory}
	upd.EstimatedValue, upd.AwardedValue, upd.Currency = commercial.Values(estimate, estimateCurrency, facts.Value, facts.Currency)
	if upd.Competitors, err = json.Marshal(orEmpty(facts.Competitors)); err != nil {
		return err
	}
	if o.FinalState == string(lifecycle.StateWon) || o.FinalState == string(lifecycle.StateContracted) {
		upd.ClosedOn = &facts.AwardedOn
	}
	recorded := []lifecycle.Competitor{}
	if len(o.Competitors) > 0 {
		if err := json.Unmarshal(o.Competitors, &recorded); err != nil {
			return err
		}
	}
	// With no awarded value the currency is the estimate's, which no award states.
	if same(upd.AwardedValue, o.AwardedValue) && (upd.AwardedValue == nil || same(upd.Currency, o.Currency)) &&
		same(upd.ReasonCategory, o.ReasonCategory) && reflect.DeepEqual(orEmpty(recorded), orEmpty(facts.Competitors)) &&
		(upd.ClosedOn == nil || *upd.ClosedOn == o.ClosedOn) {
		return nil
	}
	return s.write(ctx, actor, traceID, tenantID, tenderID, o.FinalState, func(seq int64) error {
		return s.d.Store.UpdateOutcomeAward(ctx, tenantID, tenderID, upd, seq)
	})
}

// firstStated takes each fact from the first award that states it, and the date from the first award.
func firstStated(awards []lifecycle.AwardFacts) lifecycle.AwardFacts {
	out := awards[0]
	for _, a := range awards[1:] {
		if out.Value == nil {
			out.Value, out.Currency = a.Value, a.Currency
		}
		if out.ReasonCategory == nil {
			out.ReasonCategory = a.ReasonCategory
		}
		if len(out.Competitors) == 0 {
			out.Competitors = a.Competitors
		}
	}
	return out
}

func same(a, b *string) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// OnTenderRestricted marks the record of a Tender that has one, with the sequence of the restriction's own entry, and
// announces the record again (§7.1.27 step 5).
func (s *Outcomes) OnTenderRestricted(ctx context.Context, tenantID, tenderID uuid.UUID, chainSeq int64) error {
	if _, err := s.d.Store.Outcome(ctx, tenantID, tenderID); errors.Is(err, commercial.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if err := s.d.Store.SetOutcomeRestricted(ctx, tenantID, tenderID, chainSeq); err != nil {
		return err
	}
	return s.announce(ctx, tenantID, tenderID)
}

// write appends OutcomeWritten, stores its sequence on the record through change, and announces the record (§7.6.12
// rule 9).
func (s *Outcomes) write(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID uuid.UUID, finalState string,
	change func(chainSeq int64) error,
) error {
	e, err := s.d.Evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: tenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: commercial.EntryOutcomeWritten,
		Actor: actor, Payload: commercial.OutcomeWrittenFacts(tenderID, finalState), TraceID: traceID,
	})
	if err != nil {
		return err
	}
	if err := change(e.Seq); err != nil {
		return err
	}
	return s.announce(ctx, tenantID, tenderID)
}

// announce enqueues TenderOutcomeRecorded with the whole record as it stands (§6.2.6.4).
func (s *Outcomes) announce(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	o, err := s.d.Store.Outcome(ctx, tenantID, tenderID)
	if err != nil {
		return err
	}
	return s.d.Outbox.Enqueue(ctx, port.Event{Type: commercial.EventOutcomeRecorded, TenantID: tenantID, OrderingKey: tenderID,
		Subject: tenderID.String(), Payload: outcomeEvent(o)})
}

// outcomeEvent is the payload of TenderOutcomeRecorded; an unset optional field is omitted.
func outcomeEvent(o commercial.Outcome) map[string]any {
	p := map[string]any{
		"tender_id": o.TenderID, "outcome_id": o.ID, "final_state": o.FinalState, "closed_on": o.ClosedOn, "competitors": o.Competitors,
		"restricted": o.Restricted, "record_version": o.RecordVersion, "chain_seq": o.ChainSeq, "occurred_at": o.OccurredAt.UTC(),
	}
	if o.ClientID != nil {
		p["client_id"] = *o.ClientID
	}
	if o.SubmittedAt != nil {
		p["submitted_at"] = o.SubmittedAt.UTC()
	}
	for k, v := range map[string]*string{
		"sector": o.Sector, "region": o.Region, "reason_category": o.ReasonCategory, "estimated_value": o.EstimatedValue,
		"awarded_value": o.AwardedValue, "currency": o.Currency, "bid_cost_hours": o.BidCostHours, "bid_cost_amount": o.BidCostAmount,
		"bid_cost_currency": o.BidCostCurrency, "withdrawn_by": o.WithdrawnBy,
	} {
		if v != nil {
			p[k] = *v
		}
	}
	if o.HasBidCostCategories() {
		p["bid_cost_by_category"] = o.BidCostByCategory
	}
	return p
}

func orEmpty(c []lifecycle.Competitor) []lifecycle.Competitor {
	if c == nil {
		return []lifecycle.Competitor{}
	}
	return c
}
