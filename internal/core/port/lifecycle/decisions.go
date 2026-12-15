package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// DecisionMove names a sealed decision whose Tender and Stage moves the lifecycle module applies (§7.4.5).
type DecisionMove struct {
	DecisionID uuid.UUID
	Kind       string
	Outcome    string
	// OfferValidUntil is the new offer validity end of an accepted validity extension.
	OfferValidUntil *time.Time
	// PackageID is the Package a vendor selection names; its evaluation Stage moves to selected.
	PackageID *uuid.UUID
	// SubmissionDeadline is the new submission deadline of a revised offer the company makes.
	SubmissionDeadline *time.Time
	// ReasonCategory is the decision's reason category, which the outcome record of a closing decision keeps (§7.6.12 rule 5).
	ReasonCategory *string
	// Holders are the users TenderDeadlineMoved names on a restricted Tender, read before the transaction (§6.2.3.1).
	Holders []uuid.UUID
}

// DecisionMoves applies a sealed decision's moves in the sealing transaction, which already holds the Tender row
// lock, and counts the Tenders that count toward the concurrent-Tender limit (§7.4.4, §7.4.5).
type DecisionMoves interface {
	ApplyDecision(ctx context.Context, id identity.Identity, cur lifecycle.Tender, m DecisionMove) error
	CountTowardLimit(ctx context.Context, tenantID uuid.UUID) (int, error)
}

// DecisionSteps reports whether a decision holds a step of a Stage, which the generic step routes refuse (§7.1.24 step 3).
type DecisionSteps interface {
	// StepDecided is true when a decision of the Stage that is not cancelled names the step key.
	StepDecided(ctx context.Context, tenantID, tenderID, stageID uuid.UUID, stepKey string) (bool, error)
}
