package lifecycle

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portlc.ResponseMoves = (*Tenders)(nil)

// Cause of the moves a counterparty response makes, and the events of §6.2.4.6.
const (
	causeResponse = "counterparty_response"
	eventWon      = "TenderWon"
	eventLost     = "TenderLost"

	awardConditional      = "conditional_award"
	responseAward         = "award"
	responseQualification = "qualification_result"
)

// liveInstancePage bounds the Stages read for the outside answer; a Tender has a handful of live Stages.
const liveInstancePage = 100

// ApplyResponse makes the Tender and Stage moves of a counterparty response (§7.4.18 steps 7 to 9). The caller holds the
// Tender row lock and has checked the Tender's state for the kind. A move to Lost cancels the other live Stages.
func (s *Tenders) ApplyResponse(ctx context.Context, id identity.Identity, cur lifecycle.Tender, m portlc.ResponseMove) error {
	facts := map[string]any{"response_id": m.ResponseID, "response_kind": m.Kind}
	extra := map[string]any{"response_id": m.ResponseID}
	favourable := m.Favourable != nil && *m.Favourable
	switch {
	case m.Kind == responseQualification && favourable:
		return s.moveStageWithCause(ctx, id, cur, "prequalification", []string{"in_progress", "submitted"}, "qualified", causeResponse, facts)
	case m.Kind == responseQualification:
		if err := s.requireBidCost(ctx, cur); err != nil {
			return err
		}
		extra["response_kind"] = m.Kind
		if err := s.tell(ctx, cur, m.Holders, extra); err != nil {
			return err
		}
		return s.responseLost(ctx, id, cur, "prequalification", []string{"in_progress", "submitted"}, "not_qualified", facts, extra, m)
	case m.Kind == responseAward && favourable && m.AwardKind != nil && *m.AwardKind == awardConditional:
		return nil
	case m.Kind == responseAward && favourable && cur.State == lifecycle.StateSubmitted:
		if err := s.requireBidCost(ctx, cur); err != nil {
			return err
		}
		if err := s.tell(ctx, cur, m.Holders, extra); err != nil {
			return err
		}
		after, err := s.store.Move(ctx, id.TenantID, cur.ID, cur.State, lifecycle.StateWon)
		if err != nil {
			return err
		}
		if err := s.decisionMoved(ctx, id, cur, after, causeResponse, facts, eventWon, extra); err != nil {
			return err
		}
		if err := s.moveStageWithCause(ctx, id, cur, "post_bid_award", []string{"in_progress"}, "awarded", causeResponse, facts); err != nil {
			return err
		}
		return s.recordOutcome(ctx, id, after, cur.State, m)
	case m.Kind == responseAward && !favourable:
		if err := s.requireBidCost(ctx, cur); err != nil {
			return err
		}
		extra["response_kind"] = m.Kind
		if err := s.tell(ctx, cur, m.Holders, extra); err != nil {
			return err
		}
		return s.responseLost(ctx, id, cur, "post_bid_award", []string{"in_progress"}, "not_awarded", facts, extra, m)
	}
	return nil
}

// requireBidCost refuses a move to Won or Lost while the Tender's currency or any of the four required bid cost
// categories is missing. A category of zero is filled, and the optional and tenant categories never make up for a
// required one (LLD §2.18.7 item 4).
func (s *Tenders) requireBidCost(ctx context.Context, cur lifecycle.Tender) error {
	items, err := s.store.BidCostItems(ctx, cur.TenantID, cur.ID)
	if err != nil {
		return err
	}
	if cur.BidCostCurrency == nil || lifecycle.MissingRequiredBidCost(items) {
		return errcode.New(errcode.BidCostRequired, "")
	}
	return nil
}

// recordOutcome calls the outcome hook for the move to Won, which the closed-state path does not cover (§7.6.12).
func (s *Tenders) recordOutcome(ctx context.Context, id identity.Identity, after lifecycle.Tender, from lifecycle.State, m portlc.ResponseMove) error {
	if s.outcome == nil {
		return nil
	}
	return s.outcome.OnTenderOutcome(ctx, id, after, from, lifecycle.OutcomeFacts{ReasonCategory: m.ReasonCategory, Award: m.Award})
}

// tell puts the recipients of TenderWon or TenderLost into the event's extra fields. The working departments are read
// before the move, because closing the Tender abandons the Deliverables that name them (§6.2.3.1).
func (s *Tenders) tell(ctx context.Context, cur lifecycle.Tender, holders []uuid.UUID, extra map[string]any) error {
	to, err := workingRecipients(ctx, s.store, cur, holders)
	extra["recipients"] = to
	return err
}

// responseLost moves the Tender to Lost with the closed-state effects of §7.1.13, moving the response's own Stage as
// stageType and to say before the others are cancelled.
func (s *Tenders) responseLost(ctx context.Context, id identity.Identity, cur lifecycle.Tender, stageType string, from []string, to string,
	facts, extra map[string]any, m portlc.ResponseMove,
) error {
	after, _, err := s.close(ctx, id, cur, lifecycle.StateLost, nil, lifecycle.OutcomeFacts{ReasonCategory: m.ReasonCategory, Award: m.Award}, func(st lifecycle.LiveStage) (string, string, bool) {
		if st.Type == stageType && slices.Contains(from, st.State) {
			return to, causeResponse, true
		}
		return "cancelled", lifecycle.CauseTenderClosed, true
	})
	if err != nil {
		return err
	}
	return s.decisionMoved(ctx, id, cur, after, causeResponse, facts, eventLost, extra)
}

// moveStageWithCause moves the Tender's live Stage of the type out of one of the states, when it has one.
func (s *Tenders) moveStageWithCause(ctx context.Context, id identity.Identity, cur lifecycle.Tender, stageType string, from []string,
	to, cause string, facts map[string]any,
) error {
	live, err := s.store.LockLiveStages(ctx, id.TenantID, cur.ID)
	if err != nil {
		return err
	}
	for _, st := range live {
		if st.Type != stageType || !slices.Contains(from, st.State) {
			continue
		}
		if err := s.store.MoveStage(ctx, id.TenantID, st.ID, st.State, to); err != nil {
			return err
		}
		moved := lifecycle.StageMovedFacts(st, to, cause)
		for k, v := range facts {
			moved[k] = v
		}
		_, err := s.appendFact(ctx, id, cur.ID, lifecycle.EntryStageMoved, moved)
		return err
	}
	return nil
}

// LiveInstances lists the engine instances of the Tender's live Stages, for the outside answer (§7.4.18 step 12).
func (s *Tenders) LiveInstances(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error) {
	stages, err := s.store.Stages(ctx, tenantID, tenderID, true, nil, liveInstancePage)
	if err != nil {
		return nil, err
	}
	var out []uuid.UUID
	for _, st := range stages {
		if st.InstanceID != nil && st.EngineEndedAt == nil {
			out = append(out, *st.InstanceID)
		}
	}
	return out, nil
}
