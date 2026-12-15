package commercial

import (
	"context"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// SecurityFilter narrows a Tender's security list. After is the id of the last record of the previous page.
type SecurityFilter struct {
	Kind   *commercial.SecurityKind
	Status *commercial.SecurityStatus
	After  uuid.UUID
	Limit  int
}

// SecurityStore holds the security records (§3.8). A missing row answers commercial.ErrNotFound.
type SecurityStore interface {
	ListSecurities(ctx context.Context, tenantID, tenderID uuid.UUID, f SecurityFilter) ([]commercial.Security, error)
	GetSecurity(ctx context.Context, tenantID, id uuid.UUID) (commercial.Security, error)
	// LockSecurity reads the record and takes its row lock.
	LockSecurity(ctx context.Context, tenantID, id uuid.UUID) (commercial.Security, error)
	// InsertSecurity adds a record in status requested.
	InsertSecurity(ctx context.Context, s commercial.Security) error
	// UpdateSecurityDetails writes the descriptive fields of the record whose version matches and which is not terminal;
	// no match answers commercial.ErrNotFound.
	UpdateSecurityDetails(ctx context.Context, tenantID uuid.UUID, version int64, s commercial.Security) error
	// SetSecurityStatus moves the record whose version matches. The document version and the validity end are replaced
	// when given; no match answers commercial.ErrNotFound.
	SetSecurityStatus(ctx context.Context, tenantID, id uuid.UUID, version int64, to commercial.SecurityStatus,
		documentID *uuid.UUID, validUntil *string) error
	// SecurityCoverage compares each live security's validity end with the date it must cover, at the database's date.
	SecurityCoverage(ctx context.Context, tenantID, tenderID uuid.UUID) ([]commercial.CoverageItem, error)
	// RequestBidBondExtensions moves the Tender's bid bonds in status received, submitted or extended whose validity end
	// is before the date to extension_requested, in id order, and answers each with the status it left (§7.6.5 step 2).
	RequestBidBondExtensions(ctx context.Context, tenantID, tenderID uuid.UUID, offerValidUntil string) ([]commercial.BondMove, error)
	// MarkBidBondsReleaseDue sets the release flag on the Tender's bid bonds that are not terminal (§7.6.6 step 4).
	MarkBidBondsReleaseDue(ctx context.Context, tenantID, tenderID uuid.UUID) error
	// CancelRequestedOnClose cancels every record of the Tender in status requested, in no particular order, and answers
	// each with its kind (§7.6.15 rule 1).
	CancelRequestedOnClose(ctx context.Context, tenantID, tenderID uuid.UUID) ([]commercial.Security, error)
}

// SecurityDocuments reads the document version a status move files and marks it cited in the caller's transaction
// (§7.6.3 rules 4 and 8).
type SecurityDocuments interface {
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	MarkCited(ctx context.Context, tenantID, tenderID uuid.UUID, versionIDs []uuid.UUID) error
}
