package procurement

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
)

var _ portproc.WorkListStore = (*Store)(nil)

func (s *Store) ProposedIssues(ctx context.Context, tenantID uuid.UUID, tenderID *uuid.UUID, roles []string, after *procurement.Cursor, limit int,
) ([]procurement.WorkItem, error) {
	p := sqlcgen.ListProposedVendorIssuesForTenantParams{
		TenantID: tenantID, TenderID: pg.UUID(tenderID), AddendumRoles: roles, PageSize: int32(limit), //nolint:gosec // limit is at most 51
	}
	if after != nil {
		p.CursorReceivedAt = pgtype.Timestamptz{Time: after.At, Valid: true}
		p.CursorDocumentID = pgtype.UUID{Bytes: after.DocumentID, Valid: true}
		p.CursorPackageID = pgtype.UUID{Bytes: after.PackageID, Valid: true}
	}
	var rows []sqlcgen.ListProposedVendorIssuesForTenantRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListProposedVendorIssuesForTenant(ctx, p)
		return e
	})
	out := make([]procurement.WorkItem, len(rows))
	for i, r := range rows {
		out[i] = procurement.WorkItem{
			Kind: procurement.KindProposedIssue, TenderID: uuid.UUID(r.TenderID.Bytes), TenderTitle: r.TenderTitle, Restricted: r.TenderRestricted,
			PackageID: r.PackageID, PackageName: r.PackageName, Round: int(r.Round), OfferDueAt: pg.FromTimestamp(r.OfferDueAt),
			DocumentVersionID: r.DocumentVersionID, DocumentName: r.DocumentName.String, ReceivedAt: r.ReceivedAt,
			PackageState: procurement.PackageState(r.PackageState),
		}
	}
	return out, err
}

func (s *Store) ClosingPackages(ctx context.Context, tenantID uuid.UUID, horizon time.Time, after *procurement.Cursor, limit int,
) ([]procurement.WorkItem, error) {
	p := sqlcgen.ListProcurementClosingPackagesParams{TenantID: tenantID, Horizon: horizon, PageSize: int32(limit)} //nolint:gosec // limit is at most 51
	if after != nil {
		p.CursorDueAt = pgtype.Timestamptz{Time: after.At, Valid: true}
		p.CursorID = pgtype.UUID{Bytes: after.PackageID, Valid: true}
	}
	var rows []sqlcgen.ListProcurementClosingPackagesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListProcurementClosingPackages(ctx, p)
		return e
	})
	out := make([]procurement.WorkItem, len(rows))
	for i, r := range rows {
		out[i] = procurement.WorkItem{
			Kind: procurement.KindClosingPackage, TenderID: r.TenderID, TenderTitle: r.TenderTitle, Restricted: r.TenderRestricted,
			PackageID: r.PackageID, PackageName: r.PackageName, Round: int(r.Round), OfferDueAt: pg.FromTimestamp(r.OfferDueAt),
			PackageState: procurement.PackageIssued, Outstanding: int(r.OutstandingCount),
		}
	}
	return out, err
}
