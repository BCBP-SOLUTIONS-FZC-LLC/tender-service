package lifecycle

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

func (s *Store) Stages(ctx context.Context, tenantID, tenderID uuid.UUID, liveOnly bool, after *lifecycle.Cursor, limit int) ([]lifecycle.Stage, error) {
	p := sqlcgen.ListStagesForTenderParams{TenantID: tenantID, TenderID: tenderID, PageLimit: int32(limit)} //nolint:gosec // bounded by the route
	if liveOnly {
		p.LiveOnly.Bool, p.LiveOnly.Valid = true, true
	}
	if after != nil {
		p.AfterCreatedAt = pg.Timestamp(&after.At)
		p.AfterID = pg.UUID(&after.ID)
	}
	var rows []sqlcgen.Stage
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListStagesForTender(ctx, p)
		return e
	})
	out := make([]lifecycle.Stage, len(rows))
	for i, r := range rows {
		out[i] = stage(r)
	}
	return out, err
}

func (s *Store) Stage(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (lifecycle.Stage, error) {
	var row sqlcgen.Stage
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetStage(ctx, sqlcgen.GetStageParams{TenantID: tenantID, TenderID: tenderID, ID: stageID})
		return e
	})
	return stageOrNotFound(row, err)
}

func (s *Store) LockStage(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (lifecycle.Stage, error) {
	var row sqlcgen.Stage
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetStageForUpdate(ctx, sqlcgen.GetStageForUpdateParams{TenantID: tenantID, ID: stageID})
		return e
	})
	if err == nil && row.TenderID != tenderID {
		return lifecycle.Stage{}, lifecycle.ErrNotFound
	}
	return stageOrNotFound(row, err)
}

func (s *Store) StageMoveAllowed(ctx context.Context, stageType, from, to string) (bool, error) {
	var ok bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ok, e = q.StageMoveAllowed(ctx, sqlcgen.StageMoveAllowedParams{StageType: stageType, FromState: from, ToState: to})
		return e
	})
	return ok, err
}

func (s *Store) InsertStage(ctx context.Context, n lifecycle.NewStage) (lifecycle.Stage, error) {
	overrides := n.AssigneeOverrides
	if len(overrides) == 0 {
		overrides = []byte("{}")
	}
	var row sqlcgen.Stage
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertStage(ctx, sqlcgen.InsertStageParams{
			ID: n.ID, TenantID: n.TenantID, TenderID: n.TenderID, PackageID: pg.UUID(n.PackageID),
			StageType: sqlcgen.StageType(n.Type), WorkflowID: n.WorkflowID, WorkflowVersionID: n.WorkflowVersionID,
			AssigneeOverrides: overrides, StartedBySubjectID: n.StartedBy,
			StartedByService: n.StartedByService,
		})
		return e
	})
	return stageOrNotFound(row, err)
}

func (s *Store) LiveStageLevelRows(ctx context.Context, tenantID, tenderID uuid.UUID, stageType string) (int, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.CountLiveStageLevelRows(ctx, sqlcgen.CountLiveStageLevelRowsParams{
			TenantID: tenantID, TenderID: tenderID, StageType: sqlcgen.StageType(stageType),
		})
		return e
	})
	return int(n), err
}

func (s *Store) StartRefusal(ctx context.Context, tenantID, stageID uuid.UUID) (portlc.StartRefusal, error) {
	var row sqlcgen.GetStartRefusalRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetStartRefusal(ctx, sqlcgen.GetStartRefusalParams{TenantID: tenantID, StageID: pg.UUID(&stageID)})
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return portlc.StartRefusal{}, nil
	}
	if err != nil {
		return portlc.StartRefusal{}, err
	}
	out := portlc.StartRefusal{Code: row.ErrorCode}
	if err := json.Unmarshal(row.NodeKeys, &out.NodeKeys); err != nil {
		return portlc.StartRefusal{}, err
	}
	return out, nil
}

func stageOrNotFound(r sqlcgen.Stage, err error) (lifecycle.Stage, error) {
	if errors.Is(err, pgcommon.ErrNoRows) {
		return lifecycle.Stage{}, lifecycle.ErrNotFound
	}
	if err != nil {
		return lifecycle.Stage{}, err
	}
	return stage(r), nil
}

func stage(r sqlcgen.Stage) lifecycle.Stage {
	s := lifecycle.Stage{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, PackageID: pg.FromUUID(r.PackageID), Type: string(r.StageType),
		State: string(r.State), WorkflowID: r.WorkflowID, WorkflowVersionID: r.WorkflowVersionID,
		InstanceID: pg.FromUUID(r.WorkflowInstanceID), Wanted: lifecycle.Posture(r.EngineWanted),
		EngineEndedAt: pg.FromTimestamp(r.EngineEndedAt), EngineAttempts: int(r.EngineAttempts),
		StartedBySubjectID: r.StartedBySubjectID, StartedAt: pg.FromTimestamp(r.StartedAt), EndedAt: pg.FromTimestamp(r.EndedAt),
		CreatedAt: r.CreatedAt, RecordVersion: r.RecordVersion,
	}
	if r.EngineApplied.Valid {
		p := lifecycle.Posture(r.EngineApplied.EnginePosture)
		s.Applied = &p
	}
	return s
}

func (s *Store) StagesOfInstances(ctx context.Context, tenantID uuid.UUID, instanceIDs []uuid.UUID) (map[uuid.UUID]lifecycle.LiveStage, error) {
	out := map[uuid.UUID]lifecycle.LiveStage{}
	if len(instanceIDs) == 0 {
		return out, nil
	}
	var rows []sqlcgen.ListStagesByInstanceIdsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListStagesByInstanceIds(ctx, sqlcgen.ListStagesByInstanceIdsParams{TenantID: tenantID, InstanceIds: pg.UUIDs(instanceIDs)})
		return e
	})
	for _, r := range rows {
		if inst := pg.FromUUID(r.WorkflowInstanceID); inst != nil {
			out[*inst] = lifecycle.LiveStage{ID: r.ID, TenderID: r.TenderID, Type: string(r.StageType), State: string(r.State)}
		}
	}
	return out, err
}
