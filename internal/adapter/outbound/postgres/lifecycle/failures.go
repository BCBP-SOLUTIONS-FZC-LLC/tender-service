package lifecycle

import (
	"context"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

func (s *Store) Failures(ctx context.Context, tenantID uuid.UUID, f lifecycle.FailureFilter) ([]lifecycle.Failure, error) {
	p := sqlcgen.ListTerminalFailuresParams{
		TenantID: tenantID, IncludeResolved: f.IncludeResolved, TenderID: pg.UUID(f.TenderID), Operation: pg.Text(f.Operation),
		PageLimit: int32(f.Limit), //nolint:gosec // bounded by the route
	}
	if f.After != nil {
		p.AfterCreatedAt = pg.Timestamp(&f.After.At)
		p.AfterID = pg.UUID(&f.After.ID)
	}
	var rows []sqlcgen.ListTerminalFailuresRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListTerminalFailures(ctx, p)
		return e
	})
	out := make([]lifecycle.Failure, len(rows))
	for i, r := range rows {
		out[i] = failure(sqlcgen.TerminalFailure{
			ID: r.ID, TenantID: tenantID, TenderID: r.TenderID, Operation: r.Operation, SubjectID: r.SubjectID,
			Attempts: r.Attempts, ErrorCode: r.ErrorCode, LastAttemptAt: r.LastAttemptAt, ResolvedAt: r.ResolvedAt,
			Resolution: r.Resolution, ResolvedBySubjectID: r.ResolvedBySubjectID, CreatedAt: r.CreatedAt, RecordVersion: r.RecordVersion,
		})
	}
	return out, err
}

func (s *Store) Failure(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Failure, error) {
	var row sqlcgen.TerminalFailure
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetTerminalFailure(ctx, sqlcgen.GetTerminalFailureParams{TenantID: tenantID, ID: id})
		return e
	})
	return failureOrNotFound(row, err)
}

func (s *Store) LockFailure(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Failure, error) {
	var row sqlcgen.TerminalFailure
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetTerminalFailureForUpdate(ctx, sqlcgen.GetTerminalFailureForUpdateParams{TenantID: tenantID, ID: id})
		return e
	})
	return failureOrNotFound(row, err)
}

func (s *Store) ResolveFailure(ctx context.Context, tenantID, id, by uuid.UUID, resolution string) (lifecycle.Failure, error) {
	var row sqlcgen.TerminalFailure
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.ResolveTerminalFailure(ctx, sqlcgen.ResolveTerminalFailureParams{
			Resolution: sqlcgen.FailureResolution(resolution), SubjectID: by, TenantID: tenantID, ID: id,
		})
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return lifecycle.Failure{}, lifecycle.ErrStateChanged
	}
	return failureOrNotFound(row, err)
}

func (s *Store) PostponeFailure(ctx context.Context, tenantID, id uuid.UUID, by time.Duration) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.PostponeTerminalFailure(ctx, sqlcgen.PostponeTerminalFailureParams{
			Seconds: int32(by / time.Second), TenantID: tenantID, ID: id, //nolint:gosec // a wait of hours
		})
	})
}

func (s *Store) RestrictedTenders(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var out []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		out, e = q.ListRestrictedTenderIds(ctx, sqlcgen.ListRestrictedTenderIdsParams{TenantID: tenantID, Ids: pg.UUIDs(ids)})
		return e
	})
	return out, err
}

func (s *Store) RearmStageCall(ctx context.Context, tenantID, stageID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.RearmEngineCall(ctx, sqlcgen.RearmEngineCallParams{TenantID: tenantID, ID: stageID})
	})
}

func failureOrNotFound(r sqlcgen.TerminalFailure, err error) (lifecycle.Failure, error) {
	if errors.Is(err, pgcommon.ErrNoRows) {
		return lifecycle.Failure{}, lifecycle.ErrNotFound
	}
	if err != nil {
		return lifecycle.Failure{}, err
	}
	return failure(r), nil
}

func (s *Store) OpenFailureStats(ctx context.Context) ([]portlc.FailureStat, error) {
	var rows []sqlcgen.OpenFailureStatsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.OpenFailureStats(ctx)
		return e
	})
	out := make([]portlc.FailureStat, len(rows))
	for i, r := range rows {
		out[i] = portlc.FailureStat{Operation: r.Operation, Open: int(r.OpenCount), OldestAge: time.Duration(r.OldestAgeSeconds * float64(time.Second))}
	}
	return out, err
}

func failure(r sqlcgen.TerminalFailure) lifecycle.Failure {
	f := lifecycle.Failure{
		ID: r.ID, TenantID: r.TenantID, TenderID: pg.FromUUID(r.TenderID), Operation: r.Operation, SubjectID: pg.FromUUID(r.SubjectID),
		Inputs: r.Inputs, Attempts: int(r.Attempts), ErrorCode: r.ErrorCode, Protected: pg.FromText(r.Protected),
		LastAttemptAt: r.LastAttemptAt, ResolvedAt: pg.FromTimestamp(r.ResolvedAt),
		ResolvedBySubjectID: pg.FromUUID(r.ResolvedBySubjectID), CreatedAt: r.CreatedAt, RecordVersion: r.RecordVersion,
	}
	if r.Resolution.Valid {
		v := string(r.Resolution.FailureResolution)
		f.Resolution = &v
	}
	return f
}
