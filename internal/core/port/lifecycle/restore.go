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
