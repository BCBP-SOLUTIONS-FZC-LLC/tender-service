package lifecycle

import (
	"time"

	"github.com/google/uuid"
)

const (
	StageCancelled = "cancelled"
	// StageCompleted ends the Stage row of a type whose package workflows run one per Package (§2.2.1).
	StageCompleted = "completed"
)

// States of a Tender Strategy Stage that a strategy revision moves (§7.1.21 step 9).
const (
	StrategyApproved   = "approved"
	StrategySuperseded = "superseded"
)

type Stage struct {
	ID                 uuid.UUID
	TenantID           uuid.UUID
	TenderID           uuid.UUID
	PackageID          *uuid.UUID
	Type               string
	State              string
	WorkflowID         uuid.UUID
	WorkflowVersionID  uuid.UUID
	InstanceID         *uuid.UUID
	Wanted             Posture
	Applied            *Posture
	EngineEndedAt      *time.Time
	EngineAttempts     int
	StartedBySubjectID uuid.UUID
	StartedAt          *time.Time
	EndedAt            *time.Time
	CreatedAt          time.Time
	RecordVersion      int64
}

// NewStage is a Stage to insert. Its base date and wanted posture come from the locked Tender row (§7.1.21 step 17).
type NewStage struct {
	ID                uuid.UUID
	TenantID          uuid.UUID
	TenderID          uuid.UUID
	PackageID         *uuid.UUID
	Type              string
	WorkflowID        uuid.UUID
	WorkflowVersionID uuid.UUID
	AssigneeOverrides []byte
	StartedBy         uuid.UUID
	// StartedByService marks a Stage the service starts under the automation principal; a person's start leaves it false.
	StartedByService bool
}

type Cursor struct {
	At time.Time
	ID uuid.UUID
}
