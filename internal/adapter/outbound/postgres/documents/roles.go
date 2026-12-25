package documents

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// SetRoleByPerson sets the role when the role number is the one expected. A stale number matches no row.
func (s *Store) SetRoleByPerson(ctx context.Context, tenantID, versionID uuid.UUID, role string, expectedRoleVersion int) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.SetRoleByPerson(ctx, sqlcgen.SetRoleByPersonParams{
			DocumentRole: role, TenantID: tenantID, ID: versionID, ExpectedRoleVersion: int32(expectedRoleVersion), //nolint:gosec // a role number
		})
		return e
	})
	return one(row, err)
}

// RetryScan returns the versions sharing a failed object to pending, none when the version cannot be retried.
func (s *Store) RetryScan(ctx context.Context, tenantID, versionID uuid.UUID) ([]documents.Version, error) {
	var rows []sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.RetryScan(ctx, sqlcgen.RetryScanParams{TenantID: tenantID, ID: versionID})
		return e
	})
	return many(rows), err
}

func (s *Store) TakeSharedScan(ctx context.Context, tenantID uuid.UUID, objectKey string) ([]documents.Version, error) {
	var rows []sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.TakeSharedScan(ctx, sqlcgen.TakeSharedScanParams{TenantID: tenantID, ObjectKey: objectKey})
		return e
	})
	return many(rows), err
}

func (s *Store) RetryQuarantined(ctx context.Context, tenantID, versionID uuid.UUID, archive bool) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		if archive {
			row, e = q.SetArchiveRetry(ctx, sqlcgen.SetArchiveRetryParams{TenantID: tenantID, ID: versionID})
		} else {
			row, e = q.RetryQuarantinedVersion(ctx, sqlcgen.RetryQuarantinedVersionParams{TenantID: tenantID, ID: versionID})
		}
		return e
	})
	return one(row, err)
}
