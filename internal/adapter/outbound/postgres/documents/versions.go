package documents

import (
	"context"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

var _ portdoc.VersionWriter = (*Store)(nil)

const defaultRetentionDays = 30

func (s *Store) GetForUpdate(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetDocumentVersionForUpdate(ctx, sqlcgen.GetDocumentVersionForUpdateParams{TenantID: tenantID, ID: versionID})
		return e
	})
	return one(row, err)
}

func (s *Store) RetentionDays(ctx context.Context, tenantID uuid.UUID) (int, error) {
	var days int32
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		days, e = q.GetDeletedDocumentRetentionDays(ctx, tenantID)
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return defaultRetentionDays, nil
	}
	return int(days), err
}

func (s *Store) SoftDelete(ctx context.Context, tenantID, versionID uuid.UUID, reason string, purgeDueAt time.Time) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.SoftDeleteVersion(ctx, sqlcgen.SoftDeleteVersionParams{
			TenantID: tenantID, ID: versionID, Reason: sqlcgen.NullDocumentDeletedReason{DocumentDeletedReason: sqlcgen.DocumentDeletedReason(reason), Valid: true},
			PurgeDueAt: pg.Timestamp(&purgeDueAt),
		})
		return e
	})
	return one(row, err)
}

func (s *Store) SoftDeleteAtOnce(ctx context.Context, tenantID, versionID uuid.UUID, reason string) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.SoftDeleteVersionAtOnce(ctx, sqlcgen.SoftDeleteVersionAtOnceParams{
			TenantID: tenantID, ID: versionID, Reason: sqlcgen.NullDocumentDeletedReason{DocumentDeletedReason: sqlcgen.DocumentDeletedReason(reason), Valid: true},
		})
		return e
	})
	return one(row, err)
}

func (s *Store) Restore(ctx context.Context, tenantID, versionID uuid.UUID, duplicateOf *uuid.UUID, announce bool) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.RestoreVersion(ctx, sqlcgen.RestoreVersionParams{TenantID: tenantID, ID: versionID, DuplicateOfID: pg.UUID(duplicateOf), Announce: announce})
		return e
	})
	return one(row, err)
}

func (s *Store) MarkPurged(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.MarkVersionPurgedImmediate(ctx, sqlcgen.MarkVersionPurgedImmediateParams{TenantID: tenantID, ID: versionID})
		return e
	})
	return one(row, err)
}

func (s *Store) ObjectSharers(ctx context.Context, tenantID, versionID uuid.UUID, objectKey string) (int, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.CountObjectSharers(ctx, sqlcgen.CountObjectSharersParams{TenantID: tenantID, ObjectKey: objectKey, ID: versionID})
		return e
	})
	return int(n), err
}
