package documents

import (
	"context"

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
