package documents

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// KeyReader reads the latest Key Tender Information version of a Tender with its decrypted fields, for the Sealing
// module's two-envelope check and Risk Profile. A Tender with no version answers documents.ErrNotFound.
type KeyReader interface {
	LatestKeyInformation(ctx context.Context, tenantID, tenderID uuid.UUID) (documents.KeyVersion, documents.KeyInformation, error)
}
