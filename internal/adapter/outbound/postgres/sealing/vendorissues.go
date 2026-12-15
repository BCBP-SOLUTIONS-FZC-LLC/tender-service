package sealing

import (
	"context"

	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
)

var _ portproc.VendorIssues = (*Store)(nil)

// VendorIssues reads every issue sent to a Package's vendors from its uncorrected vendor_package records.
func (s *Store) VendorIssues(ctx context.Context, tenantID, packageID uuid.UUID) ([]procurement.Issue, error) {
	var rows []sqlcgen.ListVendorIssuesForPackageRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListVendorIssuesForPackage(ctx, sqlcgen.ListVendorIssuesForPackageParams{TenantID: tenantID, PackageID: pg.UUID(&packageID)})
		return e
	})
	out := make([]procurement.Issue, len(rows))
	for i, r := range rows {
		out[i] = procurement.Issue{SubmissionID: r.ID, SentAt: r.SentAt, Channel: string(r.Channel), AboutDocumentVersionID: pg.FromUUID(r.AboutDocumentVersionID)}
	}
	return out, err
}
