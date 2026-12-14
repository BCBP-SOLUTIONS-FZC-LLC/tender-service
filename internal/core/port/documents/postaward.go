package documents

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// PostAwardReader reads the post-award security requirements of a Tender from its Key Tender Information (LLD §7.6.6
// step 1). It may call the key service, so a caller reads before its transaction. A Tender with no requirement
// answers an empty list.
type PostAwardReader interface {
	PostAwardRequirements(ctx context.Context, tenantID, tenderID uuid.UUID) ([]documents.PostAwardRequirement, error)
}
