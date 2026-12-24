package documents

import (
	"context"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

var _ portdoc.HandoverVersions = (*Store)(nil)

func (s *Store) HandoverVersions(ctx context.Context, tenantID, handoverID uuid.UUID) ([]documents.Version, error) {
	var rows []sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListHandoverVersions(ctx, sqlcgen.ListHandoverVersionsParams{TenantID: tenantID, HandoverID: pg.UUID(&handoverID)})
		return e
	})
	return many(rows), err
}

func (s *Store) CountLinkUploads(ctx context.Context, tenantID, handoverID uuid.UUID) (int, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.CountLinkUploads(ctx, sqlcgen.CountLinkUploadsParams{TenantID: tenantID, HandoverID: pg.UUID(&handoverID)})
		return e
	})
	return int(n), err
}

func (s *Store) FileVersion(ctx context.Context, tenantID, versionID, tenderID uuid.UUID) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.FileHandoverVersion(ctx, sqlcgen.FileHandoverVersionParams{TenderID: pg.UUID(&tenderID), TenantID: tenantID, ID: versionID})
		return e
	})
	if pgcommon.IsUniqueViolation(err) && pgcommon.ConstraintName(err) == liveOriginalIndex {
		return documents.Version{}, documents.ErrOriginalExists
	}
	return one(row, err)
}

func (s *Store) SoftDeleteHandover(ctx context.Context, tenantID, handoverID uuid.UUID, reason string, purgeDueAt time.Time) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ids, e = q.SoftDeleteHandoverVersions(ctx, sqlcgen.SoftDeleteHandoverVersionsParams{
			Reason:     sqlcgen.NullDocumentDeletedReason{DocumentDeletedReason: sqlcgen.DocumentDeletedReason(reason), Valid: true},
			PurgeDueAt: pg.Timestamp(&purgeDueAt), TenantID: tenantID, HandoverID: pg.UUID(&handoverID),
		})
		return e
	})
	return ids, err
}
