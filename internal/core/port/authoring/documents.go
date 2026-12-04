package authoring

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// KeySupplier records a person's value for a Key Tender Information field with no supporting evidence. Supply reads
// and encrypts before the transaction; the apply it returns runs inside the caller's transaction (§7.3.20 step 6).
type KeySupplier interface {
	Supply(ctx context.Context, id identity.Identity, tenderID uuid.UUID, fieldKey, value string) (func(context.Context) error, error)
}

// GapTerms names the gaps of source required document or key information field whose term is now present
// (§7.3.20 step 11).
type GapTerms interface {
	Present(ctx context.Context, tenantID, tenderID uuid.UUID, gaps []authoring.Gap) ([]uuid.UUID, error)
}

// RequiredDocuments runs the required-document check of a Tender inside the caller's transaction: a gap for each
// role the Regime expects with no live version, and the close of a gap whose role now has one (§7.2.20).
type RequiredDocuments interface {
	CheckRequiredDocuments(ctx context.Context, id identity.Identity, tenderID uuid.UUID) error
}
