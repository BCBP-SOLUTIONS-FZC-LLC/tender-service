package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

func (s *Store) tq(ctx context.Context, tenantID uuid.UUID, fn func(*sqlcgen.Queries) error) error {
	return s.q(pg.WithTenant(ctx, tenantID), fn)
}

func (s *Store) ClaimEngineCalls(ctx context.Context, batch int, lease time.Duration) ([]portlc.StageRef, error) {
	var rows []sqlcgen.ClaimStageEngineCallsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimStageEngineCalls(ctx, sqlcgen.ClaimStageEngineCallsParams{Batch: int32(batch), LeaseSeconds: int32(lease.Seconds())}) //nolint:gosec // small bounded values
		return e
	})
	if err != nil {
		return nil, fmt.Errorf("claim stage engine calls: %w", err)
	}
	out := make([]portlc.StageRef, len(rows))
	for i, r := range rows {
		out[i] = portlc.StageRef{TenantID: r.TenantID, StageID: r.StageID}
	}
	return out, nil
}

func (s *Store) ClaimTenderEngineCalls(ctx context.Context, tenantID, tenderID uuid.UUID, lease time.Duration) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var e error
		ids, e = q.ClaimTenderEngineCalls(ctx, sqlcgen.ClaimTenderEngineCallsParams{
			LeaseSeconds: int32(lease.Seconds()), TenantID: tenantID, TenderID: tenderID, //nolint:gosec // a small configured lease
		})
		return e
	})
	return ids, err
}

func (s *Store) ClaimStageStart(ctx context.Context, tenantID, stageID uuid.UUID, lease time.Duration) (bool, error) {
	var ids []uuid.UUID
	err := s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var e error
		ids, e = q.ClaimStageStart(ctx, sqlcgen.ClaimStageStartParams{
			LeaseSeconds: int32(lease.Seconds()), TenantID: tenantID, ID: stageID, //nolint:gosec // a small configured lease
		})
		return e
	})
	return len(ids) == 1, err
}

func (s *Store) EngineStage(ctx context.Context, tenantID, stageID uuid.UUID) (lifecycle.EngineStage, error) {
	var row sqlcgen.Stage
	err := s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetStageForEngineCall(ctx, sqlcgen.GetStageForEngineCallParams{TenantID: tenantID, ID: stageID})
		return e
	})
	return engineStage(row, err)
}

// LockEngineStage locks the Tender row, then the Stage (§10.2).
func (s *Store) LockEngineStage(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (lifecycle.EngineStage, error) {
	var row sqlcgen.Stage
	err := s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		if _, e := q.GetTenderForUpdate(ctx, sqlcgen.GetTenderForUpdateParams{TenantID: tenantID, ID: tenderID}); e != nil {
			return e
		}
		var e error
		row, e = q.GetStageForUpdate(ctx, sqlcgen.GetStageForUpdateParams{TenantID: tenantID, ID: stageID})
		return e
	})
	return engineStage(row, err)
}

func (s *Store) RecordStartAccepted(ctx context.Context, tenantID, stageID, instanceID uuid.UUID, baseDateSent *time.Time) error {
	return s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return q.RecordEngineStartAccepted(ctx, sqlcgen.RecordEngineStartAcceptedParams{
			WorkflowInstanceID: pg.UUID(&instanceID), BaseDateSent: pg.Timestamp(baseDateSent), TenantID: tenantID, ID: stageID,
		})
	})
}

func (s *Store) RecordApplied(ctx context.Context, tenantID, stageID uuid.UUID, posture lifecycle.Posture) error {
	return s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return q.RecordEngineApplied(ctx, sqlcgen.RecordEngineAppliedParams{Posture: sqlcgen.EnginePosture(posture), TenantID: tenantID, ID: stageID})
	})
}

func (s *Store) RecordAttemptFailed(ctx context.Context, tenantID, stageID uuid.UUID, next time.Time) (int, error) {
	var n int32
	err := s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.RecordEngineAttemptFailed(ctx, sqlcgen.RecordEngineAttemptFailedParams{NextAttemptAt: next, TenantID: tenantID, ID: stageID})
		return e
	})
	return int(n), err
}

func (s *Store) Park(ctx context.Context, tenantID, stageID uuid.UUID) error {
	return s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return q.ParkEngineCall(ctx, sqlcgen.ParkEngineCallParams{TenantID: tenantID, ID: stageID})
	})
}

func (s *Store) RecordEnded(ctx context.Context, tenantID, stageID uuid.UUID) error {
	err := s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		_, e := q.RecordEngineEnded(ctx, sqlcgen.RecordEngineEndedParams{TenantID: tenantID, ID: stageID})
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return nil
	}
	return err
}

func (s *Store) Rearm(ctx context.Context, tenantID, stageID uuid.UUID, applied lifecycle.Posture) error {
	return s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return q.RearmEngineCall(ctx, sqlcgen.RearmEngineCallParams{
			EngineApplied: sqlcgen.NullEnginePosture{EnginePosture: sqlcgen.EnginePosture(applied), Valid: true}, TenantID: tenantID, ID: stageID,
		})
	})
}

func (s *Store) SetStatus(ctx context.Context, tenantID, stageID uuid.UUID, status string, at time.Time) error {
	return s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return q.SetEngineStatus(ctx, sqlcgen.SetEngineStatusParams{
			EngineStatus: pg.Text(&status), StatusAt: pg.Timestamp(&at), TenantID: tenantID, ID: stageID,
		})
	})
}

func (s *Store) RecordBaseDateApplied(ctx context.Context, tenantID, stageID uuid.UUID, sent time.Time) error {
	return s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return q.RecordEngineBaseDateApplied(ctx, sqlcgen.RecordEngineBaseDateAppliedParams{BaseDateSent: pg.Timestamp(&sent), TenantID: tenantID, ID: stageID})
	})
}

func (s *Store) CancelStage(ctx context.Context, tenantID, stageID uuid.UUID, from string) error {
	return s.MoveStage(pg.WithTenant(ctx, tenantID), tenantID, stageID, from, "cancelled")
}

func (s *Store) InsertTerminalFailure(ctx context.Context, f portlc.TerminalFailure) error {
	inputs, err := json.Marshal(f.Inputs)
	if err != nil {
		return err
	}
	return s.tq(ctx, f.TenantID, func(q *sqlcgen.Queries) error {
		_, e := q.InsertTerminalFailure(ctx, sqlcgen.InsertTerminalFailureParams{
			ID: f.ID, TenantID: f.TenantID, TenderID: pg.UUID(f.TenderID), Operation: f.Operation, SubjectID: pg.UUID(f.SubjectID),
			Inputs: inputs, Attempts: int32(f.Attempts), ErrorCode: f.ErrorCode, LastAttemptAt: f.At, //nolint:gosec // attempts are bounded by 24
		})
		return e
	})
}

func engineStage(r sqlcgen.Stage, err error) (lifecycle.EngineStage, error) {
	if errors.Is(err, pgcommon.ErrNoRows) {
		return lifecycle.EngineStage{}, lifecycle.ErrNotFound
	}
	if err != nil {
		return lifecycle.EngineStage{}, fmt.Errorf("stage: %w", err)
	}
	s := lifecycle.EngineStage{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, Type: string(r.StageType), State: string(r.State), Ended: r.EndedAt.Valid,
		PackageID:         pg.FromUUID(r.PackageID),
		WorkflowVersionID: r.WorkflowVersionID, InstanceID: pg.FromUUID(r.WorkflowInstanceID),
		Wanted: lifecycle.Posture(r.EngineWanted), StartSent: r.EngineStartSentAt.Valid,
		BaseDate: pg.FromTimestamp(r.BaseDate), BaseDateApplied: pg.FromTimestamp(r.BaseDateApplied),
		Attempts: int(r.EngineAttempts), StartedBySubjectID: r.StartedBySubjectID, StartedByService: r.StartedByService, AssigneeOverrides: r.AssigneeOverrides,
	}
	if r.EngineApplied.Valid {
		p := lifecycle.Posture(r.EngineApplied.EnginePosture)
		s.Applied = &p
	}
	return s, nil
}
