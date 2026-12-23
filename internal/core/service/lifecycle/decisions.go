package lifecycle

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portlc.DecisionMoves = (*Tenders)(nil)

// Causes of the moves a sealed decision makes: §7.1.6 names rejection; every other decision move is cause decision,
// with the decision's kind and id in the facts.
const (
	causeRejection = "rejection"
	causeDecision  = "decision"
)

// Event of a sealed bid decision (§6.2.1.21) and of a decline (§6.2.1.22), and the rejection event (§6.2.1.3).
const (
	eventRejected  = "TenderRejected"
	eventActivated = "TenderActivated"
	eventDeclined  = "TenderDeclined"
)

func (s *Tenders) CountTowardLimit(ctx context.Context, tenantID uuid.UUID) (int, error) {
	return s.store.CountTowardLimit(ctx, tenantID)
}

// ApplyDecision makes the Tender and Stage moves of a sealed decision (§7.4.5). The caller holds the Tender row lock
// and has checked the Tender's state for the kind.
func (s *Tenders) ApplyDecision(ctx context.Context, id identity.Identity, cur lifecycle.Tender, m portlc.DecisionMove) error {
	facts := map[string]any{"decision_id": m.DecisionID, "decision_kind": m.Kind}
	decided := map[string]any{"decision_id": m.DecisionID}
	cancelOthers := func(keep func(lifecycle.LiveStage) (string, bool)) func(lifecycle.LiveStage) (string, string, bool) {
		return func(st lifecycle.LiveStage) (string, string, bool) {
			if to, ok := keep(st); ok {
				return to, causeDecision, true
			}
			return "cancelled", lifecycle.CauseTenderClosed, true
		}
	}
	none := func(lifecycle.LiveStage) (string, bool) { return "", false }
	of := func(stageType, to string) func(lifecycle.LiveStage) (string, bool) {
		return func(st lifecycle.LiveStage) (string, bool) {
			return to, st.Type == stageType && st.State == "in_progress"
		}
	}
	switch {
	case m.Kind == "reject":
		return s.decisionClose(ctx, id, cur, lifecycle.StateRejected, causeRejection, facts, cancelOthers(none), eventRejected, decided,
			m.ReasonCategory)
	case m.Kind == "bid":
		if err := s.decisionMove(ctx, id, cur, lifecycle.StateActive, facts, eventActivated, decided); err != nil {
			return err
		}
		return s.moveLiveStage(ctx, id, cur, "bid_no_bid", "bid", facts)
	case m.Kind == "no_bid":
		decided["decision_kind"] = m.Kind
		return s.decisionClose(ctx, id, cur, lifecycle.StateDeclined, causeDecision, facts, cancelOthers(of("bid_no_bid", "no_bid")),
			eventDeclined, decided, m.ReasonCategory)
	case m.Kind == "eoi_response" && m.Outcome == "decline":
		decided["decision_kind"] = m.Kind
		return s.decisionClose(ctx, id, cur, lifecycle.StateDeclined, causeDecision, facts,
			cancelOthers(of("expression_of_interest", "declined")), eventDeclined, decided, m.ReasonCategory)
	case m.Kind == "prequalification_pursuit" && m.Outcome == "decline":
		decided["decision_kind"] = m.Kind
		return s.decisionClose(ctx, id, cur, lifecycle.StateDeclined, causeDecision, facts, cancelOthers(of("prequalification", "declined")),
			eventDeclined, decided, m.ReasonCategory)
	case m.Kind == "withdraw":
		bidPrep := func(st lifecycle.LiveStage) (string, bool) { return "withdrawn", st.Type == "bid_preparation" }
		decided["party_kind"], decided["withdrawn_from_state"] = lifecycle.PartyCompany, string(cur.State)
		return s.decisionClose(ctx, id, cur, lifecycle.StateWithdrawn, causeDecision, facts, cancelOthers(bidPrep), lifecycle.EventWithdrawn,
			decided, m.ReasonCategory)
	case m.Kind == "strategy_approval":
		return s.moveLiveStage(ctx, id, cur, "tender_strategy", "approved", facts)
	case m.Kind == "vendor_selection" && m.PackageID != nil:
		return s.movePackageStage(ctx, id, cur, *m.PackageID, "vendor_bid_evaluation", "selected", facts)
	case m.Kind == "validity_extension" && m.Outcome == "accept" && m.OfferValidUntil != nil:
		return s.extendValidity(ctx, cur, m)
	case m.Kind == "revised_offer" && m.Outcome == "make" && m.SubmissionDeadline != nil:
		return s.startRevision(ctx, id, cur, m, facts, decided)
	}
	return nil
}

// startRevision moves the submission deadline and the Tender Submitted to Active, then enqueues TenderRevisionStarted
// and TenderDeadlineMoved with source revised_offer (§7.4.5).
func (s *Tenders) startRevision(ctx context.Context, id identity.Identity, cur lifecycle.Tender, m portlc.DecisionMove,
	facts, decided map[string]any,
) error {
	t := cur
	prev, changed := t.SetKeyDate(lifecycle.DeadlineSubmission, *m.SubmissionDeadline)
	if changed {
		var err error
		if t, err = s.store.SetKeyDates(ctx, t); err != nil {
			return err
		}
	}
	if err := s.decisionMove(ctx, id, t, lifecycle.StateActive, facts, eventRevisionStarted, decided); err != nil {
		return err
	}
	if !changed {
		return nil
	}
	to, err := workingRecipients(ctx, s.store, t, m.Holders)
	if err != nil {
		return err
	}
	p := lifecycle.DeadlineMovedEvent(t.ID, lifecycle.DeadlineSubmission, sourceRevisedOffer, prev, *m.SubmissionDeadline, s.now())
	p["caused_by_id"], p["recipients"] = m.DecisionID, to
	return s.outbox.Enqueue(ctx, port.Event{Type: lifecycle.EventDeadlineMoved, TenantID: t.TenantID, OrderingKey: t.ID,
		Subject: t.ID.String(), Payload: p})
}

// decisionMove moves the Tender to an open state, appends TenderMoved and enqueues the lifecycle event.
func (s *Tenders) decisionMove(ctx context.Context, id identity.Identity, cur lifecycle.Tender, to lifecycle.State, facts map[string]any,
	eventType string, extra map[string]any,
) error {
	after, err := s.store.Move(ctx, id.TenantID, cur.ID, cur.State, to)
	if err != nil {
		return err
	}
	return s.decisionMoved(ctx, id, cur, after, causeDecision, facts, eventType, extra)
}

// decisionClose moves the Tender to a closed state with the closed-state effects of §7.1.13, moving the decision's
// own Stage as stageMove says before the others are cancelled.
func (s *Tenders) decisionClose(ctx context.Context, id identity.Identity, cur lifecycle.Tender, to lifecycle.State, cause string,
	facts map[string]any, stageMove func(lifecycle.LiveStage) (string, string, bool), eventType string, extra map[string]any,
	reasonCategory *string,
) error {
	outcome := lifecycle.OutcomeFacts{ReasonCategory: reasonCategory}
	if to == lifecycle.StateWithdrawn {
		outcome.WithdrawnBy = new(lifecycle.PartyCompany)
	}
	after, _, err := s.close(ctx, id, cur, to, nil, outcome, stageMove)
	if err != nil {
		return err
	}
	return s.decisionMoved(ctx, id, cur, after, cause, facts, eventType, extra)
}

func (s *Tenders) decisionMoved(ctx context.Context, id identity.Identity, before, after lifecycle.Tender, cause string,
	facts map[string]any, eventType string, extra map[string]any,
) error {
	moved := lifecycle.MovedFacts(before.ID, before.State, after.State, cause)
	for k, v := range facts {
		moved[k] = v
	}
	e, err := s.evidence.Append(ctx, evidence.Draft{
		ID: s.newID(), TenantID: id.TenantID, ChainKey: before.ID, OccurredAt: s.now(), EntryType: lifecycle.EntryTenderMoved,
		Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: moved, TraceID: id.RequestID,
	})
	if err != nil {
		return err
	}
	return s.enqueue(ctx, after, eventType, lifecycle.LifecycleEvent(after, e.Seq, extra))
}

// moveLiveStage moves the Tender's live Stage of the type from in_progress, when it has one (§7.4.5).
func (s *Tenders) moveLiveStage(ctx context.Context, id identity.Identity, cur lifecycle.Tender, stageType, to string, facts map[string]any) error {
	_, err := s.moveStageWhere(ctx, id, cur, to, facts, func(st lifecycle.LiveStage) bool { return st.Type == stageType })
	return err
}

// movePackageStage moves the Package's live Stage of the type from in_progress, when it has one, and tests the Stage
// row of the type, which a Package ending without a live Stage can also complete (§7.4.5, §7.1.25 item 5).
func (s *Tenders) movePackageStage(ctx context.Context, id identity.Identity, cur lifecycle.Tender, packageID uuid.UUID, stageType, to string,
	facts map[string]any,
) error {
	_, err := s.moveStageWhere(ctx, id, cur, to, facts, func(st lifecycle.LiveStage) bool {
		return st.Type == stageType && st.PackageID != nil && *st.PackageID == packageID
	})
	if err != nil {
		return err
	}
	return s.completeStageRow(ctx, id, cur.ID, stageType, s.stages)
}

func (s *Tenders) moveStageWhere(ctx context.Context, id identity.Identity, cur lifecycle.Tender, to string, facts map[string]any,
	match func(lifecycle.LiveStage) bool,
) (bool, error) {
	live, err := s.store.LockLiveStages(ctx, id.TenantID, cur.ID)
	if err != nil {
		return false, err
	}
	for _, st := range live {
		if !match(st) || st.State != "in_progress" {
			continue
		}
		if err := s.store.MoveStage(ctx, id.TenantID, st.ID, st.State, to); err != nil {
			return false, err
		}
		moved := lifecycle.StageMovedFacts(st, to, causeDecision)
		for k, v := range facts {
			moved[k] = v
		}
		_, err := s.appendFact(ctx, id, cur.ID, lifecycle.EntryStageMoved, moved)
		return true, err
	}
	return false, nil
}

// extendValidity moves the offer validity end and enqueues TenderDeadlineMoved with source validity_extension.
func (s *Tenders) extendValidity(ctx context.Context, cur lifecycle.Tender, m portlc.DecisionMove) error {
	t := cur
	prev, changed := t.SetKeyDate(lifecycle.DeadlineOfferValidity, *m.OfferValidUntil)
	if !changed {
		return nil
	}
	out, err := s.store.SetKeyDates(ctx, t)
	if err != nil {
		return err
	}
	to, err := workingRecipients(ctx, s.store, out, m.Holders)
	if err != nil {
		return err
	}
	p := lifecycle.DeadlineMovedEvent(out.ID, lifecycle.DeadlineOfferValidity, sourceValidityExtension, prev, *m.OfferValidUntil, s.now())
	p["caused_by_id"], p["recipients"] = m.DecisionID, to
	return s.outbox.Enqueue(ctx, port.Event{Type: lifecycle.EventDeadlineMoved, TenantID: out.TenantID, OrderingKey: out.ID,
		Subject: out.ID.String(), Payload: p})
}

const (
	sourceValidityExtension = "validity_extension"
	sourceRevisedOffer      = "revised_offer"
	eventRevisionStarted    = "TenderRevisionStarted"
)
