package lifecycle

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

type BindingStore interface {
	Bindings(ctx context.Context, tenantID uuid.UUID) ([]lifecycle.Binding, error)
	Binding(ctx context.Context, tenantID, workflowID uuid.UUID) (lifecycle.Binding, error)
	UpsertBinding(ctx context.Context, id, tenantID uuid.UUID, b lifecycle.Binding) (lifecycle.Binding, error)
	DeleteBinding(ctx context.Context, tenantID, workflowID uuid.UUID) (bool, error)
}

type Workflow struct {
	ID               uuid.UUID
	PublishedVersion *uuid.UUID
}

// WorkflowCatalog reads workflows from the Definition Service with the caller's identity (§16.3).
type WorkflowCatalog interface {
	Workflow(ctx context.Context, caller identity.Identity, workflowID uuid.UUID) (Workflow, error)
}
