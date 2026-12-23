package authoring

import (
	"time"

	"github.com/google/uuid"
)

type ClarificationState string

const (
	ClarificationDrafted    ClarificationState = "drafted"
	ClarificationIssued     ClarificationState = "issued"
	ClarificationResponded  ClarificationState = "responded"
	ClarificationAccepted   ClarificationState = "accepted"
	ClarificationFollowedUp ClarificationState = "followed_up"
)

// Clarification is one Clarification Register item (§2.11.3). Its question, response and acceptance note are one
// protected value.
type Clarification struct {
	ID                      uuid.UUID
	TenantID                uuid.UUID
	TenderID                uuid.UUID
	StageID                 *uuid.UUID
	PackageID               *uuid.UUID
	VendorID                *uuid.UUID
	FromCounterparty        bool
	RaisedByDepartmentID    *uuid.UUID
	Round                   int
	ParentItemID            *uuid.UUID
	State                   ClarificationState
	Reference               *string
	Impact                  *string
	Confidential            bool
	Late                    bool
	SourceDocumentVersionID *uuid.UUID
	IssuedInSubmissionID    *uuid.UUID
	IssuedAt                *time.Time
	RespondedAt             *time.Time
	AcceptedAt              *time.Time
	Protected               string
	// AuthoredBySubjectID is the user who created the item; nil for an item no user created (§19.4 step 3).
	AuthoredBySubjectID *uuid.UUID
	RecordVersion       int64
	CreatedAt           time.Time
}

// ClarificationText is the protected value of an item.
type ClarificationText struct {
	Question       string  `json:"question"`
	Response       *string `json:"response,omitempty"`
	AcceptanceNote *string `json:"acceptance_note,omitempty"`
}

// ChainLink is one item of the chain of follow-ups an item belongs to.
type ChainLink struct {
	ID    uuid.UUID
	State ClarificationState
	Round int
	// Confidential keeps the link from a caller who may not read the item.
	Confidential bool
}

// SubmissionClarification is the Submission record kind that issues company questions (§7.3.21 step 7).
const SubmissionClarification = "clarification"

// SubmissionRecord is the part of a recorded Submission the issue of an item reads.
type SubmissionRecord struct {
	ID       uuid.UUID
	TenderID uuid.UUID
	Kind     string
	SentAt   time.Time
}

// GapText is the protected value of a gap: its description and, once accepted, the assumption it was accepted on.
type GapText struct {
	Description string  `json:"description"`
	Assumption  *string `json:"assumption,omitempty"`
	Note        *string `json:"note,omitempty"`
}
