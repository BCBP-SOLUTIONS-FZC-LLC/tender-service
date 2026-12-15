package documents

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

func (s *Store) DeleteUnnamed(ctx context.Context, limit int) ([]documents.Version, error) {
	var rows []sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.DeleteUnnamedTenantVersions(ctx, int32(limit)) //nolint:gosec // a configured batch size
		return e
	})
	return many(rows), err
}

func (s *Store) DuePurges(ctx context.Context, limit int) ([]documents.Version, error) {
	var rows []sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListVersionsDueForPurge(ctx, int32(limit)) //nolint:gosec // a configured batch size
		return e
	})
	return many(rows), err
}

func (s *Store) Purge(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.PurgeVersion(ctx, sqlcgen.PurgeVersionParams{TenantID: tenantID, ID: versionID})
		return e
	})
	return one(row, err)
}

func (s *Store) EraseNow(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.EraseVersionNow(ctx, sqlcgen.EraseVersionNowParams{TenantID: tenantID, ID: versionID})
		return e
	})
	return one(row, err)
}
