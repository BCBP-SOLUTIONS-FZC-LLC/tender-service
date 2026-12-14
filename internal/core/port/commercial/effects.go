package commercial

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// SecurityEffects is the Commercial module's side of a sealed validity extension and of a letter of award. Each call
// runs in the caller's transaction, after the Tender row lock, and makes no peer call (LLD §7.6.5, §7.6.6, §10.2).
type SecurityEffects interface {
	// RequestBidBondExtensions moves every bid bond in status received, submitted or extended whose validity end falls
	// before the new offer validity date to extension_requested, with one SecurityRecordMoved each (§7.6.5 step 2).
	RequestBidBondExtensions(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID uuid.UUID,
		offerValidUntil time.Time) error
	// AwardSecurities inserts a requested record for each requirement, due the stated days after awardedOn, and marks
	// the Tender's bid bonds for release (§7.6.6 steps 2 to 4). awardedOn is an ISO date.
	AwardSecurities(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID uuid.UUID, awardedOn string,
		requirements []documents.PostAwardRequirement) error
}
