package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

type Instance struct {
	ID            uuid.UUID
	BusinessKey   string
	Status        lifecycle.InstanceStatus
	RecordVersion int64
}

type StartRequest struct {
	WorkflowVersionID uuid.UUID
	TenderID          uuid.UUID
	StageID           uuid.UUID
	OverrideMap       json.RawMessage
	BaseDate          *time.Time
	StartedBy         uuid.UUID
}

type EngineErrorKind int

const (
	EngineUnavailable EngineErrorKind = iota
	EngineRefused
	EngineForbidden
	EngineDuplicate
	EngineAlreadyTerminal
	EngineInvalidState
)

type EngineError struct {
	Kind EngineErrorKind
	Code string
	Err  error
}

func (e *EngineError) Error() string { return "workflow engine: " + e.Code }
func (e *EngineError) Unwrap() error { return e.Err }

func EngineErrorKindOf(err error) (EngineErrorKind, bool) {
	var e *EngineError
	if errors.As(err, &e) {
		return e.Kind, true
	}
	return 0, false
}

// Step is an open task of an instance with its active holders.
type Step struct {
	ID         uuid.UUID
	InstanceID uuid.UUID
	NodeKey    string
	Status     string
	DueAt      *time.Time
	Holders    []uuid.UUID
}

type WorkflowEngine interface {
	// OpenSteps reads the READY and IN_PROGRESS tasks with the caller's identity,
	// of one instance or of one assignee.
	OpenSteps(ctx context.Context, caller identity.Identity, instanceID, assignee *uuid.UUID) ([]Step, error)
	// MyOpenSteps reads the caller's READY and IN_PROGRESS tasks, at most 100 of
	// each, on the dashboard timeout. complete is false when a page was full (§7.1.4 step 7).
	MyOpenSteps(ctx context.Context, caller identity.Identity) (steps []Step, complete bool, err error)
	Start(ctx context.Context, tenantID uuid.UUID, req StartRequest) (Instance, error)
	Instance(ctx context.Context, tenantID, instanceID uuid.UUID) (Instance, error)
	FindByBusinessKey(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (Instance, bool, error)
	Pause(ctx context.Context, tenantID uuid.UUID, inst Instance) error
	Resume(ctx context.Context, tenantID uuid.UUID, inst Instance) error
	Cancel(ctx context.Context, tenantID uuid.UUID, inst Instance) error
	MoveBaseDate(ctx context.Context, tenantID uuid.UUID, inst Instance, baseDate time.Time) error
}

type StageRef struct {
	TenantID uuid.UUID
	StageID  uuid.UUID
}

type TerminalFailure struct {
	ID        uuid.UUID
	TenantID  uuid.UUID
	TenderID  *uuid.UUID
	Operation string
	SubjectID *uuid.UUID
	Inputs    map[string]any
	Attempts  int
	ErrorCode string
	At        time.Time
}

// EngineStore holds the Stage columns of the Stage retry job and the engine events. Each call names
// its tenant, because a loop item carries no request identity.
type EngineStore interface {
	ClaimEngineCalls(ctx context.Context, batch int, lease time.Duration) ([]StageRef, error)
	ClaimTenderEngineCalls(ctx context.Context, tenantID, tenderID uuid.UUID, lease time.Duration) ([]uuid.UUID, error)
	ClaimStageStart(ctx context.Context, tenantID, stageID uuid.UUID, lease time.Duration) (bool, error)
	EngineStage(ctx context.Context, tenantID, stageID uuid.UUID) (lifecycle.EngineStage, error)
	LockEngineStage(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (lifecycle.EngineStage, error)
	RecordStartAccepted(ctx context.Context, tenantID, stageID, instanceID uuid.UUID, baseDateSent *time.Time) error
	RecordApplied(ctx context.Context, tenantID, stageID uuid.UUID, posture lifecycle.Posture) error
	RecordAttemptFailed(ctx context.Context, tenantID, stageID uuid.UUID, next time.Time) (int, error)
	Park(ctx context.Context, tenantID, stageID uuid.UUID) error
	RecordEnded(ctx context.Context, tenantID, stageID uuid.UUID) error
	// Rearm sets the applied posture and arms the next engine call, unless the instance has ended.
	Rearm(ctx context.Context, tenantID, stageID uuid.UUID, applied lifecycle.Posture) error
	// SetStatus records the instance status an engine event reported, unless a newer one is held.
	SetStatus(ctx context.Context, tenantID, stageID uuid.UUID, status string, at time.Time) error
	RecordBaseDateApplied(ctx context.Context, tenantID, stageID uuid.UUID, sent time.Time) error
	CancelStage(ctx context.Context, tenantID, stageID uuid.UUID, from string) error
	InsertTerminalFailure(ctx context.Context, f TerminalFailure) error
}

// FailureRecorder writes a terminal-failure record for any module, inside the
// caller's transaction (§7.1.0 terminal failure).
type FailureRecorder interface {
	Record(ctx context.Context, f TerminalFailure) error
}
