package authoring

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
)

func (s *Store) Draft(ctx context.Context, tenantID, sectionID uuid.UUID) (authoring.Draft, error) {
	var row sqlcgen.SectionDraft
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetSectionDraft(ctx, sqlcgen.GetSectionDraftParams{TenantID: tenantID, SectionID: sectionID})
		return e
	})
	return draft(row), err
}

func (s *Store) InsertDraft(ctx context.Context, d authoring.Draft) (authoring.Draft, bool, error) {
	var row sqlcgen.SectionDraft
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertSectionDraft(ctx, sqlcgen.InsertSectionDraftParams{
			TenantID: d.TenantID, SectionID: d.SectionID, SavedBySubjectID: d.SavedBy, Protected: d.Protected,
		})
		return e
	})
	if errors.Is(err, authoring.ErrNotFound) {
		return d, false, nil
	}
	return draft(row), err == nil, err
}

func (s *Store) UpdateDraft(ctx context.Context, d authoring.Draft) (authoring.Draft, error) {
	var row sqlcgen.SectionDraft
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.UpdateSectionDraft(ctx, sqlcgen.UpdateSectionDraftParams{
			SavedBySubjectID: d.SavedBy, Protected: d.Protected, TenantID: d.TenantID, SectionID: d.SectionID, RecordVersion: d.RecordVersion,
		})
		return e
	})
	return draft(row), err
}

func (s *Store) DeleteDraft(ctx context.Context, tenantID, sectionID uuid.UUID, recordVersion *int64) (bool, error) {
	var n int64
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		p := sqlcgen.DeleteSectionDraftParams{TenantID: tenantID, SectionID: sectionID}
		if recordVersion != nil {
			p.RecordVersion = pgtype.Int8{Int64: *recordVersion, Valid: true}
		}
		var e error
		n, e = q.DeleteSectionDraft(ctx, p)
		return e
	})
	return n > 0, err
}

func (s *Store) LockDeliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error) {
	var row sqlcgen.Deliverable
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.LockDeliverable(ctx, sqlcgen.LockDeliverableParams{TenantID: tenantID, TenderID: tenderID, DeliverableID: deliverableID})
		return e
	})
	return deliverable(row), err
}

func (s *Store) LockSection(ctx context.Context, tenantID, tenderID, sectionID uuid.UUID) (authoring.Section, error) {
	var row sqlcgen.Section
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.LockSection(ctx, sqlcgen.LockSectionParams{TenantID: tenantID, SectionID: sectionID, TenderID: tenderID})
		return e
	})
	return section(row), err
}

func (s *Store) NextVersionNo(ctx context.Context, tenantID, sectionID uuid.UUID) (int, error) {
	var n int32
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		n, e = q.NextContentVersionNo(ctx, sqlcgen.NextContentVersionNoParams{TenantID: tenantID, SectionID: sectionID})
		return e
	})
	return int(n), err
}

func (s *Store) KTIVersionOfTender(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (bool, error) {
	var found bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		found, e = q.KtiVersionOfTender(ctx, sqlcgen.KtiVersionOfTenderParams{TenantID: tenantID, TenderID: tenderID, ID: versionID})
		return e
	})
	return found, err
}

func (s *Store) SetUploadRecord(ctx context.Context, tenantID uuid.UUID, key, protected string) error {
	return s.q(ctx, func(q *sqlcgen.Queries) error {
		return q.SetUploadRecord(ctx, sqlcgen.SetUploadRecordParams{Protected: pg.Text(&protected), TenantID: tenantID, IdempotencyKey: key})
	})
}

func (s *Store) UploadRecord(ctx context.Context, tenantID, uploadID uuid.UUID) (string, error) {
	var t pgtype.Text
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		t, e = q.GetUploadRecord(ctx, sqlcgen.GetUploadRecordParams{TenantID: tenantID, UploadID: pg.UUID(&uploadID)})
		return e
	})
	return t.String, err
}

func (s *Store) InsertContentVersion(ctx context.Context, v authoring.ContentVersion) (authoring.ContentVersion, error) {
	var row sqlcgen.ContentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertContentVersion(ctx, sqlcgen.InsertContentVersionParams{
			ID: v.ID, TenantID: v.TenantID, SectionID: v.SectionID, VersionNo: int32(v.VersionNo), ObjectKey: v.ObjectKey, //nolint:gosec // a version number
			ContentHash: v.ContentHash, AuthorSubjectID: v.AuthorID, GenerationID: pg.Text(v.GenerationID),
			GenerationSectionVersion: pg.Text(v.GenerationSectionVersion), KtiVersionID: pg.UUID(v.KTIVersionID),
			CausedByCommentID: pg.UUID(v.CausedByCommentID), FileName: pg.Text(v.FileName), MediaType: pg.Text(v.MediaType),
			CitedDocumentVersionIds: pg.UUIDs(v.CitedDocumentVersions),
		})
		return e
	})
	return contentVersion(row), err
}

func (s *Store) RecordContent(ctx context.Context, sec authoring.Section, versionID uuid.UUID, to authoring.SectionState, tier authoring.Tier) (authoring.Section, error) {
	var row sqlcgen.Section
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.RecordSectionContent(ctx, sqlcgen.RecordSectionContentParams{
			ContentVersionID: pg.UUID(&versionID), NewState: sqlcgen.SectionState(to), NewTierReached: int16(tier),
			TenantID: sec.TenantID, SectionID: sec.ID, RecordVersion: sec.RecordVersion,
		})
		return e
	})
	return section(row), err
}

func (s *Store) OpenGap(ctx context.Context, tenantID, tenderID uuid.UUID, source authoring.GapSource, subject *string, sectionID *uuid.UUID) (authoring.Gap, error) {
	var row sqlcgen.Gap
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.FindOpenGapBySubject(ctx, sqlcgen.FindOpenGapBySubjectParams{
			TenantID: tenantID, TenderID: tenderID, Source: sqlcgen.GapSource(source), SubjectKey: pg.Text(subject), SectionID: pg.UUID(sectionID),
		})
		return e
	})
	return gap(row), err
}

func (s *Store) InsertGap(ctx context.Context, g authoring.Gap) (authoring.Gap, error) {
	var row sqlcgen.Gap
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.InsertGap(ctx, sqlcgen.InsertGapParams{
			ID: g.ID, TenantID: g.TenantID, TenderID: g.TenderID, Source: sqlcgen.GapSource(g.Source), SubjectKey: pg.Text(g.SubjectKey),
			SectionID: pg.UUID(g.SectionID), Protected: g.Protected,
		})
		return e
	})
	return gap(row), err
}

func (s *Store) CloseGap(ctx context.Context, g authoring.Gap, resolution authoring.GapResolution, by *uuid.UUID, protected *string) (authoring.Gap, error) {
	var row sqlcgen.Gap
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.CloseGap(ctx, sqlcgen.CloseGapParams{
			Resolution:        sqlcgen.NullGapResolution{GapResolution: sqlcgen.GapResolution(resolution), Valid: true},
			ClosedBySubjectID: pg.UUID(by), Protected: pg.Text(protected), TenantID: g.TenantID, GapID: g.ID, RecordVersion: g.RecordVersion,
		})
		return e
	})
	return gap(row), err
}

func (s *Store) OpenGapsOfSection(ctx context.Context, tenantID, sectionID uuid.UUID, source authoring.GapSource) ([]authoring.Gap, error) {
	var rows []sqlcgen.Gap
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListOpenGapsOfSection(ctx, sqlcgen.ListOpenGapsOfSectionParams{
			TenantID: tenantID, SectionID: pg.UUID(&sectionID), Source: sqlcgen.GapSource(source),
		})
		return e
	})
	return mapAll(rows, gap), err
}

func draft(r sqlcgen.SectionDraft) authoring.Draft {
	return authoring.Draft{
		TenantID: r.TenantID, SectionID: r.SectionID, SavedBy: r.SavedBySubjectID, Protected: r.Protected,
		RecordVersion: r.RecordVersion, UpdatedAt: r.UpdatedAt,
	}
}

func gap(r sqlcgen.Gap) authoring.Gap {
	g := authoring.Gap{
		ID: r.ID, TenantID: r.TenantID, TenderID: r.TenderID, Source: authoring.GapSource(r.Source), SubjectKey: pg.FromText(r.SubjectKey),
		SectionID: pg.FromUUID(r.SectionID), State: authoring.GapState(r.State), ClarificationItemID: pg.FromUUID(r.ClarificationItemID),
		ClosedBy: pg.FromUUID(r.ClosedBySubjectID), ClosedAt: pg.FromTimestamp(r.ClosedAt), Protected: r.Protected,
		RecordVersion: r.RecordVersion, CreatedAt: r.CreatedAt,
	}
	if r.Resolution.Valid {
		res := authoring.GapResolution(r.Resolution.GapResolution)
		g.Resolution = &res
	}
	return g
}
