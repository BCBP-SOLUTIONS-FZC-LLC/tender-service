package sealing

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

// RiskTender is what the computation reads of a Tender before it locks the row.
type RiskTender struct {
	State    string
	ClientID *uuid.UUID
}

// RiskStore holds the Risk Profile versions and the inputs a computation reads (§3.6, §7.4.20). A missing row answers
// sealing.ErrNotFound.
type RiskStore interface {
	LatestRisk(ctx context.Context, tenantID, tenderID uuid.UUID) (sealing.RiskProfile, error)
	RiskByVersion(ctx context.Context, tenantID, tenderID uuid.UUID, versionNo int) (sealing.RiskProfile, error)
	// RiskProfile is the reference of the version with the id.
	RiskProfile(ctx context.Context, tenantID, tenderID, id uuid.UUID) (sealing.RiskRef, error)
	// RiskVersions reads versions newest first, those below before when it is set.
	RiskVersions(ctx context.Context, tenantID, tenderID uuid.UUID, before *int, limit int) ([]sealing.RiskVersion, error)
	// InsertRisk inserts the version as the next of its Tender, which the caller has locked.
	InsertRisk(ctx context.Context, p sealing.RiskProfile) (sealing.RiskProfile, error)
	RiskTender(ctx context.Context, tenantID, tenderID uuid.UUID) (RiskTender, error)
	// LatestKeyVersion is the id of the Tender's latest Key Tender Information version.
	LatestKeyVersion(ctx context.Context, tenantID, tenderID uuid.UUID) (uuid.UUID, error)
	ContractPositions(ctx context.Context, tenantID uuid.UUID) ([]sealing.ContractPosition, error)
	ActiveDeviations(ctx context.Context, tenantID, tenderID uuid.UUID) ([]sealing.Deviation, error)
	// ClaimRiskChecks takes Assessing Tenders across tenants and holds each for the lease (§7.4.20 step 13).
	ClaimRiskChecks(ctx context.Context, lease time.Duration, batch int) ([]Ref, error)
	// OutcomeTenders names the Tenders of up to limit earlier outcomes with the same client, restricted ones left out.
	OutcomeTenders(ctx context.Context, tenantID, clientID uuid.UUID, limit int) ([]uuid.UUID, error)
}

// RiskScorer scores the factors of a rule set. The placeholder rule reads numeric bounds only; an assessment by a
// language model may replace it behind this port (§7.4.20 step 7).
type RiskScorer interface {
	Score(ctx context.Context, in sealing.RiskInputs) (sealing.RiskScore, error)
}
