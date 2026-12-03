package lifecycle

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

// TenderAccess is how other modules read a Tender with the caller's standing
// and take its row lock (§7.1.0, §10.2).
type TenderAccess interface {
	Load(ctx context.Context, id identity.Identity, tenderID uuid.UUID, need access.Level, strong bool) (lifecycle.Tender, error)
	Lock(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error)
	WorkingDepartments(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error)
}
