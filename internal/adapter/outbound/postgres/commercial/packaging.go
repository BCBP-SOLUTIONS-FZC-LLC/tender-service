package commercial

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
)

var (
	_ portcomm.PackageStore  = (*PackageStore)(nil)
	_ portcomm.PackageReader = (*PackageStore)(nil)
)

// PackageStore is the Client Packaging rows (§3.6). It reads through the module's store.
type PackageStore struct{ *Store }

func NewPackageStore(s *Store) *PackageStore { return &PackageStore{Store: s} }

// firstPage is the position before the newest package: a time and an id above any row's.
var (
	farFuture = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	maxID     = uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff")
)

func (s *PackageStore) Rules(ctx context.Context, tenantID, tenderID uuid.UUID) (portcomm.RulesInForce, error) {
	var row sqlcgen.GetPackagingRulesInForceRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetPackagingRulesInForce(ctx, sqlcgen.GetPackagingRulesInForceParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	return portcomm.RulesInForce{Tender: row.TenderRules, Client: row.ClientRules}, err
}

func (s *PackageStore) SetRules(ctx context.Context, tenantID, tenderID uuid.UUID, version int64, rules []byte) (int64, error) {
	var row sqlcgen.SetTenderPackagingRulesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.SetTenderPackagingRules(ctx, sqlcgen.SetTenderPackagingRulesParams{
			PackagingRules: rules, TenantID: tenantID, ID: tenderID, RecordVersion: version,
		})
		return e
	})
	return row.RecordVersion, err
}

func (s *PackageStore) Supersede(ctx context.Context, tenantID, tenderID uuid.UUID, kind string, envelope *string) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.SupersedeLivePackage(ctx, sqlcgen.SupersedeLivePackageParams{
			TenantID: tenantID, TenderID: tenderID, Kind: sqlcgen.SubmissionKind(kind), Envelope: pg.Text(envelope),
		})
	})
}

func (s *PackageStore) Insert(ctx context.Context, p commercial.SubmissionPackage) (commercial.SubmissionPackage, error) {
	var row sqlcgen.SubmissionPackage
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertSubmissionPackage(ctx, sqlcgen.InsertSubmissionPackageParams{
			ID: p.ID, TenantID: p.TenantID, TenderID: p.TenderID, Kind: sqlcgen.SubmissionKind(p.Kind), Envelope: pg.Text(p.Envelope),
			RequestedBySubjectID: p.RequestedBy, ArtifactIds: pg.UUIDs(p.ArtifactIDs), NativeFileVersionIds: pg.UUIDs(p.NativeFileVersionIDs),
			Rules: p.Rules, RulesSource: p.RulesSource, RulesHash: p.RulesHash,
		})
		return e
	})
	if err != nil {
		return commercial.SubmissionPackage{}, err
	}
	return packageOf(row)
}

func (s *PackageStore) List(ctx context.Context, tenantID, tenderID uuid.UUID, after *portcomm.PackageCursor, limit int) ([]commercial.SubmissionPackage, error) {
	at, id := farFuture, maxID
	if after != nil {
		at, id = after.At, after.ID
	}
	var rows []sqlcgen.ListSubmissionPackagesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListSubmissionPackages(ctx, sqlcgen.ListSubmissionPackagesParams{
			TenantID: tenantID, TenderID: tenderID, BeforeCreatedAt: at, BeforeID: id, PageSize: int32(limit), //nolint:gosec // a page of at most 101
		})
		return e
	})
	out := make([]commercial.SubmissionPackage, len(rows))
	for i, r := range rows {
		out[i] = commercial.SubmissionPackage{
			ID: r.ID, TenantID: tenantID, TenderID: r.TenderID, Kind: string(r.Kind), Envelope: pg.FromText(r.Envelope), State: string(r.State),
			RulesSource: r.RulesSource, RulesHash: r.RulesHash, ArtifactIDs: r.ArtifactIds, NativeFileVersionIDs: r.NativeFileVersionIds,
			FailedCheckCount: failedCount(r.FailedCheckCount), PackageHash: pg.FromText(r.PackageHash), SizeBytes: sizeOf(r.SizeBytes),
			AssembledAt: fromTime(r.AssembledAt), FailureReason: pg.FromText(r.FailureReason), CreatedAt: r.CreatedAt, RecordVersion: r.RecordVersion,
		}
	}
	return out, err
}

func (s *PackageStore) Get(ctx context.Context, tenantID, tenderID, packageID uuid.UUID) (commercial.SubmissionPackage, error) {
	var row sqlcgen.SubmissionPackage
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetSubmissionPackage(ctx, sqlcgen.GetSubmissionPackageParams{TenantID: tenantID, TenderID: tenderID, ID: packageID})
		return e
	})
	return packageResult(row, err)
}

func (s *PackageStore) Package(ctx context.Context, tenantID, packageID uuid.UUID) (commercial.SubmissionPackage, error) {
	var row sqlcgen.SubmissionPackage
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetSubmissionPackageByID(ctx, sqlcgen.GetSubmissionPackageByIDParams{TenantID: tenantID, ID: packageID})
		return e
	})
	return packageResult(row, err)
}

func packageResult(row sqlcgen.SubmissionPackage, err error) (commercial.SubmissionPackage, error) {
	if errors.Is(err, commercial.ErrNotFound) {
		return commercial.SubmissionPackage{}, commercial.ErrPackageNotFound
	}
	if err != nil {
		return commercial.SubmissionPackage{}, err
	}
	return packageOf(row)
}

func packageOf(r sqlcgen.SubmissionPackage) (commercial.SubmissionPackage, error) {
	p := commercial.SubmissionPackage{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, Kind: string(r.Kind), Envelope: pg.FromText(r.Envelope), State: string(r.State),
		RequestedBy: r.RequestedBySubjectID, ArtifactIDs: r.ArtifactIds, NativeFileVersionIDs: r.NativeFileVersionIds, Rules: r.Rules,
		RulesSource: r.RulesSource, RulesHash: r.RulesHash, FailedCheckCount: failedCount(r.FailedCheckCount), ObjectKey: pg.FromText(r.ObjectKey),
		PackageHash: pg.FromText(r.PackageHash), SizeBytes: sizeOf(r.SizeBytes), Attempts: int(r.Attempts), NextAttemptAt: r.NextAttemptAt,
		FailureReason: pg.FromText(r.FailureReason), AssembledAt: fromTime(r.AssembledAt), RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt,
	}
	if len(r.Manifest) > 0 {
		if err := json.Unmarshal(r.Manifest, &p.Manifest); err != nil {
			return p, err
		}
	}
	if len(r.Checks) > 0 {
		if err := json.Unmarshal(r.Checks, &p.Checks); err != nil {
			return p, err
		}
	}
	return p, nil
}

func failedCount(v pgtype.Int4) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int32)
	return &n
}

func sizeOf(v pgtype.Int8) *int64 {
	if !v.Valid {
		return nil
	}
	return &v.Int64
}

func fromTime(v pgtype.Timestamptz) *time.Time {
	if !v.Valid {
		return nil
	}
	return &v.Time
}

func (s *PackageStore) Claim(ctx context.Context, lease time.Duration, limit int) ([]portcomm.PackageRef, error) {
	var rows []sqlcgen.ClaimSubmissionPackagesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimSubmissionPackages(ctx, sqlcgen.ClaimSubmissionPackagesParams{
			Batch: int32(limit), LeaseSeconds: int32(lease / time.Second), //nolint:gosec // a batch of one and a lease of minutes
		})
		return e
	})
	out := make([]portcomm.PackageRef, len(rows))
	for i, r := range rows {
		out[i] = portcomm.PackageRef{TenantID: r.TenantID, ID: r.PackageID}
	}
	return out, err
}

func (s *PackageStore) Sources(ctx context.Context, tenantID, tenderID uuid.UUID, artifactIDs, nativeIDs []uuid.UUID) ([]portcomm.SourceArtifact, []portcomm.SourceNative, error) {
	var arts []sqlcgen.ListPackageArtifactsRow
	var natives []sqlcgen.ListPackageNativeVersionsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		if arts, e = q.ListPackageArtifacts(ctx, sqlcgen.ListPackageArtifactsParams{TenantID: tenantID, TenderID: tenderID, Ids: pg.UUIDs(artifactIDs)}); e != nil {
			return e
		}
		natives, e = q.ListPackageNativeVersions(ctx, sqlcgen.ListPackageNativeVersionsParams{TenantID: tenantID, TenderID: tenderID, Ids: pg.UUIDs(nativeIDs)})
		return e
	})
	sa := make([]portcomm.SourceArtifact, len(arts))
	for i, a := range arts {
		sa[i] = portcomm.SourceArtifact{ID: a.ID, DeliverableKey: a.DeliverableKey, Title: a.Title, SealedObjectKey: a.SealedObjectKey, SealedHash: a.SealedHash}
	}
	sn := make([]portcomm.SourceNative, len(natives))
	for i, n := range natives {
		sn[i] = portcomm.SourceNative{ID: n.ID, DeliverableKey: n.DeliverableKey, Title: n.Title, ObjectKey: n.ObjectKey, ContentHash: n.ContentHash, FileName: n.FileName,
			Stored: envelope.StoredFile{TenantID: tenantID, ObjectKey: n.ObjectKey, ObjectVersionID: n.ObjectVersionID, WrappedKey: n.WrappedDataKey,
				BoundRowID: n.BoundVersionID, Size: n.SizeBytes, SHA256: n.ContentHash}}
	}
	return sa, sn, err
}

func (s *PackageStore) UncleanFileStates(ctx context.Context, tenantID uuid.UUID, artifactIDs, nativeIDs []uuid.UUID) ([]string, error) {
	var states []string
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		states, e = q.ListUncleanPackageFiles(ctx, sqlcgen.ListUncleanPackageFilesParams{TenantID: tenantID,
			NativeIds: pg.UUIDs(nativeIDs), ArtifactIds: pg.UUIDs(artifactIDs)})
		return e
	})
	return states, err
}

func (s *PackageStore) NativeVersionsOK(ctx context.Context, tenantID, tenderID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	_, natives, err := s.Sources(ctx, tenantID, tenderID, nil, ids)
	out := make([]uuid.UUID, len(natives))
	for i, n := range natives {
		out[i] = n.ID
	}
	return out, err
}

func (s *PackageStore) ClientReference(ctx context.Context, tenantID, tenderID uuid.UUID) (string, error) {
	var ref string
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ref, e = q.GetTenderClientReference(ctx, sqlcgen.GetTenderClientReferenceParams{TenantID: tenantID, ID: tenderID})
		return e
	})
	return ref, err
}

func (s *PackageStore) RecordAssembled(ctx context.Context, tenantID, packageID uuid.UUID, a portcomm.Assembled) (bool, error) {
	manifest, err := json.Marshal(emptyIfNil(a.Manifest))
	if err != nil {
		return false, err
	}
	checks, err := json.Marshal(emptyIfNil(a.Checks))
	if err != nil {
		return false, err
	}
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.RecordPackageAssembled(ctx, sqlcgen.RecordPackageAssembledParams{
			Manifest: manifest, Checks: checks, FailedCheckCount: pgtype.Int4{Int32: int32(a.Failed), Valid: true}, //nolint:gosec // a count of checks
			ObjectKey: pgtype.Text{String: a.ObjectKey, Valid: true}, PackageHash: pgtype.Text{String: a.PackageHash, Valid: true},
			SizeBytes: pgtype.Int8{Int64: a.SizeBytes, Valid: true}, TenantID: tenantID, ID: packageID,
		})
		return e
	})
	if errors.Is(err, commercial.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func emptyIfNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

func (s *PackageStore) RecordAttemptFailed(ctx context.Context, tenantID, packageID uuid.UUID, next time.Time, giveUp bool, reason string) (string, error) {
	var row sqlcgen.RecordPackageAttemptFailedRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.RecordPackageAttemptFailed(ctx, sqlcgen.RecordPackageAttemptFailedParams{
			NextAttemptAt: next, GiveUp: giveUp, FailureReason: pgtype.Text{String: reason, Valid: giveUp}, TenantID: tenantID, ID: packageID,
		})
		return e
	})
	if errors.Is(err, commercial.ErrNotFound) {
		return "", nil
	}
	return string(row.State), err
}

// OfferPackage reads a package for the record that names it. A package of another Tender is read like any other; the
// service compares its Tender (§7.4.15 step 9).
func (s *PackageStore) OfferPackage(ctx context.Context, tenantID, packageID uuid.UUID) (portcomm.OfferPackage, error) {
	p, err := s.Package(ctx, tenantID, packageID)
	if err != nil {
		return portcomm.OfferPackage{}, err
	}
	out := portcomm.OfferPackage{
		ID: p.ID, TenderID: p.TenderID, Kind: p.Kind, Envelope: p.Envelope, ArtifactIDs: p.ArtifactIDs, Assembled: p.State == commercial.PackageAssembled,
		RulesHash: p.RulesHash, ObjectKeys: p.ObjectKeys(),
	}
	if p.PackageHash != nil {
		out.Hash = *p.PackageHash
	}
	if p.FailedCheckCount != nil {
		out.Failed = *p.FailedCheckCount
	}
	return out, nil
}
