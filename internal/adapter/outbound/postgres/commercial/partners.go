package commercial

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var _ portcomm.PartnerStore = (*Store)(nil)

func (s *Store) Protected(ctx context.Context, tenantID, tenderID uuid.UUID) (*string, error) {
	var sealed pgtype.Text
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		sealed, e = q.GetTenderPartners(ctx, sqlcgen.GetTenderPartnersParams{TenantID: tenantID, ID: tenderID})
		return e
	})
	return pg.FromText(sealed), err
}

func (s *Store) Replace(ctx context.Context, tenantID, tenderID uuid.UUID, prev *string, next string) error {
	var rows int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ReplaceTenderPartners(ctx, sqlcgen.ReplaceTenderPartnersParams{
			Next: pgtype.Text{String: next, Valid: true}, TenantID: tenantID, ID: tenderID, Prev: pg.Text(prev),
		})
		return e
	})
	if err == nil && rows == 0 {
		return commercial.ErrNotFound
	}
	return err
}

func (s *Store) Unknown(ctx context.Context, tenantID, tenderID uuid.UUID, deliverables, sections []uuid.UUID) (badDeliverables, badSections []uuid.UUID, err error) {
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		if len(deliverables) > 0 {
			badDeliverables, e = q.ListUnknownDeliverables(ctx, sqlcgen.ListUnknownDeliverablesParams{Ids: pg.UUIDs(deliverables), TenantID: tenantID, TenderID: tenderID})
			if e != nil {
				return e
			}
		}
		if len(sections) > 0 {
			badSections, e = q.ListUnknownSections(ctx, sqlcgen.ListUnknownSectionsParams{Ids: pg.UUIDs(sections), TenantID: tenantID, TenderID: tenderID})
		}
		return e
	})
	return badDeliverables, badSections, err
}
