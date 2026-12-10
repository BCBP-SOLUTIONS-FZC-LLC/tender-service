package documents

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// KeyStore holds the Key Tender Information versions (§7.2.14 to §7.2.17). A missing version is ErrNotFound.
type KeyStore interface {
	LatestKey(ctx context.Context, tenantID, tenderID uuid.UUID) (documents.KeyVersion, error)
	KeyByNumber(ctx context.Context, tenantID, tenderID uuid.UUID, versionNo int) (documents.KeyVersion, error)
	KeyVersions(ctx context.Context, tenantID, tenderID uuid.UUID, beforeVersionNo *int, limit int) ([]documents.KeyVersion, error)
	// WriteKey replaces the protected object when the record version still matches; ErrNotFound otherwise.
	WriteKey(ctx context.Context, tenantID, versionID uuid.UUID, recordVersion int64, protected string) (documents.KeyVersion, error)
	// InsertKey records a new version as the next of its Tender; a repeated extraction ref inserts nothing and
	// returns inserted false.
	InsertKey(ctx context.Context, v documents.KeyVersion) (out documents.KeyVersion, inserted bool, err error)
	// FlagAddendum adds reasons to a version's addendum flag, unless it is decided or deleted.
	FlagAddendum(ctx context.Context, tenantID, versionID uuid.UUID, reasons ...string) (bool, error)
	// AddendumAcks lists the acknowledgement marks of a Tender's live client addendum versions, oldest received first (§2.8.1).
	AddendumAcks(ctx context.Context, tenantID, tenderID uuid.UUID) ([]documents.AddendumAck, error)
	// AddendumAckForUpdate locks the acknowledgement of one such version in the caller's transaction; ErrNotFound for any other.
	AddendumAckForUpdate(ctx context.Context, tenantID, tenderID, versionID uuid.UUID) (documents.AddendumAck, error)
	// SetAddendumMark sets the mark of a version, or withdraws it when nil, and returns the new record version.
	SetAddendumMark(ctx context.Context, tenantID, versionID uuid.UUID, mark *string, by uuid.UUID, at time.Time) (int64, error)
	// IndexedVersions lists a Tender's live indexed versions, latest first.
	IndexedVersions(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error)
}

// ExtractionCall is the request of the generation subsystem's asynchronous extraction route (§16.10).
type ExtractionCall struct {
	TenantID       uuid.UUID
	TenderID       uuid.UUID
	CollectionID   *uuid.UUID
	SchemaRef      string
	ProfileVersion string
	TriggerVersion *uuid.UUID
	DocumentIDs    []uuid.UUID
	Departments    []uuid.UUID
	IdempotencyKey string
	Plan           string
	FeatureFlags   []string
}

// Extractor starts an extraction; the result arrives as an event (§7.2.14).
type Extractor interface {
	StartExtraction(ctx context.Context, call ExtractionCall) error
}

// ExtractionReader reads a finished extraction's result from the generation subsystem (§7.2.14 step 1).
type ExtractionReader interface {
	ReadExtraction(ctx context.Context, tenantID uuid.UUID, artefactID, artefactVersionID string) (documents.KeyInformation, error)
}
