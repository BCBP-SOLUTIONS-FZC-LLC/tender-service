package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

type FailureStore interface {
	Failures(ctx context.Context, tenantID uuid.UUID, f lifecycle.FailureFilter) ([]lifecycle.Failure, error)
	Failure(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Failure, error)
	LockFailure(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Failure, error)
	ResolveFailure(ctx context.Context, tenantID, id, by uuid.UUID, resolution string) (lifecycle.Failure, error)
	// PostponeFailure keeps an open record out of the job's claim for the duration.
	PostponeFailure(ctx context.Context, tenantID, id uuid.UUID, by time.Duration) error
	RestrictedTenders(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error)
	RearmStageCall(ctx context.Context, tenantID, stageID uuid.UUID) error
}

// FailureStat is the open terminal-failure records of one operation (§13.4 failed_operations).
type FailureStat struct {
	Operation string
	Open      int
	OldestAge time.Duration
}

// FailureGaugeStore reads the open terminal-failure records of every tenant by operation, under the system role.
type FailureGaugeStore interface {
	OpenFailureStats(ctx context.Context) ([]FailureStat, error)
}

// FailureGaugeMetrics exports the open terminal-failure records. An operation not in stats has none open.
type FailureGaugeMetrics interface {
	OpenFailures(stats []FailureStat)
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

// ResponseAnswerReplay makes the one attempt at the outside answer of a counterparty response that a Tender Admin's
// replay of its terminal failure asks for (§7.4.18 step 14, §7.1.30 step 4). It runs before the replay's transaction,
// because it calls the engine.
type ResponseAnswerReplay interface {
	ReplayAnswer(ctx context.Context, tenantID, responseID uuid.UUID) error
}

// PackageStates admits the Package of a replayed service Stage start (§7.1.30 step 4, §7.5.7 step 6). It runs in the
// replay's transaction, with the Tender locked.
type PackageStates interface {
	// TakeStage answers PACKAGE_STATE_INVALID unless the Package can take a Stage of the type now. With starts set the
	// replay inserts that Stage, and the Package moves as its causing step would have moved it.
	TakeStage(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID, stageType string, starts bool) error
}

// TenderPackages tells the Stage-level row of Vendor Bid Evaluation whether a Package of the Tender is still neither
// selected nor abandoned (§7.1.25 item 5). It runs in the caller's transaction, with the Tender locked.
type TenderPackages interface {
	AnyPackageOpen(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error)
}
