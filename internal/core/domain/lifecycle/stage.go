package lifecycle

import (
	"time"

	"github.com/google/uuid"
)

const StageCancelled = "cancelled"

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

type StageCursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}
