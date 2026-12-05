package documents

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// ArchiveStore holds the calls of the archive expansion job (§7.2.3).
type ArchiveStore interface {
	ClaimArchives(ctx context.Context, batch int, lease time.Duration) ([]VersionRef, error)
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	EntryRecorded(ctx context.Context, tenantID, archiveID uuid.UUID, folder *string, name string) (bool, error)
	FinishArchive(ctx context.Context, tenantID, archiveID uuid.UUID) error
	// FailArchive counts a failed pass, sets the next attempt time and returns the count so far.
	FailArchive(ctx context.Context, tenantID, archiveID uuid.UUID, next time.Time) (int, error)
	QuarantineArchive(ctx context.Context, tenantID, archiveID uuid.UUID, reason string) error
}
