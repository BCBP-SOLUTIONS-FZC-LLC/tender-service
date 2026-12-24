package documents

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// HandoverVersions holds the versions that arrived on a mail handover.
type HandoverVersions interface {
	// HandoverVersions lists every version of the handover by receipt time and id.
	HandoverVersions(ctx context.Context, tenantID, handoverID uuid.UUID) ([]documents.Version, error)
	// CountLinkUploads counts the files a person uploaded against the handover's links.
	CountLinkUploads(ctx context.Context, tenantID, handoverID uuid.UUID) (int, error)
	// FileVersion files one held version under a Tender, as a duplicate of a live original of its bytes. A version
	// recorded at the same moment as the original answers ErrOriginalExists.
	FileVersion(ctx context.Context, tenantID, versionID, tenderID uuid.UUID) (documents.Version, error)
	SoftDeleteHandover(ctx context.Context, tenantID, handoverID uuid.UUID, reason string, purgeDueAt time.Time) ([]uuid.UUID, error)
	// RetentionDays is the tenant's deleted_document_retention_days.
	RetentionDays(ctx context.Context, tenantID uuid.UUID) (int, error)
}

// ClientMatcher asks Company Records which active clients have a contact with the sender's address, at most two
// (LLD §7.1.15 step 10).
type ClientMatcher interface {
	MatchClients(ctx context.Context, tenantID uuid.UUID, sender string) ([]uuid.UUID, error)
}
