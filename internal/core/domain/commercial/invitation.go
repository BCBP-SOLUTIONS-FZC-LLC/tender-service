package commercial

import (
	"errors"
	"math/big"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

type InvitationStatus string

const (
	InvitationInvited       InvitationStatus = "invited"
	InvitationAcknowledged  InvitationStatus = "acknowledged"
	InvitationDeclined      InvitationStatus = "declined"
	InvitationOfferReceived InvitationStatus = "offer_received"
	InvitationLate          InvitationStatus = "late"
	InvitationNoResponse    InvitationStatus = "no_response"
	InvitationWithdrawn     InvitationStatus = "withdrawn"
)

func (s InvitationStatus) Valid() bool {
	switch s {
	case InvitationInvited, InvitationAcknowledged, InvitationDeclined, InvitationOfferReceived, InvitationLate,
		InvitationNoResponse, InvitationWithdrawn:
		return true
	}
	return false
}

// Withdrawal reasons a person states; the system alone uses package_abandoned (§7.6.2 step 12).
const (
	WithdrawnByCompany        = "company_withdrew"
	WithdrawnByVendor         = "vendor_withdrew"
	WithdrawnPackageAbandoned = "package_abandoned"
)

func ValidWithdrawReason(s string) bool { return s == WithdrawnByCompany || s == WithdrawnByVendor }

const (
	EntryInvitationMoved     = "InvitationMoved"
	EntryInvitationWithdrawn = "InvitationWithdrawn"
)

// ErrDuplicateInvitation is a second invitation of one vendor to one Package round.
var ErrDuplicateInvitation = errors.New("commercial: vendor already invited to the round")

// Invitation is one vendor's invitation to one Package round, with its vendor as the copy holds it.
type Invitation struct {
	ID                      uuid.UUID
	TenantID                uuid.UUID
	PackageID               uuid.UUID
	VendorID                uuid.UUID
	VendorName              string
	VendorArchived          bool
	VendorPrequalifiedUntil *string
	ClientApproval          *string
	Round                   int
	Status                  InvitationStatus
	WithdrawnReason         *string
	IssuedSubmissionID      *uuid.UUID
	OfferAmount             *string
	OfferCurrency           *string
	SelectedAt              *time.Time
	RecordVersion           int64
	UpdatedAt               time.Time
}

// Vendor is the part of a vendor copy an invitation checks.
type Vendor struct {
	ID       uuid.UUID
	Name     string
	Archived bool
}

// HistoryItem is one invitation of a vendor across the tenant's Tenders.
type HistoryItem struct {
	InvitationID     uuid.UUID
	TenderID         uuid.UUID
	TenderTitle      string
	TenderRestricted bool
	PackageID        uuid.UUID
	PackageName      string
	Round            int
	Status           InvitationStatus
	OfferAmount      *string
	OfferCurrency    *string
	SelectedAt       *time.Time
}

// userMoves are the moves the status route makes (§7.6.2 step 9).
var userMoves = map[InvitationStatus][]InvitationStatus{
	InvitationAcknowledged:  {InvitationInvited},
	InvitationDeclined:      {InvitationInvited, InvitationAcknowledged},
	InvitationOfferReceived: {InvitationInvited, InvitationAcknowledged},
	InvitationWithdrawn:     {InvitationInvited, InvitationAcknowledged, InvitationOfferReceived, InvitationLate},
}

// UserMove reports whether the status route moves an invitation from one status to another.
func UserMove(from, to InvitationStatus) bool {
	for _, f := range userMoves[to] {
		if f == from {
			return true
		}
	}
	return false
}

// NeedsIssue reports whether a move needs the Package issued (§7.6.2 step 10).
func NeedsIssue(to InvitationStatus) bool {
	return to == InvitationAcknowledged || to == InvitationDeclined || to == InvitationOfferReceived
}

// OfferEditable reports whether an invitation's status takes an offer amount (§7.6.2 step 8).
func OfferEditable(s InvitationStatus) bool {
	return s == InvitationInvited || s == InvitationAcknowledged || s == InvitationOfferReceived || s == InvitationLate
}

// PositiveMoney reports whether s is a money amount above zero.
func PositiveMoney(s string) bool {
	if !money.MatchString(s) {
		return false
	}
	r, ok := new(big.Rat).SetString(s)
	return ok && r.Sign() > 0
}

func ValidCurrency(s string) bool { return currencyCode.MatchString(s) }

// MovedFacts is the InvitationMoved payload; from is empty for a new invitation.
func MovedFacts(i Invitation, from, to InvitationStatus) map[string]any {
	var f any
	if from != "" {
		f = string(from)
	}
	return map[string]any{
		"invitation_id": i.ID, "package_id": i.PackageID, "vendor_id": i.VendorID, "round": i.Round, "from_state": f, "to_state": string(to),
	}
}

// WithdrawnFacts is the InvitationWithdrawn payload (§7.6.2 step 14).
func WithdrawnFacts(i Invitation, reason string) map[string]any {
	return map[string]any{"invitation_id": i.ID, "package_id": i.PackageID, "vendor_id": i.VendorID, "round": i.Round, "reason": reason}
}

func init() {
	evidence.RegisterShape(EntryInvitationMoved, "invitation_id", "package_id", "vendor_id", "round", "from_state", "to_state")
	evidence.RegisterShape(EntryInvitationWithdrawn, "invitation_id", "package_id", "vendor_id", "round", "reason")
}
