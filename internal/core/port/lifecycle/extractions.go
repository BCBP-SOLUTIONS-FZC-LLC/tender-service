package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"
)

type ExtractionClaim struct {
	TenantID  uuid.UUID
	TenderID  uuid.UUID
	DueAt     time.Time
	ClaimedAt time.Time
}

// Extractions holds the coalesced Key Tender Information extraction requests on the Tender row (§7.2.18).
// Every call but Claim runs inside the caller's transaction with the Tender locked.
type Extractions interface {
	// Request records a request and returns the time the coalesced call is due, no earlier than window after the last call.
	Request(ctx context.Context, tenantID, tenderID uuid.UUID, window time.Duration) (time.Time, error)
	// Due is the pending due time, or nil when no call is pending.
	Due(ctx context.Context, tenantID, tenderID uuid.UUID) (*time.Time, error)
	Claim(ctx context.Context, batch int, lease time.Duration) ([]ExtractionClaim, error)
	// Called records an accepted call; a request made since the claim keeps the extraction due.
	Called(ctx context.Context, tenantID, tenderID uuid.UUID, claimedAt time.Time, source *uuid.UUID, window time.Duration) error
	// Failed counts a failed call and moves the due time by base, doubled per earlier failure up to the cap;
	// it returns the failed calls so far.
	Failed(ctx context.Context, tenantID, tenderID uuid.UUID, base, cap time.Duration) (int, error)
	Clear(ctx context.Context, tenantID, tenderID uuid.UUID) error
	// Unanswered lists the Tenders whose last call is older than age with no version since and no open failure.
	Unanswered(ctx context.Context, batch int, age time.Duration) ([]ExtractionClaim, error)
}

// ExtractionTrigger asks for a coalesced extraction on behalf of an automatic trigger: accepting a Tender,
// an indexed version, or a version deleted or moved away (§7.2.18 step 1).
type ExtractionTrigger interface {
	// Allowed is read before the transaction: false for a read-only or suspended tenant. A failed
	// Entitlements read allows the request, because the extraction job checks the tenant again.
	Allowed(ctx context.Context, tenantID uuid.UUID) bool
	// Ask runs inside the caller's transaction with the Tender locked.
	Ask(ctx context.Context, tenantID, tenderID uuid.UUID) error
}
