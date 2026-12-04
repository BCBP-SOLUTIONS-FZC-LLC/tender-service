package authoring

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
)

// Store holds the rows of the module. A write that names a record version and matches no row
// answers authoring.ErrNotFound.
type Store interface {
	InsertDeliverable(ctx context.Context, d authoring.Deliverable) (authoring.Deliverable, error)
	InsertSection(ctx context.Context, s authoring.Section) (authoring.Section, error)
	InsertQuestion(ctx context.Context, q authoring.Question) error
	LockOpenDeliverablesOfStage(ctx context.Context, tenantID, stageID uuid.UUID) ([]authoring.Deliverable, error)
	LockSections(ctx context.Context, tenantID, deliverableID uuid.UUID) ([]authoring.Section, error)
	MoveDeliverable(ctx context.Context, d authoring.Deliverable, to authoring.DeliverableState) (authoring.Deliverable, error)
	MoveSection(ctx context.Context, s authoring.Section, to authoring.SectionState, tierReached authoring.Tier) (authoring.Section, error)
	DeleteDrafts(ctx context.Context, tenantID, deliverableID uuid.UUID) error
}
