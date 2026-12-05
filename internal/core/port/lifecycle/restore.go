package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// LiveInstance is a Stage whose engine instance has not ended.
type LiveInstance struct {
	StageID    uuid.UUID
	InstanceID uuid.UUID
}

// RestoreStore serves the restore reconciliation job (§20.6).
type RestoreStore interface {
	// ClaimRestoreTenants pages the tenants whose chains changed at or after the restore point by tenant id.
	ClaimRestoreTenants(ctx context.Context, since time.Time, after *uuid.UUID, limit int) ([]uuid.UUID, error)
	LiveInstances(ctx context.Context, tenantID uuid.UUID) ([]LiveInstance, error)
	// RestoreAppliedRecorded reports whether the tenant chain holds RestoreApplied for the restore point.
	RestoreAppliedRecorded(ctx context.Context, tenantID uuid.UUID, restorePoint string) (bool, error)
	// SupersededAnchors lists the checkpoint anchors the tenant holds that were taken after the restore point.
	SupersededAnchors(ctx context.Context, tenantID uuid.UUID, since time.Time) ([]string, error)
	// RequestCopyResync asks for the tenant's company copy to be read again, and reports whether a copy state row exists.
	RequestCopyResync(ctx context.Context, tenantID uuid.UUID) (bool, error)
}

// UnrecreatedObject is a sealed object newer than the restore point that has no row and that the reconciliation found
// but did not recreate, with the reason.
type UnrecreatedObject struct {
	Key    string
	Reason string
}

// SealedRecovery is what the reconciliation of one tenant's sealed objects did: the rows it recreated, the count of
// objects it found and did not recreate, and the first of those objects.
type SealedRecovery struct {
	Recreated    int
	NotRecreated int
	Listed       []UnrecreatedObject
}

// SealedRecoverer finds the sealed objects of a tenant written after the restore point that have no row, and recreates
// the rows whose object carries what they need (§20.6).
type SealedRecoverer interface {
	RecoverSealed(ctx context.Context, tenantID uuid.UUID, since time.Time) (SealedRecovery, error)
}
