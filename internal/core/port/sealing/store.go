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
	// RenderedOf reads the rendered artifact of each listed Deliverable that has one.
	RenderedOf(ctx context.Context, tenantID uuid.UUID, deliverableIDs []uuid.UUID) ([]sealing.Artifact, error)
	InsertRendered(ctx context.Context, a sealing.Artifact) (sealing.Artifact, error)
	// VoidRendered voids the Deliverable's rendered artifact and returns it; with none it answers sealing.ErrNotFound.
	VoidRendered(ctx context.Context, tenantID, deliverableID uuid.UUID) (sealing.Artifact, error)
	Artifact(ctx context.Context, tenantID, id uuid.UUID) (sealing.Artifact, error)
	// ArtifactForUpdate locks the artifact row (§10.2).
	ArtifactForUpdate(ctx context.Context, tenantID, id uuid.UUID) (sealing.Artifact, error)
	// Artifacts reads a page of the Deliverable's artifacts, newest first; after is the id of the last one read.
	Artifacts(ctx context.Context, tenantID, deliverableID uuid.UUID, state *sealing.ArtifactState, after *uuid.UUID, limit int) ([]sealing.Artifact, error)
	// SealArtifact seals a rendered artifact; MarkUnattached records a seal whose workflow step had moved.
	SealArtifact(ctx context.Context, tenantID, id uuid.UUID, seal sealing.ArtifactSeal) error
	MarkUnattached(ctx context.Context, tenantID, id uuid.UUID, seal sealing.ArtifactSeal) error
	// LatestSealedPriceDecision reads the Deliverable's sealed price decision of the offer round, or nil.
	LatestSealedPriceDecision(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID, round int) (*sealing.PriceDecisionRef, error)
	// SealedRevisedOfferMakes counts the Tender's sealed revised-offer decisions with outcome make.
	SealedRevisedOfferMakes(ctx context.Context, tenantID, tenderID uuid.UUID) (int, error)
}

// DecisionFilter narrows a Tender's decision list; After is the last decision of the previous page.
type DecisionFilter struct {
	Kind  *sealing.DecisionKind
	State *sealing.DecisionState
	After *sealing.Decision
	Limit int
}

// Ref names a claimed item with its tenant.
type Ref struct {
	TenantID uuid.UUID
	ID       uuid.UUID
}

// RateSource answers the rate that converts a currency into the settings' base currency, nil when there is none
// (§2.12.2).
type RateSource interface {
	Rate(ctx context.Context, s sealing.LimitSettings, currency string) (*sealing.ExchangeRate, error)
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
	LimitSettings(ctx context.Context, tenantID uuid.UUID) (sealing.LimitSettings, error)
	// ShareSettingsVersion share-locks the tenant's settings row, creating it when the tenant has none, and answers its
	// record version.
	ShareSettingsVersion(ctx context.Context, tenantID uuid.UUID) (int64, error)
	// FavourableAwardValue reads the contract value of the Tender's current award when it is favourable, or nil.
	FavourableAwardValue(ctx context.Context, tenantID, tenderID uuid.UUID) (*sealing.Money, error)
	// DecisionForUpdate locks the decision row and reads it with its slots.
	DecisionForUpdate(ctx context.Context, tenantID, id uuid.UUID) (sealing.Decision, error)
	// FillSlot fills an open slot and reports false when it was already filled.
	FillSlot(ctx context.Context, tenantID, decisionID uuid.UUID, slot sealing.Slot) (bool, error)
	// SealAwaiting seals an awaiting decision with the seal.
	SealAwaiting(ctx context.Context, tenantID, id uuid.UUID, seal sealing.Seal) error
	// SetStepCompleted records the confirmed completion of the decision's workflow step; a decision already completed
	// answers sealing.ErrNotFound.
	SetStepCompleted(ctx context.Context, tenantID, id uuid.UUID, at time.Time) error
	// SetStepTask stores the id of the open task the decider completes; it is set once and a later id is ignored.
	SetStepTask(ctx context.Context, tenantID, id, taskID uuid.UUID) error
	// ClaimStepRetries takes the sealed decisions whose step completion is not confirmed, across tenants, and holds each
	// for the lease (§7.4.9 step 8).
	ClaimStepRetries(ctx context.Context, lease time.Duration, batch int) ([]Ref, error)
	// WaitingOnMe reads a page of the open slots the caller matches, oldest decision first; After is the last item of
	// the previous page.
	WaitingOnMe(ctx context.Context, tenantID uuid.UUID, roles []string, departments map[uuid.UUID]string, after *sealing.WaitingItem,
		limit int) ([]sealing.WaitingItem, error)
	// CountWaitingOnMe counts the open slots the caller matches on Tenders that are not restricted.
	CountWaitingOnMe(ctx context.Context, tenantID uuid.UUID, roles []string, departments map[uuid.UUID]string) (int, error)
	// CurrentValidityRequest reads the current validity extension request of the Tender, or nil.
	CurrentValidityRequest(ctx context.Context, tenantID, tenderID uuid.UUID) (*sealing.ValidityRequest, error)
	// CurrentRevisedOfferRequest reads the id of the current revised-offer request of the Tender, or nil.
	CurrentRevisedOfferRequest(ctx context.Context, tenantID, tenderID uuid.UUID) (*uuid.UUID, error)
	// SealedRevisedOfferMakes counts the Tender's sealed revised-offer decisions with outcome make.
	SealedRevisedOfferMakes(ctx context.Context, tenantID, tenderID uuid.UUID) (int, error)
}
