package sealing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
)

var (
	_ portseal.SubmissionStore = (*Store)(nil)
	_ portseal.RestoreStore    = (*Store)(nil)
)

func (s *Store) InsertSubmission(ctx context.Context, r sealing.Submission) error {
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.InsertSubmissionSealed(ctx, sqlcgen.InsertSubmissionSealedParams{
			ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, Kind: sqlcgen.SubmissionKind(r.Kind), Channel: sqlcgen.SubmissionChannel(r.Channel),
			SentAt: r.SentAt, IssuedBySubjectID: r.IssuedBy, Envelope: pg.Text(r.Envelope), SubmissionGroupID: pg.UUID(r.GroupID),
			RevisesSubmissionID: pg.UUID(r.RevisesID), CorrectsSubmissionID: pg.UUID(r.CorrectsID), PackageID: pg.UUID(r.PackageID),
			AboutDocumentVersionID: pg.UUID(r.AboutDocumentVersionID), ProofDocumentVersionID: pg.UUID(r.ProofDocumentVersionID),
			ProofKind: pg.Text(r.ProofKind), IncludedArtifactIds: pg.UUIDs(r.IncludedArtifactIDs), SubmissionPackageID: pg.UUID(r.SubmissionPackageID),
			SubmissionPackageHash: pg.Text(r.SubmissionPackageHash), SealedObjectKey: r.SealedObjectKey, SealedHash: r.SealedHash,
			SealKeyVersion: int32(r.SealKeyVersion), SealedAt: r.SealedAt, Source: r.Source, //nolint:gosec // a key version
			SealVersion: int32(r.SealVersion), TsaProfile: r.TSAProfile, //nolint:gosec // a format version
		})
	})
	if pgcommon.IsUniqueViolation(err) {
		return sealing.ErrAlreadyCorrected
	}
	return err
}

func (s *Store) Submission(ctx context.Context, tenantID, id uuid.UUID) (sealing.Submission, error) {
	var out sealing.Submission
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.GetSubmission(ctx, sqlcgen.GetSubmissionParams{TenantID: tenantID, ID: id})
		if err != nil {
			return err
		}
		out = submission(sqlcgen.ListSubmissionsWithSealRow(row))
		return nil
	})
	return out, err
}

func (s *Store) Submissions(ctx context.Context, tenantID, tenderID uuid.UUID, f sealing.SubmissionFilter) ([]sealing.Submission, error) {
	p := sqlcgen.ListSubmissionsWithSealParams{TenantID: tenantID, TenderID: tenderID, IncludeCorrected: f.IncludeCorrected,
		PageSize: int32(f.Limit), PackageID: pg.UUID(f.PackageID)} //nolint:gosec // a page size
	if f.Kind != nil {
		p.Kind = sqlcgen.NullSubmissionKind{SubmissionKind: sqlcgen.SubmissionKind(*f.Kind), Valid: true}
	}
	if f.After != nil {
		p.CursorSentAt = pg.Timestamp(&f.After.SentAt)
		p.CursorID = pg.UUID(&f.After.ID)
	}
	var out []sealing.Submission
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListSubmissionsWithSeal(ctx, p)
		for _, row := range rows {
			out = append(out, submission(row))
		}
		return err
	})
	return out, err
}

func (s *Store) CurrentEnvelopes(ctx context.Context, tenantID, tenderID uuid.UUID) ([]sealing.EnvelopeRecord, error) {
	var out []sealing.EnvelopeRecord
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListCurrentMainOfferRecords(ctx, sqlcgen.ListCurrentMainOfferRecordsParams{TenantID: tenantID, TenderID: tenderID})
		for _, r := range rows {
			if env, group := pg.FromText(r.Envelope), pg.FromUUID(r.SubmissionGroupID); env != nil && group != nil {
				out = append(out, sealing.EnvelopeRecord{ID: r.ID, Envelope: *env, GroupID: *group})
			}
		}
		return err
	})
	return out, err
}

func (s *Store) SealedArtifacts(ctx context.Context, tenantID, tenderID uuid.UUID, ids []uuid.UUID) ([]sealing.SealedArtifactRef, error) {
	var out []sealing.SealedArtifactRef
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListSealedArtifactsOfTender(ctx, sqlcgen.ListSealedArtifactsOfTenderParams{TenantID: tenantID, TenderID: tenderID,
			Ids: pg.UUIDs(ids)})
		for _, r := range rows {
			ref := sealing.SealedArtifactRef{ID: r.ID, DeliverableID: r.DeliverableID}
			if h := pg.FromText(r.SealedHash); h != nil {
				ref.SealedHash = *h
			}
			if r.SealedAt.Valid {
				ref.SealedAt = r.SealedAt.Time
			}
			out = append(out, ref)
		}
		return err
	})
	return out, err
}

func (s *Store) CurrentOfferRecords(ctx context.Context, tenantID, tenderID uuid.UUID) ([]sealing.OfferRecord, error) {
	var out []sealing.OfferRecord
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListCurrentOfferRecords(ctx, sqlcgen.ListCurrentOfferRecordsParams{TenantID: tenantID, TenderID: tenderID})
		for _, r := range rows {
			out = append(out, sealing.OfferRecord{ID: r.ID, Kind: sealing.SubmissionKind(r.Kind)})
		}
		return err
	})
	return out, err
}

func (s *Store) LatestRevisedOfferMake(ctx context.Context, tenantID, tenderID uuid.UUID, before *time.Time) (*time.Time, error) {
	var out *time.Time
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		at, err := q.GetLatestRevisedOfferMakeSealedAt(ctx, sqlcgen.GetLatestRevisedOfferMakeSealedAtParams{TenantID: tenantID, TenderID: tenderID, Before: pg.Timestamp(before)})
		if err == nil && at.Valid {
			out = &at.Time
		}
		return err
	})
	if errors.Is(err, sealing.ErrNotFound) {
		return nil, nil
	}
	return out, err
}

func (s *Store) DocumentVersions(ctx context.Context, tenantID, tenderID uuid.UUID, ids []uuid.UUID) ([]sealing.DocumentRef, error) {
	var out []sealing.DocumentRef
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListLiveDocumentVersionsOfTender(ctx, sqlcgen.ListLiveDocumentVersionsOfTenderParams{TenantID: tenantID,
			TenderID: pg.UUID(&tenderID), Ids: pg.UUIDs(ids)})
		for _, r := range rows {
			out = append(out, sealing.DocumentRef{ID: r.ID, Role: r.DocumentRole, ContentHash: r.ContentHash})
		}
		return err
	})
	return out, err
}

func (s *Store) ReturnablesHardStop(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	var on bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		on, e = q.GetReturnablesHardStop(ctx, tenantID)
		return e
	})
	if errors.Is(err, sealing.ErrNotFound) {
		return false, nil
	}
	return on, err
}

func submission(r sqlcgen.ListSubmissionsWithSealRow) sealing.Submission {
	return sealing.Submission{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, Kind: sealing.SubmissionKind(r.Kind), Channel: string(r.Channel), SentAt: r.SentAt,
		IssuedBy: r.IssuedBySubjectID, Envelope: pg.FromText(r.Envelope), GroupID: pg.FromUUID(r.SubmissionGroupID),
		RevisesID: pg.FromUUID(r.RevisesSubmissionID), CorrectsID: pg.FromUUID(r.CorrectsSubmissionID), PackageID: pg.FromUUID(r.PackageID),
		AboutDocumentVersionID: pg.FromUUID(r.AboutDocumentVersionID), ProofDocumentVersionID: pg.FromUUID(r.ProofDocumentVersionID),
		ProofKind: pg.FromText(r.ProofKind), IncludedArtifactIDs: r.IncludedArtifactIds, SubmissionPackageID: pg.FromUUID(r.SubmissionPackageID),
		SubmissionPackageHash: pg.FromText(r.SubmissionPackageHash), SealedObjectKey: r.SealedObjectKey, SealedHash: r.SealedHash,
		SealKeyVersion: int(r.SealKeyVersion), SealVersion: int(r.SealVersion), TSAProfile: r.TsaProfile, SealedAt: r.SealedAt, Source: r.Source, Corrected: r.Corrected, CreatedAt: r.CreatedAt,
	}
}

func (s *Store) SealedRowExists(ctx context.Context, tenantID uuid.UUID, table string, id uuid.UUID) (bool, error) {
	var present bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		switch table {
		case sealing.TableSubmission:
			present, e = q.SubmissionRowExists(ctx, sqlcgen.SubmissionRowExistsParams{TenantID: tenantID, ID: id})
		case sealing.TableArtifact:
			present, e = q.ArtifactRowExists(ctx, sqlcgen.ArtifactRowExistsParams{TenantID: tenantID, ID: id})
		default:
			e = fmt.Errorf("no sealed objects of table %q", table)
		}
		return e
	})
	return present, err
}

func (s *Store) MissingSubmissionReferences(ctx context.Context, r sealing.Submission) ([]string, error) {
	var row sqlcgen.SubmissionReferencesMissingRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.SubmissionReferencesMissing(ctx, sqlcgen.SubmissionReferencesMissingParams{
			TenantID: r.TenantID, TenderID: r.TenderID, ProofDocumentVersionID: pg.UUID(r.ProofDocumentVersionID),
			AboutDocumentVersionID: pg.UUID(r.AboutDocumentVersionID), CorrectsSubmissionID: pg.UUID(r.CorrectsID),
			SubmissionPackageID: pg.UUID(r.SubmissionPackageID),
		})
		return e
	})
	var missing []string
	for name, absent := range map[string]bool{"tender": row.TenderMissing, "proof_document_version": row.ProofMissing,
		"about_document_version": row.AboutMissing, "corrected_submission": row.CorrectsMissing,
		"submission_package": row.PackageMissing} {
		if absent {
			missing = append(missing, name)
		}
	}
	slices.Sort(missing)
	return missing, err
}
