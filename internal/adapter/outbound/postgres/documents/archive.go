package documents

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents/sqlcgen"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

func (s *Store) ClaimArchives(ctx context.Context, batch int, lease time.Duration) ([]portdoc.VersionRef, error) {
	var rows []sqlcgen.ClaimArchiveExpansionsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimArchiveExpansions(ctx, sqlcgen.ClaimArchiveExpansionsParams{
			Batch: int32(batch), LeaseSeconds: int32(lease.Seconds()), //nolint:gosec // small configured values
		})
		return e
	})
	out := make([]portdoc.VersionRef, len(rows))
	for i, r := range rows {
		out[i] = portdoc.VersionRef{TenantID: r.TenantID, VersionID: r.DocumentVersionID}
	}
	return out, err
}

func (s *Store) EntryRecorded(ctx context.Context, tenantID, archiveID uuid.UUID, folder *string, name string) (bool, error) {
	var present bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		present, e = q.ExpandedEntryExists(ctx, sqlcgen.ExpandedEntryExistsParams{
			TenantID: tenantID, ArchiveVersionID: pgtype.UUID{Bytes: archiveID, Valid: true},
			FolderPath: optText(folder), Name: pgtype.Text{String: name, Valid: true},
		})
		return e
	})
	return present, err
}

func (s *Store) FinishArchive(ctx context.Context, tenantID, archiveID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.SetArchiveExpansion(ctx, sqlcgen.SetArchiveExpansionParams{
			State: sqlcgen.ArchiveExpansionStateDone, TenantID: tenantID, ID: archiveID,
		})
	})
}

func (s *Store) FailArchive(ctx context.Context, tenantID, archiveID uuid.UUID, next time.Time) (int, error) {
	var n int32
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.FailArchive(ctx, sqlcgen.FailArchiveParams{NextAttemptAt: pg.Timestamp(&next), TenantID: tenantID, ID: archiveID})
		return e
	})
	return int(n), err
}

func (s *Store) QuarantineArchive(ctx context.Context, tenantID, archiveID uuid.UUID, reason string) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.QuarantineArchive(ctx, sqlcgen.QuarantineArchiveParams{
			Reason: pgtype.Text{String: reason, Valid: true}, TenantID: tenantID, ID: archiveID,
		})
	})
}

func optText(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *s, Valid: true}
}
