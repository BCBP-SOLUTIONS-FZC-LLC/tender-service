// Package documents is the PostgreSQL store of the Documents module.
package documents

import (
	"cmp"
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

// liveOriginalIndex is the unique index of one live original of identical bytes per Tender.
const liveOriginalIndex = "document_tender_hash_uq"

type Store struct {
	pool *pgcommon.Pool
}

func NewStore(pool *pgcommon.Pool) *Store { return &Store{pool: pool} }

func (s *Store) q(ctx context.Context, fn func(*sqlcgen.Queries) error) error {
	return pg.Exec(ctx, s.pool, func(db pg.DBTX) error { return fn(sqlcgen.New(db)) })
}

// CheckCitable refuses a named version that is not clean, before a record seals anything (§7.2.22 step 18). An id
// that names no version is left to the caller's own reference check.
func (s *Store) CheckCitable(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) error {
	if len(versionIDs) == 0 {
		return nil
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListCitationStates(ctx, sqlcgen.ListCitationStatesParams{TenantID: tenantID, Ids: pg.UUIDs(versionIDs)})
		if err != nil {
			return err
		}
		versions := make([]documents.Version, len(rows))
		for i, r := range rows {
			versions[i] = documents.Version{ScanState: documents.ScanState(r.ScanState), QuarantineReason: pg.FromText(r.QuarantineReason)}
		}
		return documents.Citable(versions...)
	})
}

// LockCitable is CheckCitable in the caller's transaction, with the versions locked until it ends.
func (s *Store) LockCitable(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) error {
	if len(versionIDs) == 0 {
		return nil
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.LockCitationStates(ctx, sqlcgen.LockCitationStatesParams{TenantID: tenantID, Ids: pg.UUIDs(versionIDs)})
		if err != nil {
			return err
		}
		versions := make([]documents.Version, len(rows))
		for i, r := range rows {
			versions[i] = documents.Version{ScanState: documents.ScanState(r.ScanState), QuarantineReason: pg.FromText(r.QuarantineReason)}
		}
		return documents.Citable(versions...)
	})
}

// MarkCited locks the versions, refuses one that is not clean and sets cited on them, in the caller's transaction.
func (s *Store) MarkCited(ctx context.Context, tenantID, tenderID uuid.UUID, versionIDs []uuid.UUID) error {
	if len(versionIDs) == 0 {
		return nil
	}
	if err := s.LockCitable(ctx, tenantID, versionIDs); err != nil {
		return err
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.MarkDocumentVersionsCited(ctx, sqlcgen.MarkDocumentVersionsCitedParams{TenantID: tenantID, TenderID: pg.UUID(&tenderID), Ids: pg.UUIDs(versionIDs)})
	})
}

// MarkTenantLevelCited sets cited on the tenant-level versions a company record copy names, in the caller's transaction
// (§6.3.3 Writes). A version of a Tender is left alone.
func (s *Store) MarkTenantLevelCited(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) error {
	if len(versionIDs) == 0 {
		return nil
	}
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.MarkDocumentVersionsCited(ctx, sqlcgen.MarkDocumentVersionsCitedParams{TenantID: tenantID, TenderID: pg.UUID(nil), Ids: pg.UUIDs(versionIDs)})
	})
}

// Insert records a version. A repeated upload id inserts nothing and reports false. A second live original of the same
// bytes in the Tender answers ErrOriginalExists.
func (s *Store) Insert(ctx context.Context, v documents.Version) (documents.Version, bool, error) {
	conf, err := pg.Numeric(ptr(strconv.FormatFloat(v.RoleConfidence, 'f', 3, 64)))
	if err != nil {
		return v, false, err
	}
	p := sqlcgen.InsertDocumentVersionParams{
		ID: v.ID, TenantID: v.TenantID, TenderID: pg.UUID(v.TenderID), HandoverID: pg.UUID(v.HandoverID),
		DocumentID: v.DocumentID, VersionNo: int32(v.VersionNo), ArchiveVersionID: pg.UUID(v.ArchiveVersionID), //nolint:gosec // small
		PackageID: pg.UUID(v.PackageID), PartnerID: pg.UUID(v.PartnerID), VendorID: pg.UUID(v.VendorID), ObjectKey: v.ObjectKey,
		ObjectVersionID: pg.Text(v.ObjectVersionID), ContentHash: v.ContentHash, SizeBytes: v.SizeBytes, MediaType: v.MediaType,
		ReceivedAt: v.ReceivedAt, IngestStage: pg.Text(v.IngestStage), DocumentRole: v.Role,
		RoleSource: sqlcgen.ClassificationSource(v.RoleSource), RoleConfidence: conf, Name: pg.Text(v.Name),
		FolderPath: pg.Text(v.FolderPath), DuplicateOfID: pg.UUID(v.DuplicateOfID), WrappedDataKey: pg.Text(v.WrappedDataKey),
		EncryptedAt: pg.Timestamp(v.EncryptedAt), AnnouncedAt: pg.Timestamp(v.AnnouncedAt),
		ScanState: scanState(v), ScanCompletedAt: pg.Timestamp(v.ScanCompletedAt), ScanObjectVersionID: pg.Text(v.ScanObjectVersionID),
		Source: sqlcgen.DocumentSource(cmp.Or(v.Source, documents.SourceUpload)), UploadedBySubjectID: pg.UUID(v.UploadedBy),
	}
	if v.MailLinkNo != nil {
		p.MailLinkNo = pgtype.Int2{Int16: int16(*v.MailLinkNo), Valid: true} //nolint:gosec // at most 100
	}
	if v.DataKeyVersion != nil {
		p.DataKeyVersion = pgtype.Int4{Int32: int32(*v.DataKeyVersion), Valid: true} //nolint:gosec // a key version
	}
	if v.ArchiveExpansion != nil {
		p.ArchiveExpansion = sqlcgen.NullArchiveExpansionState{ArchiveExpansionState: sqlcgen.ArchiveExpansionState(*v.ArchiveExpansion), Valid: true}
	}
	var row sqlcgen.DocumentVersion
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertDocumentVersion(ctx, p)
		return e
	})
	switch {
	case errors.Is(err, pgcommon.ErrNoRows):
		return v, false, nil
	case pgcommon.IsUniqueViolation(err) && pgcommon.ConstraintName(err) == liveOriginalIndex:
		return v, false, documents.ErrOriginalExists
	case err != nil:
		return v, false, err
	}
	return version(row), true, nil
}

// liveTenantOriginalIndex is the unique index of one live tenant-level original of identical bytes per tenant.
const liveTenantOriginalIndex = "document_tenant_hash_uq"

// InsertTenant records a tenant-level version. A repeated upload id inserts nothing and reports false.
func (s *Store) InsertTenant(ctx context.Context, v documents.Version) (documents.Version, bool, error) {
	conf, err := pg.Numeric(ptr(strconv.FormatFloat(v.RoleConfidence, 'f', 3, 64)))
	if err != nil {
		return v, false, err
	}
	p := sqlcgen.InsertTenantDocumentVersionParams{
		ID: v.ID, TenantID: v.TenantID, TenantPurpose: pg.Text(v.TenantPurpose), DocumentID: v.DocumentID, ObjectKey: v.ObjectKey,
		ObjectVersionID: pg.Text(v.ObjectVersionID), ContentHash: v.ContentHash, SizeBytes: v.SizeBytes, MediaType: v.MediaType,
		ReceivedAt: v.ReceivedAt, DocumentRole: v.Role, RoleSource: sqlcgen.ClassificationSource(v.RoleSource), RoleConfidence: conf,
		Name: pg.Text(v.Name), DuplicateOfID: pg.UUID(v.DuplicateOfID), WrappedDataKey: pg.Text(v.WrappedDataKey),
		EncryptedAt: pg.Timestamp(v.EncryptedAt), AnnouncedAt: pg.Timestamp(v.AnnouncedAt),
		ScanState: scanState(v), ScanCompletedAt: pg.Timestamp(v.ScanCompletedAt), ScanObjectVersionID: pg.Text(v.ScanObjectVersionID),
	}
	if v.DataKeyVersion != nil {
		p.DataKeyVersion = pgtype.Int4{Int32: int32(*v.DataKeyVersion), Valid: true} //nolint:gosec // a key version
	}
	var row sqlcgen.DocumentVersion
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertTenantDocumentVersion(ctx, p)
		return e
	})
	switch {
	case errors.Is(err, pgcommon.ErrNoRows):
		return v, false, nil
	case pgcommon.IsUniqueViolation(err) && pgcommon.ConstraintName(err) == liveTenantOriginalIndex:
		return v, false, documents.ErrOriginalExists
	case err != nil:
		return v, false, err
	}
	return version(row), true, nil
}

func (s *Store) LiveTenantOriginal(ctx context.Context, tenantID uuid.UUID, hash string) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.FindLiveTenantOriginalByHash(ctx, sqlcgen.FindLiveTenantOriginalByHashParams{TenantID: tenantID, ContentHash: hash})
		return e
	})
	return one(row, err)
}

func (s *Store) TenantView(ctx context.Context, tenantID, versionID uuid.UUID) (documents.TenantView, error) {
	var row sqlcgen.GetTenantDocumentVersionRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetTenantDocumentVersion(ctx, sqlcgen.GetTenantDocumentVersionParams{TenantID: tenantID, ID: versionID})
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return documents.TenantView{}, documents.ErrNotFound
	}
	if err != nil {
		return documents.TenantView{}, err
	}
	return documents.TenantView{
		ID: row.ID, Purpose: row.TenantPurpose.String, Name: pg.FromText(row.Name), MediaType: row.MediaType, SizeBytes: row.SizeBytes,
		ContentHash: row.ContentHash, IngestState: documents.IngestState(row.IngestState), Deleted: row.Deleted, ReceivedAt: row.ReceivedAt,
		ScanState: documents.ScanState(row.ScanState),
	}, nil
}

func (s *Store) Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetDocumentVersion(ctx, sqlcgen.GetDocumentVersionParams{TenantID: tenantID, ID: versionID})
		return e
	})
	return one(row, err)
}

// LatestSinceReceived is the latest live version that arrived since the Tender left Received, or ErrNotFound.
func (s *Store) LatestSinceReceived(ctx context.Context, tenantID, tenderID uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		id, e = q.LatestVersionSinceReceived(ctx, sqlcgen.LatestVersionSinceReceivedParams{TenantID: tenantID, TenderID: pg.UUID(&tenderID)})
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return id, documents.ErrNotFound
	}
	return id, err
}

// DecideAddendum records the decision on a pending flag, or answers ErrNotFound when none is pending.
func (s *Store) DecideAddendum(ctx context.Context, tenantID, tenderID, versionID uuid.UUID, material bool, by uuid.UUID, stageID *uuid.UUID) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.DecideAddendum(ctx, sqlcgen.DecideAddendumParams{
			Material: pgtype.Bool{Bool: material, Valid: true}, SubjectID: pg.UUID(&by), StageID: pg.UUID(stageID), TenantID: tenantID,
			ID: versionID, TenderID: pg.UUID(&tenderID),
		})
		return e
	})
	return one(row, err)
}

func (s *Store) NextVersionNo(ctx context.Context, tenantID, tenderID, documentID uuid.UUID) (int, bool, error) {
	var row sqlcgen.NextVersionNumberRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.NextVersionNumber(ctx, sqlcgen.NextVersionNumberParams{TenantID: tenantID, DocumentID: documentID, TenderID: pg.UUID(&tenderID)})
		return e
	})
	return int(row.NextVersionNo), row.Existing > 0, err
}

func (s *Store) LiveOriginal(ctx context.Context, tenantID, tenderID uuid.UUID, hash string) (documents.Version, error) {
	var row sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.FindLiveOriginalByHash(ctx, sqlcgen.FindLiveOriginalByHashParams{TenantID: tenantID, TenderID: pg.UUID(&tenderID), ContentHash: hash})
		return e
	})
	return one(row, err)
}

func (s *Store) List(ctx context.Context, tenantID, tenderID uuid.UUID, f portdoc.ListFilter) ([]documents.Version, error) {
	var rows []sqlcgen.DocumentVersion
	limit := int32(f.Limit) //nolint:gosec // bounded by the route
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		switch {
		case f.NameContains != nil:
			rows, e = q.SearchDocumentsByName(ctx, sqlcgen.SearchDocumentsByNameParams{
				TenantID: tenantID, TenderID: pg.UUID(&tenderID), NameContains: likeLiteral(*f.NameContains),
				AfterName: pg.Text(f.AfterName), AfterID: pg.UUID(f.AfterID), PageLimit: limit,
			})
		case f.View == documents.ViewDeleted:
			rows, e = q.ListDeletedVersions(ctx, sqlcgen.ListDeletedVersionsParams{
				TenantID: tenantID, TenderID: pg.UUID(&tenderID), AfterPurgeDueAt: pg.Timestamp(f.AfterAt), AfterID: pg.UUID(f.AfterID), PageLimit: limit,
			})
		case f.View == documents.ViewQuarantined:
			rows, e = q.ListQuarantinedVersions(ctx, sqlcgen.ListQuarantinedVersionsParams{
				TenantID: tenantID, TenderID: pg.UUID(&tenderID), AfterReceivedAt: pg.Timestamp(f.AfterAt), AfterID: pg.UUID(f.AfterID), PageLimit: limit,
			})
		default:
			p := sqlcgen.ListDocumentsParams{
				TenantID: tenantID, TenderID: pg.UUID(&tenderID), DocumentRole: pg.Text(f.Role),
				AfterReceivedAt: pg.Timestamp(f.AfterAt), AfterID: pg.UUID(f.AfterID), PageLimit: limit,
			}
			if f.IngestState != nil {
				p.IngestState = sqlcgen.NullIngestState{IngestState: sqlcgen.IngestState(*f.IngestState), Valid: true}
			}
			if f.AddendumPending {
				p.AddendumPending = pgtype.Bool{Bool: true, Valid: true}
			}
			rows, e = q.ListDocuments(ctx, p)
		}
		return e
	})
	return many(rows), err
}

func (s *Store) Versions(ctx context.Context, tenantID, tenderID, documentID uuid.UUID, afterVersionNo *int, limit int) ([]documents.Version, error) {
	p := sqlcgen.ListDocumentVersionsParams{TenantID: tenantID, TenderID: pg.UUID(&tenderID), DocumentID: documentID, PageLimit: int32(limit)} //nolint:gosec // bounded
	if afterVersionNo != nil {
		p.AfterVersionNo = pgtype.Int4{Int32: int32(*afterVersionNo), Valid: true} //nolint:gosec // a version number
	}
	var rows []sqlcgen.DocumentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListDocumentVersions(ctx, p)
		return e
	})
	return many(rows), err
}

func one(r sqlcgen.DocumentVersion, err error) (documents.Version, error) {
	if errors.Is(err, pgcommon.ErrNoRows) {
		return documents.Version{}, documents.ErrNotFound
	}
	if err != nil {
		return documents.Version{}, err
	}
	return version(r), nil
}

func many(rows []sqlcgen.DocumentVersion) []documents.Version {
	out := make([]documents.Version, len(rows))
	for i, r := range rows {
		out[i] = version(r)
	}
	return out
}

func version(r sqlcgen.DocumentVersion) documents.Version {
	v := documents.Version{
		ID: r.ID, TenantID: r.TenantID, TenderID: pg.FromUUID(r.TenderID), HandoverID: pg.FromUUID(r.HandoverID),
		TenantLevel: r.TenantLevel, TenantPurpose: pg.FromText(r.TenantPurpose), DocumentID: r.DocumentID, VersionNo: int(r.VersionNo), ArchiveVersionID: pg.FromUUID(r.ArchiveVersionID),
		PackageID: pg.FromUUID(r.PackageID), PartnerID: pg.FromUUID(r.PartnerID), VendorID: pg.FromUUID(r.VendorID), ObjectKey: r.ObjectKey,
		ObjectVersionID: pg.FromText(r.ObjectVersionID), WrappedDataKey: pg.FromText(r.WrappedDataKey),
		EncryptedAt: pg.FromTimestamp(r.EncryptedAt), AnnouncedAt: pg.FromTimestamp(r.AnnouncedAt), ContentHash: r.ContentHash, SizeBytes: r.SizeBytes, MediaType: r.MediaType,
		ReceivedAt: r.ReceivedAt, IngestState: documents.IngestState(r.IngestState), IngestStage: pg.FromText(r.IngestStage),
		IngestFailures: int(r.IngestFailureCount), QuarantineReason: pg.FromText(r.QuarantineReason), Role: r.DocumentRole,
		RoleSource: documents.RoleSource(r.RoleSource), RoleVersion: int(r.RoleVersion), RoleReindexedVersion: int(r.RoleReindexedVersion), DeletedAt: pg.FromTimestamp(r.DeletedAt),
		PurgeDueAt: pg.FromTimestamp(r.PurgeDueAt), PurgedAt: pg.FromTimestamp(r.PurgedAt), Name: pg.FromText(r.Name),
		FolderPath: pg.FromText(r.FolderPath), DuplicateOfID: pg.FromUUID(r.DuplicateOfID), RecordVersion: r.RecordVersion,
		Cited: r.Cited,
	}
	v.Source, v.UploadedBy = documents.Source(r.Source), pg.FromUUID(r.UploadedBySubjectID)
	if r.MailLinkNo.Valid {
		n := int(r.MailLinkNo.Int16)
		v.MailLinkNo = &n
	}
	v.ScanState, v.ScanAttempts = documents.ScanState(r.ScanState), int(r.ScanAttempts)
	v.ScanRequestID, v.ScanObjectVersionID, v.ScanEngine = pg.FromUUID(r.ScanRequestID), pg.FromText(r.ScanObjectVersionID), pg.FromText(r.ScanEngine)
	v.ScanRequestedAt, v.ScanAcceptedAt, v.ScanCompletedAt = pg.FromTimestamp(r.ScanRequestedAt), pg.FromTimestamp(r.ScanAcceptedAt), pg.FromTimestamp(r.ScanCompletedAt)
	v.UploadID, v.PendingKey, v.Attempts = pg.FromText(r.EncryptionUploadID), pg.FromText(r.EncryptionWrappedKeyPending), int(r.EncryptionAttempts)
	v.ArchiveAttempts, v.StagingVersion = int(r.ArchiveAttempts), pg.FromText(r.EncryptionStagingVersion)
	if r.EncryptionNextPart.Valid {
		n := int(r.EncryptionNextPart.Int32)
		v.NextPart = &n
	}
	if r.DataKeyVersion.Valid {
		n := int(r.DataKeyVersion.Int32)
		v.DataKeyVersion = &n
	}
	if c := pg.FromNumeric(r.RoleConfidence); c != nil {
		v.RoleConfidence, _ = strconv.ParseFloat(*c, 64)
	}
	if len(r.AddendumReasons) > 0 {
		v.AddendumReasons = r.AddendumReasons
	}
	if r.AddendumMaterial.Valid {
		m := r.AddendumMaterial.Bool
		v.AddendumMaterial = &m
	}
	if r.DeletedReason.Valid {
		s := string(r.DeletedReason.DocumentDeletedReason)
		v.DeletedReason = &s
	}
	if r.ArchiveExpansion.Valid {
		s := string(r.ArchiveExpansion.ArchiveExpansionState)
		v.ArchiveExpansion = &s
	}
	return v
}

func scanState(v documents.Version) sqlcgen.DocumentScanState {
	if v.ScanState == "" {
		return sqlcgen.DocumentScanState(documents.InitialScanState)
	}
	return sqlcgen.DocumentScanState(v.ScanState)
}

func ptr[T any](v T) *T { return &v }

func likeLiteral(s string) string {
	return strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(s)
}
