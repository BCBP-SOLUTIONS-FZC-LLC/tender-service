package commercial

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// InvitationFilter narrows a Package round's bidder list. After is the id of the last invitation of the previous page.
type InvitationFilter struct {
	Round  int
	Status *commercial.InvitationStatus
	After  uuid.UUID
	Limit  int
}

// InvitationStore holds the invitations and reads the vendor copy (§3.8). A missing row answers commercial.ErrNotFound.
type InvitationStore interface {
	ListInvitations(ctx context.Context, tenantID, tenderID, packageID uuid.UUID, f InvitationFilter) ([]commercial.Invitation, error)
	// GetInvitation reads an invitation of the Package with its vendor; the Tender gives the client of the approval status.
	GetInvitation(ctx context.Context, tenantID, tenderID, packageID, id uuid.UUID) (commercial.Invitation, error)
	// LockInvitation locks the invitation row and reads it without its vendor.
	LockInvitation(ctx context.Context, tenantID, id uuid.UUID) (commercial.Invitation, error)
	// InsertInvitation adds an invitation in status invited; a second one for the vendor and round answers
	// commercial.ErrDuplicateInvitation.
	InsertInvitation(ctx context.Context, id, tenantID, packageID, vendorID uuid.UUID, round int) error
	// DeleteInvitation removes an invitation in status invited with no issuing record; another answers commercial.ErrNotFound.
	DeleteInvitation(ctx context.Context, tenantID, id uuid.UUID) error
	// SetInvitationStatus and SetInvitationOffer match the record version; no match answers commercial.ErrNotFound.
	SetInvitationStatus(ctx context.Context, tenantID, id uuid.UUID, version int64, status commercial.InvitationStatus, reason *string) error
	SetInvitationOffer(ctx context.Context, tenantID, id uuid.UUID, version int64, amount, currency string) error
	// WithdrawOpenInvitations withdraws the invited and acknowledged invitations of the Packages with the reason
	// package_abandoned and returns them.
	WithdrawOpenInvitations(ctx context.Context, tenantID uuid.UUID, packageIDs []uuid.UUID) ([]commercial.Invitation, error)
	// SetInvitationsIssued sets the issuing record on the named invitations of the round that have none.
	SetInvitationsIssued(ctx context.Context, tenantID, packageID uuid.UUID, round int, ids []uuid.UUID, submissionID uuid.UUID) error
	// WithdrawSelectedInvitation withdraws the selected invitation of the Package round; none answers commercial.ErrNotFound.
	WithdrawSelectedInvitation(ctx context.Context, tenantID, packageID uuid.UUID, round int, reason string) (commercial.Invitation, error)
	// SelectInvitation sets the selection time of a selectable invitation of the Package round with an offer amount; none
	// answers commercial.ErrNotFound.
	SelectInvitation(ctx context.Context, tenantID, packageID uuid.UUID, round int, id uuid.UUID, at time.Time) error
	// SetRoundNoResponse moves the round's invited and acknowledged invitations to no_response; each returned carries
	// the status it left.
	SetRoundNoResponse(ctx context.Context, tenantID, packageID uuid.UUID, round int) ([]commercial.Invitation, error)
	CountRoundOffers(ctx context.Context, tenantID, packageID uuid.UUID, round int) (int, error)
	// MarkOfferArrived moves the vendor's open invitation of the Package's round to offer_received, or late after the
	// offer due date. The invitation returned carries the status it left; none answers commercial.ErrNotFound.
	MarkOfferArrived(ctx context.Context, tenantID, packageID, vendorID uuid.UUID, at time.Time) (commercial.Invitation, commercial.InvitationStatus, error)
	Vendor(ctx context.Context, tenantID, vendorID uuid.UUID) (commercial.Vendor, error)
	// VendorHistory reads a vendor's invitations across Tenders, newest first, after the given id.
	VendorHistory(ctx context.Context, tenantID, vendorID uuid.UUID, after *uuid.UUID, limit int) ([]commercial.HistoryItem, error)
}

// OfferDocuments reads the document version an offer_received move names (§7.6.2 step 11).
type OfferDocuments interface {
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	// LockCitable refuses a version that is not clean, locked for the caller's transaction (§7.2.22 step 18).
	LockCitable(ctx context.Context, tenantID uuid.UUID, versionIDs []uuid.UUID) error
}
