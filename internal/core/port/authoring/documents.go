package authoring

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
)

// KeySupplier records a person's value for a Key Tender Information field with no supporting evidence. Supply reads
// and encrypts before the transaction; the apply it returns runs inside the caller's transaction (§7.3.20 step 6).
type KeySupplier interface {
	Supply(ctx context.Context, id identity.Identity, tenderID uuid.UUID, fieldKey, value string) (func(context.Context) error, error)
}

// Citations refuses a document version that is not clean: CheckCitable before anything is sealed, LockCitable in the
// citing transaction (§7.2.22 step 18).
type Citations interface {
	CheckCitable(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) error
	LockCitable(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) error
}

// GapTerms names the gaps of source required document or key information field whose term is now present
// (§7.3.20 step 11).
type GapTerms interface {
	Present(ctx context.Context, tenantID, tenderID uuid.UUID, gaps []authoring.Gap) ([]uuid.UUID, error)
}

// RequiredDocuments runs the required-document check of a Tender: a gap for each role the Regime expects with no live
// version, and the close of a gap whose role now has one (§7.2.20). PrepareRequiredDocuments reads the Domain Profile
// and seals one gap description per role of the Regime before the caller's transaction opens, and the check runs
// inside it with that input and makes no peer call. A nil regime prepares nothing.
type RequiredDocuments interface {
	PrepareRequiredDocuments(ctx context.Context, tenantID uuid.UUID, regime *string) (profile.RequiredDocumentsInput, error)
	CheckRequiredDocuments(ctx context.Context, id identity.Identity, tenderID uuid.UUID, in profile.RequiredDocumentsInput) error
}
