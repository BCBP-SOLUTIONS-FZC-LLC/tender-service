package documents

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// ErasureStore holds the version calls of an erasure request, under the retention purge role (§19.4 step 6).
type ErasureStore interface {
	// Get reads the version; ErrNotFound when the tenant holds none.
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	// EraseNow deletes a version that is not purged and not cited, with the reason erasure unless it already has one, and
	// brings its purge time to now; ErrNotFound when no such version remains.
	EraseNow(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	// Purge marks a deleted, uncited version purged once its purge time has come; ErrNotFound otherwise.
	Purge(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	ObjectSharers(ctx context.Context, tenantID, versionID uuid.UUID, objectKey string) (int, error)
}
