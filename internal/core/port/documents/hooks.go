package documents

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// AuthoringHooks are the Authoring module's parts of a documents write, run in its transaction: the required-document
// check (§7.2.20) and the citation notice of a removed version (§7.2.5 step 6).
type AuthoringHooks interface {
	CheckRequiredDocuments(ctx context.Context, id identity.Identity, tenderID uuid.UUID) error
	SourceRemoved(ctx context.Context, id identity.Identity, tenderID, versionID uuid.UUID, cause string) error
}

// KeyDependents reports whether Sections of the Tender were written against a Key Tender Information version (§7.2.13
// step 1).
type KeyDependents interface {
	SectionsDependOn(ctx context.Context, tenantID, tenderID, ktiVersionID uuid.UUID) (bool, error)
}

// AddendumStore reads the version a Regime change flags and records a decision (§7.1.7 step 6, §7.2.13).
type AddendumStore interface {
	LatestSinceReceived(ctx context.Context, tenantID, tenderID uuid.UUID) (uuid.UUID, error)
	DecideAddendum(ctx context.Context, tenantID, tenderID, versionID uuid.UUID, material bool, by uuid.UUID, stageID *uuid.UUID) (documents.Version, error)
}
