package port

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
)

// GrantPair names one Tender and one person for the batch grant check.
type GrantPair struct {
	TenderID uuid.UUID
	UserID   uuid.UUID
}

// Grants reads grants from the Tender ACL Service (LLD §16.3). A failed read
// is returned as 503 TENDER_ACL_UNAVAILABLE, and the caller fails closed (§11.7 rule 4).
type Grants interface {
	// Check is the single-user grant check. Strong asks for the uncached read
	// of a write or a decision (§12.7).
	Check(ctx context.Context, tenantID, tenderID, userID uuid.UUID, strong bool) (access.Grant, error)
	// BatchCheck answers up to 50 pairs, in request order.
	BatchCheck(ctx context.Context, tenantID uuid.UUID, pairs []GrantPair) ([]access.Grant, error)
}

// SystemDepartments resolves the Catalog's system department ids (LLD §7.1.0,
// §11.11). A failed read with no usable cached ids answers 503 DEPARTMENTS_UNAVAILABLE.
type SystemDepartments interface {
	Resolve(ctx context.Context, tenantID uuid.UUID) (access.SystemDepartments, error)
}
