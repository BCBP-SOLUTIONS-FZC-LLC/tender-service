package documents

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// PurgeStore holds the purge job's calls under the retention purge role, across tenants (§7.2.9).
type PurgeStore interface {
	// DeleteUnnamed deletes for an immediate purge the tenant-level versions that no copy row names past the
	// tenant's retention.
	DeleteUnnamed(ctx context.Context, limit int) ([]documents.Version, error)
	DuePurges(ctx context.Context, limit int) ([]documents.Version, error)
	// Purge marks a deleted, uncited version purged once its purge time has come; ErrNotFound otherwise.
	Purge(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	ObjectSharers(ctx context.Context, tenantID, versionID uuid.UUID, objectKey string) (int, error)
	// DeleteOrphanScanRequests removes the scan_request rows of the hashes no file of their tenant still holds
	// (§7.2.22 step 17).
	DeleteOrphanScanRequests(ctx context.Context, batch int) (int, error)
}
