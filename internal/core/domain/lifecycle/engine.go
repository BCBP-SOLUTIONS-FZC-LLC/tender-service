package lifecycle

import (
	"math"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
)

type InstanceStatus string

const (
	InstanceRunning    InstanceStatus = "RUNNING"
	InstancePaused     InstanceStatus = "PAUSED"
	InstanceDegraded   InstanceStatus = "DEGRADED"
	InstanceCompleted  InstanceStatus = "COMPLETED"
	InstanceTerminated InstanceStatus = "TERMINATED"
	InstanceFailed     InstanceStatus = "FAILED"
)

func (s InstanceStatus) Ended() bool {
	return s == InstanceCompleted || s == InstanceTerminated || s == InstanceFailed
}

// Instance statuses a Stage shows from the engine's events (stage.engine_status).
const (
	EngineStatusRunning  = "running"
	EngineStatusPaused   = "paused"
	EngineStatusDegraded = "degraded"
	EngineStatusFailed   = "failed"
)

// InstanceChange is what one instance event says about a Stage's instance (§6.2.1.30).
type InstanceChange struct {
	Status   string
	Ended    bool
	Finished bool
}

// InstanceChanges are the instance events the service acts on, by event type.
var InstanceChanges = map[string]InstanceChange{
	"WorkflowInstancePaused":     {Status: EngineStatusPaused},
	"WorkflowInstanceResumed":    {Status: EngineStatusRunning},
	"WorkflowInstanceDegraded":   {Status: EngineStatusDegraded},
	"WorkflowInstanceFailed":     {Status: EngineStatusFailed, Ended: true},
	"WorkflowInstanceCancelled":  {Ended: true},
	"WorkflowInstanceTerminated": {Ended: true},
	"WorkflowInstanceFinished":   {Ended: true, Finished: true},
}

// FinishedMove is the state a Stage moves to when its instance finishes. A generic Stage in progress and a
// post-bid Stage in Contracted complete; every other Stage keeps its state.
func FinishedMove(stageType, state string) (string, bool) {
	switch {
	case stageType == StageGeneric && state == "in_progress", stageType == "post_bid_award" && state == "contracted":
		return "completed", true
	}
	return "", false
}

// EngineStage is a Stage as the Stage retry job sees it (§7.1.20).
type EngineStage struct {
	ID                 uuid.UUID
	TenantID           uuid.UUID
	TenderID           uuid.UUID
	PackageID          *uuid.UUID
	Type               string
	State              string
	Ended              bool
	WorkflowVersionID  uuid.UUID
	InstanceID         *uuid.UUID
	Wanted             Posture
	Applied            *Posture
	StartSent          bool
	BaseDate           *time.Time
	BaseDateApplied    *time.Time
	Attempts           int
	StartedBySubjectID uuid.UUID
	StartedByService   bool
	AssigneeOverrides  []byte
}

type EngineAction int

const (
	ActionNone EngineAction = iota
	ActionStart
	ActionPause
	ActionResume
	ActionCancel
	ActionMoveBaseDate
	ActionApplyCancelled
	ActionApplyPaused
	ActionApplyRunning
	ActionRecordEnded
)

// NextEngineAction decides the call of §7.1.20 steps 4 to 12 and 19. status is
// the instance's status as just read, and is ignored when the Stage has no instance.
func NextEngineAction(s EngineStage, status InstanceStatus) EngineAction {
	if s.InstanceID == nil {
		if s.Wanted == PostureCancelled && !s.StartSent {
			return ActionApplyCancelled
		}
		return ActionStart
	}
	if status.Ended() {
		return ActionRecordEnded
	}
	switch s.Wanted {
	case PostureCancelled:
		return ActionCancel
	case PosturePaused:
		if status != InstancePaused {
			return ActionPause
		}
		if !sameTime(s.BaseDate, s.BaseDateApplied) {
			return ActionMoveBaseDate
		}
		return ActionApplyPaused
	case PostureRunning:
		if status != InstanceRunning {
			return ActionResume
		}
		if s.Applied == nil || *s.Applied != PostureRunning {
			return ActionApplyRunning
		}
	}
	if !sameTime(s.BaseDate, s.BaseDateApplied) {
		return ActionMoveBaseDate
	}
	return ActionNone
}

// OwesOnlyBaseDate reports an instance whose posture is applied and whose base date is still to move.
func (s EngineStage) OwesOnlyBaseDate() bool {
	return s.InstanceID != nil && s.Applied != nil && *s.Applied == s.Wanted && !sameTime(s.BaseDate, s.BaseDateApplied)
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// Retry bounds of §7.1.20 steps 14 and 20.
type RetryPolicy struct {
	Base     time.Duration
	Cap      time.Duration
	Jitter   float64
	MaxTries int
}

// NextAttempt is now plus base times two to the power of attempts, capped,
// with the jitter as a fraction either way (§7.1.20 step 14).
func (p RetryPolicy) NextAttempt(now time.Time, attempts int) time.Time {
	wait := float64(p.Base) * math.Pow(2, float64(attempts))
	wait = math.Min(wait, float64(p.Cap))
	wait *= 1 + p.Jitter*(2*rand.Float64()-1) //nolint:gosec // jitter needs no cryptographic source
	return now.Add(time.Duration(wait))
}
