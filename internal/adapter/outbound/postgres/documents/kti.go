package documents

import (
	"context"
	"errors"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

func (s *Store) LatestKey(ctx context.Context, tenantID, tenderID uuid.UUID) (documents.KeyVersion, error) {
	var row sqlcgen.KtiVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetLatestKtiVersion(ctx, sqlcgen.GetLatestKtiVersionParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	return keyVersion(row, err)
}

func (s *Store) KeyByNumber(ctx context.Context, tenantID, tenderID uuid.UUID, versionNo int) (documents.KeyVersion, error) {
	var row sqlcgen.KtiVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetKtiVersionByNumber(ctx, sqlcgen.GetKtiVersionByNumberParams{
			TenantID: tenantID, TenderID: tenderID, VersionNo: int32(versionNo), //nolint:gosec // a version number
		})
		return e
	})
	return keyVersion(row, err)
}

func (s *Store) KeyVersions(ctx context.Context, tenantID, tenderID uuid.UUID, beforeVersionNo *int, limit int) ([]documents.KeyVersion, error) {
	var rows []sqlcgen.ListKtiVersionsRow
	before := pgtype.Int4{}
	if beforeVersionNo != nil {
		before = pgtype.Int4{Int32: int32(*beforeVersionNo), Valid: true} //nolint:gosec // a version number
	}
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListKtiVersions(ctx, sqlcgen.ListKtiVersionsParams{
			TenantID: tenantID, TenderID: tenderID, BeforeVersionNo: before, PageLimit: int32(limit), //nolint:gosec // a page size
		})
		return e
	})
	out := make([]documents.KeyVersion, len(rows))
	for i, r := range rows {
		out[i] = documents.KeyVersion{
			ID: r.ID, TenantID: tenantID, TenderID: tenderID, VersionNo: int(r.VersionNo),
			SourceDocumentVersionID: pg.FromUUID(r.SourceDocumentVersionID), ProfileVersion: r.ProfileVersion,
			RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt,
		}
	}
	return out, err
}

func (s *Store) WriteKey(ctx context.Context, tenantID, versionID uuid.UUID, recordVersion int64, protected string) (documents.KeyVersion, error) {
	var row sqlcgen.KtiVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.UpdateKtiProtected(ctx, sqlcgen.UpdateKtiProtectedParams{
			Protected: protected, TenantID: tenantID, ID: versionID, RecordVersion: recordVersion,
		})
		return e
	})
	return keyVersion(row, err)
}

func (s *Store) IndexedVersions(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ids, e = q.ListIndexedVersionIds(ctx, sqlcgen.ListIndexedVersionIdsParams{TenantID: tenantID, TenderID: pgtype.UUID{Bytes: tenderID, Valid: true}})
		return e
	})
	return ids, err
}

func (s *Store) InsertKey(ctx context.Context, v documents.KeyVersion) (documents.KeyVersion, bool, error) {
	var row sqlcgen.KtiVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertKtiVersion(ctx, sqlcgen.InsertKtiVersionParams{
			ID: v.ID, TenantID: v.TenantID, TenderID: v.TenderID, SourceDocumentVersionID: pg.UUID(v.SourceDocumentVersionID),
			ExtractionRef: pg.Text(v.ExtractionRef), ProfileVersion: v.ProfileVersion, Protected: v.Protected,
		})
		return e
	})
	out, err := keyVersion(row, err)
	if errors.Is(err, documents.ErrNotFound) {
		return documents.KeyVersion{}, false, nil
	}
	return out, err == nil, err
}

func (s *Store) FlagAddendum(ctx context.Context, tenantID, versionID uuid.UUID, reasons ...string) (bool, error) {
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.FlagAddendum(ctx, sqlcgen.FlagAddendumParams{Reasons: reasons, TenantID: tenantID, ID: versionID})
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func keyVersion(r sqlcgen.KtiVersion, err error) (documents.KeyVersion, error) {
	if errors.Is(err, pgcommon.ErrNoRows) {
		return documents.KeyVersion{}, documents.ErrNotFound
	}
	if err != nil {
		return documents.KeyVersion{}, err
	}
	return documents.KeyVersion{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, VersionNo: int(r.VersionNo),
		SourceDocumentVersionID: pg.FromUUID(r.SourceDocumentVersionID), ExtractionRef: pg.FromText(r.ExtractionRef),
		ProfileVersion: r.ProfileVersion, Protected: r.Protected, RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt,
	}, nil
}
