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

func (s *Store) ClaimRestoreTenants(ctx context.Context, since time.Time, after *uuid.UUID, limit int) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ids, e = q.ClaimRestoreTenants(ctx, sqlcgen.ClaimRestoreTenantsParams{Since: since, AfterTenant: pg.UUID(after), Batch: int32(limit)}) //nolint:gosec // a configured batch size
		return e
	})
	return ids, err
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
