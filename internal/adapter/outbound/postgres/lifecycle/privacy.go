package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

var (
	_ portlc.PrivacyStore       = (*Store)(nil)
	_ portlc.ErasureStore       = (*Store)(nil)
	_ portlc.SubjectAccessStore = (*Store)(nil)
)

func privacyRequest(r sqlcgen.PrivacyRequest) lifecycle.PrivacyRequest {
	out := lifecycle.PrivacyRequest{
		ID: r.ID, TenantID: r.TenantID, Kind: string(r.Kind), State: string(r.State), SubjectKind: string(r.SubjectKind),
		SubjectUserID: pg.FromUUID(r.SubjectUserID), ContactOwnerID: pg.FromUUID(r.ContactOwnerID), ContactEntryID: pg.FromUUID(r.ContactEntryID),
		TenderID: pg.FromUUID(r.TenderID), DocumentVersionID: pg.FromUUID(r.DocumentVersionID), LegalDeterminationRef: pg.FromText(r.LegalDeterminationRef),
		Reference: r.Reference, RequestedBy: r.RequestedBySubjectID, ExportObjectKey: pg.FromText(r.ExportObjectKey),
		ExportPlainHash: pg.FromText(r.ExportPlainHash),
		ExportExpiresAt: pg.FromTimestamp(r.ExportExpiresAt), CompletedAt: pg.FromTimestamp(r.CompletedAt), CreatedAt: r.CreatedAt,
	}
	if r.ExportPlainSize.Valid {
		out.ExportPlainSize = &r.ExportPlainSize.Int64
	}
	if r.ContactOwnerKind.Valid {
		k := string(r.ContactOwnerKind.PrivacyContactOwner)
		out.ContactOwnerKind = &k
	}
	if r.Basis.Valid {
		b := string(r.Basis.ErasureBasis)
		out.Basis = &b
	}
	if len(r.RowCounts) > 0 {
		_ = json.Unmarshal(r.RowCounts, &out.RowCounts)
	}
	return out
}

func requestResult(row sqlcgen.PrivacyRequest, err error) (lifecycle.PrivacyRequest, error) {
	if errors.Is(err, pgcommon.ErrNoRows) {
		return lifecycle.PrivacyRequest{}, lifecycle.ErrNotFound
	}
	if err != nil {
		return lifecycle.PrivacyRequest{}, fmt.Errorf("privacy request: %w", err)
	}
	return privacyRequest(row), nil
}

func (s *Store) InsertPrivacyRequest(ctx context.Context, r lifecycle.PrivacyRequest) (lifecycle.PrivacyRequest, error) {
	p := sqlcgen.InsertPrivacyRequestParams{
		ID: r.ID, TenantID: r.TenantID, Kind: sqlcgen.PrivacyRequestKind(r.Kind), SubjectKind: sqlcgen.PrivacySubjectKind(r.SubjectKind),
		SubjectUserID: pg.UUID(r.SubjectUserID), ContactOwnerID: pg.UUID(r.ContactOwnerID), ContactEntryID: pg.UUID(r.ContactEntryID),
		TenderID: pg.UUID(r.TenderID), DocumentVersionID: pg.UUID(r.DocumentVersionID), LegalDeterminationRef: pg.Text(r.LegalDeterminationRef),
		Reference: r.Reference, RequestedBySubjectID: r.RequestedBy,
	}
	if r.ContactOwnerKind != nil {
		p.ContactOwnerKind = sqlcgen.NullPrivacyContactOwner{PrivacyContactOwner: sqlcgen.PrivacyContactOwner(*r.ContactOwnerKind), Valid: true}
	}
	if r.Basis != nil {
		p.Basis = sqlcgen.NullErasureBasis{ErasureBasis: sqlcgen.ErasureBasis(*r.Basis), Valid: true}
	}
	var row sqlcgen.PrivacyRequest
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertPrivacyRequest(ctx, p)
		return e
	})
	return requestResult(row, err)
}

func (s *Store) PrivacyRequest(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.PrivacyRequest, error) {
	var row sqlcgen.PrivacyRequest
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetPrivacyRequest(ctx, sqlcgen.GetPrivacyRequestParams{TenantID: tenantID, ID: id})
		return e
	})
	return requestResult(row, err)
}

func (s *Store) UserKnown(ctx context.Context, tenantID, userID uuid.UUID) (bool, error) {
	var known bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		known, e = q.PrivacyUserKnown(ctx, sqlcgen.PrivacyUserKnownParams{TenantID: tenantID, UserID: userID})
		return e
	})
	return known, err
}

func (s *Store) TenderExists(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error) {
	exists, _, err := s.Exists(ctx, tenantID, tenderID)
	return exists, err
}

func (s *Store) HandoverExists(ctx context.Context, tenantID, handoverID uuid.UUID) (bool, error) {
	_, err := s.GetHandover(ctx, tenantID, handoverID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) VersionCited(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (cited, found bool, err error) {
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		cited, e = q.PrivacyVersionCited(ctx, sqlcgen.PrivacyVersionCitedParams{TenantID: tenantID, TenderID: pg.UUID(&tenderID), ID: versionID})
		return e
	})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return false, false, nil
	}
	return cited, err == nil, err
}

func (s *Store) ClaimPrivacyRequests(ctx context.Context, kind string, limit int, lease time.Duration) ([]portlc.PrivacyClaim, error) {
	var rows []sqlcgen.ClaimPrivacyRequestsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimPrivacyRequests(ctx, sqlcgen.ClaimPrivacyRequestsParams{
			Kind: sqlcgen.PrivacyRequestKind(kind), Batch: int32(limit), LeaseSeconds: int32(lease.Seconds()), //nolint:gosec // a configured batch and lease
		})
		return e
	})
	out := make([]portlc.PrivacyClaim, len(rows))
	for i, r := range rows {
		out[i] = portlc.PrivacyClaim{TenantID: r.TenantID, RequestID: r.RequestID}
	}
	return out, err
}

func (s *Store) ClaimExpiredExports(ctx context.Context, limit int) ([]portlc.PrivacyClaim, error) {
	var rows []sqlcgen.ClaimExpiredPrivacyExportsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClaimExpiredPrivacyExports(ctx, int32(limit)) //nolint:gosec // a configured batch size
		return e
	})
	out := make([]portlc.PrivacyClaim, len(rows))
	for i, r := range rows {
		out[i] = portlc.PrivacyClaim{TenantID: r.TenantID, RequestID: r.RequestID}
	}
	return out, err
}

// authoredRows adapts the row type of each table's list query to the one shape the jobs read.
func authoredRows[T any](rows []T, err error, of func(T) lifecycle.AuthoredRow) ([]lifecycle.AuthoredRow, error) {
	out := make([]lifecycle.AuthoredRow, len(rows))
	for i, r := range rows {
		out[i] = of(r)
	}
	return out, err
}

func (s *Store) AuthoredPage(ctx context.Context, table string, tenantID, subjectID, after uuid.UUID, limit int) ([]lifecycle.AuthoredRow, error) {
	var out []lifecycle.AuthoredRow
	n := int32(limit) //nolint:gosec // a fixed page size
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var err error
		switch table {
		case lifecycle.TableComment:
			rows, e := q.ListAuthoredComments(ctx, sqlcgen.ListAuthoredCommentsParams{TenantID: tenantID, SubjectID: subjectID, AfterID: after, PageLimit: n})
			out, err = authoredRows(rows, e, func(r sqlcgen.ListAuthoredCommentsRow) lifecycle.AuthoredRow {
				return lifecycle.AuthoredRow{ID: r.ID, TenderID: &r.TenderID, Protected: r.Protected}
			})
		case lifecycle.TableGap:
			rows, e := q.ListAuthoredGaps(ctx, sqlcgen.ListAuthoredGapsParams{TenantID: tenantID, SubjectID: pg.UUID(&subjectID), AfterID: after, PageLimit: n})
			out, err = authoredRows(rows, e, func(r sqlcgen.ListAuthoredGapsRow) lifecycle.AuthoredRow {
				return lifecycle.AuthoredRow{ID: r.ID, TenderID: &r.TenderID, Protected: r.Protected}
			})
		case lifecycle.TablePostBidItem:
			rows, e := q.ListAuthoredPostBidItems(ctx, sqlcgen.ListAuthoredPostBidItemsParams{TenantID: tenantID, SubjectID: subjectID, AfterID: after, PageLimit: n})
			out, err = authoredRows(rows, e, func(r sqlcgen.ListAuthoredPostBidItemsRow) lifecycle.AuthoredRow {
				return lifecycle.AuthoredRow{ID: r.ID, TenderID: &r.TenderID, Protected: r.Protected}
			})
		case lifecycle.TableWaiver:
			rows, e := q.ListAuthoredWaivers(ctx, sqlcgen.ListAuthoredWaiversParams{TenantID: tenantID, SubjectID: subjectID, AfterID: after, PageLimit: n})
			out, err = authoredRows(rows, e, func(r sqlcgen.ListAuthoredWaiversRow) lifecycle.AuthoredRow {
				return lifecycle.AuthoredRow{ID: r.ID, Protected: r.Protected}
			})
		case lifecycle.TableClarification:
			rows, e := q.ListAuthoredClarifications(ctx, sqlcgen.ListAuthoredClarificationsParams{TenantID: tenantID, SubjectID: pg.UUID(&subjectID), AfterID: after, PageLimit: n})
			out, err = authoredRows(rows, e, func(r sqlcgen.ListAuthoredClarificationsRow) lifecycle.AuthoredRow {
				return lifecycle.AuthoredRow{ID: r.ID, TenderID: &r.TenderID, Protected: r.Protected}
			})
		case lifecycle.TableCompliance:
			rows, e := q.ListAuthoredComplianceItems(ctx, sqlcgen.ListAuthoredComplianceItemsParams{TenantID: tenantID, SubjectID: subjectID, AfterID: after, PageLimit: n})
			out, err = authoredRows(rows, e, func(r sqlcgen.ListAuthoredComplianceItemsRow) lifecycle.AuthoredRow {
				return lifecycle.AuthoredRow{ID: r.ID, TenderID: &r.TenderID, Protected: r.Protected}
			})
		case lifecycle.TableEntryText:
			rows, e := q.ListAuthoredEntryTexts(ctx, sqlcgen.ListAuthoredEntryTextsParams{TenantID: tenantID, SubjectID: subjectID, AfterID: after, PageLimit: n})
			out, err = authoredRows(rows, e, func(r sqlcgen.ListAuthoredEntryTextsRow) lifecycle.AuthoredRow {
				return lifecycle.AuthoredRow{ID: r.ID, TenderID: pg.FromUUID(r.TenderID), Protected: r.Protected}
			})
		case lifecycle.TableDecision:
			rows, e := q.ListAuthoredDecisions(ctx, sqlcgen.ListAuthoredDecisionsParams{TenantID: tenantID, SubjectID: subjectID, AfterID: after, PageLimit: n})
			out, err = authoredRows(rows, e, func(r sqlcgen.ListAuthoredDecisionsRow) lifecycle.AuthoredRow {
				return lifecycle.AuthoredRow{ID: r.ID, TenderID: &r.TenderID, Protected: r.Protected}
			})
		case lifecycle.TableResponse:
			rows, e := q.ListAuthoredResponses(ctx, sqlcgen.ListAuthoredResponsesParams{TenantID: tenantID, SubjectID: subjectID, AfterID: after, PageLimit: n})
			out, err = authoredRows(rows, e, func(r sqlcgen.ListAuthoredResponsesRow) lifecycle.AuthoredRow {
				return lifecycle.AuthoredRow{ID: r.ID, TenderID: &r.TenderID, Protected: r.Protected.String}
			})
		default:
			err = fmt.Errorf("privacy: %q holds no authored text", table)
		}
		return err
	})
	return out, err
}

func (s *Store) OldestPendingErasureAge(ctx context.Context) (time.Duration, error) {
	var seconds float64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		seconds, e = q.OldestPendingErasureAge(ctx)
		return e
	})
	return time.Duration(seconds * float64(time.Second)), err
}

func (s *Store) ReplaceProtected(ctx context.Context, table string, tenantID uuid.UUID, changes []lifecycle.RowChange) (int64, error) {
	var total int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		for _, c := range changes {
			var n int64
			var err error
			switch table {
			case lifecycle.TableComment:
				n, err = q.ReplaceCommentProtected(ctx, sqlcgen.ReplaceCommentProtectedParams{Next: c.New, TenantID: tenantID, ID: c.ID, Prev: c.Old})
			case lifecycle.TableGap:
				n, err = q.ReplaceGapProtected(ctx, sqlcgen.ReplaceGapProtectedParams{Next: c.New, TenantID: tenantID, ID: c.ID, Prev: c.Old})
			case lifecycle.TablePostBidItem:
				n, err = q.ReplacePostBidItemProtected(ctx, sqlcgen.ReplacePostBidItemProtectedParams{Next: c.New, TenantID: tenantID, ID: c.ID, Prev: c.Old})
			case lifecycle.TableWaiver:
				n, err = q.ReplaceWaiverProtected(ctx, sqlcgen.ReplaceWaiverProtectedParams{Next: c.New, TenantID: tenantID, ID: c.ID, Prev: c.Old})
			case lifecycle.TableClarification:
				n, err = q.ReplaceClarificationProtected(ctx, sqlcgen.ReplaceClarificationProtectedParams{Next: c.New, TenantID: tenantID, ID: c.ID, Prev: c.Old})
			case lifecycle.TableCompliance:
				n, err = q.ReplaceComplianceItemProtected(ctx, sqlcgen.ReplaceComplianceItemProtectedParams{Next: c.New, TenantID: tenantID, ID: c.ID, Prev: c.Old})
			case lifecycle.TableEntryText:
				n, err = q.ReplaceEntryTextProtected(ctx, sqlcgen.ReplaceEntryTextProtectedParams{Next: c.New, TenantID: tenantID, ID: c.ID, Prev: c.Old})
			default:
				err = fmt.Errorf("privacy: %q holds no authored text", table)
			}
			if err != nil {
				return err
			}
			total += n
		}
		return nil
	})
	return total, err
}

func (s *Store) Redact(ctx context.Context, table string, tenantID, subjectID uuid.UUID, limit int) (int64, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		switch table {
		case lifecycle.TableDecision:
			n, e = q.RedactDecisionRecords(ctx, sqlcgen.RedactDecisionRecordsParams{TenantID: tenantID, SubjectID: subjectID, PageLimit: int32(limit)}) //nolint:gosec // a fixed page size
		case lifecycle.TableResponse:
			n, e = q.RedactCounterpartyResponses(ctx, sqlcgen.RedactCounterpartyResponsesParams{TenantID: tenantID, SubjectID: subjectID, PageLimit: int32(limit)}) //nolint:gosec // a fixed page size
		default:
			e = fmt.Errorf("privacy: %q holds no redactable text", table)
		}
		return e
	})
	return n, err
}

func (s *Store) DeletePreferences(ctx context.Context, tenantID, userID uuid.UUID) (int64, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.DeleteDraftingPreferences(ctx, sqlcgen.DeleteDraftingPreferencesParams{TenantID: tenantID, UserID: userID})
		return e
	})
	return n, err
}

func (s *Store) DeleteDrafts(ctx context.Context, tenantID, userID uuid.UUID, limit int) (int64, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.DeleteSectionDrafts(ctx, sqlcgen.DeleteSectionDraftsParams{TenantID: tenantID, UserID: userID, PageLimit: int32(limit)}) //nolint:gosec // a fixed page size
		return e
	})
	return n, err
}

func (s *Store) LockTender(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	_, err := s.GetForUpdate(ctx, tenantID, tenderID)
	return err
}

func (s *Store) Complete(ctx context.Context, tenantID, id uuid.UUID, counts map[string]int64) (lifecycle.PrivacyRequest, bool, error) {
	raw, err := json.Marshal(counts)
	if err != nil {
		return lifecycle.PrivacyRequest{}, false, err
	}
	var row sqlcgen.PrivacyRequest
	err = s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.CompleteErasureRequest(ctx, sqlcgen.CompleteErasureRequestParams{RowCounts: raw, TenantID: tenantID, ID: id})
		return e
	})
	return completed(row, err)
}

func completed(row sqlcgen.PrivacyRequest, err error) (lifecycle.PrivacyRequest, bool, error) {
	if errors.Is(err, pgcommon.ErrNoRows) {
		return lifecycle.PrivacyRequest{}, false, nil
	}
	if err != nil {
		return lifecycle.PrivacyRequest{}, false, fmt.Errorf("privacy request: %w", err)
	}
	return privacyRequest(row), true, nil
}

func (s *Store) FirstEvidenceAt(ctx context.Context, tenantID, actorID uuid.UUID) (time.Time, bool, error) {
	var rows []time.Time
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.FirstEvidenceAt(ctx, sqlcgen.FirstEvidenceAtParams{TenantID: tenantID, ActorID: actorID})
		return e
	})
	if err != nil || len(rows) == 0 {
		return time.Time{}, false, err
	}
	return rows[0], true, nil
}

func (s *Store) EvidenceByActor(ctx context.Context, tenantID, actorID uuid.UUID, from, until, afterAt time.Time, afterID uuid.UUID, limit int) ([]portlc.EvidenceRef, error) {
	var rows []sqlcgen.ListEvidenceByActorRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListEvidenceByActor(ctx, sqlcgen.ListEvidenceByActorParams{
			TenantID: tenantID, ActorID: actorID, RangeFrom: from, RangeUntil: until, AfterAt: afterAt, AfterID: afterID, PageLimit: int32(limit), //nolint:gosec // a fixed page size
		})
		return e
	})
	out := make([]portlc.EvidenceRef, len(rows))
	for i, r := range rows {
		out[i] = portlc.EvidenceRef{ID: r.ID, OccurredAt: r.OccurredAt, ChainKey: r.ChainKey, Seq: r.Seq, EntryType: r.EntryType, Payload: r.Payload}
	}
	return out, err
}

func (s *Store) UploadedVersions(ctx context.Context, tenantID, actorID uuid.UUID, afterAt time.Time, afterID uuid.UUID, limit int) ([]portlc.UploadedVersion, error) {
	var rows []sqlcgen.ListUploadedVersionsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListUploadedVersions(ctx, sqlcgen.ListUploadedVersionsParams{
			TenantID: tenantID, ActorID: actorID, AfterAt: afterAt, AfterID: afterID, PageLimit: int32(limit), //nolint:gosec // a fixed page size
		})
		return e
	})
	out := make([]portlc.UploadedVersion, len(rows))
	for i, r := range rows {
		out[i] = portlc.UploadedVersion{EntryID: r.EntryID, Recorded: r.Recorded, OccurredAt: r.OccurredAt, VersionID: r.VersionID, Name: pg.FromText(r.Name), TenderID: pg.FromUUID(r.TenderID)}
	}
	return out, err
}

func (s *Store) Preferences(ctx context.Context, tenantID, userID uuid.UUID) ([]portlc.Preference, error) {
	var rows []sqlcgen.ListDraftingPreferencesRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListDraftingPreferences(ctx, sqlcgen.ListDraftingPreferencesParams{TenantID: tenantID, UserID: userID})
		return e
	})
	out := make([]portlc.Preference, len(rows))
	for i, r := range rows {
		out[i] = portlc.Preference{Capability: r.Capability, Automation: r.Automation}
	}
	return out, err
}

func (s *Store) Restricted(ctx context.Context, tenantID uuid.UUID, tenderIDs []uuid.UUID) ([]uuid.UUID, error) {
	if len(tenderIDs) == 0 {
		return nil, nil
	}
	var ids []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ids, e = q.ListRestrictedOfTenders(ctx, sqlcgen.ListRestrictedOfTendersParams{TenantID: tenantID, Ids: pg.UUIDs(tenderIDs)})
		return e
	})
	return ids, err
}

func (s *Store) CompleteExport(ctx context.Context, tenantID, id uuid.UUID, objectKey string, plainSize int64, plainHash string, days int) (lifecycle.PrivacyRequest, bool, error) {
	var row sqlcgen.PrivacyRequest
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.CompleteSubjectAccessRequest(ctx, sqlcgen.CompleteSubjectAccessRequestParams{
			ExportObjectKey: pg.Text(&objectKey), ExportPlainSize: pgtype.Int8{Int64: plainSize, Valid: true}, ExportPlainHash: pg.Text(&plainHash),
			ExportDays: int32(days), TenantID: tenantID, ID: id, //nolint:gosec // a configured number of days
		})
		return e
	})
	return completed(row, err)
}

func (s *Store) ExpireExport(ctx context.Context, tenantID, id uuid.UUID) (bool, error) {
	var row sqlcgen.PrivacyRequest
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.ExpirePrivacyExport(ctx, sqlcgen.ExpirePrivacyExportParams{TenantID: tenantID, ID: id})
		return e
	})
	_, ok, err := completed(row, err)
	return ok, err
}
