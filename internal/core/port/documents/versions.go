package documents

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// VersionWriter holds the store calls of deletion, restoration, move and purge (§7.2.5 to §7.2.8).
type VersionWriter interface {
	GetForUpdate(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	// RetentionDays reads the tenant's deleted_document_retention_days, or the default of 30 when no settings row exists.
	RetentionDays(ctx context.Context, tenantID uuid.UUID) (int, error)
	SoftDelete(ctx context.Context, tenantID, versionID uuid.UUID, reason string, purgeDueAt time.Time) (documents.Version, error)
	// SoftDeleteAtOnce sets the purge time to the deletion time.
	SoftDeleteAtOnce(ctx context.Context, tenantID, versionID uuid.UUID, reason string) (documents.Version, error)
	Restore(ctx context.Context, tenantID, versionID uuid.UUID, duplicateOf *uuid.UUID, announce bool) (documents.Version, error)
	MarkPurged(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	ObjectSharers(ctx context.Context, tenantID, versionID uuid.UUID, objectKey string) (int, error)
}
