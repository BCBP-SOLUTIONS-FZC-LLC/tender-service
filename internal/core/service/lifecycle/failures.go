package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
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
	Next  *lifecycle.StageCursor
}

type FailureDetail struct {
	lifecycle.Failure
	PeerMessage *string
}

// Failures lists, replays and dismisses terminal-failure records (§7.1.30).
type Failures struct {
	access   *Access
	store    portlc.FailureStore
	writes   *write.Runner
	evidence port.EvidenceLog
	crypto   port.Encrypter
	now      func() time.Time
	newID    func() uuid.UUID
}

func NewFailures(a *Access, store portlc.FailureStore, writes *write.Runner, log port.EvidenceLog, crypto port.Encrypter) *Failures {
	return &Failures{access: a, store: store, writes: writes, evidence: log, crypto: crypto, now: time.Now,
		newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

func (s *Failures) List(ctx context.Context, id identity.Identity, f lifecycle.FailureFilter) (FailurePage, error) {
	if err := s.access.RequireTenderAdmin(id); err != nil {
		return FailurePage{}, err
	}
	limit := f.Limit
	f.Limit++
	rows, err := s.store.Failures(ctx, id.TenantID, f)
	if err != nil {
		return FailurePage{}, err
	}
	var page FailurePage
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		page.Next = &lifecycle.StageCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	hidden, err := s.hidden(ctx, id, rows)
	if err != nil {
		return FailurePage{}, err
	}
	for _, r := range rows {
		if r.TenderID == nil || !hidden[*r.TenderID] {
			page.Items = append(page.Items, r)
		}
	}
	return page, nil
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
	if _, err := s.visible(ctx, id, failureID); err != nil {
		return FailureDetail{}, false, err
	}
	entryID := s.newID()
	text, err := s.note(ctx, id, entryID, note)
	if err != nil {
		return FailureDetail{}, false, err
	}
	_, replayed, err := s.writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		f, err := s.store.LockFailure(ctx, id.TenantID, failureID)
		if errors.Is(err, lifecycle.ErrNotFound) {
			return idempotency.Result{}, errcode.New(errcode.TerminalFailureNotFound, "")
		}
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

// replay re-arms the Stage call of a Stage operation (§7.1.30 step 4). The
// operations of modules not built yet answer REPLAY_NOT_SUPPORTED.
func (s *Failures) replay(ctx context.Context, f lifecycle.Failure) error {
	if !lifecycle.StageOperation(f.Operation) || f.SubjectID == nil {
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

func (s *Failures) note(ctx context.Context, id identity.Identity, entryID uuid.UUID, note *string) (*evidence.Text, error) {
	if note == nil {
		return nil, nil
	}
	plain, err := json.Marshal(map[string]string{"note": *note})
	if err != nil {
		return nil, err
	}
	protected, err := s.crypto.Encrypt(ctx, id.TenantID, entryTextTable, entryID, plain)
	if err != nil {
		return nil, err
	}
	return &evidence.Text{AuthorSubjectID: id.UserID, SHA256: evidence.HashText(string(plain)), Protected: protected}, nil
}
