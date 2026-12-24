package documents

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// RoleStore holds the role and ingestion-state writes of a version (§7.2.10 to §7.2.12).
type RoleStore interface {
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	SetRoleByPerson(ctx context.Context, tenantID, versionID uuid.UUID, role string, expectedRoleVersion int) (documents.Version, error)
	RetryQuarantined(ctx context.Context, tenantID, versionID uuid.UUID, archive bool) (documents.Version, error)
	// RetryScan returns a version quarantined with engine_error by the scan to pending (§7.2.22 step 10).
	RetryScan(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
}

// Ingestion is the Ingestion service's re-index route (§16.11).
type Ingestion interface {
	Reindex(ctx context.Context, tenantID, versionID uuid.UUID) error
}
