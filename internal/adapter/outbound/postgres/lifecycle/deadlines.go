package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portlc.DeadlineStore = (*Store)(nil)

func keyset(after *portlc.TenderKey) (tenant, id *uuid.UUID) {
	if after == nil {
		return nil, nil
	}
	return &after.TenantID, &after.TenderID
}

func (s *Store) ClaimDateWarnings(ctx context.Context, since, until time.Time, after *portlc.TenderKey, limit int) ([]portlc.DateWarning, error) {
	tenant, id := keyset(after)
	var rows []sqlcgen.ClaimDateWarningsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimDateWarnings(ctx, sqlcgen.ClaimDateWarningsParams{
			Since: since, Until: until, AfterTenant: pg.UUID(tenant), AfterID: pg.UUID(id), Batch: int32(limit),
		})
		return e
	})
	out := make([]portlc.DateWarning, 0, len(rows))
	for _, r := range rows {
		out = append(out, portlc.DateWarning{
			TenderKey: portlc.TenderKey{TenantID: r.TenantID, TenderID: r.TenderID},
			Kind:      r.DeadlineKind, DueAt: r.DueAt, WarnDays: int(r.WarnDays),
		})
	}
	return out, err
}

func (s *Store) ClaimLapseCandidates(ctx context.Context, since, until time.Time, period time.Duration, after *portlc.TenderKey, limit int) ([]portlc.TenderKey, error) {
	tenant, id := keyset(after)
	var rows []sqlcgen.ClaimLapseCandidatesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimLapseCandidates(ctx, sqlcgen.ClaimLapseCandidatesParams{
			Since: since, Until: until, PeriodSeconds: period.Seconds(), AfterTenant: pg.UUID(tenant), AfterID: pg.UUID(id), Batch: int32(limit),
		})
		return e
	})
	out := make([]portlc.TenderKey, 0, len(rows))
	for _, r := range rows {
		out = append(out, portlc.TenderKey{TenantID: r.TenantID, TenderID: r.TenderID})
	}
	return out, err
}

func (s *Store) ClaimWonReviews(ctx context.Context, since, until time.Time, after *portlc.TenderKey, limit int) ([]portlc.WonReview, error) {
	tenant, id := keyset(after)
	var rows []sqlcgen.ClaimWonReviewCandidatesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimWonReviewCandidates(ctx, sqlcgen.ClaimWonReviewCandidatesParams{
			Since: since, Until: until, AfterTenant: pg.UUID(tenant), AfterID: pg.UUID(id), Batch: int32(limit),
		})
		return e
	})
	out := make([]portlc.WonReview, 0, len(rows))
	for _, r := range rows {
		out = append(out, portlc.WonReview{
			TenderKey: portlc.TenderKey{TenantID: r.TenantID, TenderID: r.TenderID}, WonSince: r.WonSince, Days: int(r.WonReviewDays),
		})
	}
	return out, err
}

func (s *Store) MarkLapseProposed(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.MarkLapseProposed(ctx, sqlcgen.MarkLapseProposedParams{TenantID: tenantID, ID: tenderID})
	})
}
