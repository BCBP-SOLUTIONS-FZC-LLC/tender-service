package sealing

import (
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

type DecisionKind string

const (
	KindReject                 DecisionKind = "reject"
	KindBid                    DecisionKind = "bid"
	KindNoBid                  DecisionKind = "no_bid"
	KindWithdraw               DecisionKind = "withdraw"
	KindEOIResponse            DecisionKind = "eoi_response"
	KindPrequalificationPursue DecisionKind = "prequalification_pursuit"
	KindStrategyApproval       DecisionKind = "strategy_approval"
	KindVendorSelection        DecisionKind = "vendor_selection"
	KindPrice                  DecisionKind = "price"
	KindValidityExtension      DecisionKind = "validity_extension"
	KindRevisedOffer           DecisionKind = "revised_offer"
	KindContractAcceptance     DecisionKind = "contract_acceptance"
)

type DecisionState string

const (
	DecisionAwaiting  DecisionState = "awaiting_approval"
	DecisionSealed    DecisionState = "sealed"
	DecisionCancelled DecisionState = "cancelled"
)

// Cancel reasons (§7.4.7, §7.4.22).
const (
	CancelByAuthor     = "withdrawn_by_author"
	CancelTenderClosed = "tender_closed"
)

// Evidence entries and the event of the module's decisions.
const (
	EntryDecisionRecorded       = "DecisionRecorded"
	EntryDecisionApprovalFilled = "DecisionApprovalFilled"
	EntryDecisionCancelled      = "DecisionCancelled"
	EventDecisionRecorded       = "TenderDecisionRecorded"
)

var outcomes = map[DecisionKind][]string{
	KindReject: {"reject"}, KindBid: {"bid"}, KindNoBid: {"no_bid"}, KindWithdraw: {"withdraw"},
	KindEOIResponse: {"respond", "decline"}, KindPrequalificationPursue: {"pursue", "decline"}, KindStrategyApproval: {"approved"},
	KindVendorSelection: {"selected"}, KindPrice: {"approved"}, KindValidityExtension: {"accept", "refuse"},
	KindRevisedOffer: {"make", "decline"}, KindContractAcceptance: {"accept"},
}

var kindStates = map[DecisionKind][]lifecycle.State{
	KindReject: {lifecycle.StateReceived},
	KindBid:    {lifecycle.StateAssessing}, KindNoBid: {lifecycle.StateAssessing}, KindEOIResponse: {lifecycle.StateAssessing},
	KindPrequalificationPursue: {lifecycle.StateAssessing},
	KindWithdraw: {lifecycle.StateReceived, lifecycle.StateAssessing, lifecycle.StateActive, lifecycle.StateSubmitted, lifecycle.StateWon,
		lifecycle.StateOnHold},
	KindStrategyApproval: {lifecycle.StateActive}, KindVendorSelection: {lifecycle.StateActive}, KindPrice: {lifecycle.StateActive},
	KindValidityExtension: {lifecycle.StateSubmitted}, KindRevisedOffer: {lifecycle.StateSubmitted},
	KindContractAcceptance: {lifecycle.StateWon},
}

// LegalOutcome reports whether the pair of kind and outcome is one of the sixteen legal pairs (§7.4.2 step 6).
func LegalOutcome(kind DecisionKind, outcome string) bool {
	return slices.Contains(outcomes[kind], outcome)
}

// AllowedIn reports whether a decision of the kind may be taken on a Tender in the state (§7.4.2 step 9).
func AllowedIn(kind DecisionKind, state lifecycle.State) bool {
	return slices.Contains(kindStates[kind], state)
}

// Decision is a decision record with its approval slots (§2.12).
type Decision struct {
	ID              uuid.UUID
	TenantID        uuid.UUID
	TenderID        uuid.UUID
	Kind            DecisionKind
	Outcome         string
	State           DecisionState
	StageID         *uuid.UUID
	StepKey         *string
	DeliverableID   *uuid.UUID
	OfferRound      *int
	PackageID       *uuid.UUID
	InvitationID    *uuid.UUID
	RiskProfileID   *uuid.UUID
	AccountableID   uuid.UUID
	TakenAt         time.Time
	AuthTime        time.Time
	Inputs          map[string]any
	RationaleHash   string
	Protected       string
	CanonicalHash   *string
	Seal            []byte
	TimestampToken  []byte
	SealKeyVersion  *int
	SealedAt        *time.Time
	StepCompletedAt *time.Time
	CancelledAt     *time.Time
	CancelledBy     *uuid.UUID
	CancelReason    *string
	RecordVersion   int64
	Slots           []Slot
}

// Slot is one approval a decision waits for: a tenant role, or a department and a role level (§2.12.2 step 7).
type Slot struct {
	ID           uuid.UUID
	ApproverRole *string
	DepartmentID *uuid.UUID
	RoleLevel    *string
	ApprovedBy   *uuid.UUID
	ApprovedAt   *time.Time
	AuthTime     *time.Time
	Warnings     []string
}

// Open reports whether no one has filled the slot.
func (s Slot) Open() bool { return s.ApprovedAt == nil }

// ApprovalLimit is a tenant setting that names a further approver for a decision kind above a value or a risk score
// (§2.18.9).
type ApprovalLimit struct {
	DecisionKind         DecisionKind `json:"decision_kind"`
	MinValue             *string      `json:"min_value,omitempty"`
	MinRiskScore         *float64     `json:"min_risk_score,omitempty"`
	ApproverRole         *string      `json:"approver_role,omitempty"`
	ApproverDepartmentID *uuid.UUID   `json:"approver_department_id,omitempty"`
	ApproverRoleLevel    *string      `json:"approver_role_level,omitempty"`
}

// ValidityRequest is the client's current request to extend the offer validity to a date (§2.13.6).
type ValidityRequest struct {
	ID         uuid.UUID
	ValidUntil time.Time
}

// RiskRef is the Risk Profile version a decision records and whose score approval limits compare against.
type RiskRef struct {
	ID          uuid.UUID
	Version     int
	Score       string
	RuleVersion string
}
