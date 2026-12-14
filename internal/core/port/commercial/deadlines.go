package commercial

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// SecurityRef names a security record with its tenant, the keyset position of a claim page.
type SecurityRef struct {
	TenantID   uuid.UUID
	SecurityID uuid.UUID
}

// SecurityWarning is one due validity warning a claim returned: the security and the offset in days (§7.6.4 step 2).
type SecurityWarning struct {
	SecurityRef
	WarnDays int
}

// SecurityDeadlineStore serves the security deadline job (§7.6.4). The warning and coverage-gap claims are read only and
// page by security with the keyset, a nil after starting the first page. The expiry claim leases its securities to the run.
type SecurityDeadlineStore interface {
	ClaimWarnings(ctx context.Context, since, until time.Time, after *SecurityRef, limit int) ([]SecurityWarning, error)
	ClaimCoverageGaps(ctx context.Context, after *SecurityRef, limit int) ([]SecurityRef, error)
	ClaimExpiries(ctx context.Context, limit int, lease time.Duration) ([]SecurityRef, error)
	// Expire moves a claimed security to expired and clears its lease. A security that is no longer open, or whose
	// validity end is not before today (an ISO date), is not moved and answers false.
	Expire(ctx context.Context, tenantID, id uuid.UUID, today string) (bool, error)
}
