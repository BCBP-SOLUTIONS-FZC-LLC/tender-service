package lifecycle

import (
	"context"
	"time"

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
	// DepartmentsChanged raises departments_version of a Tender the caller has locked and returns the
	// TenderDepartmentsChanged payload with the full list (§6.2.1.11).
	DepartmentsChanged(ctx context.Context, tenantID, tenderID uuid.UUID, chainSeq int64) (map[string]any, error)
	RequireTenderBDOrAdmin(ctx context.Context, id identity.Identity) error
	// SetCollection stores ingestion's collection id on the Tender once (§7.2.12 step 2).
	SetCollection(ctx context.Context, tenantID, tenderID, collectionID uuid.UUID) error
}

// KeyDates copies a corrected Key Tender Information date onto a Tender the caller has locked (§7.2.16 step 8).
type KeyDates interface {
	Correct(ctx context.Context, t lifecycle.Tender, kind string, at time.Time, chainSeq int64) error
	// Extracted copies an extraction's dates without announcing a deadline move. It returns the version to flag
	// for a moved submission deadline, or nil (§7.2.14 step 8).
	Extracted(ctx context.Context, t lifecycle.Tender, dates map[string]time.Time, chainSeq int64) (*uuid.UUID, error)
}
