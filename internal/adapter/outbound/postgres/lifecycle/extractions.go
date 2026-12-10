package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var _ portlc.Extractions = (*Store)(nil)

func (s *Store) Request(ctx context.Context, tenantID, tenderID uuid.UUID, window time.Duration) (time.Time, error) {
	var due time.Time
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		due, e = q.RequestKtiExtraction(ctx, sqlcgen.RequestKtiExtractionParams{WindowSeconds: window.Seconds(), TenantID: tenantID, ID: tenderID})
		return e
	})
	return due, err
}

func (s *Store) Claim(ctx context.Context, batch int, lease time.Duration) ([]portlc.ExtractionClaim, error) {
	var rows []sqlcgen.ClaimKtiExtractionsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimKtiExtractions(ctx, sqlcgen.ClaimKtiExtractionsParams{
			Batch: int32(batch), LeaseSeconds: int32(lease.Seconds()), //nolint:gosec // small configured values
		})
		return e
	})
	out := make([]portlc.ExtractionClaim, len(rows))
	for i, r := range rows {
		out[i] = portlc.ExtractionClaim{TenantID: r.TenantID, TenderID: r.TenderID, DueAt: r.ClaimedDueAt, ClaimedAt: r.ClaimedAt}
	}
	return out, err
}

func (s *Store) Called(ctx context.Context, tenantID, tenderID uuid.UUID, claimedAt time.Time, source *uuid.UUID, window time.Duration) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.RecordKtiExtractionCall(ctx, sqlcgen.RecordKtiExtractionCallParams{
			SourceVersionID: pg.UUID(source), ClaimedAt: claimedAt, WindowSeconds: window.Seconds(), TenantID: tenantID, ID: tenderID,
		})
	})
}

func (s *Store) Failed(ctx context.Context, tenantID, tenderID uuid.UUID, base, cap time.Duration) (int, error) {
	var n int32
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.FailKtiExtraction(ctx, sqlcgen.FailKtiExtractionParams{
			CapSeconds: cap.Seconds(), BaseSeconds: base.Seconds(), TenantID: tenantID, ID: tenderID,
		})
		return e
	})
	return int(n), err
}

func (s *Store) Clear(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.ClearKtiExtraction(ctx, sqlcgen.ClearKtiExtractionParams{TenantID: tenantID, ID: tenderID})
	})
}

func (s *Store) Due(ctx context.Context, tenantID, tenderID uuid.UUID) (*time.Time, error) {
	var due pgtype.Timestamptz
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		due, e = q.GetKtiExtractionDue(ctx, sqlcgen.GetKtiExtractionDueParams{TenantID: tenantID, ID: tenderID})
		return e
	})
	return pg.FromTimestamp(due), err
}

func (s *Store) Unanswered(ctx context.Context, batch int, age time.Duration) ([]portlc.ExtractionClaim, error) {
	var rows []sqlcgen.ClaimUnansweredExtractionsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimUnansweredExtractions(ctx, sqlcgen.ClaimUnansweredExtractionsParams{
			Batch: int32(batch), AgeSeconds: int32(age.Seconds()), //nolint:gosec // small configured values
		})
		return e
	})
	out := make([]portlc.ExtractionClaim, len(rows))
	for i, r := range rows {
		out[i] = portlc.ExtractionClaim{TenantID: r.TenantID, TenderID: r.TenderID, ClaimedAt: r.CalledAt}
	}
	return out, err
}
