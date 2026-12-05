package lifecycle

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// GrantAdmin lists, mints and revokes grants at the Tender ACL Service with the acting person's identity, whom the
// service admits by role (§16.3).
type GrantAdmin interface {
	Grants(ctx context.Context, caller identity.Identity, tenderID uuid.UUID, limit, offset int) ([]lifecycle.AccessGrant, bool, error)
	Grant(ctx context.Context, caller identity.Identity, tenderID uuid.UUID, g lifecycle.AccessGrant) (lifecycle.AccessGrant, error)
	Revoke(ctx context.Context, caller identity.Identity, tenderID, userID uuid.UUID, version int64) error
}

// SystemGrantList reads a Tender's grant list as the system caller on the internal route, where no person acts, such
// as the recipients of a document event (§7.2.12 step 5).
type SystemGrantList interface {
	SystemGrants(ctx context.Context, tenantID, tenderID uuid.UUID, limit, offset int) ([]lifecycle.AccessGrant, bool, error)
}
