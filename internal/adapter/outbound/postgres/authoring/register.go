package authoring

import (
	"context"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

func (s *Store) Gaps(ctx context.Context, tenantID, tenderID uuid.UUID, f portauth.GapFilter) ([]authoring.Gap, error) {
	p := sqlcgen.ListGapsByTenderParams{
		TenantID: tenantID, TenderID: tenderID, AfterID: f.After, SectionID: pg.UUID(f.SectionID), OpenOnly: f.OpenOnly,
		PageSize: int32(f.Limit), //nolint:gosec // a page size of at most 201
	}
	if f.State != nil {
		p.State = sqlcgen.NullGapState{GapState: sqlcgen.GapState(*f.State), Valid: true}
	}
	if f.Source != nil {
		p.Source = sqlcgen.NullGapSource{GapSource: sqlcgen.GapSource(*f.Source), Valid: true}
	}
	var rows []sqlcgen.Gap
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListGapsByTender(ctx, p)
		return e
	})
	return mapAll(rows, gap), err
}

func (s *Store) SubmissionGaps(ctx context.Context, tenantID, tenderID uuid.UUID) ([]portauth.OpenGap, error) {
	var rows []sqlcgen.ListOpenGapsForSubmissionRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListOpenGapsForSubmission(ctx, sqlcgen.ListOpenGapsForSubmissionParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	return mapAll(rows, func(r sqlcgen.ListOpenGapsForSubmissionRow) portauth.OpenGap {
		return portauth.OpenGap{ID: r.ID, Source: authoring.GapSource(r.Source), SubjectKey: pg.FromText(r.SubjectKey)}
	}), err
}

func (s *Store) SubmissionItems(ctx context.Context, tenantID, tenderID uuid.UUID) ([]portauth.RegisterItem, error) {
	var rows []sqlcgen.ListUnresolvedClarificationItemsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListUnresolvedClarificationItems(ctx, sqlcgen.ListUnresolvedClarificationItemsParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	return mapAll(rows, func(r sqlcgen.ListUnresolvedClarificationItemsRow) portauth.RegisterItem {
		return portauth.RegisterItem{ID: r.ID, State: authoring.ClarificationState(r.State), Round: int(r.Round)}
	}), err
}

func (s *Store) Gap(ctx context.Context, tenantID, tenderID, gapID uuid.UUID) (authoring.Gap, error) {
	return s.oneGap(ctx, func(q *sqlcgen.Queries) (sqlcgen.Gap, error) {
		return q.GetGap(ctx, sqlcgen.GetGapParams{TenantID: tenantID, TenderID: tenderID, GapID: gapID})
	})
}

func (s *Store) AwaitGap(ctx context.Context, g authoring.Gap, itemID *uuid.UUID) (authoring.Gap, error) {
	out, err := s.oneGap(ctx, func(q *sqlcgen.Queries) (sqlcgen.Gap, error) {
		return q.MoveGapToAwaiting(ctx, sqlcgen.MoveGapToAwaitingParams{
			ClarificationItemID: pg.UUID(itemID), TenantID: g.TenantID, GapID: g.ID, RecordVersion: g.RecordVersion,
		})
	})
	if pgcommon.IsUniqueViolation(err) {
		return out, authoring.ErrItemLinked
	}
	return out, err
}

func (s *Store) ReopenGap(ctx context.Context, g authoring.Gap) (authoring.Gap, error) {
	return s.oneGap(ctx, func(q *sqlcgen.Queries) (sqlcgen.Gap, error) {
		return q.ReopenGap(ctx, sqlcgen.ReopenGapParams{TenantID: g.TenantID, GapID: g.ID, RecordVersion: g.RecordVersion})
	})
}

func (s *Store) AwaitingGapsOfItem(ctx context.Context, tenantID, itemID uuid.UUID) ([]authoring.Gap, error) {
	var rows []sqlcgen.Gap
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListAwaitingGapsOfItem(ctx, sqlcgen.ListAwaitingGapsOfItemParams{TenantID: tenantID, ItemID: pg.UUID(&itemID)})
		return e
	})
	return mapAll(rows, gap), err
}

func (s *Store) ClearGapLinks(ctx context.Context, tenantID, itemID uuid.UUID) ([]authoring.Gap, error) {
	var rows []sqlcgen.Gap
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		_, e := q.UnlinkClosedGapsOfItem(ctx, sqlcgen.UnlinkClosedGapsOfItemParams{TenantID: tenantID, ItemID: pg.UUID(&itemID)})
		if e != nil {
			return e
		}
		rows, e = q.ClearGapLinkOfItem(ctx, sqlcgen.ClearGapLinkOfItemParams{TenantID: tenantID, ItemID: pg.UUID(&itemID)})
		return e
	})
	return mapAll(rows, gap), err
}

func (s *Store) oneGap(ctx context.Context, fn func(*sqlcgen.Queries) (sqlcgen.Gap, error)) (authoring.Gap, error) {
	var row sqlcgen.Gap
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = fn(q)
		return e
	})
	return gap(row), err
}

func (s *Store) Clarifications(ctx context.Context, tenantID, tenderID uuid.UUID, f portauth.ClarificationFilter) ([]authoring.Clarification, error) {
	p := sqlcgen.ListClarificationItemsParams{
		TenantID: tenantID, TenderID: tenderID, AfterID: f.After, PackageID: pg.UUID(f.PackageID), VendorID: pg.UUID(f.VendorID),
		HideConfidential: f.HideConfidential, OpenOnly: f.OpenOnly,
		PageSize: int32(f.Limit), //nolint:gosec // a page size of at most 201
	}
	if f.State != nil {
		p.State = sqlcgen.NullClarificationState{ClarificationState: sqlcgen.ClarificationState(*f.State), Valid: true}
	}
	if f.Round != nil {
		p.Round.Int32, p.Round.Valid = int32(*f.Round), true //nolint:gosec // a round
	}
	if f.FromCounterparty != nil {
		p.FromCounterparty.Bool, p.FromCounterparty.Valid = *f.FromCounterparty, true
	}
	var rows []sqlcgen.ClarificationItem
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListClarificationItems(ctx, p)
		return e
	})
	return mapAll(rows, clarification), err
}

func (s *Store) Clarification(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (authoring.Clarification, error) {
	return s.oneItem(ctx, func(q *sqlcgen.Queries) (sqlcgen.ClarificationItem, error) {
		return q.GetClarificationItem(ctx, sqlcgen.GetClarificationItemParams{TenantID: tenantID, TenderID: tenderID, ItemID: itemID})
	})
}

func (s *Store) ClarificationChain(ctx context.Context, tenantID, itemID uuid.UUID) ([]authoring.ChainLink, error) {
	var rows []sqlcgen.ClarificationChainRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ClarificationChain(ctx, sqlcgen.ClarificationChainParams{TenantID: tenantID, ItemID: itemID})
		return e
	})
	return mapAll(rows, func(r sqlcgen.ClarificationChainRow) authoring.ChainLink {
		return authoring.ChainLink{ID: r.ID, State: authoring.ClarificationState(r.State), Round: int(r.Round), Confidential: r.Confidential}
	}), err
}

func (s *Store) InsertClarification(ctx context.Context, c authoring.Clarification) (authoring.Clarification, error) {
	return s.oneItem(ctx, func(q *sqlcgen.Queries) (sqlcgen.ClarificationItem, error) {
		return q.InsertClarificationItem(ctx, sqlcgen.InsertClarificationItemParams{
			ID: c.ID, TenantID: c.TenantID, TenderID: c.TenderID, StageID: pg.UUID(c.StageID), PackageID: pg.UUID(c.PackageID),
			VendorID: pg.UUID(c.VendorID), FromCounterparty: c.FromCounterparty, RaisedByDepartmentID: pg.UUID(c.RaisedByDepartmentID),
			Round: int32(c.Round), ParentItemID: pg.UUID(c.ParentItemID), State: sqlcgen.ClarificationState(c.State), //nolint:gosec // a round
			Reference: pg.Text(c.Reference), Confidential: c.Confidential, SourceDocumentVersionID: pg.UUID(c.SourceDocumentVersionID),
			IssuedAt: pg.Timestamp(c.IssuedAt), Protected: c.Protected, AuthoredBySubjectID: pg.UUID(c.AuthoredBySubjectID),
		})
	})
}

func (s *Store) EditClarification(ctx context.Context, c authoring.Clarification) (authoring.Clarification, error) {
	return s.oneItem(ctx, func(q *sqlcgen.Queries) (sqlcgen.ClarificationItem, error) {
		return q.EditDraftedClarificationItem(ctx, sqlcgen.EditDraftedClarificationItemParams{
			PackageID: pg.UUID(c.PackageID), VendorID: pg.UUID(c.VendorID), StageID: pg.UUID(c.StageID), Confidential: c.Confidential,
			Reference: pg.Text(c.Reference), Protected: c.Protected, TenantID: c.TenantID, ItemID: c.ID, RecordVersion: c.RecordVersion,
		})
	})
}

func (s *Store) AssessClarification(ctx context.Context, c authoring.Clarification) (authoring.Clarification, error) {
	return s.oneItem(ctx, func(q *sqlcgen.Queries) (sqlcgen.ClarificationItem, error) {
		return q.AssessClarificationItem(ctx, sqlcgen.AssessClarificationItemParams{
			Impact: impact(c.Impact), Reference: pg.Text(c.Reference), Protected: c.Protected, TenantID: c.TenantID, ItemID: c.ID,
			RecordVersion: c.RecordVersion,
		})
	})
}

func (s *Store) DeleteClarification(ctx context.Context, c authoring.Clarification) (bool, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.DeleteDraftedClarificationItem(ctx, sqlcgen.DeleteDraftedClarificationItemParams{
			TenantID: c.TenantID, ItemID: c.ID, RecordVersion: c.RecordVersion,
		})
		return e
	})
	// The keys are ON DELETE RESTRICT, which raises restrict_violation (23001), not the 23503 of IsForeignKeyViolation.
	if state := pgcommon.SQLState(err); state == "23001" || state == "23503" {
		return false, authoring.ErrReferenced
	}
	return n == 1, err
}

func (s *Store) IssueClarification(ctx context.Context, c authoring.Clarification, submissionID uuid.UUID, at time.Time, late bool) (authoring.Clarification, error) {
	return s.oneItem(ctx, func(q *sqlcgen.Queries) (sqlcgen.ClarificationItem, error) {
		return q.IssueClarificationItem(ctx, sqlcgen.IssueClarificationItemParams{
			IssuedAt: pg.Timestamp(&at), IssuedInSubmissionID: pg.UUID(&submissionID), Late: late, TenantID: c.TenantID, ItemID: c.ID,
			RecordVersion: c.RecordVersion,
		})
	})
}

func (s *Store) RespondClarification(ctx context.Context, c authoring.Clarification, at time.Time) (authoring.Clarification, error) {
	return s.oneItem(ctx, func(q *sqlcgen.Queries) (sqlcgen.ClarificationItem, error) {
		return q.RecordClarificationResponse(ctx, sqlcgen.RecordClarificationResponseParams{
			RespondedAt: pg.Timestamp(&at), Impact: impact(c.Impact), Protected: c.Protected, TenantID: c.TenantID, ItemID: c.ID,
			RecordVersion: c.RecordVersion,
		})
	})
}

func (s *Store) AcceptClarification(ctx context.Context, c authoring.Clarification) (authoring.Clarification, error) {
	return s.oneItem(ctx, func(q *sqlcgen.Queries) (sqlcgen.ClarificationItem, error) {
		return q.AcceptClarificationItem(ctx, sqlcgen.AcceptClarificationItemParams{
			Protected: c.Protected, TenantID: c.TenantID, ItemID: c.ID, RecordVersion: c.RecordVersion,
		})
	})
}

func (s *Store) FollowUpClarification(ctx context.Context, c authoring.Clarification) (authoring.Clarification, error) {
	return s.oneItem(ctx, func(q *sqlcgen.Queries) (sqlcgen.ClarificationItem, error) {
		return q.MarkClarificationFollowedUp(ctx, sqlcgen.MarkClarificationFollowedUpParams{
			TenantID: c.TenantID, ItemID: c.ID, RecordVersion: c.RecordVersion,
		})
	})
}

func (s *Store) MaxClarificationRound(ctx context.Context, tenantID, tenderID uuid.UUID, packageID *uuid.UUID) (int, error) {
	var n int32
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.MaxClarificationRound(ctx, sqlcgen.MaxClarificationRoundParams{TenantID: tenantID, TenderID: tenderID, PackageID: pg.UUID(packageID)})
		return e
	})
	return int(n), err
}

func (s *Store) SubmissionRecord(ctx context.Context, tenantID, submissionID uuid.UUID) (authoring.SubmissionRecord, error) {
	var r sqlcgen.GetSubmissionRecordRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		r, e = q.GetSubmissionRecord(ctx, sqlcgen.GetSubmissionRecordParams{TenantID: tenantID, SubmissionID: submissionID})
		return e
	})
	return authoring.SubmissionRecord{ID: r.ID, TenderID: r.TenderID, Kind: string(r.Kind), SentAt: r.SentAt}, err
}

func (s *Store) VendorExists(ctx context.Context, tenantID, vendorID uuid.UUID) (bool, error) {
	var ok bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ok, e = q.VendorCopyExists(ctx, sqlcgen.VendorCopyExistsParams{TenantID: tenantID, VendorID: vendorID})
		return e
	})
	return ok, err
}

func (s *Store) PackageOfTender(ctx context.Context, tenantID, tenderID, packageID uuid.UUID) (bool, error) {
	var ok bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ok, e = q.PackageOfTender(ctx, sqlcgen.PackageOfTenderParams{TenantID: tenantID, TenderID: tenderID, PackageID: packageID})
		return e
	})
	return ok, err
}

func (s *Store) StageOfTender(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (bool, error) {
	var ok bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ok, e = q.StageOfTender(ctx, sqlcgen.StageOfTenderParams{TenantID: tenantID, TenderID: tenderID, StageID: stageID})
		return e
	})
	return ok, err
}

func (s *Store) DocumentVersionOfTender(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (bool, error) {
	var ok bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ok, e = q.DocumentVersionOfTender(ctx, sqlcgen.DocumentVersionOfTenderParams{TenantID: tenantID, TenderID: pg.UUID(&tenderID), VersionID: versionID})
		return e
	})
	return ok, err
}

func (s *Store) oneItem(ctx context.Context, fn func(*sqlcgen.Queries) (sqlcgen.ClarificationItem, error)) (authoring.Clarification, error) {
	var row sqlcgen.ClarificationItem
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = fn(q)
		return e
	})
	return clarification(row), err
}

func impact(s *string) sqlcgen.NullClarificationImpact {
	if s == nil {
		return sqlcgen.NullClarificationImpact{}
	}
	return sqlcgen.NullClarificationImpact{ClarificationImpact: sqlcgen.ClarificationImpact(*s), Valid: true}
}

func clarification(r sqlcgen.ClarificationItem) authoring.Clarification {
	c := authoring.Clarification{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, StageID: pg.FromUUID(r.StageID), PackageID: pg.FromUUID(r.PackageID),
		VendorID: pg.FromUUID(r.VendorID), FromCounterparty: r.FromCounterparty, RaisedByDepartmentID: pg.FromUUID(r.RaisedByDepartmentID),
		Round: int(r.Round), ParentItemID: pg.FromUUID(r.ParentItemID), State: authoring.ClarificationState(r.State),
		Reference: pg.FromText(r.Reference), Confidential: r.Confidential, Late: r.Late,
		SourceDocumentVersionID: pg.FromUUID(r.SourceDocumentVersionID), IssuedInSubmissionID: pg.FromUUID(r.IssuedInSubmissionID),
		IssuedAt: pg.FromTimestamp(r.IssuedAt), RespondedAt: pg.FromTimestamp(r.RespondedAt), AcceptedAt: pg.FromTimestamp(r.AcceptedAt),
		Protected: r.Protected, AuthoredBySubjectID: pg.FromUUID(r.AuthoredBySubjectID), RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt,
	}
	if r.Impact.Valid {
		v := string(r.Impact.ClarificationImpact)
		c.Impact = &v
	}
	return c
}
