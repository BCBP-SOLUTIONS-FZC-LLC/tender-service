package consumer

import (
	"context"

	"github.com/google/uuid"
)

// RiskTrigger computes a Risk Profile version of a Tender; it reports whether it inserted one.
type RiskTrigger interface {
	RiskRecompute(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error)
}

// RiskCompletionHandlers are the Sealing handlers of the llm_generation queue: a Risk Profile version is computed once the
// extraction's Key Tender Information version has committed (§6.2.4.7, §7.4.20 step 12). A failure is logged by the
// dispatcher and left to the risk reconciler.
func RiskCompletionHandlers(r RiskTrigger) map[string][]Handler {
	return map[string][]Handler{"ExtractionCompleted": {{
		After: func(ctx context.Context, ev Event, _ any) error {
			in, err := Decode[completedEvent](ev)
			if err != nil || in.TenderID == nil || ev.TenantID == uuid.Nil {
				return err
			}
			_, err = r.RiskRecompute(ctx, ev.TenantID, *in.TenderID)
			return err
		},
	}}}
}
