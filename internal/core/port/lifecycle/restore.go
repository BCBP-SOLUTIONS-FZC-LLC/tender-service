package lifecycle

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// LiveInstance is a Stage whose engine instance has not ended.
type LiveInstance struct {
	StageID    uuid.UUID
	InstanceID uuid.UUID
}

// DeliverableStep is a Deliverable that is under way, with the engine nodes of its tiers. State is the Deliverable
// state as the database stores it.
type DeliverableStep struct {
	DeliverableID uuid.UUID
	StageID       uuid.UUID
	State         string
	Prepare       *string
	Review        *string
	Approve       *string
}

// RestoreStore serves the restore reconciliation job (§20.6).
type RestoreStore interface {
	// ClaimRestoreTenants pages every tenant that has a chain by tenant id.
	ClaimRestoreTenants(ctx context.Context, after *uuid.UUID, limit int) ([]uuid.UUID, error)
	LiveInstances(ctx context.Context, tenantID uuid.UUID) ([]LiveInstance, error)
	// StagesAmong returns the ids among stageIDs that name a Stage of the tenant.
	StagesAmong(ctx context.Context, tenantID uuid.UUID, stageIDs []uuid.UUID) ([]uuid.UUID, error)
	// OpenDeliverablesOfStages lists the Deliverables of the Stages that are In preparation, In review or Awaiting approval.
	OpenDeliverablesOfStages(ctx context.Context, tenantID uuid.UUID, stageIDs []uuid.UUID) ([]DeliverableStep, error)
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

// ScanRecovery is what one tenant's scan states needed: the files asked for again, those set clean from their stored
// object, those left because their object proves too little, those quarantined with neither object, the first of the
// last two, and the sealed copies that carry a blocked file.
type ScanRecovery struct {
	Asked       int
	Restored    int
	Unproven    int
	Missing     int
	Listed      []UnrecreatedObject
	Blocked     int
	BlockedList []UnrecreatedObject
}

// ScanRecoverer brings the scan states of a restored tenant back to what its objects prove (§20.6 rows Scan states and
// blocked files under object lock).
type ScanRecoverer interface {
	RecoverScans(ctx context.Context, tenantID uuid.UUID) (ScanRecovery, error)
}

// AuditEntry is one entry of the Audit Log's tenant read: the Tender event's payload as the service published it, and
// the entry's id and time.
type AuditEntry struct {
	ID         string
	OccurredAt time.Time
	EntryType  string
	Metadata   json.RawMessage
}

// AuditLog reads a tenant's entries of the named Tender event types from the Audit Log (§16.8 AL-7).
type AuditLog interface {
	// TenantEntries returns every entry of the types recorded at or after from, oldest first.
	TenantEntries(ctx context.Context, tenantID uuid.UUID, from time.Time, entryTypes []string) ([]AuditEntry, error)
}

// RestoreReplayStore is what the replay of the Audit Log's entries reads and writes, in the caller's tenant
// transaction (§20.6 rows IAM, and Erasures and departures).
type RestoreReplayStore interface {
	// GetForUpdate locks the Tender row; lifecycle.ErrNotFound when it is gone.
	GetForUpdate(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error)
	Restrict(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, bool, error)
	WorkingDepartments(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error)
	// PrivacyRequest answers lifecycle.ErrNotFound when no row names the request.
	PrivacyRequest(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.PrivacyRequest, error)
	InsertPrivacyRequest(ctx context.Context, r lifecycle.PrivacyRequest) (lifecycle.PrivacyRequest, error)
	TenderExists(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error)
	VersionCited(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (cited, found bool, err error)
}
