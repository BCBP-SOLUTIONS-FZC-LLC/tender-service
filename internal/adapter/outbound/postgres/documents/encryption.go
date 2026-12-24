package documents

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

func (s *Store) tq(ctx context.Context, tenantID uuid.UUID, fn func(*sqlcgen.Queries) error) error {
	return s.q(pg.WithTenant(ctx, tenantID), fn)
}

func (s *Store) ClaimEncryptions(ctx context.Context, batch int, lease time.Duration) ([]portdoc.VersionRef, error) {
	var rows []sqlcgen.ClaimDocumentEncryptionsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimDocumentEncryptions(ctx, sqlcgen.ClaimDocumentEncryptionsParams{
			Batch: int32(batch), LeaseSeconds: int32(lease.Seconds()), //nolint:gosec // small configured values
		})
		return e
	})
	out := make([]portdoc.VersionRef, len(rows))
	for i, r := range rows {
		out[i] = portdoc.VersionRef{TenantID: r.TenantID, VersionID: r.VersionID, Kind: r.TargetKind}
	}
	return out, err
}

func (s *Store) StartEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID, wrappedKey, stagingVersion string) error {
	return s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return written(q.StartEncryption(ctx, sqlcgen.StartEncryptionParams{
			UploadID: pg.Text(&uploadID), WrappedKey: pg.Text(&wrappedKey), StagingVersion: pg.Text(&stagingVersion),
			TenantID: tenantID, ID: versionID,
		}))
	})
}

// written answers ErrNotFound when a write matched no row.
func written(rows int64, err error) error {
	if err == nil && rows == 0 {
		return documents.ErrNotFound
	}
	return err
}

func (s *Store) ClearEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID string) error {
	return s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return q.ClearEncryptionUpload(ctx, sqlcgen.ClearEncryptionUploadParams{TenantID: tenantID, ID: versionID, UploadID: pg.Text(&uploadID)})
	})
}

func (s *Store) AdvanceEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID string, nextPart int) error {
	return s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return written(q.AdvanceEncryptionPart(ctx, sqlcgen.AdvanceEncryptionPartParams{
			NextPart: pgtype.Int4{Int32: int32(nextPart), Valid: true}, //nolint:gosec // a part number
			TenantID: tenantID, ID: versionID, UploadID: pg.Text(&uploadID),
		}))
	})
}

func (s *Store) CompleteEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID, objectVersionID string, keyVersion int) (documents.Version, []documents.Version, error) {
	var row sqlcgen.DocumentVersion
	var dups []sqlcgen.DocumentVersion
	err := s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.CompleteEncryption(ctx, sqlcgen.CompleteEncryptionParams{
			ObjectVersionID: pg.Text(&objectVersionID), DataKeyVersion: pgtype.Int4{Int32: int32(keyVersion), Valid: true}, //nolint:gosec // a key version
			TenantID: tenantID, ID: versionID, UploadID: pg.Text(&uploadID),
		})
		if e != nil {
			return e
		}
		dups, e = q.CopyEncryptionToDuplicates(ctx, sqlcgen.CopyEncryptionToDuplicatesParams{TenantID: tenantID, ID: versionID})
		return e
	})
	if err != nil {
		return documents.Version{}, nil, notFound(err)
	}
	return version(row), many(dups), nil
}

func (s *Store) FailEncryption(ctx context.Context, tenantID, versionID uuid.UUID, next time.Time) (int, error) {
	var n int32
	err := s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.FailEncryption(ctx, sqlcgen.FailEncryptionParams{NextAttemptAt: pg.Timestamp(&next), TenantID: tenantID, ID: versionID})
		return e
	})
	return int(n), notFound(err)
}

func (s *Store) ResetEncryption(ctx context.Context, tenantID, versionID uuid.UUID) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.ResetEncryptionAttempts(ctx, sqlcgen.ResetEncryptionAttemptsParams{TenantID: tenantID, ID: versionID})
	})
}

func (s *Store) QuarantineMismatch(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.QuarantineStagingMismatch(ctx, sqlcgen.QuarantineStagingMismatchParams{TenantID: tenantID, ID: versionID})
		return e
	})
	return one(row, err)
}
