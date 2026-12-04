// Package sealing holds the ports of the Sealing and Decisions module.
package sealing

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

// ArtifactStore holds the artifact rows (§3.6). A missing row answers sealing.ErrNotFound.
type ArtifactStore interface {
	Rendered(ctx context.Context, tenantID, deliverableID uuid.UUID) (sealing.Artifact, error)
	InsertRendered(ctx context.Context, a sealing.Artifact) (sealing.Artifact, error)
	// VoidRendered voids the Deliverable's rendered artifact and returns it; with none it answers sealing.ErrNotFound.
	VoidRendered(ctx context.Context, tenantID, deliverableID uuid.UUID) (sealing.Artifact, error)
}

// DecisionFilter narrows a Tender's decision list; After is the last decision of the previous page.
type DecisionFilter struct {
	Kind  *sealing.DecisionKind
	State *sealing.DecisionState
	After *sealing.Decision
	Limit int
}

// DecisionStore holds the decision records and their approval slots (§3.6). A missing row answers sealing.ErrNotFound.
type DecisionStore interface {
	// InsertDecision inserts the decision and its slots; a second live bid or no-bid decision answers
	// sealing.ErrDecisionTaken.
	InsertDecision(ctx context.Context, d sealing.Decision) (sealing.Decision, error)
	Decision(ctx context.Context, tenantID, id uuid.UUID) (sealing.Decision, error)
	Decisions(ctx context.Context, tenantID, tenderID uuid.UUID, f DecisionFilter) ([]sealing.Decision, error)
	// CancelByAuthor cancels an awaiting decision its author took; any other answers sealing.ErrNotFound.
	CancelByAuthor(ctx context.Context, tenantID, id, by uuid.UUID, at time.Time) error
	// CancelOnClose cancels every awaiting decision of the Tender and returns their ids.
	CancelOnClose(ctx context.Context, tenantID, tenderID uuid.UUID, at time.Time) ([]uuid.UUID, error)
	LiveBidDecision(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error)
	LatestRiskProfile(ctx context.Context, tenantID, tenderID uuid.UUID) (*sealing.RiskRef, error)
	RiskProfile(ctx context.Context, tenantID, tenderID, id uuid.UUID) (sealing.RiskRef, error)
	ApprovalLimits(ctx context.Context, tenantID uuid.UUID) ([]sealing.ApprovalLimit, error)
	// DecisionForUpdate locks the decision row and reads it with its slots.
	DecisionForUpdate(ctx context.Context, tenantID, id uuid.UUID) (sealing.Decision, error)
	// FillSlot fills an open slot and reports false when it was already filled.
	FillSlot(ctx context.Context, tenantID, decisionID uuid.UUID, slot sealing.Slot) (bool, error)
	// SealAwaiting seals an awaiting decision with the seal.
	SealAwaiting(ctx context.Context, tenantID, id uuid.UUID, seal sealing.Seal) error
	// SetStepCompleted records the confirmed completion of the decision's workflow step; a decision already completed
	// answers sealing.ErrNotFound.
	SetStepCompleted(ctx context.Context, tenantID, id uuid.UUID, at time.Time) error
	// WaitingOnMe reads a page of the open slots the caller matches, oldest decision first; After is the last item of
	// the previous page.
	WaitingOnMe(ctx context.Context, tenantID uuid.UUID, roles []string, departments map[uuid.UUID]string, after *sealing.WaitingItem,
		limit int) ([]sealing.WaitingItem, error)
	// CountWaitingOnMe counts the open slots the caller matches on Tenders that are not restricted.
	CountWaitingOnMe(ctx context.Context, tenantID uuid.UUID, roles []string, departments map[uuid.UUID]string) (int, error)
	// CurrentValidityRequest reads the current validity extension request of the Tender, or nil.
	CurrentValidityRequest(ctx context.Context, tenantID, tenderID uuid.UUID) (*sealing.ValidityRequest, error)
}
