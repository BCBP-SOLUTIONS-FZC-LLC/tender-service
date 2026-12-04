//go:build integration

package postgres_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// OverrideAssignee hands the open step to the new user and answers its first holder; overrideErr fails it instead.
func (e *fakeEngine) OverrideAssignee(_ context.Context, _ identity.Identity, task portlc.Task, newUser uuid.UUID, _, _ string) (*uuid.UUID, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.overrideErr != nil {
		return nil, e.overrideErr
	}
	for i, s := range e.steps {
		if s.ID == task.ID {
			var previous *uuid.UUID
			if len(s.Holders) > 0 {
				previous = &s.Holders[0]
			}
			e.steps[i].Holders = []uuid.UUID{newUser}
			return previous, nil
		}
	}
	return nil, &portlc.EngineError{Kind: portlc.EngineRefused, Code: "TASK_NOT_FOUND"}
}

type stepsEnv struct {
	*authoringEnv
	steps  *svclc.Steps
	holder identity.Identity
	step   portlc.Step
}

func newStepsEnv(t *testing.T) *stepsEnv {
	t.Helper()
	return newStepsEnvWith(t, nil)
}

// newStepsEnvWith builds the service with the ports it reads wrapped by f, when f is set.
func newStepsEnvWith(t *testing.T, f *faults) *stepsEnv {
	t.Helper()
	e := newAuthoringEnv(t)
	prof, err := profile.Parse([]byte(strings.Replace(assignmentProfile, `"bid_preparation":{`,
		`"bid_preparation":{"step_outcomes":[{"outcome":"done"},{"outcome":"failed"}],`, 1)))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(gomock.NewController(t))
	profiles.EXPECT().Latest(gomock.Any(), e.id.TenantID).Return(prof, nil).AnyTimes()
	holder := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator}}
	step := portlc.Step{ID: uuid.New(), InstanceID: e.instance, NodeKey: "Ops/Check", Status: "READY", RecordVersion: 4, Holders: []uuid.UUID{holder.UserID}}
	e.engine.steps = append(e.engine.steps, step)
	return &stepsEnv{
		authoringEnv: e, holder: holder, step: step,
		steps: svclc.NewSteps(e.tenders, wrapped[portlc.WorkflowEngine](t, f, "Engine", lifecyclemocks.NewMockWorkflowEngine, portlc.WorkflowEngine(e.engine)),
			wrapped[portlc.StepActions](t, f, "Actions", lifecyclemocks.NewMockStepActions, portlc.StepActions(e.engine)),
			wrapped[portauth.OwnedNodes](t, f, "Owned", authoringmocks.NewMockOwnedNodes, portauth.OwnedNodes(e.svc)),
			wrapped[port.ProfileSource](t, f, "Profiles", mocks.NewMockProfileSource, port.ProfileSource(profiles)), e.cache, 0),
	}
}

func (e *stepsEnv) complete(id identity.Identity, key string, step uuid.UUID, outcome string) (portlc.Task, bool, error) {
	return e.steps.Complete(e.ctx, id, &write.Key{Value: key, Fingerprint: key}, e.tender, e.stage, step, outcome,
		map[string]any{"note": "checked"}, 4)
}

func TestStepListReadsTheStageInstance(t *testing.T) {
	e := newStepsEnv(t)
	e.engine.steps = append(e.engine.steps, portlc.Step{ID: uuid.New(), InstanceID: uuid.New(), NodeKey: "Other/Step"})
	got, err := e.steps.List(e.ctx, e.id, e.tender, e.stage)
	require.NoError(t, err)
	nodes := make([]string, len(got))
	for i, s := range got {
		nodes[i] = s.NodeKey
	}
	assert.ElementsMatch(t, []string{"Eng/Prep", "Ops/Check"}, nodes, "only the Stage's instance (§7.1.23 step 1)")

	_, err = e.steps.List(e.ctx, e.id, e.tender, uuid.New())
	assert.Equal(t, "STAGE_NOT_FOUND", codeName(t, err))
}

func TestStepCompletionByItsHolder(t *testing.T) {
	e := newStepsEnv(t)
	e.cache.m[svclc.DashboardKey(e.id.TenantID, e.holder.UserID)] = []byte("{}")

	_, _, err := e.complete(e.id, "c0", e.step.ID, "done")
	assert.Equal(t, "NOT_STEP_HOLDER", codeName(t, err), "only an active assignee completes (§7.1.24 step 4)")
	_, _, err = e.complete(e.holder, "c1", e.step.ID, "maybe")
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err), "an outcome the profile does not list (§7.1.24 step 5)")

	task, completed, err := e.complete(e.holder, "c2", e.step.ID, "done")
	require.NoError(t, err)
	assert.True(t, completed, "the read-back shows the caller's completion (§7.1.24 step 6)")
	assert.Equal(t, "COMPLETED", task.Status)
	assert.NotContains(t, e.cache.m, svclc.DashboardKey(e.id.TenantID, e.holder.UserID), "the holder's dashboard is dropped (§7.1.24 step 9)")
	assert.Empty(t, entryTypes(t, e.tender)[2:], "a step completion writes no evidence (§7.1.24 step 10)")

	_, completed, err = e.complete(e.holder, "c2", e.step.ID, "done")
	require.NoError(t, err, "a repeated key replays")
	assert.True(t, completed)
}

func TestStepCompletionRefusals(t *testing.T) {
	e := newStepsEnv(t)
	owned := e.engine.steps[0]
	_, _, err := e.complete(e.preparator, "o", owned.ID, "done")
	assert.Equal(t, "STEP_OWNED_BY_DELIVERABLE", codeName(t, err), "a Deliverable's tier node (§7.1.24 step 3)")

	stray := portlc.Step{ID: uuid.New(), InstanceID: uuid.New(), NodeKey: "Ops/Check", Holders: []uuid.UUID{e.holder.UserID}}
	e.engine.steps = append(e.engine.steps, stray)
	_, _, err = e.complete(e.holder, "s", stray.ID, "done")
	assert.Equal(t, "STEP_NOT_FOUND", codeName(t, err), "a task of another instance (§7.1.24 step 2)")

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = 'on_hold' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	_, _, err = e.complete(e.holder, "h", e.step.ID, "done")
	assert.Equal(t, "TENDER_ON_HOLD", codeName(t, err))
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	_, _, err = e.complete(e.holder, "l", e.step.ID, "done")
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
}

func TestAssigneeOverride(t *testing.T) {
	e := newStepsEnv(t)
	next := uuid.New()
	e.cache.m[svclc.DashboardKey(e.id.TenantID, next)] = []byte("{}")

	previous, err := e.steps.Override(e.ctx, e.id, &write.Key{Value: "o1", Fingerprint: "o1"}, e.tender, e.stage, e.step.ID, next, "on leave", 4)
	require.NoError(t, err)
	require.NotNil(t, previous)
	assert.Equal(t, e.holder.UserID, *previous)
	assert.NotContains(t, e.cache.m, svclc.DashboardKey(e.id.TenantID, next), "the new holder's dashboard is dropped (§7.1.24 step 9)")

	e.engine.overrideErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "OVERRIDE_NO_OP"}
	_, err = e.steps.Override(e.ctx, e.id, &write.Key{Value: "o2", Fingerprint: "o2"}, e.tender, e.stage, e.step.ID, next, "", 4)
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err), "OVERRIDE_NO_OP (§7.1.24 step 8)")
	e.engine.overrideErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "NODE_ALREADY_RESOLVED"}
	_, err = e.steps.Override(e.ctx, e.id, &write.Key{Value: "o3", Fingerprint: "o3"}, e.tender, e.stage, e.step.ID, next, "", 4)
	assert.Equal(t, "WORKFLOW_STEP_CONFLICT", codeName(t, err))
	e.engine.overrideErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "ASSIGNEE_INELIGIBLE"}
	_, err = e.steps.Override(e.ctx, e.id, &write.Key{Value: "o4", Fingerprint: "o4"}, e.tender, e.stage, e.step.ID, next, "", 4)
	assert.Equal(t, "ASSIGNEE_INELIGIBLE", codeName(t, err))
}

func TestStepHandlingReturnsEveryStoreAndPeerFailure(t *testing.T) {
	t.Run("the list of steps", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newStepsEnvWith(t, f)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, err := e.steps.List(e.ctx, e.id, e.tender, e.stage)
				return err
			}}
		}, nil, map[string]errcode.Code{"Engine.OpenSteps": errcode.WorkflowEngineUnavailable})
	})
	t.Run("a completion by the holder", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newStepsEnvWith(t, f)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.complete(e.holder, "c", e.step.ID, "done")
				return err
			}}
		}, nil, map[string]errcode.Code{"Engine.OpenSteps": errcode.WorkflowEngineUnavailable})
	})
	t.Run("an override", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newStepsEnvWith(t, f)
			next := uuid.New()
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, err := e.steps.Override(e.ctx, e.id, &write.Key{Value: "o", Fingerprint: "o"}, e.tender, e.stage, e.step.ID, next, "on leave", 4)
				return err
			}}
		}, nil, map[string]errcode.Code{"Engine.OpenSteps": errcode.WorkflowEngineUnavailable})
	})
}
