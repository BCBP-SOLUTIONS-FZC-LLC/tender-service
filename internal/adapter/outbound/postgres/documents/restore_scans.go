package documents

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

var (
	_ portdoc.ScanRestoreStore = (*Store)(nil)
	_ portdoc.ScanRestoreStore = (*Files)(nil)
	_ portdoc.SealedCopies     = (*Files)(nil)
)

func (s *Store) PendingScans(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]documents.Version, error) {
	var rows []sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		rows, err = q.PendingDocumentScans(ctx, sqlcgen.PendingDocumentScansParams{TenantID: tenantID, AfterID: after, Batch: int32(limit)}) //nolint:gosec // a page size
		return err
	})
	return many(rows), err
}

func (s *Store) ReaskScan(ctx context.Context, tenantID uuid.UUID, objectKey string) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.ReaskDocumentScan(ctx, sqlcgen.ReaskDocumentScanParams{TenantID: tenantID, ObjectKey: objectKey})
	})
}

func (s *Store) RestoreEncrypted(ctx context.Context, tenantID uuid.UUID, objectKey string, o portdoc.StoredObject) ([]documents.Version, error) {
	var rows []sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		rows, err = q.RestoreDocumentEncryption(ctx, sqlcgen.RestoreDocumentEncryptionParams{
			ObjectVersionID: pg.Text(&o.VersionID), WrappedDataKey: pg.Text(&o.WrappedKey), DataKeyVersion: dataKeyVersion(o.KeyVersion),
			TenantID: tenantID, ObjectKey: objectKey,
		})
		return err
	})
	return many(rows), err
}

func (f *Files) PendingScans(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]documents.Version, error) {
	var out []documents.Version
	err := f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		rows, err := q.PendingContentScans(ctx, sqlcgen.PendingContentScansParams{TenantID: tenantID, AfterID: after, Batch: int32(limit)}) //nolint:gosec // a page size
		out = make([]documents.Version, len(rows))
		for i, r := range rows {
			out[i] = file(r.ContentVersion, r.TenderID)
		}
		return err
	})
	return out, err
}

func (f *Files) ReaskScan(ctx context.Context, tenantID uuid.UUID, objectKey string) error {
	return f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		return q.ReaskContentScan(ctx, sqlcgen.ReaskContentScanParams{TenantID: tenantID, ObjectKey: objectKey})
	})
}

// RestoreEncrypted answers the restored versions by id, which is all the file hooks take.
func (f *Files) RestoreEncrypted(ctx context.Context, tenantID uuid.UUID, objectKey string, o portdoc.StoredObject) ([]documents.Version, error) {
	var out []documents.Version
	err := f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		ids, err := q.RestoreContentEncryption(ctx, sqlcgen.RestoreContentEncryptionParams{
			ObjectVersionID: pg.Text(&o.VersionID), WrappedDataKey: pg.Text(&o.WrappedKey), DataKeyVersion: dataKeyVersion(o.KeyVersion),
			BoundVersionID: pg.UUID(&o.BoundVersion), TenantID: tenantID, ObjectKey: objectKey,
		})
		out = make([]documents.Version, len(ids))
		for i, id := range ids {
			out[i] = documents.Version{File: true, ID: id, TenantID: tenantID, ObjectKey: objectKey}
		}
		return err
	})
	return out, err
}

func (f *Files) BlockedSealedCopies(ctx context.Context, tenantID uuid.UUID) ([]string, error) {
	var out []string
	err := f.s.tq(ctx, tenantID, func(q *sqlcgen.Queries) error {
		var err error
		out, err = q.ListBlockedSealedCopies(ctx, tenantID)
		return err
	})
	return out, err
}

func dataKeyVersion(v int) pgtype.Int4 { return pgtype.Int4{Int32: int32(v), Valid: true} } //nolint:gosec // a key version
