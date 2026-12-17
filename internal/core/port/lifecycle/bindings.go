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

// Node is a human task of a published workflow version. Tier is prepare, review, approve or
// participation, or empty for a node that serves no tier (§16.2.2).
//
// Successors are the keys of the steps that follow on the forward flow, which can include an automatic step or a
// receive step the node list does not carry.
type Node struct {
	Key          string
	DepartmentID *uuid.UUID
	Tier         string
	Successors   []string
}

// WorkflowCatalog reads workflows from the Definition Service with the caller's identity (§16.2.2).
type WorkflowCatalog interface {
	Workflow(ctx context.Context, caller identity.Identity, workflowID uuid.UUID) (Workflow, error)
	Nodes(ctx context.Context, caller identity.Identity, workflowID, versionID uuid.UUID) ([]Node, error)
}
