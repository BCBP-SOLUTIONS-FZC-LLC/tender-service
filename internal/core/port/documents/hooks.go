package documents

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
)

// SourceRecipients are the recipients of the citation notices of a removed version, by Deliverable id (§6.2.3.1). They
// need the workflow engine and the Tender ACL Service, so they are read before the removing transaction opens.
type SourceRecipients = map[uuid.UUID][]map[string]any

// AuthoringHooks are the Authoring module's parts of a documents write: the required-document check (§7.2.20) and the
// citation notice of a removed version (§7.2.5 step 6). The check and SourceRemoved run in the write's transaction;
// PrepareRequiredDocuments and RemovalNotice make the peer calls and run before it.
type AuthoringHooks interface {
	PrepareRequiredDocuments(ctx context.Context, tenantID uuid.UUID, regime *string) (profile.RequiredDocumentsInput, error)
	CheckRequiredDocuments(ctx context.Context, id identity.Identity, tenderID uuid.UUID, in profile.RequiredDocumentsInput) error
	RemovalNotice(ctx context.Context, id identity.Identity, tenderID uuid.UUID, restricted bool, versionID uuid.UUID) (SourceRecipients, error)
	SourceRemoved(ctx context.Context, id identity.Identity, tenderID, versionID uuid.UUID, cause string, recipients SourceRecipients) error
}

// KeyDependents is the Authoring module's part of an extraction completion: whether Sections were written against a
// Key Tender Information version (§7.2.13 step 1), and the gaps of the fields with no supporting evidence, raised and
// closed in the completion's transaction (§7.2.14 step 10).
type KeyDependents interface {
	SectionsDependOn(ctx context.Context, tenantID, tenderID, ktiVersionID uuid.UUID) (bool, error)
	KeyFieldsExtracted(ctx context.Context, tenantID, tenderID uuid.UUID, missing, present []string) error
}

// AddendumStore reads the version a Regime change flags and records a decision (§7.1.7 step 6, §7.2.13).
type AddendumStore interface {
	LatestSinceReceived(ctx context.Context, tenantID, tenderID uuid.UUID) (uuid.UUID, error)
	DecideAddendum(ctx context.Context, tenantID, tenderID, versionID uuid.UUID, material bool, by uuid.UUID, stageID *uuid.UUID) (documents.Version, error)
}
