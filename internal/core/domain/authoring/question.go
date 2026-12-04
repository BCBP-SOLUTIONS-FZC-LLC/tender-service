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
}
