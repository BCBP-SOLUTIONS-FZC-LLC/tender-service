package commercial

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var _ portcomm.SecurityDeadlineStore = (*Store)(nil)

func keyset(after *portcomm.SecurityRef) (tenant, id *uuid.UUID) {
	if after == nil {
		return nil, nil
	}
	return &after.TenantID, &after.SecurityID
}

func (s *Store) ClaimWarnings(ctx context.Context, since, until time.Time, after *portcomm.SecurityRef, limit int) ([]portcomm.SecurityWarning, error) {
	tenant, id := keyset(after)
	var rows []sqlcgen.ClaimSecurityWarningsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimSecurityWarnings(ctx, sqlcgen.ClaimSecurityWarningsParams{
			Since: since, Until: until, AfterTenant: pg.UUID(tenant), AfterID: pg.UUID(id), Batch: int32(limit), //nolint:gosec // configured bound
		})
		return e
	})
	out := make([]portcomm.SecurityWarning, len(rows))
	for i, r := range rows {
		out[i] = portcomm.SecurityWarning{SecurityRef: portcomm.SecurityRef{TenantID: r.TenantID, SecurityID: r.SecurityID}, WarnDays: int(r.OffsetDays)}
	}
	return out, err
}

func (s *Store) ClaimCoverageGaps(ctx context.Context, after *portcomm.SecurityRef, limit int) ([]portcomm.SecurityRef, error) {
	tenant, id := keyset(after)
	var rows []sqlcgen.ClaimSecurityCoverageGapsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimSecurityCoverageGaps(ctx, sqlcgen.ClaimSecurityCoverageGapsParams{
			AfterTenant: pg.UUID(tenant), AfterID: pg.UUID(id), Batch: int32(limit), //nolint:gosec // configured bound
		})
		return e
	})
	out := make([]portcomm.SecurityRef, len(rows))
	for i, r := range rows {
		out[i] = portcomm.SecurityRef{TenantID: r.TenantID, SecurityID: r.SecurityID}
	}
	return out, err
}

func (s *Store) ClaimExpiries(ctx context.Context, limit int, lease time.Duration) ([]portcomm.SecurityRef, error) {
	var rows []sqlcgen.ClaimSecurityExpiriesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimSecurityExpiries(ctx, sqlcgen.ClaimSecurityExpiriesParams{
			Batch: int32(limit), LeaseSeconds: int32(lease.Seconds()), //nolint:gosec // configured bounds
		})
		return e
	})
	out := make([]portcomm.SecurityRef, len(rows))
	for i, r := range rows {
		out[i] = portcomm.SecurityRef{TenantID: r.TenantID, SecurityID: r.SecurityID}
	}
	return out, err
}

func (s *Store) Expire(ctx context.Context, tenantID, id uuid.UUID, today string) (bool, error) {
	day, err := pg.Date(&today)
	if err != nil {
		return false, err
	}
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.ExpireSecurity(ctx, sqlcgen.ExpireSecurityParams{TenantID: tenantID, ID: id, Today: day})
		return e
	})
	if errors.Is(err, commercial.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}
