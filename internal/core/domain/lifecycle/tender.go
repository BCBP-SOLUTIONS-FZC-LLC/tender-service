// Package lifecycle holds the Tender and its Stages (LLD §2.1 to §2.5).
package lifecycle

import (
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Sentinel errors of the lifecycle store.
var (
	ErrNotFound        = errors.New("not found")
	ErrVersionConflict = errors.New("record version conflict")
	ErrStateChanged    = errors.New("state changed since it was read")
)

// State is a Tender state (§2.1.1).
type State string

// Tender states.
const (
	StateReceived   State = "received"
	StateAssessing  State = "assessing"
	StateRejected   State = "rejected"
	StateDeclined   State = "declined"
	StateActive     State = "active"
	StateSubmitted  State = "submitted"
	StateWon        State = "won"
	StateContracted State = "contracted"
	StateLost       State = "lost"
	StateLapsed     State = "lapsed"
	StateWithdrawn  State = "withdrawn"
	StateOnHold     State = "on_hold"
)

// Closed reports whether the state is terminal (§2.1.2).
func (s State) Closed() bool {
	switch s {
	case StateRejected, StateDeclined, StateContracted, StateLost, StateLapsed, StateWithdrawn:
		return true
	case StateReceived, StateAssessing, StateActive, StateSubmitted, StateWon, StateOnHold:
		return false
	}
	return false
}

// Tender is one Tender row.
type Tender struct {
	ID                     uuid.UUID
	TenantID               uuid.UUID
	State                  State
	HeldFromState          *State
	Title                  string
	ClientID               *uuid.UUID
	ClientName             *string
	ClientReference        *string
	ReissuesTenderID       *uuid.UUID
	Restricted             bool
	SharedDepartmentIDs    []uuid.UUID
	DepartmentsVersion     int64
	SubmissionDeadline     *time.Time
	OfferValidUntil        *time.Time
	ClarificationDeadline  *time.Time
	ContractExecutedOn     *string
	Sector                 *string
	Region                 *string
	BidCostHours           *string
	BidCostAmount          *string
	BidCostCurrency        *string
	ExpectedIssueDate      *string
	EstimatedValue         *string
	EstimatedValueCurrency *string
	BDOwnerUserID          *uuid.UUID
	WinProbabilityPct      *int
	Regime                 *string
	Structure              *string
	ReceivedAt             time.Time
	StateChangedAt         time.Time
	TerminalAt             *time.Time
	RecordVersion          int64
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

// LiveStage is a Stage that has not ended, as the headline and the detail show it.
type LiveStage struct {
	ID            uuid.UUID
	TenderID      uuid.UUID
	Type          string
	State         string
	PackageID     *uuid.UUID
	WorkflowEnded bool
}

var stageNames = map[string]string{
	"expression_of_interest":    "Expression of Interest",
	"prequalification":          "Prequalification",
	"bid_no_bid":                "Bid/No-Bid",
	"tender_strategy":           "Tender Strategy",
	"bid_preparation":           "Clarification and Bid Preparation",
	"subcontractor_procurement": "Subcontractor Procurement",
	"vendor_bid_evaluation":     "Vendor Bid Evaluation",
	"post_bid_award":            "Post-Bid Award",
	"generic":                   "Workflow",
}

// Headline composes the displayed status from the Tender's state and its live
// Stages, each Stage type named once in the order first seen (§2.1.3).
func Headline(state State, live []LiveStage) string {
	head := displayState(state)
	var names []string
	seen := map[string]bool{}
	for _, s := range live {
		if seen[s.Type] {
			continue
		}
		seen[s.Type] = true
		name, ok := stageNames[s.Type]
		if !ok {
			name = s.Type
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return head
	}
	return head + ": " + strings.Join(names, ", ")
}

func displayState(s State) string {
	if s == StateOnHold {
		return "On hold"
	}
	str := string(s)
	if str == "" {
		return ""
	}
	return strings.ToUpper(str[:1]) + str[1:]
}
