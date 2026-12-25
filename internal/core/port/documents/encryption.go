package documents

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

type VersionRef struct {
	TenantID  uuid.UUID
	VersionID uuid.UUID
	// Kind is content_version for a Deliverable file; empty and document_version are a received document.
	Kind string
}

// EncryptionStore holds the columns of the document encryption job (§7.2.19).
type EncryptionStore interface {
	ClaimEncryptions(ctx context.Context, batch int, lease time.Duration) ([]VersionRef, error)
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	// ObjectSharers counts the unpurged rows, this one aside, that share the object key.
	ObjectSharers(ctx context.Context, tenantID, versionID uuid.UUID, objectKey string) (int, error)
	// StartEncryption, AdvanceEncryption, CompleteEncryption and FailEncryption write only while the version is clean, and
	// answer ErrNotFound otherwise (§7.2.19 steps 2 and 5).
	StartEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID, wrappedKey, stagingVersion string) error
	// ClearEncryption drops the upload columns of an upload that cannot be resumed (§7.2.19 step 4).
	ClearEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID string) error
	AdvanceEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID string, nextPart int) error
	CompleteEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID, objectVersionID string, keyVersion int) (documents.Version, []documents.Version, error)
	FailEncryption(ctx context.Context, tenantID, versionID uuid.UUID, next time.Time) (int, error)
	// ResetEncryption zeroes the attempt count and the next attempt time, in the caller's transaction (§7.2.19 step 9).
	ResetEncryption(ctx context.Context, tenantID, versionID uuid.UUID) error
	// QuarantineMismatch answers ErrNotFound for a version that is no longer clean.
	QuarantineMismatch(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	// Uploader is the person who recorded the version, or nil when none is on record.
	Uploader(ctx context.Context, tenantID, chainKey, versionID uuid.UUID) (*uuid.UUID, error)
}
