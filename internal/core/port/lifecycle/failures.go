package lifecycle

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

type FailureStore interface {
	Failures(ctx context.Context, tenantID uuid.UUID, f lifecycle.FailureFilter) ([]lifecycle.Failure, error)
	Failure(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Failure, error)
	LockFailure(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Failure, error)
	ResolveFailure(ctx context.Context, tenantID, id, by uuid.UUID, resolution string) (lifecycle.Failure, error)
	RestrictedTenders(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error)
	RearmStageCall(ctx context.Context, tenantID, stageID uuid.UUID) error
}

// OperationReplay re-arms the retry of a failed operation that another module owns, for a Tender Admin's replay of its
// terminal failure (§7.1.30 step 4). It runs in the replay's transaction, with the failure's Tender locked.
type OperationReplay interface {
	Replay(ctx context.Context, tenantID, subjectID uuid.UUID) error
}

// DecisionStepReplay makes the one attempt at a sealed decision's step completion that a Tender Admin's replay of its
// terminal failure asks for (§7.4.9 step 10). It runs before the replay's transaction, because it calls the engine.
type DecisionStepReplay interface {
	ReplayStep(ctx context.Context, tenantID, decisionID uuid.UUID) error
}
