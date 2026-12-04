package documents

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// ReturnableReader reads the returnables of a Tender's latest Key Tender Information version, with the status each
// has on read (§7.2.17 step 5), for the approval checks (§7.4.12 step 6).
type ReturnableReader interface {
	Returnables(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (documents.KeyVersion, []documents.KeyField, error)
}

// CitedMarker sets `cited` on document versions in the caller's transaction, so a retention purge never removes a
// version a sealed record cites (§7.4.2 step 20, §7.4.13 step 24).
type CitedMarker interface {
	MarkCited(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) error
}
