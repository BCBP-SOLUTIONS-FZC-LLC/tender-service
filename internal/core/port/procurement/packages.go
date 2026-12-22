// Package procurement holds the ports of the Procurement module (LLD §7.5).
package procurement

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
)

// PackageFilter selects a page of a Tender's Packages in package-list order.
type PackageFilter struct {
	State *procurement.PackageState
	// AfterOrdinal is the ordinal of the last Package of the previous page.
	AfterOrdinal *int
	Limit        int
}

// PackageListDeliverable is an approved Deliverable of a Stage-level subcontractor_procurement Stage, with the profile
// version it pinned, which names the package list's key.
type PackageListDeliverable struct {
	Key            string
	ProfileVersion string
}

type PackageStore interface {
	List(ctx context.Context, tenantID, tenderID uuid.UUID, f PackageFilter) ([]procurement.Package, error)
	// Get reads a Package of the Tender with its counts; another Tender's Package answers ErrNotFound.
	Get(ctx context.Context, tenantID, tenderID, packageID uuid.UUID) (procurement.Package, error)
	GetForUpdate(ctx context.Context, tenantID, tenderID, packageID uuid.UUID) (procurement.Package, error)
	// Insert takes the next free ordinal. It answers ErrOrdinalTaken when a concurrent creation took it, and
	// ErrPackageLimit past ordinal 250.
	Insert(ctx context.Context, id, tenantID, tenderID uuid.UUID, in procurement.NewPackage) (procurement.Package, error)
	// Update replaces the named fields of a Package at the version that is not selected or abandoned; no match
	// answers ErrNotFound.
	Update(ctx context.Context, tenantID, packageID uuid.UUID, version int64, p procurement.Patch) error
	SectionOfTender(ctx context.Context, tenantID, tenderID, sectionID uuid.UUID) (bool, error)
	ApprovedPackageListCandidates(ctx context.Context, tenantID, tenderID uuid.UUID) ([]PackageListDeliverable, error)
	// Abandon moves an open Package to abandoned with the reason by_user; another state answers ErrNotFound.
	Abandon(ctx context.Context, tenantID, packageID uuid.UUID) error
	// AbandonOpenOnClose abandons the Tender's open Packages with the reason tender_closed. Each Package returned
	// carries the state it had before the move.
	AbandonOpenOnClose(ctx context.Context, tenantID, tenderID uuid.UUID) ([]procurement.Package, error)
	// MoveToIssued moves a drafting Package with an offer due date to issued; another answers ErrNotFound.
	MoveToIssued(ctx context.Context, tenantID, packageID uuid.UUID) error
	// Retender moves a Package to drafting in its next round, with the new offer due date when one is given, and
	// returns the round; a Package that cannot be re-tendered answers ErrNotFound.
	Retender(ctx context.Context, tenantID, packageID uuid.UUID, offerDueAt *time.Time) (int, error)
	Find(ctx context.Context, tenantID, packageID uuid.UUID) (procurement.Package, error)
	// Close moves an issued Package whose offer due date has passed to offers_received; another answers ErrNotFound.
	Close(ctx context.Context, tenantID, packageID uuid.UUID) error
	// MoveToEvaluation moves an offers_received Package to under_evaluation; another answers ErrNotFound.
	MoveToEvaluation(ctx context.Context, tenantID, packageID uuid.UUID) error
	// MoveToSelected moves an under_evaluation Package to selected; another answers ErrNotFound.
	MoveToSelected(ctx context.Context, tenantID, packageID uuid.UUID) error
	ClaimCloses(ctx context.Context, batch int, lease time.Duration) ([]PackageRef, error)
	ClaimReminders(ctx context.Context, since, until time.Time, batch int, lease time.Duration) ([]PackageRef, error)
	// HasLiveStage reports whether the Package has a Stage of the type that has not ended.
	HasLiveStage(ctx context.Context, tenantID, packageID uuid.UUID, stageType string) (bool, error)
}

type PackageRef struct {
	TenantID  uuid.UUID
	PackageID uuid.UUID
}

// InvitationEffects are the Commercial module's moves of a Package's invitations, run in the caller's transaction.
type InvitationEffects interface {
	// WithdrawOpen withdraws the invited and acknowledged invitations of the Packages with the reason package_abandoned
	// and appends InvitationWithdrawn for each (§7.5.5 step 4, §7.5.10 step 2).
	WithdrawOpen(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID uuid.UUID, packageIDs []uuid.UUID) error
	// WithdrawSelected withdraws the selected invitation of the round with the reason given and appends
	// InvitationWithdrawn (§7.5.4 step 6).
	WithdrawSelected(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID, packageID uuid.UUID, round int,
		reason string) error
	// IssueVendors answers the vendor of each named invitation, in order. Each is an invitation of the Package's round in
	// status invited or acknowledged, otherwise SUBMISSION_REFERENCE_INVALID naming invitation_ids (§7.4.15 step 10).
	IssueVendors(ctx context.Context, tenantID, tenderID, packageID uuid.UUID, round int, ids []uuid.UUID) ([]uuid.UUID, error)
	// RecordVendors answers the vendor of each named invitation of the Package, of any round and status, in order, otherwise
	// SUBMISSION_REFERENCE_INVALID naming invitation_ids (§7.4.16 step 4).
	RecordVendors(ctx context.Context, tenantID, tenderID, packageID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error)
	// MarkIssued sets the issuing record on the named invitations that have none (§7.4.15 step 19).
	MarkIssued(ctx context.Context, tenantID, packageID uuid.UUID, round int, ids []uuid.UUID, submissionID uuid.UUID) error
	CloseRound(ctx context.Context, actor evidence.Actor, tenantID, tenderID, packageID uuid.UUID, round int) error
	RoundOffers(ctx context.Context, tenantID, packageID uuid.UUID, round int) (int, error)
	// CheckSelectable answers DECISION_REFERENCE_INVALID for an invitation that is not of the Package's round in status
	// offer_received or late, and SELECTED_OFFER_MISSING for one with no offer amount (§7.4.2 step 11).
	CheckSelectable(ctx context.Context, tenantID, tenderID, packageID uuid.UUID, round int, invitationID uuid.UUID) error
	// Select sets the invitation's selection time; an invitation that can no longer be selected answers
	// SELECTED_OFFER_MISSING (§7.4.5).
	Select(ctx context.Context, tenantID, packageID uuid.UUID, round int, invitationID uuid.UUID, at time.Time) error
	// CheckVendor answers VENDOR_NOT_FOUND for a vendor the tenant's vendor copy does not hold.
	CheckVendor(ctx context.Context, tenantID, vendorID uuid.UUID) error
	// OfferArrived moves the vendor's invitation of the Package's round to offer_received or late, by whether the offer
	// arrived by the due date, and appends InvitationMoved. It answers false when the vendor has no invitation that moves.
	OfferArrived(ctx context.Context, actor evidence.Actor, traceID string, tenantID, tenderID, packageID, vendorID uuid.UUID,
		at time.Time) (bool, error)
}

// VendorIssues reads every issue sent to a Package's vendors, from its vendor_package Submission records.
type VendorIssues interface {
	VendorIssues(ctx context.Context, tenantID, packageID uuid.UUID) ([]procurement.Issue, error)
}
