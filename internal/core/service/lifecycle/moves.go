package lifecycle

import (
	"context"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	inlineCallTimeout = 2 * time.Second
	inlineCallBudget  = 4 * time.Second
)

var reasonCategory = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

type MoveResult struct {
	Detail
	EngineCallsPending int
}

type Hold struct {
	Reason                string
	AtCounterpartyRequest bool
}

type Withdrawal struct {
	Party          string
	Reason         string
	ReasonCategory *string
}

type Lapse struct {
	Reason         *string
	ReasonCategory *string
}

type ContractExecution struct {
	ExecutedOn        string
	DocumentVersionID *uuid.UUID
	Note              *string
}

// ClosedHook runs another module's closed-state effects in the closing transaction (§7.1.13 step 5).
type ClosedHook interface {
	OnTenderClosed(ctx context.Context, t lifecycle.Tender) error
}

// OutcomeHook writes the outcome record in the transaction of a move to Won or to a closed state (§7.6.12). It runs
// with the Tender after the move, the state the Tender left and what the cause of the move says.
type OutcomeHook interface {
	OnTenderOutcome(ctx context.Context, id identity.Identity, t lifecycle.Tender, from lifecycle.State, f lifecycle.OutcomeFacts) error
}

type move struct {
	settle bool
	cause  string
	text   map[string]string
	// check refuses the request before the entry text is sealed.
	check func(ctx context.Context, cur lifecycle.Tender) error
	apply func(ctx context.Context, cur lifecycle.Tender) (lifecycle.Tender, map[string]any, error)
	event func(before, after lifecycle.Tender) (string, map[string]any)
}

var holdable = []lifecycle.State{lifecycle.StateReceived, lifecycle.StateAssessing, lifecycle.StateActive, lifecycle.StateSubmitted, lifecycle.StateWon}

func (s *Tenders) Hold(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in Hold) (MoveResult, bool, error) {
	return s.runMove(ctx, id, key, tenderID, move{
		settle: true, cause: lifecycle.CauseHold, text: map[string]string{"reason": in.Reason},
		apply: func(ctx context.Context, cur lifecycle.Tender) (lifecycle.Tender, map[string]any, error) {
			if err := requireState(cur, holdable...); err != nil {
				return lifecycle.Tender{}, nil, err
			}
			t, err := s.store.Move(ctx, id.TenantID, cur.ID, cur.State, lifecycle.StateOnHold)
			if err != nil {
				return t, nil, err
			}
			return t, map[string]any{"at_counterparty_request": in.AtCounterpartyRequest},
				s.store.SetStagesWanted(ctx, id.TenantID, cur.ID, lifecycle.PosturePaused)
		},
		event: func(before, _ lifecycle.Tender) (string, map[string]any) {
			return lifecycle.EventHeld, map[string]any{"at_counterparty_request": in.AtCounterpartyRequest, "held_from_state": string(before.State)}
		},
	})
}

func (s *Tenders) Resume(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, reason string) (MoveResult, bool, error) {
	return s.runMove(ctx, id, key, tenderID, move{
		settle: true, cause: lifecycle.CauseResume, text: map[string]string{"reason": reason},
		apply: func(ctx context.Context, cur lifecycle.Tender) (lifecycle.Tender, map[string]any, error) {
			if cur.State != lifecycle.StateOnHold || cur.HeldFromState == nil {
				return lifecycle.Tender{}, nil, errcode.New(errcode.TenderStateConflict, "")
			}
			t, err := s.store.Move(ctx, id.TenantID, cur.ID, cur.State, *cur.HeldFromState)
			if err != nil {
				return t, nil, err
			}
			return t, nil, s.store.SetStagesWanted(ctx, id.TenantID, cur.ID, lifecycle.PostureRunning)
		},
		event: func(_, after lifecycle.Tender) (string, map[string]any) {
			return lifecycle.EventResumed, map[string]any{"resumed_to_state": string(after.State)}
		},
	})
}

func (s *Tenders) CounterpartyWithdrawal(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in Withdrawal) (MoveResult, bool, error) {
	if err := checkReasonCategory(in.ReasonCategory); err != nil {
		return MoveResult{}, false, err
	}
	return s.runMove(ctx, id, key, tenderID, move{
		cause: lifecycle.CauseCounterpartyWithdrawal, text: map[string]string{"party": in.Party, "reason": in.Reason},
		apply: func(ctx context.Context, cur lifecycle.Tender) (lifecycle.Tender, map[string]any, error) {
			if err := requireState(cur, append(slices.Clone(holdable), lifecycle.StateOnHold)...); err != nil {
				return lifecycle.Tender{}, nil, err
			}
			return s.close(ctx, id, cur, lifecycle.StateWithdrawn, nil, lifecycle.OutcomeFacts{
				ReasonCategory: in.ReasonCategory, WithdrawnBy: new(lifecycle.PartyCounterparty),
			}, func(lifecycle.LiveStage) (string, string, bool) {
				return "cancelled", lifecycle.CauseTenderClosed, true
			})
		},
		event: func(before, _ lifecycle.Tender) (string, map[string]any) {
			return lifecycle.EventWithdrawn, map[string]any{"party_kind": lifecycle.PartyCounterparty, "withdrawn_from_state": string(before.State)}
		},
	})
}

func (s *Tenders) ConfirmLapse(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in Lapse) (MoveResult, bool, error) {
	if err := checkReasonCategory(in.ReasonCategory); err != nil {
		return MoveResult{}, false, err
	}
	var text map[string]string
	if in.Reason != nil {
		text = map[string]string{"reason": *in.Reason}
	}
	var basis string
	var due time.Time
	return s.runMove(ctx, id, key, tenderID, move{
		cause: lifecycle.CauseLapseConfirmed, text: text,
		apply: func(ctx context.Context, cur lifecycle.Tender) (lifecycle.Tender, map[string]any, error) {
			if err := requireState(cur, lifecycle.StateAssessing, lifecycle.StateActive, lifecycle.StateSubmitted); err != nil {
				return lifecycle.Tender{}, nil, err
			}
			var err error
			if basis, due, err = lapseDue(cur, s.now()); err != nil {
				return lifecycle.Tender{}, nil, err
			}
			return s.close(ctx, id, cur, lifecycle.StateLapsed, nil, lifecycle.OutcomeFacts{ReasonCategory: in.ReasonCategory}, func(st lifecycle.LiveStage) (string, string, bool) {
				if (st.Type == "expression_of_interest" || st.Type == "prequalification") && st.State == "in_progress" {
					return "lapsed", lifecycle.CauseLapseConfirmed, true
				}
				return "cancelled", lifecycle.CauseTenderClosed, true
			})
		},
		event: func(_, _ lifecycle.Tender) (string, map[string]any) {
			return lifecycle.EventLapsed, map[string]any{"basis": basis, "due_at": due.UTC().Format(time.RFC3339Nano)}
		},
	})
}

func (s *Tenders) RecordContractExecution(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in ContractExecution) (MoveResult, bool, error) {
	var text map[string]string
	if in.Note != nil {
		text = map[string]string{"note": *in.Note}
	}
	var check func(context.Context, lifecycle.Tender) error
	if in.DocumentVersionID != nil {
		check = func(ctx context.Context, cur lifecycle.Tender) error {
			// A Tender that cannot take the record is answered by the transaction, ahead of its document.
			if cur.State != lifecycle.StateWon {
				return nil
			}
			if err := s.liveDocument(ctx, id.TenantID, tenderID, *in.DocumentVersionID); err != nil {
				return err
			}
			return s.citations.CheckCitable(ctx, id.TenantID, []uuid.UUID{*in.DocumentVersionID})
		}
	}
	return s.runMove(ctx, id, key, tenderID, move{
		cause: lifecycle.CauseContractExecuted, text: text, check: check,
		apply: func(ctx context.Context, cur lifecycle.Tender) (lifecycle.Tender, map[string]any, error) {
			if cur.State != lifecycle.StateWon {
				return lifecycle.Tender{}, nil, errcode.New(errcode.TenderStateConflict, "")
			}
			if in.DocumentVersionID != nil {
				if err := s.liveDocument(ctx, id.TenantID, cur.ID, *in.DocumentVersionID); err != nil {
					return lifecycle.Tender{}, nil, err
				}
				if err := s.citations.LockCitable(ctx, id.TenantID, []uuid.UUID{*in.DocumentVersionID}); err != nil {
					return lifecycle.Tender{}, nil, err
				}
			}
			t, _, err := s.close(ctx, id, cur, lifecycle.StateContracted, &in.ExecutedOn, lifecycle.OutcomeFacts{}, func(st lifecycle.LiveStage) (string, string, bool) {
				switch {
				case st.Type != "post_bid_award":
					return "cancelled", lifecycle.CauseTenderClosed, true
				case st.State == "awarded" || st.State == "in_progress":
					return "contracted", lifecycle.CauseContractExecuted, true
				}
				return "", "", false
			})
			return t, map[string]any{"document_version_id": in.DocumentVersionID}, err
		},
		event: func(_, _ lifecycle.Tender) (string, map[string]any) {
			return lifecycle.EventContracted, map[string]any{"executed_on": in.ExecutedOn, "document_version_id": in.DocumentVersionID}
		},
	})
}

func (s *Tenders) liveDocument(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) error {
	live, err := s.store.IsLiveDocumentVersion(ctx, tenantID, tenderID, versionID)
	if err == nil && !live {
		err = errcode.New(errcode.DocumentVersionNotFound, "")
	}
	return err
}

// runMove is the standard write of a lifecycle move: the entry text is encrypted
// before the transaction (§8.1 rule 3), the Tender row is locked first, and the
// move, its entries and its event commit together.
func (s *Tenders) runMove(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, m move) (MoveResult, bool, error) {
	if err := s.access.RequireTenderAdmin(id); err != nil {
		return MoveResult{}, false, err
	}
	before, err := s.load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return MoveResult{}, false, err
	}
	// A repeat of a committed move answers its stored result, whatever its document became since.
	if m.check != nil {
		if _, done, err := s.writes.Replay(ctx, id.TenantID, key); err != nil {
			return MoveResult{}, false, err
		} else if !done {
			if err := m.check(ctx, before); err != nil {
				return MoveResult{}, false, err
			}
		}
	}
	entryID := s.newID()
	text, err := write.EntryText(ctx, s.crypto, id, entryID, m.text)
	if err != nil {
		return MoveResult{}, false, err
	}
	_, replayed, err := s.writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		cur, err := s.lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		after, extra, err := m.apply(ctx, cur)
		if err != nil {
			return idempotency.Result{}, err
		}
		facts := lifecycle.MovedFacts(cur.ID, cur.State, after.State, m.cause)
		for k, v := range extra {
			facts[k] = v
		}
		if text != nil {
			facts["text_sha256"] = text.SHA256
		}
		e, err := s.evidence.Append(ctx, evidence.Draft{
			ID: entryID, TenantID: id.TenantID, ChainKey: cur.ID, OccurredAt: s.now(), EntryType: lifecycle.EntryTenderMoved,
			Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID, Text: text,
		})
		if err != nil {
			return idempotency.Result{}, err
		}
		eventType, eventExtra := m.event(cur, after)
		if err := s.enqueue(ctx, after, eventType, lifecycle.LifecycleEvent(after, e.Seq, eventExtra)); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 200, Type: resultTender, ID: cur.ID}, nil
	})
	if err != nil {
		return MoveResult{}, false, err
	}
	if m.settle && !replayed && s.engine != nil {
		s.engine.Settle(ctx, id.TenantID, tenderID, inlineCallTimeout, inlineCallBudget)
	}
	d, err := s.Get(ctx, id, tenderID)
	if err != nil {
		return MoveResult{}, false, err
	}
	if !replayed {
		s.metrics.TenderMoved(string(d.State))
	}
	pending, err := s.store.PendingEngineCalls(ctx, id.TenantID, tenderID)
	return MoveResult{Detail: d, EngineCallsPending: pending}, replayed, err
}

// close moves the Tender to a closed state and runs the closed-state effects of §7.1.13.
func (s *Tenders) close(ctx context.Context, id identity.Identity, cur lifecycle.Tender, to lifecycle.State,
	executedOn *string, facts lifecycle.OutcomeFacts, stageMove func(lifecycle.LiveStage) (state, cause string, move bool),
) (lifecycle.Tender, map[string]any, error) {
	var t lifecycle.Tender
	var err error
	if executedOn != nil {
		t, err = s.store.MoveToContracted(ctx, id.TenantID, cur.ID, cur.State, *executedOn)
	} else {
		t, err = s.store.Move(ctx, id.TenantID, cur.ID, cur.State, to)
	}
	if err != nil {
		return t, nil, err
	}
	live, err := s.store.LockLiveStages(ctx, id.TenantID, cur.ID)
	if err != nil {
		return t, nil, err
	}
	for _, st := range live {
		state, cause, ok := stageMove(st)
		if !ok {
			continue
		}
		if err := s.store.MoveStage(ctx, id.TenantID, st.ID, st.State, state); err != nil {
			return t, nil, err
		}
		if _, err := s.appendFact(ctx, id, cur.ID, lifecycle.EntryStageMoved, lifecycle.StageMovedFacts(st, state, cause)); err != nil {
			return t, nil, err
		}
	}
	if err := s.store.CancelInstancesOfEndedStages(ctx, id.TenantID, cur.ID); err != nil {
		return t, nil, err
	}
	for _, h := range s.closedHooks {
		if err := h.OnTenderClosed(ctx, t); err != nil {
			return t, nil, err
		}
	}
	if s.outcome != nil {
		if err := s.outcome.OnTenderOutcome(ctx, id, t, cur.State, facts); err != nil {
			return t, nil, err
		}
	}
	return t, nil, nil
}

func requireState(t lifecycle.Tender, allowed ...lifecycle.State) error {
	switch {
	case slices.Contains(allowed, t.State):
		return nil
	case t.State.Closed():
		return errcode.New(errcode.TenderClosed, "")
	default:
		return errcode.New(errcode.TenderStateConflict, "")
	}
}

// lapseDue requires a lapse proposal made in the current state and a passed date (§7.1.11 steps 3 and 4).
func lapseDue(t lifecycle.Tender, now time.Time) (string, time.Time, error) {
	if t.LapseProposedAt == nil || t.LapseProposedAt.Before(t.StateChangedAt) {
		return "", time.Time{}, errcode.New(errcode.LapseNotProposed, "")
	}
	basis, due := lifecycle.DeadlineSubmission, t.SubmissionDeadline
	if t.State == lifecycle.StateSubmitted {
		basis, due = lifecycle.DeadlineOfferValidity, t.OfferValidUntil
	}
	if due == nil || due.After(now) {
		return "", time.Time{}, errcode.New(errcode.LapseNotDue, "")
	}
	return basis, *due, nil
}

func checkReasonCategory(c *string) error {
	if c != nil && !reasonCategory.MatchString(*c) {
		return errcode.New(errcode.ReasonCategoryInvalid, "")
	}
	return nil
}
