package documents

import (
	"context"
	"time"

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

// SealedKeyGap is the gap of one field with no supporting evidence: its id and its text encrypted under that id.
type SealedKeyGap struct {
	Key       string
	ID        uuid.UUID
	Protected string
}

// KeyDependents is the Authoring module's part of an extraction completion: whether Sections were written against a
// Key Tender Information version (§7.2.13 step 1), and the gaps of the fields with no supporting evidence, raised and
// closed in the completion's transaction (§7.2.14 step 10). SealKeyGaps encrypts, so it runs before that transaction.
type KeyDependents interface {
	SectionsDependOn(ctx context.Context, tenantID, tenderID, ktiVersionID uuid.UUID) (bool, error)
	SealKeyGaps(ctx context.Context, tenantID uuid.UUID, missing []string) ([]SealedKeyGap, error)
	KeyFieldsExtracted(ctx context.Context, tenantID, tenderID uuid.UUID, missing []SealedKeyGap, present []string) error
}

// OfferApply runs in the recording transaction, after the offer's version is inserted.
type OfferApply = func(ctx context.Context, receivedAt time.Time) error

// OfferArrivals is the Procurement module's part of recording a vendor offer (§7.5.7). PrepareOffer makes the checks and
// peer calls before the recording transaction.
type OfferArrivals interface {
	PrepareOffer(ctx context.Context, id identity.Identity, tenderID, packageID, vendorID uuid.UUID) (OfferApply, error)
}

// PartnerCheck is the Commercial Records module's part of recording a partner's document (§7.6.11 step 8). It makes a
// peer call, so it runs before the recording transaction.
type PartnerCheck interface {
	// IsActivePartner reports whether the id names an entry of the Tender's partner list that is not removed.
	IsActivePartner(ctx context.Context, tenantID, tenderID, partnerID uuid.UUID) (bool, error)
}

// AddendumStore reads the version a Regime change flags and records a decision (§7.1.7 step 6, §7.2.13).
type AddendumStore interface {
	LatestSinceReceived(ctx context.Context, tenantID, tenderID uuid.UUID) (uuid.UUID, error)
	DecideAddendum(ctx context.Context, tenantID, tenderID, versionID uuid.UUID, material bool, by uuid.UUID, stageID *uuid.UUID) (documents.Version, error)
}
