package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// ExtractionTrigger records the automatic extraction requests of §7.2.18 step 1.
type ExtractionTrigger struct {
	requests     portlc.Extractions
	entitlements port.EntitlementSource
	window       time.Duration
}

var _ portlc.ExtractionTrigger = (*ExtractionTrigger)(nil)

func NewExtractionTrigger(requests portlc.Extractions, ent port.EntitlementSource, window time.Duration) *ExtractionTrigger {
	return &ExtractionTrigger{requests: requests, entitlements: ent, window: window}
}

func (x *ExtractionTrigger) Allowed(ctx context.Context, tenantID uuid.UUID) bool {
	e, err := x.entitlements.Get(ctx, tenantID)
	return err != nil || e.Active()
}

func (x *ExtractionTrigger) Ask(ctx context.Context, tenantID, tenderID uuid.UUID) error {
	_, err := x.requests.Request(ctx, tenantID, tenderID, x.window)
	return err
}
