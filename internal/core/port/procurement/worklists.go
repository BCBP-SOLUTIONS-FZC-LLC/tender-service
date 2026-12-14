package procurement

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
)

// WorkListStore reads the proposed vendor issues and the closing Packages (§4.4.7, §4.5.3). Each read answers at most
// limit rows after the cursor, in the order of its keys.
type WorkListStore interface {
	// ProposedIssues reads the pairs of a client document of one of the roles and an open Package that no vendor_package
	// record names, of one Tender or, with a nil tenderID, of the tenant's Tenders that are not closed. Rows carry
	// Restricted; the caller filters them.
	ProposedIssues(ctx context.Context, tenantID uuid.UUID, tenderID *uuid.UUID, roles []string, after *procurement.Cursor, limit int) (
		[]procurement.WorkItem, error)
	// ClosingPackages reads the issued Packages that close by the horizon and still have outstanding invitations.
	ClosingPackages(ctx context.Context, tenantID uuid.UUID, horizon time.Time, after *procurement.Cursor, limit int) ([]procurement.WorkItem, error)
}
