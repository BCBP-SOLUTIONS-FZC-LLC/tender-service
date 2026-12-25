package authoring

import (
	"context"
	"errors"

	"github.com/google/uuid"

	pg "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
)

func (s *Store) Deliverables(ctx context.Context, tenantID, tenderID uuid.UUID, f portauth.DeliverableFilter) ([]authoring.Deliverable, error) {
	p := sqlcgen.ListDeliverablesByTenderParams{
		TenantID: tenantID, TenderID: tenderID, AfterID: f.After, StageID: pg.UUID(f.StageID), DepartmentID: pg.UUID(f.DepartmentID),
		PackageID: pg.UUID(f.PackageID), OwnerUserID: pg.UUID(f.OwnerUserID), PageSize: int32(f.Limit), //nolint:gosec // bounded by the route
	}
	if f.State != nil {
		p.State = sqlcgen.NullDeliverableState{DeliverableState: sqlcgen.DeliverableState(*f.State), Valid: true}
	}
	var rows []sqlcgen.Deliverable
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListDeliverablesByTender(ctx, p)
		return e
	})
	return mapAll(rows, deliverable), err
}

func (s *Store) Deliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error) {
	var row sqlcgen.Deliverable
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetDeliverable(ctx, sqlcgen.GetDeliverableParams{TenantID: tenantID, TenderID: tenderID, DeliverableID: deliverableID})
		return e
	})
	return deliverable(row), err
}

func (s *Store) DeliverablesOfStage(ctx context.Context, tenantID, stageID uuid.UUID) ([]authoring.Deliverable, error) {
	var rows []sqlcgen.Deliverable
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListDeliverablesOfStage(ctx, sqlcgen.ListDeliverablesOfStageParams{TenantID: tenantID, StageID: stageID})
		return e
	})
	return mapAll(rows, deliverable), err
}

func (s *Store) SectionCounts(ctx context.Context, tenantID, tenderID uuid.UUID, deliverables []uuid.UUID) (map[uuid.UUID]map[authoring.SectionState]int, error) {
	var rows []sqlcgen.CountSectionsByDeliverableStateRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.CountSectionsByDeliverableState(ctx, sqlcgen.CountSectionsByDeliverableStateParams{
			TenantID: tenantID, TenderID: tenderID, DeliverableIds: pg.UUIDs(deliverables),
		})
		return e
	})
	out := map[uuid.UUID]map[authoring.SectionState]int{}
	for _, r := range rows {
		if out[r.DeliverableID] == nil {
			out[r.DeliverableID] = map[authoring.SectionState]int{}
		}
		out[r.DeliverableID][authoring.SectionState(r.State)] = int(r.SectionCount)
	}
	return out, err
}

func (s *Store) StageInstance(ctx context.Context, tenantID, stageID uuid.UUID) (*uuid.UUID, error) {
	var row sqlcgen.GetStageForDeliverableRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetStageForDeliverable(ctx, sqlcgen.GetStageForDeliverableParams{TenantID: tenantID, StageID: stageID})
		return e
	})
	return pg.FromUUID(row.WorkflowInstanceID), err
}

func (s *Store) LiveRunID(ctx context.Context, tenantID, deliverableID uuid.UUID) (*uuid.UUID, error) {
	var row sqlcgen.AutomationRun
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetLiveRunOfDeliverable(ctx, sqlcgen.GetLiveRunOfDeliverableParams{TenantID: tenantID, DeliverableID: deliverableID})
		return e
	})
	if errors.Is(err, authoring.ErrNotFound) {
		return nil, nil
	}
	return &row.ID, err
}

func (s *Store) LiveArtifact(ctx context.Context, tenantID, deliverableID uuid.UUID) (*authoring.ArtifactSummary, error) {
	var row sqlcgen.GetLiveArtifactOfDeliverableRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetLiveArtifactOfDeliverable(ctx, sqlcgen.GetLiveArtifactOfDeliverableParams{TenantID: tenantID, DeliverableID: deliverableID})
		return e
	})
	if errors.Is(err, authoring.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &authoring.ArtifactSummary{ID: row.ID, State: string(row.State), RenderedHash: row.RenderedHash, RenderedAt: row.CreatedAt}, nil
}

func (s *Store) LatestKTI(ctx context.Context, tenantID, tenderID uuid.UUID) (*uuid.UUID, error) {
	var row sqlcgen.AuthoringGetLatestKtiVersionRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.AuthoringGetLatestKtiVersion(ctx, sqlcgen.AuthoringGetLatestKtiVersionParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	if errors.Is(err, authoring.ErrNotFound) {
		return nil, nil
	}
	return &row.ID, err
}

func (s *Store) StaleSections(ctx context.Context, tenantID, tenderID, latest uuid.UUID) (map[uuid.UUID]int, error) {
	var rows []sqlcgen.ListStaleSectionsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListStaleSections(ctx, sqlcgen.ListStaleSectionsParams{TenantID: tenantID, TenderID: tenderID, LatestKtiVersionID: pg.UUID(&latest)})
		return e
	})
	out := map[uuid.UUID]int{}
	for _, r := range rows {
		out[r.DeliverableID]++
	}
	return out, err
}

func (s *Store) Sections(ctx context.Context, tenantID, deliverableID uuid.UUID, afterPosition, limit int) ([]authoring.Section, error) {
	var rows []sqlcgen.Section
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListSectionsByDeliverable(ctx, sqlcgen.ListSectionsByDeliverableParams{
			TenantID: tenantID, DeliverableID: deliverableID, AfterPosition: int32(afterPosition), PageSize: int32(limit), //nolint:gosec // bounded
		})
		return e
	})
	return mapAll(rows, section), err
}

func (s *Store) Section(ctx context.Context, tenantID, tenderID, sectionID uuid.UUID) (authoring.Section, error) {
	var row sqlcgen.Section
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetSection(ctx, sqlcgen.GetSectionParams{TenantID: tenantID, SectionID: sectionID, TenderID: tenderID})
		return e
	})
	return section(row), err
}

func (s *Store) ContentVersionsByID(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]authoring.ContentVersion, error) {
	out := map[uuid.UUID]authoring.ContentVersion{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []sqlcgen.ContentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListContentVersionsByIDs(ctx, sqlcgen.ListContentVersionsByIDsParams{TenantID: tenantID, Ids: pg.UUIDs(ids)})
		return e
	})
	for _, r := range rows {
		out[r.ID] = contentVersion(r)
	}
	return out, err
}

func (s *Store) OpenCommentCounts(ctx context.Context, tenantID uuid.UUID, sections []uuid.UUID) (map[uuid.UUID]int, error) {
	var rows []sqlcgen.CountOpenCommentsBySectionRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.CountOpenCommentsBySection(ctx, sqlcgen.CountOpenCommentsBySectionParams{TenantID: tenantID, SectionIds: pg.UUIDs(sections)})
		return e
	})
	out := map[uuid.UUID]int{}
	for _, r := range rows {
		out[r.SectionID] = int(r.OpenComments)
	}
	return out, err
}

func (s *Store) OpenGapCounts(ctx context.Context, tenantID, tenderID uuid.UUID) (map[uuid.UUID]int, error) {
	var rows []sqlcgen.CountOpenGapsBySectionRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.CountOpenGapsBySection(ctx, sqlcgen.CountOpenGapsBySectionParams{TenantID: tenantID, TenderID: tenderID})
		return e
	})
	out := map[uuid.UUID]int{}
	for _, r := range rows {
		if id := pg.FromUUID(r.SectionID); id != nil {
			out[*id] = int(r.OpenGaps)
		}
	}
	return out, err
}

func (s *Store) SectionsWithDraft(ctx context.Context, tenantID uuid.UUID, sections []uuid.UUID) (map[uuid.UUID]bool, error) {
	var ids []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ids, e = q.ListSectionsWithDraft(ctx, sqlcgen.ListSectionsWithDraftParams{TenantID: tenantID, SectionIds: pg.UUIDs(sections)})
		return e
	})
	out := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, err
}

func (s *Store) RemovedSources(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]authoring.RemovedSource, error) {
	var rows []sqlcgen.ListRemovedDocumentVersionsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListRemovedDocumentVersions(ctx, sqlcgen.ListRemovedDocumentVersionsParams{TenantID: tenantID, Ids: pg.UUIDs(ids)})
		return e
	})
	out := make([]authoring.RemovedSource, len(rows))
	for i, r := range rows {
		cause := authoring.SourceDeleted
		if r.DeletedReason.DocumentDeletedReason == sqlcgen.DocumentDeletedReasonMoved {
			cause = authoring.SourceMoved
		}
		out[i] = authoring.RemovedSource{DocumentVersionID: r.ID, Cause: cause, RemovedAt: r.DeletedAt.Time}
	}
	return out, err
}

func (s *Store) Outcomes(ctx context.Context, tenantID, sectionID uuid.UUID, limit int) ([]authoring.ReviewOutcome, error) {
	var rows []sqlcgen.ReviewOutcome
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListReviewOutcomesBySection(ctx, sqlcgen.ListReviewOutcomesBySectionParams{
			TenantID: tenantID, SectionID: sectionID, PageSize: int32(limit), //nolint:gosec // bounded
		})
		return e
	})
	return mapAll(rows, outcome), err
}

func (s *Store) Waivers(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]portauth.Waiver, error) {
	var rows []sqlcgen.ListTwoPersonRuleWaiversByIDsRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListTwoPersonRuleWaiversByIDs(ctx, sqlcgen.ListTwoPersonRuleWaiversByIDsParams{TenantID: tenantID, Ids: pg.UUIDs(ids)})
		return e
	})
	return mapAll(rows, func(r sqlcgen.ListTwoPersonRuleWaiversByIDsRow) portauth.Waiver {
		return portauth.Waiver{ID: r.ID, Protected: r.Protected}
	}), err
}

func (s *Store) TwoPersonRule(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	var on bool
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		on, e = q.GetTwoPersonRule(ctx, tenantID)
		return e
	})
	if errors.Is(err, authoring.ErrNotFound) {
		return true, nil
	}
	return on, err
}

func (s *Store) EarlierActors(ctx context.Context, tenantID, sectionID uuid.UUID, tier authoring.Tier) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		ids, e = q.ListEarlierActorsOfSection(ctx, sqlcgen.ListEarlierActorsOfSectionParams{Tenant: tenantID, Section: sectionID, Tier: int16(tier)})
		return e
	})
	return ids, err
}

func (s *Store) ContentVersions(ctx context.Context, tenantID, sectionID uuid.UUID, beforeNo, limit int) ([]authoring.ContentVersion, error) {
	var rows []sqlcgen.ContentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListContentVersions(ctx, sqlcgen.ListContentVersionsParams{
			TenantID: tenantID, SectionID: sectionID, BeforeVersionNo: int32(beforeNo), PageSize: int32(limit), //nolint:gosec // bounded
		})
		return e
	})
	return mapAll(rows, contentVersion), err
}

func (s *Store) ContentVersion(ctx context.Context, tenantID, sectionID, versionID uuid.UUID) (authoring.ContentVersion, error) {
	var row sqlcgen.ContentVersion
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		row, e = q.GetContentVersion(ctx, sqlcgen.GetContentVersionParams{TenantID: tenantID, SectionID: sectionID, ContentVersionID: versionID})
		return e
	})
	return contentVersion(row), err
}

func (s *Store) AwaitingByInstances(ctx context.Context, tenantID uuid.UUID, instances []uuid.UUID) ([]portauth.WorkCandidate, error) {
	if len(instances) == 0 {
		return nil, nil
	}
	var rows []sqlcgen.ListDeliverablesAwaitingByInstanceRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListDeliverablesAwaitingByInstance(ctx, sqlcgen.ListDeliverablesAwaitingByInstanceParams{TenantID: tenantID, InstanceIds: pg.UUIDs(instances)})
		return e
	})
	out := make([]portauth.WorkCandidate, 0, len(rows))
	for _, r := range rows {
		out = append(out, portauth.WorkCandidate{Deliverable: deliverable(r.Deliverable), InstanceID: pg.FromUUID(r.WorkflowInstanceID),
			TenderTitle: r.TenderTitle, Restricted: r.Restricted})
	}
	return out, err
}

func (s *Store) AwaitingByDepartments(ctx context.Context, tenantID uuid.UUID, departments []uuid.UUID, limit int) ([]portauth.WorkCandidate, error) {
	if len(departments) == 0 {
		return nil, nil
	}
	var rows []sqlcgen.ListDeliverablesAwaitingByDepartmentRow
	err := s.q(ctx, func(q *sqlcgen.Queries) error {
		var e error
		rows, e = q.ListDeliverablesAwaitingByDepartment(ctx, sqlcgen.ListDeliverablesAwaitingByDepartmentParams{
			TenantID: tenantID, DepartmentIds: pg.UUIDs(departments), PageSize: int32(limit), //nolint:gosec // bounded
		})
		return e
	})
	out := make([]portauth.WorkCandidate, 0, len(rows))
	for _, r := range rows {
		out = append(out, portauth.WorkCandidate{Deliverable: deliverable(r.Deliverable), TenderTitle: r.TenderTitle, Restricted: r.Restricted})
	}
	return out, err
}

func contentVersion(r sqlcgen.ContentVersion) authoring.ContentVersion {
	return authoring.ContentVersion{
		ID: r.ID, TenantID: r.TenantID, SectionID: r.SectionID, VersionNo: int(r.VersionNo), ObjectKey: r.ObjectKey,
		ContentHash: r.ContentHash, AuthorID: r.AuthorSubjectID, GenerationID: pg.FromText(r.GenerationID),
		GenerationSectionVersion: pg.FromText(r.GenerationSectionVersion), KTIVersionID: pg.FromUUID(r.KtiVersionID),
		CausedByCommentID: pg.FromUUID(r.CausedByCommentID), FileName: pg.FromText(r.FileName), MediaType: pg.FromText(r.MediaType),
		SizeBytes: pg.FromInt8(r.SizeBytes), CitedDocumentVersions: r.CitedDocumentVersionIds, CreatedAt: r.CreatedAt,
		ScanState: authoring.ScanState(r.ScanState.DocumentScanState), ScanEngine: pg.FromText(r.ScanEngine),
		ScanClearedAt: pg.FromTimestamp(r.ScanClearedAt), ScanCompletedAt: pg.FromTimestamp(r.ScanCompletedAt),
		ObjectVersionID: pg.FromText(r.ObjectVersionID), WrappedDataKey: pg.FromText(r.WrappedDataKey),
		DataKeyVersion: pg.FromInt4(r.DataKeyVersion), EncryptedAt: pg.FromTimestamp(r.EncryptedAt), BoundVersionID: pg.FromUUID(r.BoundVersionID),
		ScanReason: pg.FromText(r.ScanReason),
	}
}

func outcome(r sqlcgen.ReviewOutcome) authoring.ReviewOutcome {
	return authoring.ReviewOutcome{
		ID: r.ID, TenantID: r.TenantID, SectionID: r.SectionID, ContentVersionID: r.ContentVersionID, Tier: authoring.Tier(r.Tier),
		Approved: r.Approved, ActorID: r.ActorSubjectID, ReturnTargetNodeKey: pg.FromText(r.ReturnTargetNodeKey), CreatedAt: r.CreatedAt,
		TwoPersonRuleWaiverID: pg.FromUUID(r.TwoPersonRuleWaiverID),
	}
}
