package sealing

import (
	"math/big"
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

var stepResultKeys = map[DecisionKind]string{
	KindBid: "bid_decision", KindNoBid: "bid_decision", KindEOIResponse: "eoi_decision", KindPrequalificationPursue: "prequalification_decision",
	KindStrategyApproval: "strategy_decision", KindVendorSelection: "vendor_selection_decision", KindPrice: "price_decision",
	KindValidityExtension: "validity_extension_decision", KindRevisedOffer: "revised_offer_decision", KindContractAcceptance: "contract_decision",
}

// StepResultKey is the key of the result a sealed decision of the kind completes its workflow step with (§7.4.9 step
// 4). A kind with no workflow step answers false.
func StepResultKey(kind DecisionKind) (string, bool) {
	k, ok := stepResultKeys[kind]
	return k, ok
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
	ID             uuid.UUID
	TenantID       uuid.UUID
	TenderID       uuid.UUID
	Kind           DecisionKind
	Outcome        string
	State          DecisionState
	StageID        *uuid.UUID
	StepKey        *string
	DeliverableID  *uuid.UUID
	OfferRound     *int
	PackageID      *uuid.UUID
	InvitationID   *uuid.UUID
	RiskProfileID  *uuid.UUID
	AccountableID  uuid.UUID
	TakenAt        time.Time
	AuthTime       time.Time
	Inputs         map[string]any
	RationaleHash  string
	Protected      string
	CanonicalHash  *string
	Seal           []byte
	TimestampToken []byte
	SealKeyVersion *int
	// SealVersion and TSAProfile are the seal's format version and timestamp authority profile, set with the seal.
	SealVersion     *int
	TSAProfile      *string
	SealedAt        *time.Time
	StepTaskID      *uuid.UUID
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

// Matches reports whether the person fills the slot: by holding its role, or its level or a higher one in its
// department (§7.4.6 step 6).
func (s Slot) Matches(roles []string, departments map[uuid.UUID]int) bool {
	if s.ApproverRole != nil {
		return slices.Contains(roles, *s.ApproverRole)
	}
	if s.DepartmentID == nil || s.RoleLevel == nil {
		return false
	}
	rank, ok := levelRank[*s.RoleLevel]
	return ok && departments[*s.DepartmentID] >= rank
}

var levelRank = map[string]int{"preparator": 1, "reviewer": 2, "approver": 3}

// KnownRoleLevel reports whether level is one a decision approval slot can hold.
func KnownRoleLevel(level string) bool {
	_, ok := levelRank[level]
	return ok
}

// Slot warnings (§7.4.6 step 7).
const (
	WarnSamePersonMultipleSlots = "same_person_multiple_slots"
	WarnApproverIsDecider       = "approver_is_decider"
)

// WaitingItem is one open slot an approver matches, with its decision and Tender (§7.4.8).
type WaitingItem struct {
	DecisionID             uuid.UUID
	TenderID               uuid.UUID
	TenderTitle            string
	TenderRestricted       bool
	Kind                   DecisionKind
	Outcome                string
	TakenAt                time.Time
	AccountableID          uuid.UUID
	SlotID                 uuid.UUID
	ApproverRole           *string
	DepartmentID           *uuid.UUID
	RoleLevel              *string
	EstimatedValue         *string
	EstimatedValueCurrency *string
	DeliverableID          *uuid.UUID
}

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

// ExchangeRate is the company's finance-approved rate of one currency: how much of the base currency one unit is worth,
// from which date and by which source (§2.18.9).
type ExchangeRate struct {
	Currency string `json:"currency"`
	Rate     string `json:"rate"`
	AsOf     string `json:"as_of"`
	Source   string `json:"source"`
}

// LimitSettings is the tenant's approval limits with the currency of their minimum values and its exchange rates
// (§2.18.9), and whether one person may fill several approval slots of a decision (§7.4.6 step 7).
type LimitSettings struct {
	Limits               []ApprovalLimit
	BaseCurrency         *string
	Rates                []ExchangeRate
	SingleSeniorApprover bool
}

// Converted is a value in the base currency, with the rate that converted it; Rate is nil for a value already in it.
type Converted struct {
	Amount   string
	Currency string
	Rate     *ExchangeRate
}

// ToBase answers the value in the base currency, rounded to two decimals, or false when it cannot be converted.
func (s LimitSettings) ToBase(v Money) (Converted, bool) {
	if s.BaseCurrency == nil || v.Currency == nil {
		return Converted{}, false
	}
	if *v.Currency == *s.BaseCurrency {
		return Converted{Amount: v.Amount, Currency: *s.BaseCurrency}, true
	}
	i := slices.IndexFunc(s.Rates, func(r ExchangeRate) bool { return r.Currency == *v.Currency })
	if i < 0 {
		return Converted{}, false
	}
	used := s.Rates[i]
	amount, okAmount := new(big.Rat).SetString(v.Amount)
	rate, okRate := new(big.Rat).SetString(used.Rate)
	if !okAmount || !okRate || rate.Sign() <= 0 {
		return Converted{}, false
	}
	return Converted{Amount: amount.Mul(amount, rate).FloatString(2), Currency: *s.BaseCurrency, Rate: &used}, true
}

// HasLimit reports whether any limit of the kind exists.
func (s LimitSettings) HasLimit(kind DecisionKind) bool {
	return slices.ContainsFunc(s.Limits, func(l ApprovalLimit) bool { return l.DecisionKind == kind })
}

// HasValueLimit reports whether a limit of the kind names a minimum value.
func (s LimitSettings) HasValueLimit(kind DecisionKind) bool {
	for _, l := range s.Limits {
		if l.DecisionKind == kind && l.MinValue != nil {
			return true
		}
	}
	return false
}

// HasRiskLimit reports whether a limit of the kind names a minimum risk score.
func (s LimitSettings) HasRiskLimit(kind DecisionKind) bool {
	for _, l := range s.Limits {
		if l.DecisionKind == kind && l.MinRiskScore != nil {
			return true
		}
	}
	return false
}

// Money is an amount with its currency, as a decision's value is compared with the limits (§2.12.2).
type Money struct {
	Amount   string
	Currency *string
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
