package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

func (s *Store) SetKeyDates(ctx context.Context, t lifecycle.Tender) (lifecycle.Tender, error) {
	var row sqlcgen.Tender
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.SetTenderKeyDates(ctx, sqlcgen.SetTenderKeyDatesParams{
			SubmissionDeadline: pg.Timestamp(t.SubmissionDeadline), OfferValidUntil: pg.Timestamp(t.OfferValidUntil),
			ClarificationDeadline: pg.Timestamp(t.ClarificationDeadline), TenantID: t.TenantID, ID: t.ID,
		})
		return e
	})
	return result(row, err, lifecycle.ErrNotFound)
}

func (s *Store) SetLiveStageBaseDates(ctx context.Context, tenantID, tenderID uuid.UUID, base time.Time) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.SetLiveStageBaseDates(ctx, sqlcgen.SetLiveStageBaseDatesParams{BaseDate: pg.Timestamp(&base), TenantID: tenantID, TenderID: tenderID})
	})
}

func (s *Store) SetCollection(ctx context.Context, tenantID, tenderID, collectionID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.SetTenderCollection(ctx, sqlcgen.SetTenderCollectionParams{
			CollectionID: pgtype.UUID{Bytes: collectionID, Valid: true}, TenantID: tenantID, ID: tenderID,
		})
	})
}

func (s *Store) SetUnsetLiveStageBaseDates(ctx context.Context, tenantID, tenderID uuid.UUID, base time.Time) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.SetUnsetLiveStageBaseDates(ctx, sqlcgen.SetUnsetLiveStageBaseDatesParams{
			BaseDate: pg.Timestamp(&base), TenantID: tenantID, TenderID: tenderID,
		})
	})
}

func (s *Store) ExtractionSource(ctx context.Context, tenantID, tenderID uuid.UUID) (*uuid.UUID, error) {
	var id pgtype.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		id, e = q.GetKtiExtractionSource(ctx, sqlcgen.GetKtiExtractionSourceParams{TenantID: tenantID, ID: tenderID})
		return e
	})
	return pg.FromUUID(id), err
}
