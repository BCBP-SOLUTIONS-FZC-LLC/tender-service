package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portlc.RestoreStore = (*Store)(nil)

func (s *Store) ClaimRestoreTenants(ctx context.Context, after *uuid.UUID, limit int) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ids, e = q.ClaimRestoreTenants(ctx, sqlcgen.ClaimRestoreTenantsParams{AfterTenant: pg.UUID(after), Batch: int32(limit)}) //nolint:gosec // a configured batch size
		return e
	})
	return ids, err
}

func (s *Store) StagesAmong(ctx context.Context, tenantID uuid.UUID, stageIDs []uuid.UUID) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var e error
		ids, e = q.StagesAmong(ctx, sqlcgen.StagesAmongParams{TenantID: tenantID, StageIds: pg.UUIDs(stageIDs)})
		return e
	})
	return ids, err
}

func (s *Store) OpenDeliverablesOfStages(ctx context.Context, tenantID uuid.UUID, stageIDs []uuid.UUID) ([]portlc.DeliverableStep, error) {
	var rows []sqlcgen.OpenDeliverablesOfStagesRow
	err := s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.OpenDeliverablesOfStages(ctx, sqlcgen.OpenDeliverablesOfStagesParams{TenantID: tenantID, StageIds: pg.UUIDs(stageIDs)})
		return e
	})
	out := make([]portlc.DeliverableStep, 0, len(rows))
	for _, r := range rows {
		out = append(out, portlc.DeliverableStep{
			DeliverableID: r.DeliverableID, StageID: r.StageID, State: r.State,
			Prepare: pg.FromText(r.PrepareNodeKey), Review: pg.FromText(r.ReviewNodeKey), Approve: pg.FromText(r.ApproveNodeKey),
		})
	}
	return out, err
}

func (s *Store) LiveInstances(ctx context.Context, tenantID uuid.UUID) ([]portlc.LiveInstance, error) {
	var rows []sqlcgen.LiveInstancesOfTenantRow
	err := s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.LiveInstancesOfTenant(ctx, tenantID)
		return e
	})
	out := make([]portlc.LiveInstance, 0, len(rows))
	for _, r := range rows {
		out = append(out, portlc.LiveInstance{StageID: r.StageID, InstanceID: r.InstanceID})
	}
	return out, err
}

func (s *Store) RestoreAppliedRecorded(ctx context.Context, tenantID uuid.UUID, restorePoint string) (bool, error) {
	var recorded bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		recorded, e = q.RestoreAppliedRecorded(ctx, sqlcgen.RestoreAppliedRecordedParams{TenantID: tenantID, RestorePoint: restorePoint})
		return e
	})
	return recorded, err
}

func (s *Store) SupersededAnchors(ctx context.Context, tenantID uuid.UUID, since time.Time) ([]string, error) {
	var refs []string
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		refs, e = q.SupersededAnchorRefs(ctx, sqlcgen.SupersededAnchorRefsParams{TenantID: tenantID, Since: since})
		return e
	})
	return refs, err
}

func (s *Store) RequestCopyResync(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.RequestCopyResyncAfterRestore(ctx, tenantID)
		return e
	})
	return n > 0, err
}
