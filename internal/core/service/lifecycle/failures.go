package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultFailure = "terminal_failure"
	failureTable  = "terminal_failure"
)

type FailurePage struct {
	Items []lifecycle.Failure
	Next  *lifecycle.Cursor
}

type FailureDetail struct {
	lifecycle.Failure
	PeerMessage *string
}

// Failures lists, replays and dismisses terminal-failure records (§7.1.30).
type Failures struct {
	access     *Access
	store      portlc.FailureStore
	writes     *write.Runner
	evidence   port.EvidenceLog
	crypto     port.Encrypter
	extraction portlc.ExtractionTrigger
	steps      portlc.DecisionStepReplay
	replays    map[string]portlc.OperationReplay
	now        func() time.Time
	newID      func() uuid.UUID
}

func NewFailures(a *Access, store portlc.FailureStore, writes *write.Runner, log port.EvidenceLog, crypto port.Encrypter) *Failures {
	return &Failures{access: a, store: store, writes: writes, evidence: log, crypto: crypto, now: time.Now,
		newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// FailureGauges exports the open terminal-failure records by operation (§13.4 failed_operations and
// terminal_failure_oldest_age_seconds).
type FailureGauges struct {
	store   portlc.FailureGaugeStore
	metrics portlc.FailureGaugeMetrics
}

func NewFailureGauges(store portlc.FailureGaugeStore, metrics portlc.FailureGaugeMetrics) *FailureGauges {
	return &FailureGauges{store: store, metrics: metrics}
}

// Refresh reads the open records with one query and sets the gauges. A failed read leaves them at their last value.
func (g *FailureGauges) Refresh(ctx context.Context) error {
	stats, err := g.store.OpenFailureStats(ctx)
	if err != nil {
		return fmt.Errorf("open failure stats: %w", err)
	}
	g.metrics.OpenFailures(stats)
	return nil
}

func (s *Failures) List(ctx context.Context, id identity.Identity, f lifecycle.FailureFilter) (FailurePage, error) {
	if err := s.access.RequireTenderAdmin(id); err != nil {
		return FailurePage{}, err
	}
	want := f.Limit
	f.Limit = want + 1
	var page FailurePage
	for round := 1; ; round++ {
		rows, err := s.store.Failures(ctx, id.TenantID, f)
		if err != nil {
			return FailurePage{}, err
		}
		hidden, err := s.hidden(ctx, id, rows)
		if err != nil {
			return FailurePage{}, err
		}
		for _, r := range rows {
			if r.TenderID != nil && hidden[*r.TenderID] {
				continue
			}
			if len(page.Items) == want {
				last := page.Items[want-1]
				page.Next = &lifecycle.Cursor{At: last.CreatedAt, ID: last.ID}
				return page, nil
			}
			page.Items = append(page.Items, r)
		}
		if len(rows) < f.Limit {
			return page, nil
		}
		last := rows[len(rows)-1]
		f.After = &lifecycle.Cursor{At: last.CreatedAt, ID: last.ID}
		if round == maxVisibleRounds {
			page.Next = f.After
			return page, nil
		}
	}
}

func (s *Failures) Get(ctx context.Context, id identity.Identity, failureID uuid.UUID) (FailureDetail, error) {
	f, err := s.visible(ctx, id, failureID)
	if err != nil {
		return FailureDetail{}, err
	}
	d := FailureDetail{Failure: f}
	if f.Protected == nil {
		return d, nil
	}
	plain, err := s.crypto.Decrypt(ctx, id.TenantID, []port.Protected{{Table: failureTable, RowID: f.ID, Ciphertext: *f.Protected}})
	if err != nil {
		return FailureDetail{}, err
	}
	msg := string(plain[0])
	d.PeerMessage = &msg
	return d, nil
}

func (s *Failures) Replay(ctx context.Context, id identity.Identity, key *write.Key, failureID uuid.UUID, note *string) (FailureDetail, bool, error) {
	return s.resolve(ctx, id, key, failureID, note, lifecycle.ResolutionReplayed)
}

func (s *Failures) Dismiss(ctx context.Context, id identity.Identity, key *write.Key, failureID uuid.UUID, note *string) (FailureDetail, bool, error) {
	return s.resolve(ctx, id, key, failureID, note, lifecycle.ResolutionDismissed)
}

func (s *Failures) resolve(ctx context.Context, id identity.Identity, key *write.Key, failureID uuid.UUID, note *string,
	resolution string,
) (FailureDetail, bool, error) {
	visible, err := s.visible(ctx, id, failureID)
	if err != nil {
		return FailureDetail{}, false, err
	}
	if resolution == lifecycle.ResolutionReplayed {
		if err := s.replayDecisionStep(ctx, visible); err != nil {
			return FailureDetail{}, false, err
		}
	}
	entryID := s.newID()
	var fields map[string]string
	if note != nil {
		fields = map[string]string{"note": *note}
	}
	text, err := write.EntryText(ctx, s.crypto, id, entryID, fields)
	if err != nil {
		return FailureDetail{}, false, err
	}
	_, replayed, err := s.writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		f, err := s.lockFailure(ctx, id.TenantID, failureID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if f.ResolvedAt != nil {
			return idempotency.Result{}, errcode.New(errcode.TerminalFailureResolved, "")
		}
		if resolution == lifecycle.ResolutionReplayed {
			if err := s.replay(ctx, f); err != nil {
				return idempotency.Result{}, err
			}
		}
		if _, err := s.store.ResolveFailure(ctx, id.TenantID, f.ID, id.UserID, resolution); err != nil {
			return idempotency.Result{}, err
		}
		chain := id.TenantID
		if f.TenderID != nil {
			chain = *f.TenderID
		}
		facts := map[string]any{"failure_id": f.ID, "operation": f.Operation, "subject_id": f.SubjectID, "resolution": resolution}
		if text != nil {
			facts["text_sha256"] = text.SHA256
		}
		_, err = s.evidence.Append(ctx, evidence.Draft{
			ID: entryID, TenantID: id.TenantID, ChainKey: chain, OccurredAt: s.now(), EntryType: lifecycle.EntryFailureResolve,
			Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: facts, TraceID: id.RequestID, Text: text,
		})
		if err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 200, Type: resultFailure, ID: f.ID}, nil
	})
	if err != nil {
		return FailureDetail{}, false, err
	}
	d, err := s.Get(ctx, id, failureID)
	return d, replayed, err
}

// lockFailure locks the failure's Tender, then the failure (§10.2 rules 1 and 2).
func (s *Failures) lockFailure(ctx context.Context, tenantID, failureID uuid.UUID) (lifecycle.Failure, error) {
	f, err := s.store.Failure(ctx, tenantID, failureID)
	if err == nil && f.TenderID != nil {
		err = lockTender(ctx, s.access.store, tenantID, *f.TenderID)
	}
	if err == nil {
		f, err = s.store.LockFailure(ctx, tenantID, failureID)
	}
	if errors.Is(err, lifecycle.ErrNotFound) {
		return f, errcode.New(errcode.TerminalFailureNotFound, "")
	}
	return f, err
}

func (s *Failures) WithDecisionSteps(r portlc.DecisionStepReplay) *Failures {
	s.steps = r
	return s
}

// replayDecisionStep runs the attempt of §7.4.9 step 10 before the replay's transaction. A record already resolved
// is left to the transaction, which refuses it.
func (s *Failures) replayDecisionStep(ctx context.Context, f lifecycle.Failure) error {
	if f.Operation != lifecycle.OpDecisionStep || f.SubjectID == nil || f.ResolvedAt != nil || s.steps == nil {
		return nil
	}
	return s.steps.ReplayStep(ctx, f.TenantID, *f.SubjectID)
}

// WithReplay sets the replay of the operation a module owns.
func (s *Failures) WithReplay(operation string, r portlc.OperationReplay) *Failures {
	if s.replays == nil {
		s.replays = map[string]portlc.OperationReplay{}
	}
	s.replays[operation] = r
	return s
}

func (s *Failures) WithExtractions(x portlc.ExtractionTrigger) *Failures {
	s.extraction = x
	return s
}

// replay re-arms the Stage call of a Stage operation, asks for a new extraction, or calls the replay of the module
// that owns the operation (§7.1.30 step 4, §7.2.18 step 14). An operation with none answers REPLAY_NOT_SUPPORTED.
func (s *Failures) replay(ctx context.Context, f lifecycle.Failure) error {
	if r, ok := s.replays[f.Operation]; ok && f.SubjectID != nil {
		return r.Replay(ctx, f.TenantID, *f.SubjectID)
	}
	switch {
	case f.Operation == lifecycle.OpKTIExtraction && f.TenderID != nil && s.extraction != nil:
		return s.extraction.Ask(ctx, f.TenantID, *f.TenderID)
	case f.Operation == lifecycle.OpDecisionStep && s.steps != nil:
		return nil
	case !lifecycle.StageOperation(f.Operation) || f.SubjectID == nil:
		return errcode.New(errcode.ReplayNotSupported, "")
	}
	return s.store.RearmStageCall(ctx, f.TenantID, *f.SubjectID)
}

func (s *Failures) visible(ctx context.Context, id identity.Identity, failureID uuid.UUID) (lifecycle.Failure, error) {
	if err := s.access.RequireTenderAdmin(id); err != nil {
		return lifecycle.Failure{}, err
	}
	f, err := s.store.Failure(ctx, id.TenantID, failureID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return f, errcode.New(errcode.TerminalFailureNotFound, "")
	}
	if err != nil {
		return f, err
	}
	hidden, err := s.hidden(ctx, id, []lifecycle.Failure{f})
	if err != nil {
		return f, err
	}
	if f.TenderID != nil && hidden[*f.TenderID] {
		return lifecycle.Failure{}, errcode.New(errcode.TerminalFailureNotFound, "")
	}
	return f, nil
}

// hidden is the set of restricted Tenders among the rows on which the caller
// holds no grant at view level.
func (s *Failures) hidden(ctx context.Context, id identity.Identity, rows []lifecycle.Failure) (map[uuid.UUID]bool, error) {
	seen := map[uuid.UUID]bool{}
	var ids []uuid.UUID
	for _, r := range rows {
		if r.TenderID != nil && !seen[*r.TenderID] {
			seen[*r.TenderID] = true
			ids = append(ids, *r.TenderID)
		}
	}
	restricted, err := s.store.RestrictedTenders(ctx, id.TenantID, ids)
	if err != nil || len(restricted) == 0 {
		return nil, err
	}
	visible, err := s.access.VisibleRestricted(ctx, id, restricted)
	if err != nil {
		return nil, err
	}
	out := map[uuid.UUID]bool{}
	for _, t := range restricted {
		if !visible[t] {
			out[t] = true
		}
	}
	return out, nil
}
