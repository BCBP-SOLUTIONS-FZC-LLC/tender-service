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
	ID uuid.UUID
	// SubjectID is the caller's identifier of what the instance is about, as the engine returns it in a list.
	SubjectID     string
	BusinessKey   string
	Status        lifecycle.InstanceStatus
	RecordVersion int64
	// LiveNodes are the nodes of the instance's open tasks and the current nodes that hold no task, such as a receive
	// node, when the read returns its tasks.
	LiveNodes []string
	// Tasks are the tasks the read returns, whatever their status.
	Tasks []Step
	// BaseDate is the date the instance's relative due dates count from, when the read returns one.
	BaseDate *time.Time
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
	// EngineUnmapped is an answer §16.2.1 does not map. It answers 500 INTERNAL_ERROR in a request (§16.1.5 rule 4).
	EngineUnmapped
)

type EngineError struct {
	Kind EngineErrorKind
	Code string
	// NodeKeys are the workflow nodes an ASSIGNEE_INELIGIBLE refusal names.
	NodeKeys []string
	Err      error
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
	ID            uuid.UUID
	InstanceID    uuid.UUID
	NodeKey       string
	Status        string
	RecordVersion int64
	DueAt         *time.Time
	Holders       []uuid.UUID
}

// Task is one task as the engine's task read returns it, with every assignment (§16.2.1).
type Task struct {
	ID            uuid.UUID
	InstanceID    uuid.UUID
	NodeKey       string
	Status        string
	RecordVersion int64
	Assignments   []Assignment
}

type Assignment struct {
	UserID      uuid.UUID
	Active      bool
	CompletedAt *time.Time
}

// Open is true while the task is READY or IN_PROGRESS. The engine applies an accepted signal after its 202, so a task a
// signal was sent to can still read as open for some hundred milliseconds (§16.2.1).
func (t Task) Open() bool { return t.Status == "READY" || t.Status == "IN_PROGRESS" }

// CompletedBy is true when the task is completed and the assignment of user records the completion (§7.3.1 rule 10).
func (t Task) CompletedBy(user uuid.UUID) bool {
	return t.Status == "COMPLETED" && t.closedFor(user)
}

// DeferredBy is true when the task is deferred and the assignment of user records the deferral, which the engine
// completes when it defers (§7.3.26 item 8).
func (t Task) DeferredBy(user uuid.UUID) bool {
	return t.Status == "DEFERRED" && t.closedFor(user)
}

// AssignmentDone is true when the assignment of user is completed, whatever the status of the task: the engine writes
// it first, and a task with several holders stays open until all have finished (§7.1.24 step 7).
func (t Task) AssignmentDone(user uuid.UUID) bool { return t.closedFor(user) }

func (t Task) closedFor(user uuid.UUID) bool {
	for _, a := range t.Assignments {
		if a.UserID == user && a.CompletedAt != nil {
			return true
		}
	}
	return false
}

// InstanceView is an instance read with the person's identity: its record version and the nodes of its open tasks.
type InstanceView struct {
	ID            uuid.UUID
	Status        string
	RecordVersion int64
	LiveNodes     []string
}

// StepActions are the task and instance actions a person takes through the service (§7.3.1 rules 8 to 10).
type StepActions interface {
	Task(ctx context.Context, caller identity.Identity, taskID uuid.UUID) (Task, error)
	CompleteTask(ctx context.Context, caller identity.Identity, task Task, result map[string]any, key string) error
	// CompleteTaskAs completes the task as the system caller and records completedBy as its completer, for a step that
	// the Tender Service has already accepted the answer to: a sealed decision, or a participation answer a Tender
	// Admin gave in the department's place (§16.2.1). The engine checks no assignee.
	CompleteTaskAs(ctx context.Context, completedBy identity.Identity, task Task, result map[string]any, key string) error
	DeferTask(ctx context.Context, caller identity.Identity, task Task, reason, key string) error
	InstanceView(ctx context.Context, caller identity.Identity, instanceID uuid.UUID) (InstanceView, error)
	ForceBack(ctx context.Context, caller identity.Identity, inst InstanceView, key string) error
	ForceForward(ctx context.Context, caller identity.Identity, inst InstanceView, target, key string) error
	// OverrideAssignee hands the task at an instance's node to another user and answers the previous holder (§7.1.24
	// step 8).
	OverrideAssignee(ctx context.Context, caller identity.Identity, task Task, newUser uuid.UUID, reason, key string) (*uuid.UUID, error)
}

type WorkflowEngine interface {
	// OpenSteps reads the READY and IN_PROGRESS tasks with the caller's identity,
	// of one instance or of one assignee.
	OpenSteps(ctx context.Context, caller identity.Identity, instanceID, assignee *uuid.UUID) ([]Step, error)
	// RevokedUserSteps reads, as the service, the READY and IN_PROGRESS tasks of a user whose membership was revoked,
	// with those whose assignment to the user the engine vacated on the same event and nobody replaced (§6.2.1.32).
	RevokedUserSteps(ctx context.Context, tenantID, userID uuid.UUID) ([]Step, error)
	// MyOpenSteps reads the caller's READY and IN_PROGRESS tasks, at most 100 of
	// each, on the dashboard timeout. complete is false when a page was full (§7.1.4 step 7).
	MyOpenSteps(ctx context.Context, caller identity.Identity) (steps []Step, complete bool, err error)
	// WorkListSteps is MyOpenSteps for the work list, on the ordinary read timeout (§16.2.1).
	WorkListSteps(ctx context.Context, caller identity.Identity) (steps []Step, complete bool, err error)
	Start(ctx context.Context, tenantID uuid.UUID, req StartRequest) (Instance, error)
	Instance(ctx context.Context, tenantID, instanceID uuid.UUID) (Instance, error)
	// SystemTask reads one task with every assignment as the system caller, for a read whose caller holds no role at
	// the task. A task the engine no longer holds answers an EngineError with code TASK_NOT_FOUND.
	SystemTask(ctx context.Context, tenantID, taskID uuid.UUID) (Task, error)
	FindByBusinessKey(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (Instance, bool, error)
	// ListLiveInstances reads every RUNNING, PAUSED or DEGRADED instance of the tenant, with the nodes the instance
	// holds, page by page until the engine names no next page.
	ListLiveInstances(ctx context.Context, tenantID uuid.UUID) ([]Instance, error)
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
	// LockLiveStages and MoveStage complete a Stage row whose last package workflow a refused start cancelled.
	LockLiveStages(ctx context.Context, tenantID, tenderID uuid.UUID) ([]lifecycle.LiveStage, error)
	MoveStage(ctx context.Context, tenantID, stageID uuid.UUID, from, to string) error
	InsertTerminalFailure(ctx context.Context, f TerminalFailure) error
}

// FailureRecorder writes a terminal-failure record for any module, inside the
// caller's transaction (§7.1.0 terminal failure).
type FailureRecorder interface {
	Record(ctx context.Context, f TerminalFailure) error
}
