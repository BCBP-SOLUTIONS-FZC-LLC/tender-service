package lifecycle

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// ResponseMove names a counterparty response whose Tender and Stage moves the lifecycle module applies (§7.4.18
// steps 7 to 9).
type ResponseMove struct {
	ResponseID uuid.UUID
	Kind       string
	Favourable *bool
	// AwardKind is the kind of an award response; a conditional award moves nothing (§7.4.18 step 8).
	AwardKind *string
	// ReasonCategory is the response's reason category, and Award the award response's facts, which the outcome record
	// keeps (§7.6.12 rules 5 and 6). Award is nil for every kind but an award.
	ReasonCategory *string
	Award          *lifecycle.AwardFacts
	// Holders are the users TenderWon and TenderLost name on a restricted Tender, read before the transaction (§6.2.3.1).
	Holders []uuid.UUID
}

// ResponseMoves applies a response's moves in the recording transaction, which already holds the Tender row lock, and
// reads the engine instances the outside answer looks at (§7.4.18).
type ResponseMoves interface {
	ApplyResponse(ctx context.Context, id identity.Identity, cur lifecycle.Tender, m ResponseMove) error
	// LiveInstances lists the engine instances of the Tender's live Stages.
	LiveInstances(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error)
}

// InstanceReader reads an engine instance with the nodes of its open tasks; WorkflowEngine reads it so.
type InstanceReader interface {
	Instance(ctx context.Context, tenantID, instanceID uuid.UUID) (Instance, error)
}

// NodeCompleter posts the outside answer to a receive node of an instance with the caller's identity (§7.4.18 step 12).
type NodeCompleter interface {
	CompleteNode(ctx context.Context, caller identity.Identity, instanceID uuid.UUID, nodeKey string, variables map[string]any, key string) error
}
