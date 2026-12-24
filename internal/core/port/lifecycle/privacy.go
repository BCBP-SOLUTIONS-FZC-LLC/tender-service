package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// PrivacyStore holds the privacy requests for the routes, in the caller's tenant transaction (§3.9, §5.2.1.13). A request
// that no row names answers lifecycle.ErrNotFound.
type PrivacyStore interface {
	InsertPrivacyRequest(ctx context.Context, r lifecycle.PrivacyRequest) (lifecycle.PrivacyRequest, error)
	PrivacyRequest(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.PrivacyRequest, error)
	// UserKnown reports whether the tenant's evidence log holds an entry the user acted in.
	UserKnown(ctx context.Context, tenantID, userID uuid.UUID) (bool, error)
	// TenderExists reports whether the tenant holds the Tender.
	TenderExists(ctx context.Context, tenantID, tenderID uuid.UUID) (bool, error)
	// HandoverExists reports whether the tenant holds the handover.
	HandoverExists(ctx context.Context, tenantID, handoverID uuid.UUID) (bool, error)
	// VersionCited reads the cited flag of a version of the Tender; found is false when the Tender has no such version.
	VersionCited(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (cited, found bool, err error)
}

// PrivacyClaim is one request a job took, with its tenant.
type PrivacyClaim struct {
	TenantID  uuid.UUID
	RequestID uuid.UUID
}

// PrivacyClaims takes pending requests of one kind with a lease, and expired exports (§19.4 step 2, §19.5 step 9).
type PrivacyClaims interface {
	ClaimPrivacyRequests(ctx context.Context, kind string, limit int, lease time.Duration) ([]PrivacyClaim, error)
	ClaimExpiredExports(ctx context.Context, limit int) ([]PrivacyClaim, error)
}

// AuthoredReader reads the protected values a person authored, in id order after a cursor, for the erasure job and the
// subject access export (§19.4 step 3, §19.5 step 4). The table is one of lifecycle.ErasureTables or RedactedTables.
type AuthoredReader interface {
	AuthoredPage(ctx context.Context, table string, tenantID, subjectID, after uuid.UUID, limit int) ([]lifecycle.AuthoredRow, error)
}

// ErasureHandovers reads a handover and replaces its encrypted content, to erase its sender (§19.4 step 5). Protected
// changes nothing once the text is cleared.
type ErasureHandovers interface {
	GetHandover(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Handover, error)
	Protected(ctx context.Context, tenantID, id uuid.UUID, ciphertext string) error
}

// ErasureStore is the erasure job's calls under the retention purge role (§19.4).
type ErasureStore interface {
	PrivacyClaims
	AuthoredReader
	PrivacyRequest(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.PrivacyRequest, error)
	// ReplaceProtected writes each change whose row still holds the old ciphertext and counts the rows it changed. An
	// entry text also records the erasure time.
	ReplaceProtected(ctx context.Context, table string, tenantID uuid.UUID, changes []lifecycle.RowChange) (int64, error)
	// Redact replaces the text of at most limit decisions or counterparty responses of the person with the marker.
	Redact(ctx context.Context, table string, tenantID, subjectID uuid.UUID, limit int) (int64, error)
	DeletePreferences(ctx context.Context, tenantID, userID uuid.UUID) (int64, error)
	// DeleteDrafts deletes at most limit section drafts the person saved.
	DeleteDrafts(ctx context.Context, tenantID, userID uuid.UUID, limit int) (int64, error)
	// LockTender locks the Tender row, as a partner write does; lifecycle.ErrNotFound when it is gone.
	LockTender(ctx context.Context, tenantID, tenderID uuid.UUID) error
	// OldestPendingErasureAge is the time since the oldest pending erasure request was created, across tenants, or zero
	// when none is pending.
	OldestPendingErasureAge(ctx context.Context) (time.Duration, error)
	// Complete sets a pending erasure request completed with its row counts; false when it is not pending.
	Complete(ctx context.Context, tenantID, id uuid.UUID, counts map[string]int64) (lifecycle.PrivacyRequest, bool, error)
}

// ErasureBacklogMetrics exports the age of the oldest pending erasure request (§19.4, §13.4).
type ErasureBacklogMetrics interface {
	ErasureOldestPendingAge(age time.Duration)
}

// VersionEraser purges a document version for an erasure request with the deleted reason erasure, through the
// Documents module's version purge (§19.4 step 6, §7.2.8). A version that is already purged answers false.
type VersionEraser interface {
	EraseVersion(ctx context.Context, tenantID, versionID uuid.UUID) (purged bool, err error)
}

// EvidenceRef is one evidence entry of the subject's actions.
type EvidenceRef struct {
	ID         uuid.UUID
	OccurredAt time.Time
	ChainKey   uuid.UUID
	Seq        int64
	EntryType  string
	Payload    []byte
}

// UploadedVersion is a document version the subject recorded.
type UploadedVersion struct {
	// EntryID is the evidence entry when Recorded, else the version id, which keeps the page key unique.
	EntryID    uuid.UUID
	Recorded   bool
	OccurredAt time.Time
	VersionID  uuid.UUID
	Name       *string
	TenderID   *uuid.UUID
}

// Preference is a drafting preference of the subject.
type Preference struct {
	Capability string
	Automation bool
}

// SubjectAccessStore is the subject access job's calls under the loop role, in a tenant transaction (§19.5).
type SubjectAccessStore interface {
	PrivacyClaims
	AuthoredReader
	PrivacyRequest(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.PrivacyRequest, error)
	// FirstEvidenceAt is the time of the actor's oldest entry; false when the actor has none.
	FirstEvidenceAt(ctx context.Context, tenantID, actorID uuid.UUID) (time.Time, bool, error)
	// EvidenceByActor reads the actor's entries that occurred in [from, until), in time order after the cursor, one page.
	// The range is one partition of the log (§19.5 step 3).
	EvidenceByActor(ctx context.Context, tenantID, actorID uuid.UUID, from, until, afterAt time.Time, afterID uuid.UUID, limit int) ([]EvidenceRef, error)
	UploadedVersions(ctx context.Context, tenantID, actorID uuid.UUID, afterAt time.Time, afterID uuid.UUID, limit int) ([]UploadedVersion, error)
	Preferences(ctx context.Context, tenantID, userID uuid.UUID) ([]Preference, error)
	// Restricted names which of the Tenders are restricted.
	Restricted(ctx context.Context, tenantID uuid.UUID, tenderIDs []uuid.UUID) ([]uuid.UUID, error)
	// CompleteExport sets a pending request completed with its export key, the size and SHA-256 of the export before it is
	// encrypted, and the expiry the given days after now.
	CompleteExport(ctx context.Context, tenantID, id uuid.UUID, objectKey string, plainSize int64, plainHash string, days int) (lifecycle.PrivacyRequest, bool, error)
	// ExpireExport sets a completed request whose export time has passed expired; false when it is not due.
	ExpireExport(ctx context.Context, tenantID, id uuid.UUID) (bool, error)
}
