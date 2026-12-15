package commercial

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
)

// PartnerStore holds the encrypted partner list of a Tender, in the Tender's protected column (§2.18.6 step 2). A Tender
// that no row names answers commercial.ErrNotFound.
type PartnerStore interface {
	// Protected reads the stored ciphertext, nil while the Tender has no partner.
	Protected(ctx context.Context, tenantID, tenderID uuid.UUID) (*string, error)
	// Replace writes the new ciphertext of a Tender the caller has locked, when the stored one is still prev. A list that
	// changed since it was read answers commercial.ErrNotFound.
	Replace(ctx context.Context, tenantID, tenderID uuid.UUID, prev *string, next string) error
	// Unknown lists the Deliverable and Section ids that are not of the Tender.
	Unknown(ctx context.Context, tenantID, tenderID uuid.UUID, deliverables, sections []uuid.UUID) (badDeliverables, badSections []uuid.UUID, err error)
}

// PartnerRoles names the partners of a Tender for a record that snapshots them (§7.4.15 step 13). The entries that are
// not removed come back in the order they were recorded; a Tender with no partner gives none.
type PartnerRoles interface {
	PartnerRoles(ctx context.Context, tenantID, tenderID uuid.UUID) ([]commercial.PartnerRole, error)
}
