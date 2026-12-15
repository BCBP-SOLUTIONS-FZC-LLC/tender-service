package commercial

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
)

// CopyStore holds the copy tables and the tenant's copy state row (§3.8, §6.3.3). Every call runs in the caller's
// transaction, which has the tenant set.
type CopyStore interface {
	// EnsureState inserts the tenant's state row when it has none.
	EnsureState(ctx context.Context, tenantID uuid.UUID) error
	// LockState locks the tenant's state row and reads it.
	LockState(ctx context.Context, tenantID uuid.UUID) (commercial.CopyState, error)
	// SetFirstEpoch sets both epochs of an empty copy.
	SetFirstEpoch(ctx context.Context, tenantID uuid.UUID, epoch int) error
	// RequestResync raises the wanted epoch and makes the resynchronisation due now.
	RequestResync(ctx context.Context, tenantID uuid.UUID, wantedEpoch int) error
	// Upsert writes the record under the epoch where the copy guards allow it.
	Upsert(ctx context.Context, tenantID uuid.UUID, epoch int, r commercial.CopyRecord) error
	// ClaimResyncs leases the tenants whose resynchronisation is due, at most batch of them.
	ClaimResyncs(ctx context.Context, batch int, lease time.Duration) ([]ResyncClaim, error)
	// ExtendResyncLease extends a claimed tenant's lease after a page of the records read.
	ExtendResyncLease(ctx context.Context, tenantID uuid.UUID, lease time.Duration) error
	// RetireBefore archives every client and vendor copy and withdraws every library version copy stored under an
	// epoch below the one given, because the records read no longer returned them.
	RetireBefore(ctx context.Context, tenantID uuid.UUID, epoch int) error
	// CompleteResync sets the epoch the copy is complete for and clears the lease.
	CompleteResync(ctx context.Context, tenantID uuid.UUID, target int, claimedAt time.Time) error
	// DeferResync counts a failed records read, schedules the next attempt with backoff and returns the attempts made.
	DeferResync(ctx context.Context, tenantID uuid.UUID) (int, error)
}

// ResyncClaim is one tenant the resynchronisation job leased.
type ResyncClaim struct {
	TenantID    uuid.UUID
	TargetEpoch int
	ClaimedAt   time.Time
}

// CopyCiter sets cited on the tenant-level document versions a copy row names, in the caller's transaction.
type CopyCiter interface {
	MarkTenantLevelCited(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) error
}

// RecordsPage is one page of the Company Records records read (§16.19).
type RecordsPage struct {
	Records    []commercial.CopyRecord
	NextCursor string
}

// RecordsSource reads every record of a tenant from the Company Records Service, page by page.
type RecordsSource interface {
	RecordsPage(ctx context.Context, tenantID uuid.UUID, cursor string) (RecordsPage, error)
}
