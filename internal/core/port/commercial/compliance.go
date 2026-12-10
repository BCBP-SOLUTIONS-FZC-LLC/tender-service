// Package commercial holds the ports of the Commercial Records module.
package commercial

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
)

// ComplianceFilter narrows a Tender's compliance items. After is the id of the last item of the previous page.
type ComplianceFilter struct {
	Statement          *commercial.Statement
	FromContractReview *bool
	IncludeWithdrawn   bool
	After              uuid.UUID
	Limit              int
}

// References says which of the ids an item names belong to the Tender.
type References struct {
	Package, Section, Clarification bool
}

// ComplianceStore holds the compliance items (§3.8). A missing row answers commercial.ErrNotFound. The text of an item
// stays in Protected; the service opens it.
type ComplianceStore interface {
	List(ctx context.Context, tenantID, tenderID uuid.UUID, f ComplianceFilter) ([]commercial.Item, error)
	Get(ctx context.Context, tenantID, tenderID, id uuid.UUID) (commercial.Item, error)
	// GetForUpdate locks the item and reads it.
	GetForUpdate(ctx context.Context, tenantID, tenderID, id uuid.UUID) (commercial.Item, error)
	// References checks the Package, Section and Clarification item an item names; an id that is nil passes.
	References(ctx context.Context, tenantID, tenderID uuid.UUID, packageID, sectionID, clarificationID *uuid.UUID) (References, error)
	Insert(ctx context.Context, i commercial.Item) error
	// Update writes the patch's fields and the new protected text, matching the Tender and the record version of an item
	// that is not withdrawn; no match answers commercial.ErrNotFound.
	Update(ctx context.Context, tenantID, tenderID, id uuid.UUID, recordVersion int64, p commercial.ItemPatch, protected *string) error
	// Withdraw and Restore match the Tender, the record version and the item's state; no match answers commercial.ErrNotFound.
	Withdraw(ctx context.Context, tenantID, tenderID, id uuid.UUID, recordVersion int64, by uuid.UUID, at time.Time) error
	Restore(ctx context.Context, tenantID, tenderID, id uuid.UUID, recordVersion int64) error
}
