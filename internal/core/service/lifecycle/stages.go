package lifecycle

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const resultStage = "stage"

type StagePage struct {
	Items []lifecycle.Stage
	Next  *lifecycle.Cursor
}

func (s *Tenders) Stages(ctx context.Context, id identity.Identity, tenderID uuid.UUID, liveOnly bool,
	after *lifecycle.Cursor, limit int,
) (StagePage, error) {
	if _, err := s.load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return StagePage{}, err
	}
	rows, err := s.store.Stages(ctx, id.TenantID, tenderID, liveOnly, after, limit+1)
	if err != nil {
		return StagePage{}, err
	}
	page := StagePage{Items: rows}
	if len(rows) > limit {
		page.Items = rows[:limit]
		last := page.Items[limit-1]
		page.Next = &lifecycle.Cursor{At: last.CreatedAt, ID: last.ID}
	}
	return page, nil
}

func (s *Tenders) Stage(ctx context.Context, id identity.Identity, tenderID, stageID uuid.UUID) (lifecycle.Stage, error) {
	if _, err := s.load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return lifecycle.Stage{}, err
	}
	return s.readStage(ctx, id.TenantID, tenderID, stageID)
}

// CancelStage cancels a Stage assigned in error (§7.1.23 steps 2 to 6). The
// Stage retry job then cancels the instance.
func (s *Tenders) CancelStage(ctx context.Context, id identity.Identity, key *write.Key, tenderID, stageID uuid.UUID,
	reason string,
) (lifecycle.Stage, bool, error) {
	if err := s.access.RequireTenderAdmin(id); err != nil {
		return lifecycle.Stage{}, false, err
	}
	if _, err := s.load(ctx, id, tenderID, access.LevelEdit, true); err != nil {
		return lifecycle.Stage{}, false, err
	}
	entryID := s.newID()
	text, err := write.EntryText(ctx, s.crypto, id, entryID, map[string]string{"reason": reason})
	if err != nil {
		return lifecycle.Stage{}, false, err
	}
	_, replayed, err := s.writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		st, err := s.lockForCancel(ctx, id.TenantID, tenderID, stageID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := s.store.MoveStage(ctx, id.TenantID, st.ID, st.State, lifecycle.StageCancelled); err != nil {
			return idempotency.Result{}, err
		}
		if s.stages != nil {
			err := s.stages.Ended(ctx, portauth.StageEnd{
				TenantID: id.TenantID, TenderID: tenderID, StageID: st.ID, Cause: lifecycle.CauseStageCancelled,
				Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, TraceID: id.RequestID,
			})
			if err != nil {
				return idempotency.Result{}, err
			}
		}
		_, err = s.evidence.Append(ctx, evidence.Draft{
			ID: entryID, TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: s.now(), EntryType: lifecycle.EntryStageCancelled,
			Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, TraceID: id.RequestID, Text: text,
			Payload: map[string]any{
				"stage_id": st.ID, "tender_id": tenderID, "stage_type": st.Type, "from_state": st.State,
				"cause": lifecycle.CauseStageCancelled, "text_sha256": text.SHA256,
			},
		})
		if err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 200, Type: resultStage, ID: st.ID}, nil
	})
	if err != nil {
		return lifecycle.Stage{}, false, err
	}
	st, err := s.readStage(ctx, id.TenantID, tenderID, stageID)
	return st, replayed, err
}

func (s *Tenders) lockForCancel(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (lifecycle.Stage, error) {
	t, err := s.lock(ctx, tenantID, tenderID)
	if err != nil {
		return lifecycle.Stage{}, err
	}
	switch {
	case t.State == lifecycle.StateOnHold:
		return lifecycle.Stage{}, errcode.New(errcode.TenderOnHold, "")
	case t.State.Closed():
		return lifecycle.Stage{}, errcode.New(errcode.TenderClosed, "")
	}
	st, err := s.store.LockStage(ctx, tenantID, tenderID, stageID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return st, errcode.New(errcode.StageNotFound, "")
	}
	if err != nil {
		return st, err
	}
	if st.EndedAt != nil {
		return st, errcode.New(errcode.StageEnded, "")
	}
	ok, err := s.store.StageMoveAllowed(ctx, st.Type, st.State, lifecycle.StageCancelled)
	if err != nil {
		return st, err
	}
	if !ok {
		return st, errcode.New(errcode.StageCancelNotAllowed, "")
	}
	return st, nil
}

func (s *Tenders) readStage(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (lifecycle.Stage, error) {
	st, err := s.store.Stage(ctx, tenantID, tenderID, stageID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return st, errcode.New(errcode.StageNotFound, "")
	}
	return st, err
}
