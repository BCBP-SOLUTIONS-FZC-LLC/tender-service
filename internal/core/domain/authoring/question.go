package authoring

import (
	"time"

	"github.com/google/uuid"
)

type QuestionState string

const (
	QuestionOpen     QuestionState = "open"
	QuestionYes      QuestionState = "yes"
	QuestionDeclined QuestionState = "declined"
)

// Question is a participation question asked of a Deliverable's owning department (§2.9.1, §7.3.29).
type Question struct {
	ID              uuid.UUID
	TenantID        uuid.UUID
	TenderID        uuid.UUID
	StageID         uuid.UUID
	PackageID       *uuid.UUID
	DeliverableKey  string
	DepartmentID    uuid.UUID
	NodeKey         string
	ProfileVersion  string
	Plan            Plan
	State           QuestionState
	AnsweredBy      *uuid.UUID
	AnsweredAt      *time.Time
	DeliverableID   *uuid.UUID
	StepCompletedAt *time.Time
	RecordVersion   int64
	CreatedAt       time.Time
	// StageEnded and InstanceID are read with the question from its Stage.
	StageEnded bool
	InstanceID *uuid.UUID
}

// Preference is a person's drafting preference for one capability (§7.3.23).
type Preference struct {
	ID            uuid.UUID
	TenantID      uuid.UUID
	UserID        uuid.UUID
	Capability    string
	Automation    bool
	RecordVersion int64
	UpdatedAt     time.Time
}

// AddendumItem is a flagged document version that awaits a Tender Admin's decision (§5.2.3.7.1).
type AddendumItem struct {
	VersionID    uuid.UUID
	TenderID     uuid.UUID
	TenderTitle  string
	Restricted   bool
	DocumentID   uuid.UUID
	VersionNo    int
	Name         *string
	DocumentRole string
	ReceivedAt   time.Time
	Reasons      []string
}
