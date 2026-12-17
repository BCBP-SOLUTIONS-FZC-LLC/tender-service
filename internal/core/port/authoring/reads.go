package authoring

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
)

type DeliverableFilter struct {
	State        *authoring.DeliverableState
	StageID      *uuid.UUID
	DepartmentID *uuid.UUID
	PackageID    *uuid.UUID
	OwnerUserID  *uuid.UUID
	After        uuid.UUID
	Limit        int
}

// WorkCandidate is a Deliverable that may be on a caller's work list, with its Tender's title and restriction.
type WorkCandidate struct {
	authoring.Deliverable
	InstanceID  *uuid.UUID
	TenderTitle string
	Restricted  bool
}

// Waiver is a two-person rule waiver's id with its encrypted reason.
type Waiver struct {
	ID        uuid.UUID
	Protected string
}

// ReadStore holds the reads of §4.3 the module's projections use (§7.3.5, §7.3.11).
type ReadStore interface {
	Deliverables(ctx context.Context, tenantID, tenderID uuid.UUID, f DeliverableFilter) ([]authoring.Deliverable, error)
	Deliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error)
	DeliverablesOfStage(ctx context.Context, tenantID, stageID uuid.UUID) ([]authoring.Deliverable, error)
	SectionCounts(ctx context.Context, tenantID, tenderID uuid.UUID, deliverables []uuid.UUID) (map[uuid.UUID]map[authoring.SectionState]int, error)
	StageInstance(ctx context.Context, tenantID, stageID uuid.UUID) (*uuid.UUID, error)
	LiveRunID(ctx context.Context, tenantID, deliverableID uuid.UUID) (*uuid.UUID, error)
	// LiveArtifact is the Deliverable's newest artifact that is not voided, or nil when it has none.
	LiveArtifact(ctx context.Context, tenantID, deliverableID uuid.UUID) (*authoring.ArtifactSummary, error)
	LatestKTI(ctx context.Context, tenantID, tenderID uuid.UUID) (*uuid.UUID, error)
	// StaleSections counts, per Deliverable, the Sections written against an older extraction than latest.
	StaleSections(ctx context.Context, tenantID, tenderID, latest uuid.UUID) (map[uuid.UUID]int, error)
	Sections(ctx context.Context, tenantID, deliverableID uuid.UUID, afterPosition, limit int) ([]authoring.Section, error)
	Section(ctx context.Context, tenantID, tenderID, sectionID uuid.UUID) (authoring.Section, error)
	ContentVersionsByID(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]authoring.ContentVersion, error)
	OpenCommentCounts(ctx context.Context, tenantID uuid.UUID, sections []uuid.UUID) (map[uuid.UUID]int, error)
	OpenGapCounts(ctx context.Context, tenantID, tenderID uuid.UUID) (map[uuid.UUID]int, error)
	SectionsWithDraft(ctx context.Context, tenantID uuid.UUID, sections []uuid.UUID) (map[uuid.UUID]bool, error)
	// RemovedSources are the deleted, moved or purged versions among ids, oldest removal first then by id. A live version
	// and an id with no row are left out.
	RemovedSources(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]authoring.RemovedSource, error)
	Outcomes(ctx context.Context, tenantID, sectionID uuid.UUID, limit int) ([]authoring.ReviewOutcome, error)
	// Waivers are the waivers among ids that the tenant holds.
	Waivers(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]Waiver, error)
	TwoPersonRule(ctx context.Context, tenantID uuid.UUID) (bool, error)
	// EarlierActors are the authors of the Section's content versions and the actors of its outcomes below tier.
	EarlierActors(ctx context.Context, tenantID, sectionID uuid.UUID, tier authoring.Tier) ([]uuid.UUID, error)
	ContentVersions(ctx context.Context, tenantID, sectionID uuid.UUID, beforeNo, limit int) ([]authoring.ContentVersion, error)
	ContentVersion(ctx context.Context, tenantID, sectionID, versionID uuid.UUID) (authoring.ContentVersion, error)
	AwaitingByInstances(ctx context.Context, tenantID uuid.UUID, instances []uuid.UUID) ([]WorkCandidate, error)
	AwaitingByDepartments(ctx context.Context, tenantID uuid.UUID, departments []uuid.UUID, limit int) ([]WorkCandidate, error)
}
