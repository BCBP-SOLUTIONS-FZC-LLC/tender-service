package lifecycle

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const resultStepCompletion = "step_completion"

// stepConflicts are the engine answers to a step action that mean the step moved (§16.2.1).
var stepConflicts = []string{"RECORD_VERSION_CONFLICT", "INVALID_TASK_STATE", "TASK_ALREADY_CLAIMED", "NODE_ALREADY_RESOLVED",
	"INSTANCE_ALREADY_TERMINAL", "INVALID_INSTANCE_STATE", "FORCE_BACK_NO_SAVED_BRANCH", "TARGET_NODE_NOT_FOUND"}

// Steps reads a Stage's steps and completes or reassigns a step that no Deliverable, question or decision owns (§7.1.23
// step 1, §7.1.24).
type Steps struct {
	t        *Tenders
	engine   portlc.WorkflowEngine
	actions  portlc.StepActions
	owned    portauth.OwnedNodes
	decided  portlc.DecisionSteps
	profiles port.ProfileSource
	cache    port.Cache
	lease    time.Duration
}

func NewSteps(t *Tenders, engine portlc.WorkflowEngine, actions portlc.StepActions, owned portauth.OwnedNodes, profiles port.ProfileSource,
	cache port.Cache, lease time.Duration,
) *Steps {
	return &Steps{t: t, engine: engine, actions: actions, owned: owned, profiles: profiles, cache: cache, lease: lease}
}

// WithDecisionSteps names the source of the decisions that hold a step, which the routes refuse like a Deliverable's.
func (s *Steps) WithDecisionSteps(d portlc.DecisionSteps) *Steps {
	s.decided = d
	return s
}

// List reads the open tasks of the Stage's instance with the caller's identity, uncached.
func (s *Steps) List(ctx context.Context, id identity.Identity, tenderID, stageID uuid.UUID) ([]portlc.Step, error) {
	st, err := s.t.Stage(ctx, id, tenderID, stageID)
	if err != nil || st.InstanceID == nil {
		return nil, err
	}
	steps, err := s.engine.OpenSteps(ctx, id, st.InstanceID, nil)
	if err != nil {
		return nil, stepFailure(err)
	}
	return steps, nil
}

// target reads the Tender with edit standing, refuses one on hold or closed, and reads the task at the Stage's
// instance; a task of another Stage is not found, and one a Deliverable, question or decision owns is refused
// (§7.1.24 steps 1 to 3).
func (s *Steps) target(ctx context.Context, id identity.Identity, tenderID, stageID, stepID uuid.UUID) (lifecycle.Stage, portlc.Task, error) {
	t, err := s.t.load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return lifecycle.Stage{}, portlc.Task{}, err
	}
	switch {
	case t.State == lifecycle.StateOnHold:
		return lifecycle.Stage{}, portlc.Task{}, errcode.New(errcode.TenderOnHold, "")
	case t.State.Closed():
		return lifecycle.Stage{}, portlc.Task{}, errcode.New(errcode.TenderClosed, "")
	}
	st, err := s.t.readStage(ctx, id.TenantID, tenderID, stageID)
	if err != nil {
		return st, portlc.Task{}, err
	}
	task, err := s.actions.Task(ctx, id, stepID)
	if err != nil {
		return st, task, stepFailure(err)
	}
	if st.InstanceID == nil || task.InstanceID != *st.InstanceID {
		return st, task, errcode.New(errcode.StepNotFound, "")
	}
	if s.owned != nil {
		owned, err := s.owned.NodeOwned(ctx, id.TenantID, tenderID, stageID, task.NodeKey)
		if err != nil {
			return st, task, err
		}
		if owned {
			return st, task, errcode.New(errcode.StepOwnedByDeliverable, "")
		}
	}
	if s.decided != nil {
		decided, err := s.decided.StepDecided(ctx, id.TenantID, tenderID, stageID, task.NodeKey)
		if err != nil {
			return st, task, err
		}
		if decided {
			return st, task, errcode.New(errcode.StepOwnedByDeliverable, "")
		}
	}
	return st, task, nil
}

// Complete sends a person's completion of a step they hold, with the outcome the profile allows for the Stage type,
// and reads the task back: completed is true only for a task the caller completed (§7.1.24 steps 4 to 7).
func (s *Steps) Complete(ctx context.Context, id identity.Identity, key *write.Key, tenderID, stageID, stepID uuid.UUID, outcome string,
	result map[string]any, recordVersion int64,
) (portlc.Task, bool, error) {
	if _, done, err := s.t.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return portlc.Task{}, false, err
		}
		if _, err := s.t.load(ctx, id, tenderID, access.LevelEdit, true); err != nil {
			return portlc.Task{}, false, err
		}
		return s.readBack(ctx, id, stepID)
	}
	st, task, err := s.target(ctx, id, tenderID, stageID, stepID)
	if err != nil {
		return portlc.Task{}, false, err
	}
	if !slices.ContainsFunc(task.Assignments, func(a portlc.Assignment) bool { return a.Active && a.UserID == id.UserID }) {
		if err := s.completedBefore(ctx, id, key, task); err != nil {
			return portlc.Task{}, false, err
		}
	}
	if err := s.allowed(ctx, id.TenantID, st.Type, outcome); err != nil {
		return portlc.Task{}, false, err
	}
	merged := map[string]any{}
	maps.Copy(merged, result)
	merged["outcome"] = outcome
	task.RecordVersion = recordVersion
	_, _, err = s.t.writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease: s.lease,
		Call: func(ctx context.Context, repeat bool) error {
			if repeat {
				// A takeover finds the step already completed by the caller when the earlier attempt took effect (§8.6).
				cur, err := s.actions.Task(ctx, id, stepID)
				if err != nil {
					return stepFailure(err)
				}
				if cur.CompletedBy(id.UserID) {
					return nil
				}
			}
			return stepFailure(s.actions.CompleteTask(ctx, id, task, merged, key.Value))
		},
		Effect: func(context.Context) (idempotency.Result, error) {
			return idempotency.Result{Status: 200, Type: resultStepCompletion, ID: stepID}, nil
		},
	})
	if err != nil {
		return portlc.Task{}, false, err
	}
	s.dropDashboards(ctx, id, task, nil)
	return s.readBack(ctx, id, stepID)
}

// completedBefore admits a caller who no longer holds the step because an earlier attempt of this request completed
// it: the task is completed by the caller and the retry takes the key over (§8.6). Any other caller is no holder.
func (s *Steps) completedBefore(ctx context.Context, id identity.Identity, key *write.Key, task portlc.Task) error {
	if task.CompletedBy(id.UserID) {
		lapsed, err := s.t.writes.Lapsed(ctx, id.TenantID, key)
		if err != nil || lapsed {
			return err
		}
	}
	return errcode.New(errcode.NotStepHolder, "")
}

// allowed checks the outcome against the profile's step outcomes of the Stage type; a type with none listed takes any
// outcome (§7.1.24 step 5).
func (s *Steps) allowed(ctx context.Context, tenantID uuid.UUID, stageType, outcome string) error {
	prof, err := s.profiles.Latest(ctx, tenantID)
	if err != nil {
		return err
	}
	st, ok := prof.StageType(stageType)
	if !ok || len(st.StepOutcomes) == 0 {
		return nil
	}
	for _, o := range st.StepOutcomes {
		if o.Outcome == outcome {
			return nil
		}
	}
	return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "outcome", Message: "is not an outcome of the Stage type"})
}

// readBack reads the task until the engine shows it ended or the caller's own assignment completed: it answers a
// completion 202 and applies it some hundred milliseconds later, and a task with other holders stays open (§16.2.1). A
// task still open with the caller's assignment open at the bound answers WORKFLOW_ENGINE_UNAVAILABLE, and the retry with
// the same key replays and reads it back again (§7.1.24 step 7).
func (s *Steps) readBack(ctx context.Context, id identity.Identity, stepID uuid.UUID) (portlc.Task, bool, error) {
	var back portlc.Task
	ended, err := s.t.writes.ReadBack(ctx, func(ctx context.Context) (bool, error) {
		var err error
		back, err = s.actions.Task(ctx, id, stepID)
		return err == nil && (!back.Open() || back.AssignmentDone(id.UserID)), err
	})
	if err != nil {
		return back, false, stepFailure(err)
	}
	if !ended {
		return back, false, errcode.New(errcode.WorkflowEngineUnavailable, "the engine has not applied the step")
	}
	return back, back.CompletedBy(id.UserID), nil
}

// Override hands a step to another user through the engine (§7.1.24 step 8). It answers the previous holder, which the
// key row keeps for a replay.
func (s *Steps) Override(ctx context.Context, id identity.Identity, key *write.Key, tenderID, stageID, stepID, newUser uuid.UUID,
	reason string, recordVersion int64,
) (*uuid.UUID, error) {
	if err := s.t.access.RequireAdmin(id); err != nil {
		return nil, err
	}
	if res, done, err := s.t.writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return nil, err
		}
		_, err = s.t.load(ctx, id, tenderID, access.LevelEdit, true)
		return holderOf(res), err
	}
	_, task, err := s.target(ctx, id, tenderID, stageID, stepID)
	if err != nil {
		return nil, err
	}
	task.RecordVersion = recordVersion
	var previous *uuid.UUID
	res, replayed, err := s.t.writes.Remote(ctx, id.TenantID, key, write.Remote{
		Lease: s.lease,
		Call: func(ctx context.Context, repeat bool) error {
			if repeat {
				// A takeover finds the step already held by the new user when the earlier attempt took effect (§8.6).
				cur, err := s.actions.Task(ctx, id, stepID)
				if err != nil {
					return stepFailure(err)
				}
				if slices.ContainsFunc(cur.Assignments, func(a portlc.Assignment) bool { return a.Active && a.UserID == newUser }) {
					return nil
				}
			}
			var err error
			previous, err = s.actions.OverrideAssignee(ctx, id, task, newUser, reason, key.Value)
			return overrideFailure(err)
		},
		Effect: func(context.Context) (idempotency.Result, error) {
			res := idempotency.Result{Status: 200, Type: resultStepCompletion, ID: stepID}
			if previous != nil {
				res.UserID = *previous
			}
			return res, nil
		},
	})
	if err != nil {
		return nil, err
	}
	if replayed {
		previous = holderOf(res)
	}
	s.dropDashboards(ctx, id, task, &newUser)
	return previous, nil
}

// holderOf is the previous holder a completed override's key row kept, or nil when the step had none.
func holderOf(res idempotency.Result) *uuid.UUID {
	if res.UserID == uuid.Nil {
		return nil
	}
	return &res.UserID
}

// dropDashboards deletes the dashboard entries of the step's holders, the new holder and the caller (§7.1.24 step 9).
func (s *Steps) dropDashboards(ctx context.Context, id identity.Identity, task portlc.Task, newUser *uuid.UUID) {
	users := []uuid.UUID{id.UserID}
	for _, a := range task.Assignments {
		users = append(users, a.UserID)
	}
	if newUser != nil {
		users = append(users, *newUser)
	}
	keys := make([]string, 0, len(users))
	for _, u := range users {
		keys = append(keys, DashboardKey(id.TenantID, u))
	}
	s.cache.Delete(ctx, keys...)
}

// stepFailure maps the engine's answer to a step action (§7.1.24 step 7, §16.2.1).
func stepFailure(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errcode.As(err); ok {
		return err
	}
	var e *portlc.EngineError
	if !errors.As(err, &e) {
		return errcode.Wrap(errcode.WorkflowEngineUnavailable, "", err)
	}
	switch {
	case e.Code == "NOT_ASSIGNEE":
		return errcode.New(errcode.NotStepHolder, "")
	case slices.Contains(stepConflicts, e.Code):
		return errcode.New(errcode.WorkflowStepConflict, "")
	case e.Code == "TASK_NOT_FOUND" || e.Code == "INSTANCE_NOT_FOUND":
		return errcode.New(errcode.StepNotFound, "")
	case e.Code == "ASSIGNEE_INELIGIBLE":
		out := errcode.New(errcode.AssigneeIneligible, "")
		if len(e.NodeKeys) > 0 {
			out = out.With("node_keys", e.NodeKeys)
		}
		return out
	case e.Code == "OVERRIDE_MAP_INVALID":
		return errcode.New(errcode.OverrideMapInvalid, "")
	case e.Code == "WAIT_NOT_FOUND" || e.Code == "NOT_WAITING" || e.Kind == portlc.EngineRefused:
		return errcode.Wrap(errcode.InternalError, "", err)
	case e.Code == "IDEMPOTENCY_KEY_REPLAY":
		return errcode.New(errcode.IdempotencyKeyInFlight, "")
	case e.Kind == portlc.EngineForbidden:
		return errcode.Wrap(errcode.InternalError, "the service's rights at the Workflow Engine are wrong", err)
	case e.Kind == portlc.EngineUnmapped:
		return errcode.Wrap(errcode.InternalError, "", err)
	}
	return errcode.Wrap(errcode.WorkflowEngineUnavailable, "", err)
}

// overrideFailure adds the override's own answers: OVERRIDE_NO_OP is a validation failure (§7.1.24 step 8).
func overrideFailure(err error) error {
	var e *portlc.EngineError
	if errors.As(err, &e) && e.Code == "OVERRIDE_NO_OP" {
		return errcode.New(errcode.ValidationFailed, "").WithFields(errcode.FieldError{Field: "new_user_id", Message: "already holds the step"})
	}
	return stepFailure(err)
}
