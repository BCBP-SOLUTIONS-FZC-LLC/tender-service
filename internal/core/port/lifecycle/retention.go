package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// PurgeDue is a Tender whose retention has ended (§19.2 step 1).
type PurgeDue struct {
	TenantID uuid.UUID
	TenderID uuid.UUID
}

// PurgeObjects are the object keys a Tender's rows name, by bucket (§19.2 step 2).
type PurgeObjects struct {
	Documents []string
	Sealed    []string
}

// RetentionStore serves the retention purge job under the retention purge role.
type RetentionStore interface {
	// DueForPurge lists up to limit Tenders whose terminal_at is older than their tenant's record_retention_years,
	// the oldest first.
	DueForPurge(ctx context.Context, limit int) ([]PurgeDue, error)
	// ObjectsOf reads the keys the Tender's rows name, the documents of its handovers included.
	ObjectsOf(ctx context.Context, tenantID, tenderID uuid.UUID) (PurgeObjects, error)
	// PurgeStillDue reports whether the Tender is due for purge under the tenant's current settings, without locking it.
	PurgeStillDue(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error)
	// Purge locks the Tender when it is still due and not locked by another transaction, then deletes its rows,
	// children first, in the caller's transaction. It returns the rows removed per table, and false when the Tender
	// is no longer due, is gone, or is locked.
	Purge(ctx context.Context, tenantID, tenderID uuid.UUID) (counts map[string]int64, purged bool, err error)
}

// PurgeBacklogStore reads how long the oldest Tender due for purge has been due (§19.2 rule 9), across tenants, under
// the system role.
type PurgeBacklogStore interface {
	// OldestPurgeDueAge is the time since the oldest Tender fell due for purge, or zero when none is due.
	OldestPurgeDueAge(ctx context.Context) (time.Duration, error)
}

// PurgeBacklogMetrics exports the age of the oldest Tender due for purge.
type PurgeBacklogMetrics interface {
	PurgeOldestDueAge(age time.Duration)
}
