package lifecycle

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// GrantAdmin lists, mints and revokes grants at the Tender ACL Service (§16.3).
type GrantAdmin interface {
	Grants(ctx context.Context, tenantID, tenderID uuid.UUID, limit, offset int) ([]lifecycle.AccessGrant, bool, error)
	Grant(ctx context.Context, caller identity.Identity, tenderID uuid.UUID, g lifecycle.AccessGrant) (lifecycle.AccessGrant, error)
	Revoke(ctx context.Context, caller identity.Identity, tenderID, userID uuid.UUID, version int64) error
}
