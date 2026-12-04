package port

import (
	"context"

	"github.com/google/uuid"
)

// RiskRecompute computes a new Risk Profile version of a Tender whose inputs changed, after the change's transaction
// committed. A run that finds the inputs unchanged inserts nothing, and a Tender the computation cannot resolve is left
// for the risk reconciler (LLD §7.4.20 steps 4, 6 and 12). A caller holds it as an optional dependency: nil computes nothing.
type RiskRecompute interface {
	Recompute(ctx context.Context, tenantID, tenderID uuid.UUID) error
}
