//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	lifecyclehttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	wfadapter "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/workflow"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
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

// lostCompletion loses the answer of one completion the engine took, and keeps naming the instance and node of the
// ended task, as the engine does.
type lostCompletion struct {
	portlc.StepActions
	step portlc.Step
	lose bool
	sent int
}

func (a *lostCompletion) Task(ctx context.Context, id identity.Identity, taskID uuid.UUID) (portlc.Task, error) {
	task, err := a.StepActions.Task(ctx, id, taskID)
	task.InstanceID, task.NodeKey = a.step.InstanceID, a.step.NodeKey
	return task, err
}

func (a *lostCompletion) CompleteTask(ctx context.Context, id identity.Identity, task portlc.Task, result map[string]any, key string) error {
	a.sent++
	err := a.StepActions.CompleteTask(ctx, id, task, result, key)
	if a.lose {
		a.lose = false
		return &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	}
	return err
}

func TestStepCompletionRepeatsAfterTheEngineTookIt(t *testing.T) {
	e := newStepsEnv(t)
	actions := &lostCompletion{StepActions: e.engine, step: e.step, lose: true}
	profiles := mocks.NewMockProfileSource(gomock.NewController(t))
	prof, err := profile.Parse([]byte(assignmentProfile))
	require.NoError(t, err)
	profiles.EXPECT().Latest(gomock.Any(), e.id.TenantID).Return(prof, nil).AnyTimes()
	e.steps = svclc.NewSteps(e.tenders, e.engine, actions, e.svc, profiles, e.cache, 0)
	key := "lost-" + uuid.NewString()

	_, _, err = e.complete(e.holder, key, e.step.ID, "done")
	require.Equal(t, "WORKFLOW_ENGINE_UNAVAILABLE", codeName(t, err))

	_, _, err = e.complete(e.holder, "other-"+key, e.step.ID, "done")
	assert.Equal(t, "NOT_STEP_HOLDER", codeName(t, err), "a new key holds no completed step")

	makeStale(t, e.id.TenantID, key)
	_, completed, err := e.complete(e.holder, key, e.step.ID, "done")

	require.NoError(t, err, "the takeover finds the caller's completion (§8.6)")
	assert.True(t, completed)
	assert.Equal(t, 1, actions.sent, "the engine is not called a second time")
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

	repeated, err := e.steps.Override(e.ctx, e.id, &write.Key{Value: "o1", Fingerprint: "o1"}, e.tender, e.stage, e.step.ID, next, "on leave", 4)
	require.NoError(t, err)
	require.NotNil(t, repeated, "a repeat of the completed key answers the holder the first answer named")
	assert.Equal(t, e.holder.UserID, *repeated)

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

// lifecycleOverride is a Tender with a started Stage and an open step its admin holds, behind the real router.
type lifecycleOverride struct {
	*lcHTTP
	tender string
	stage  string
	step   portlc.Step
	next   uuid.UUID
}

func newLifecycleOverride(t *testing.T) *lifecycleOverride {
	t.Helper()
	e := newLCHTTP(t)
	id, stage := e.staged(t, "Bridge works")
	step := portlc.Step{ID: uuid.New(), InstanceID: uuid.MustParse(stage["workflow_instance_id"].(string)), NodeKey: "Ops/Check", Status: "READY",
		RecordVersion: 4, Holders: []uuid.UUID{e.admin.UserID}}
	e.engine.steps = []portlc.Step{step}
	return &lifecycleOverride{lcHTTP: e, tender: id, stage: stage["id"].(string), step: step, next: uuid.New()}
}

func (o *lifecycleOverride) path(tender, stage, step string) string {
	return "/api/v1/tenders/" + tender + "/workflows/" + stage + "/steps/" + step + "/assignee-override"
}

func (o *lifecycleOverride) route() string { return o.path(o.tender, o.stage, o.step.ID.String()) }

func (o *lifecycleOverride) body() map[string]any {
	return map[string]any{"new_user_id": o.next, "record_version": 4}
}

// holders reads who holds the step at the engine, which only a call of the override changes.
func (o *lifecycleOverride) holders() []uuid.UUID {
	o.engine.mu.Lock()
	defer o.engine.mu.Unlock()
	for _, s := range o.engine.steps {
		if s.ID == o.step.ID {
			return slices.Clone(s.Holders)
		}
	}
	return nil
}

// setTender moves the Tender through the states in order, each a move its state machine allows.
func (o *lifecycleOverride) setTender(t *testing.T, tender string, states ...lifecycle.State) {
	t.Helper()
	for _, s := range states {
		query := `UPDATE tender SET state = $2 WHERE id = $1`
		if s == lifecycle.StateContracted {
			query = `UPDATE tender SET state = $2, contract_executed_on = DATE '2026-12-01' WHERE id = $1`
		}
		_, err := admin(t).Exec(context.Background(), query, tender, string(s))
		require.NoError(t, err)
	}
}

func TestAssigneeOverrideRoute_ReplayAfterTenderLeftOpen_AnswersFromKeyRow(t *testing.T) {
	cases := []struct {
		name  string
		state lifecycle.State
	}{
		{name: "on hold", state: lifecycle.StateOnHold},
		{name: "closed", state: lifecycle.StateWithdrawn},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := newLifecycleOverride(t)
			key := uuid.NewString()
			o.api.do(o.admin, http.MethodPost, o.route(), o.body(), "Idempotency-Key", key).ok(t, http.StatusOK)
			o.setTender(t, o.tender, tc.state)
			o.engine.overrideErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}

			got := o.api.do(o.admin, http.MethodPost, o.route(), o.body(), "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)

			assert.Equal(t, o.step.ID.String(), got["step_id"])
			assert.Equal(t, o.next.String(), got["new_user_id"])
			assert.Equal(t, []uuid.UUID{o.next}, o.holders(), "the replay made no engine call")
		})
	}
}

func TestAssigneeOverrideRoute_TenderNotVisible_Returns404(t *testing.T) {
	cases := []struct {
		name   string
		caller func(o *lifecycleOverride) identity.Identity
		tender func(o *lifecycleOverride) string
	}{
		{name: "an unknown Tender", caller: func(o *lifecycleOverride) identity.Identity { return o.admin },
			tender: func(*lifecycleOverride) string { return uuid.NewString() }},
		{name: "a caller of another tenant against this tenant's ids", caller: func(o *lifecycleOverride) identity.Identity {
			return identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: o.admin.Roles}
		}, tender: func(o *lifecycleOverride) string { return o.tender }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := newLifecycleOverride(t)

			o.api.keyed(tc.caller(o), http.MethodPost, o.path(tc.tender(o), o.stage, o.step.ID.String()), o.body()).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

			assert.Equal(t, []uuid.UUID{o.admin.UserID}, o.holders(), "no engine call")
		})
	}
}

func TestAssigneeOverrideRoute_TenderOnHoldOrClosed_Returns409(t *testing.T) {
	cases := []struct {
		name string
		path []lifecycle.State
		code string
	}{
		{name: "on hold", path: []lifecycle.State{lifecycle.StateOnHold}, code: "TENDER_ON_HOLD"},
		{name: "declined", path: []lifecycle.State{lifecycle.StateDeclined}, code: "TENDER_CLOSED"},
		{name: "contracted", path: []lifecycle.State{lifecycle.StateActive, lifecycle.StateSubmitted, lifecycle.StateWon, lifecycle.StateContracted}, code: "TENDER_CLOSED"},
		{name: "lost", path: []lifecycle.State{lifecycle.StateLost}, code: "TENDER_CLOSED"},
		{name: "lapsed", path: []lifecycle.State{lifecycle.StateLapsed}, code: "TENDER_CLOSED"},
		{name: "withdrawn", path: []lifecycle.State{lifecycle.StateWithdrawn}, code: "TENDER_CLOSED"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := newLifecycleOverride(t)
			o.setTender(t, o.tender, tc.path...)

			o.api.keyed(o.admin, http.MethodPost, o.route(), o.body()).refused(t, http.StatusConflict, tc.code)

			assert.Equal(t, []uuid.UUID{o.admin.UserID}, o.holders(), "no engine call")
		})
	}

	// Only a Tender still in Received is rejected, and it has no Stage: the state check comes before the Stage read.
	t.Run("rejected", func(t *testing.T) {
		o := newLifecycleOverride(t)
		received := o.create(t, "Enquiry")
		o.setTender(t, received, lifecycle.StateRejected)

		o.api.keyed(o.admin, http.MethodPost, o.path(received, uuid.NewString(), o.step.ID.String()), o.body()).refused(t, http.StatusConflict, "TENDER_CLOSED")

		assert.Equal(t, []uuid.UUID{o.admin.UserID}, o.holders(), "no engine call")
	})
}

func TestAssigneeOverrideRoute_StageOrStepNotFound_Returns404(t *testing.T) {
	cases := []struct {
		name  string
		code  string
		route func(t *testing.T, o *lifecycleOverride) string
	}{
		{name: "a Stage that does not exist", code: "STAGE_NOT_FOUND", route: func(_ *testing.T, o *lifecycleOverride) string {
			return o.path(o.tender, uuid.NewString(), o.step.ID.String())
		}},
		{name: "a Stage of another Tender of the tenant", code: "STAGE_NOT_FOUND", route: func(t *testing.T, o *lifecycleOverride) string {
			_, other := o.staged(t, "Tunnel inspection")
			return o.path(o.tender, other["id"].(string), o.step.ID.String())
		}},
		{name: "a task the engine does not know", code: "STEP_NOT_FOUND", route: func(_ *testing.T, o *lifecycleOverride) string {
			o.engine.taskErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "TASK_NOT_FOUND"}
			return o.route()
		}},
		{name: "an instance the engine does not know", code: "STEP_NOT_FOUND", route: func(_ *testing.T, o *lifecycleOverride) string {
			o.engine.taskErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "INSTANCE_NOT_FOUND"}
			return o.route()
		}},
		{name: "a step of another Stage's instance", code: "STEP_NOT_FOUND", route: func(_ *testing.T, o *lifecycleOverride) string {
			stray := portlc.Step{ID: uuid.New(), InstanceID: uuid.New(), NodeKey: "Ops/Check", Status: "READY", RecordVersion: 4, Holders: []uuid.UUID{o.admin.UserID}}
			o.engine.steps = append(o.engine.steps, stray)
			return o.path(o.tender, o.stage, stray.ID.String())
		}},
		{name: "a Stage that has no instance yet", code: "STEP_NOT_FOUND", route: func(t *testing.T, o *lifecycleOverride) string {
			late := o.accepted(t, "Tunnel")
			o.classified(t, late)
			down := error(&portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"})
			o.engine.every = &down
			pending := o.api.keyed(o.admin, http.MethodPost, "/api/v1/tenders/"+late+"/workflows", map[string]any{"workflow_id": o.workflow}).
				ok(t, http.StatusAccepted).JSON(t)
			return o.path(late, pending["stage"].(map[string]any)["id"].(string), o.step.ID.String())
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := newLifecycleOverride(t)
			route := tc.route(t, o)

			o.api.keyed(o.admin, http.MethodPost, route, o.body()).refused(t, http.StatusNotFound, tc.code)

			assert.Equal(t, []uuid.UUID{o.admin.UserID}, o.holders(), "no engine override call")
		})
	}
}

func TestAssigneeOverrideRoute_AnswersByRoleAndGrant(t *testing.T) {
	o := newLifecycleOverride(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, o.tender)
	require.NoError(t, err)
	member := o.person()
	o.engine.steps[0].Holders = []uuid.UUID{member.UserID}
	none, viewer, down, editor := o.person(identity.RoleTenderAdmin), o.person(identity.RoleTenantAdmin),
		o.person(identity.RoleTenderAdmin), o.person(identity.RoleTenantAdmin)
	o.acl.grants[viewer.UserID] = lifecycle.AccessGrant{UserID: viewer.UserID, Level: access.LevelView}
	o.acl.grants[editor.UserID] = lifecycle.AccessGrant{UserID: editor.UserID, Level: access.LevelEdit}
	o.acl.grants[member.UserID] = lifecycle.AccessGrant{UserID: member.UserID, Level: access.LevelEdit}
	o.acl.unavailable[down.UserID] = true
	send := func(caller identity.Identity) *apiResponse {
		return o.api.keyed(caller, http.MethodPost, o.route(), o.body())
	}

	send(member).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	send(none).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	send(viewer).refused(t, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT")
	send(down).refused(t, http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE")
	assert.Equal(t, []uuid.UUID{member.UserID}, o.holders(), "no engine call for a refused caller")

	send(editor).ok(t, http.StatusOK)
	assert.Equal(t, []uuid.UUID{o.next}, o.holders())
}

func TestAssigneeOverrideRoute_EngineRefusal_AnswersItsProblem(t *testing.T) {
	cases := []struct {
		name   string
		answer string
		status int
		code   string
		field  string
	}{
		{name: "the new user already holds the step", answer: "OVERRIDE_NO_OP", status: http.StatusBadRequest, code: "VALIDATION_FAILED", field: "new_user_id"},
		{name: "the new user is not eligible", answer: "ASSIGNEE_INELIGIBLE", status: http.StatusUnprocessableEntity, code: "ASSIGNEE_INELIGIBLE"},
		{name: "the step is gone at the override call", answer: "TASK_NOT_FOUND", status: http.StatusNotFound, code: "STEP_NOT_FOUND"},
		{name: "the instance is gone at the override call", answer: "INSTANCE_NOT_FOUND", status: http.StatusNotFound, code: "STEP_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := newLifecycleOverride(t)
			o.engine.overrideErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: tc.answer}

			got := o.api.keyed(o.admin, http.MethodPost, o.route(), o.body())

			got.refused(t, tc.status, tc.code)
			if tc.field != "" {
				fields, _ := got.JSON(t)["validationErrors"].([]any)
				require.Len(t, fields, 1, "body: %s", got.Body)
				assert.Equal(t, map[string]any{"field": tc.field, "message": "already holds the step"}, fields[0])
			}
			assert.Equal(t, []uuid.UUID{o.admin.UserID}, o.holders())
		})
	}
}

func TestAssigneeOverride_Success_DropsDashboardsOfCallerHoldersAndNewUser(t *testing.T) {
	e := newStepsEnv(t)
	second, next, bystander := uuid.New(), uuid.New(), uuid.New()
	last := len(e.engine.steps) - 1
	e.engine.steps[last].Holders = append(e.engine.steps[last].Holders, second)
	touched := []uuid.UUID{e.id.UserID, e.holder.UserID, second, next}
	seed := func() {
		for _, u := range append(slices.Clone(touched), bystander) {
			e.cache.m[svclc.DashboardKey(e.id.TenantID, u)] = []byte("{}")
		}
	}
	seed()

	e.engine.overrideErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "ASSIGNEE_INELIGIBLE"}
	_, err := e.steps.Override(e.ctx, e.id, &write.Key{Value: "o0", Fingerprint: "o0"}, e.tender, e.stage, e.step.ID, next, "", 4)
	require.Error(t, err)
	for _, u := range touched {
		assert.Contains(t, e.cache.m, svclc.DashboardKey(e.id.TenantID, u), "a failed override drops nothing")
	}

	e.engine.overrideErr = nil
	_, err = e.steps.Override(e.ctx, e.id, &write.Key{Value: "o1", Fingerprint: "o1"}, e.tender, e.stage, e.step.ID, next, "on leave", 4)
	require.NoError(t, err)
	for _, u := range touched {
		assert.NotContains(t, e.cache.m, svclc.DashboardKey(e.id.TenantID, u), "the dashboard of %s is dropped (§7.1.24 step 9)", u)
	}
	assert.Contains(t, e.cache.m, svclc.DashboardKey(e.id.TenantID, bystander), "a user who is no party keeps the entry")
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

// lifecycleStepCompletion is a Tender with a started Stage and an open step its admin holds, behind the step routes of
// the real router with the access check that reads open steps, as the service wires it.
type lifecycleStepCompletion struct {
	*lcHTTP
	tender, stage string
	step          portlc.Step
	steps         *httpAPI
}

func newLifecycleStepCompletion(t *testing.T) *lifecycleStepCompletion {
	t.Helper()
	e := newLCHTTP(t)
	id, stage := e.staged(t, "Bridge works")
	step := portlc.Step{ID: uuid.New(), InstanceID: uuid.MustParse(stage["workflow_instance_id"].(string)), NodeKey: "Ops/Check", Status: "READY",
		RecordVersion: 4, Holders: []uuid.UUID{e.admin.UserID}}
	e.engine.steps = []portlc.Step{step}
	c := &lifecycleStepCompletion{lcHTTP: e, tender: id, stage: stage["id"].(string), step: step}
	c.steps = c.serve(t, lifecycleHTTPProfile, e.actions, e.store)
	return c
}

// serve builds the step routes over the given profile, engine actions and store.
func (c *lifecycleStepCompletion) serve(t *testing.T, profileText string, actions portlc.StepActions, store portlc.Store) *httpAPI {
	t.Helper()
	ctrl := gomock.NewController(t)
	tenant := c.admin.TenantID
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _, user uuid.UUID, _ bool) (access.Grant, error) {
			return access.Grant{Level: c.acl.grants[user].Level}, nil
		}).AnyTimes()
	prof, err := profile.Parse([]byte(profileText))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(prof, nil).AnyTimes()
	standing := svclc.NewAccess(depts, grants, store).WithSteps(c.engine)
	tenders := svclc.NewTenders(standing, store, pgevidence.NewLog(), postgres.NewOutbox(), write.NewRunner(c.tx, pgidem.NewStore()), openCrypto{})
	steps := svclc.NewSteps(tenders, c.engine, actions, nil, profiles, &memCache{m: map[string][]byte{}}, 0)
	return newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Tenders: tenders, Steps: steps}))
}

func (c *lifecycleStepCompletion) path(tender, stage, step string) string {
	return "/api/v1/tenders/" + tender + "/workflows/" + stage + "/steps/" + step + "/completion"
}

func (c *lifecycleStepCompletion) route() string {
	return c.path(c.tender, c.stage, c.step.ID.String())
}

func (c *lifecycleStepCompletion) body() map[string]any {
	return map[string]any{"outcome": "done", "record_version": 4}
}

// completions counts the tasks the engine fake completed, which only a call of CompleteTask changes.
func (c *lifecycleStepCompletion) completions() int {
	c.engine.mu.Lock()
	defer c.engine.mu.Unlock()
	return len(c.engine.completed)
}

// keyRows counts the idempotency rows of the tenant under the key.
func (c *lifecycleStepCompletion) keyRows(t *testing.T, key string) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, c.admin.TenantID, key).Scan(&n))
	return n
}

// lifecycleReadBackDown answers the task read as an outage once a completion went through.
type lifecycleReadBackDown struct {
	portlc.StepActions
	completed atomic.Bool
}

func (d *lifecycleReadBackDown) Task(ctx context.Context, caller identity.Identity, taskID uuid.UUID) (portlc.Task, error) {
	if d.completed.Load() {
		return portlc.Task{}, &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	}
	return d.StepActions.Task(ctx, caller, taskID)
}

func (d *lifecycleReadBackDown) CompleteTask(ctx context.Context, caller identity.Identity, task portlc.Task, result map[string]any, key string) error {
	err := d.StepActions.CompleteTask(ctx, caller, task, result, key)
	if err == nil {
		d.completed.Store(true)
	}
	return err
}

// lifecycleCompletionRace holds the first completion call at the engine until a second one has arrived, so both
// requests have passed the holder and state checks; the first then completes and the second finds the step moved.
type lifecycleCompletionRace struct {
	portlc.StepActions
	arrivals  atomic.Int32
	second    chan struct{}
	firstDone chan struct{}
}

func (r *lifecycleCompletionRace) CompleteTask(ctx context.Context, caller identity.Identity, task portlc.Task, result map[string]any, key string) error {
	timeout := &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	if r.arrivals.Add(1) == 1 {
		select {
		case <-r.second:
		case <-time.After(30 * time.Second):
			return timeout
		}
		err := r.StepActions.CompleteTask(ctx, caller, task, result, key)
		close(r.firstDone)
		return err
	}
	close(r.second)
	select {
	case <-r.firstDone:
	case <-time.After(30 * time.Second):
		return timeout
	}
	return &portlc.EngineError{Kind: portlc.EngineRefused, Code: "RECORD_VERSION_CONFLICT"}
}

// lifecycleStageReadDown reads Stages from a store whose pool is closed and everything else from the working one.
type lifecycleStageReadDown struct {
	portlc.Store
	stages portlc.Store
}

func (s lifecycleStageReadDown) Stage(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (lifecycle.Stage, error) {
	return s.stages.Stage(ctx, tenantID, tenderID, stageID)
}

func TestStepCompletionRoute_CallerWithoutStanding_Returns404(t *testing.T) {
	cases := []struct {
		name   string
		holds  bool
		status int
		code   string
	}{
		{name: "no department, no broad role and no open step", status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "the same caller holding an open step on the Tender", holds: true, status: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newLifecycleStepCompletion(t)
			caller := c.person()
			if tc.holds {
				c.engine.steps[0].Holders = []uuid.UUID{caller.UserID}
			}

			got := c.steps.keyed(caller, http.MethodPost, c.route(), c.body())

			if tc.code != "" {
				got.refused(t, tc.status, tc.code)
				assert.Zero(t, c.completions(), "no engine call")
				return
			}
			got.ok(t, tc.status)
			assert.Equal(t, 1, c.completions())
		})
	}
}

func TestStepCompletionRoute_RestrictedTenderWithoutEditGrant_IsRefused(t *testing.T) {
	cases := []struct {
		name   string
		level  access.Level
		status int
		code   string
	}{
		{name: "a view grant only", level: access.LevelView, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "no grant", level: access.LevelNone, status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newLifecycleStepCompletion(t)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, c.tender)
			require.NoError(t, err)
			holder := c.person(identity.RoleTenderAdmin)
			c.engine.steps[0].Holders = []uuid.UUID{holder.UserID}
			if tc.level != access.LevelNone {
				c.acl.grants[holder.UserID] = lifecycle.AccessGrant{UserID: holder.UserID, Level: tc.level}
			}

			c.steps.keyed(holder, http.MethodPost, c.route(), c.body()).refused(t, tc.status, tc.code)

			assert.Zero(t, c.completions(), "holding the step does not bypass the grant")
		})
	}
}

func TestStepCompletionRoute_StageNotOfTheTender_Returns404(t *testing.T) {
	cases := []struct {
		name  string
		stage func(t *testing.T, c *lifecycleStepCompletion) string
	}{
		{name: "a Stage that does not exist", stage: func(*testing.T, *lifecycleStepCompletion) string { return uuid.NewString() }},
		{name: "a Stage of another Tender of the tenant", stage: func(t *testing.T, c *lifecycleStepCompletion) string {
			_, other := c.staged(t, "Tunnel inspection")
			return other["id"].(string)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newLifecycleStepCompletion(t)

			c.steps.keyed(c.admin, http.MethodPost, c.path(c.tender, tc.stage(t, c), c.step.ID.String()), c.body()).
				refused(t, http.StatusNotFound, "STAGE_NOT_FOUND")

			assert.Zero(t, c.completions(), "no engine call")
		})
	}
}

func TestStepCompletionRoute_StageTypeWithoutOutcomeList_AcceptsAnyOutcome(t *testing.T) {
	cases := []struct {
		name      string
		stageType string
		profile   string
	}{
		{name: "a Stage type the profile does not list", stageType: "generic", profile: lifecycleHTTPProfile},
		{name: "a Stage type that lists no outcomes", stageType: "bid_preparation", profile: assignmentProfile},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newLifecycleStepCompletion(t)
			stage := insertStage(t, c.admin.TenantID, uuid.MustParse(c.tender), tc.stageType, true)
			step := portlc.Step{ID: uuid.New(), InstanceID: *readStage(t, stage).instance, NodeKey: "Ops/Check", Status: "READY", RecordVersion: 4,
				Holders: []uuid.UUID{c.admin.UserID}}
			c.engine.steps = append(c.engine.steps, step)
			api := c.serve(t, tc.profile, c.actions, c.store)

			got := api.keyed(c.admin, http.MethodPost, c.path(c.tender, stage.String(), step.ID.String()),
				map[string]any{"outcome": "any outcome at all", "record_version": 4}).ok(t, http.StatusOK).JSON(t)

			assert.Equal(t, true, got["completed"])
			assert.Equal(t, 1, c.completions(), "the engine was called")
		})
	}
}

func TestStepCompletionRoute_EngineDownOnReadBack_Returns503AndReplays(t *testing.T) {
	c := newLifecycleStepCompletion(t)
	down := &lifecycleReadBackDown{StepActions: c.actions}
	api := c.serve(t, lifecycleHTTPProfile, down, c.store)
	key := uuid.NewString()

	api.do(c.admin, http.MethodPost, c.route(), c.body(), "Idempotency-Key", key).refused(t, http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE")
	assert.Equal(t, 1, c.completions(), "the engine had completed the step")

	down.completed.Store(false)
	got := api.do(c.admin, http.MethodPost, c.route(), c.body(), "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, got["completed"], "the key row was completed, so the retry replays and reads the task again")
	assert.Equal(t, 1, c.completions(), "the retry made no second completion")
}

func TestStepCompletionRoute_ReplayOfACompletedKeyChecksTheAccessToTheTender(t *testing.T) {
	c := newLifecycleStepCompletion(t)
	key := uuid.NewString()
	c.steps.do(c.admin, http.MethodPost, c.route(), c.body(), "Idempotency-Key", key).ok(t, http.StatusOK)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, c.tender)
	require.NoError(t, err)

	c.steps.do(c.admin, http.MethodPost, c.route(), c.body(), "Idempotency-Key", key).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.Equal(t, 1, c.completions())
}

func TestStepCompletionRoute_ReplayAfterTheTenderWentOnHold_AnswersTheFirstResult(t *testing.T) {
	c := newLifecycleStepCompletion(t)
	key := uuid.NewString()
	c.steps.do(c.admin, http.MethodPost, c.route(), c.body(), "Idempotency-Key", key).ok(t, http.StatusOK)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'on_hold', held_from_state = 'assessing' WHERE id = $1`, c.tender)
	require.NoError(t, err)

	c.steps.do(c.admin, http.MethodPost, c.route(), c.body(), "Idempotency-Key", key).ok(t, http.StatusOK)
	assert.Equal(t, 1, c.completions())
}

func TestAssigneeOverrideRoute_ReplayOfACompletedKeyChecksTheAccessToTheTender(t *testing.T) {
	o := newLifecycleOverride(t)
	key := uuid.NewString()
	o.api.do(o.admin, http.MethodPost, o.route(), o.body(), "Idempotency-Key", key).ok(t, http.StatusOK)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, o.tender)
	require.NoError(t, err)

	o.api.do(o.admin, http.MethodPost, o.route(), o.body(), "Idempotency-Key", key).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.Equal(t, []uuid.UUID{o.next}, o.holders())
}

// lifecycleListEngine fails the open-step read with err.
type lifecycleListEngine struct {
	portlc.WorkflowEngine
	err error
}

func (e lifecycleListEngine) OpenSteps(context.Context, identity.Identity, *uuid.UUID, *uuid.UUID) ([]portlc.Step, error) {
	return nil, e.err
}

func TestStepListAnswersTheEngineFailureByItsKind(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want errcode.Code
	}{
		{name: "the service's rights at the engine are refused", err: &portlc.EngineError{Kind: portlc.EngineForbidden, Code: "FORBIDDEN"}, want: errcode.InternalError},
		{name: "a refusal the table does not name", err: &portlc.EngineError{Kind: portlc.EngineUnmapped, Code: "BAD_QUERY"}, want: errcode.InternalError},
		{name: "an outage", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}, want: errcode.WorkflowEngineUnavailable},
		{name: "a failure that is no engine answer", err: errors.New("connection refused"), want: errcode.WorkflowEngineUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newStepsEnv(t)
			svc := svclc.NewSteps(e.tenders, lifecycleListEngine{WorkflowEngine: e.engine, err: tc.err}, e.engine, e.svc, mocks.NewMockProfileSource(gomock.NewController(t)), e.cache, 0)
			_, err := svc.List(e.ctx, e.id, e.tender, e.stage)
			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.want, got.Code)
		})
	}
}

func TestStepCompletionRoute_CompletedStep_ListsNoAssigneeIDsAsEmptyArray(t *testing.T) {
	cases := []struct{ name string }{
		{name: "the only holder completed it"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newLifecycleStepCompletion(t)

			got := c.steps.keyed(c.admin, http.MethodPost, c.route(), c.body()).ok(t, http.StatusOK).JSON(t)

			step := got["step"].(map[string]any)
			assert.Equal(t, []any{}, step["assignee_user_ids"], "an empty array, not null")
			assert.Equal(t, "COMPLETED", step["status"])
		})
	}
}

func TestStepCompletionRoute_BodyNotAValidRequest_Returns400(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		field string
	}{
		{name: "a body that is not JSON", body: `{"outcome":`},
		{name: "an outcome that is a number", body: `{"outcome":5,"record_version":4}`, field: "outcome"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newLifecycleStepCompletion(t)

			got := c.steps.keyed(c.admin, http.MethodPost, c.route(), tc.body)

			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			if tc.field != "" {
				fields, _ := got.JSON(t)["validationErrors"].([]any)
				require.NotEmpty(t, fields, "body: %s", got.Body)
				assert.Equal(t, tc.field, fields[0].(map[string]any)["field"])
			}
			assert.Zero(t, c.completions(), "no engine call")
		})
	}
}

func TestStepCompletionRoute_BodyOverOneMiB_Returns413(t *testing.T) {
	cases := []struct {
		name string
		size int
	}{
		{name: "a result map over 1 MiB", size: 1 << 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newLifecycleStepCompletion(t)
			body := `{"outcome":"done","record_version":4,"result":{"blob":"` + strings.Repeat("a", tc.size) + `"}}`

			c.steps.keyed(c.admin, http.MethodPost, c.route(), body).refused(t, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE")

			assert.Zero(t, c.completions(), "no engine call")
		})
	}
}

func TestStepCompletionRoute_IdempotencyKeyNotValid_Returns400(t *testing.T) {
	cases := []struct {
		name string
		key  string
	}{
		{name: "a key of 256 bytes", key: strings.Repeat("k", 256)},
		{name: "a key with a control character", key: "key\x01end"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newLifecycleStepCompletion(t)

			got := c.steps.do(c.admin, http.MethodPost, c.route(), c.body(), "Idempotency-Key", tc.key)

			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			fields, _ := got.JSON(t)["validationErrors"].([]any)
			require.Len(t, fields, 1, "body: %s", got.Body)
			assert.Equal(t, "Idempotency-Key", fields[0].(map[string]any)["field"])
			assert.Zero(t, c.completions(), "no engine call")
			assert.Zero(t, c.keyRows(t, tc.key), "no key row")
		})
	}
}

func TestStepCompletionRoute_DatabaseDown_Returns503(t *testing.T) {
	c := newLifecycleStepCompletion(t)
	closed := tenantPool(t, postgres.RoleApp)
	closed.Close()
	api := c.serve(t, lifecycleHTTPProfile, c.actions, lifecycleStageReadDown{Store: c.store, stages: pglc.NewStore(closed)})
	key := uuid.NewString()

	got := api.do(c.admin, http.MethodPost, c.route(), c.body(), "Idempotency-Key", key)

	got.refused(t, http.StatusServiceUnavailable, "TENDER_UNAVAILABLE")
	assert.NotContains(t, strings.ToLower(string(got.Body)), "closed", "a generic problem that carries nothing of the error")
	assert.Zero(t, c.completions(), "no engine call")
	assert.Zero(t, c.keyRows(t, key), "no key row")
}

func TestStepCompletionRoute_TwoKeysOnTheSameStepAtOnce_FirstCompletesSecondConflicts(t *testing.T) {
	c := newLifecycleStepCompletion(t)
	race := &lifecycleCompletionRace{StepActions: c.actions, second: make(chan struct{}), firstDone: make(chan struct{})}
	api := c.serve(t, lifecycleHTTPProfile, race, c.store)

	got := make([]*apiResponse, 2)
	var wg sync.WaitGroup
	for i := range got {
		wg.Go(func() { got[i] = api.keyed(c.admin, http.MethodPost, c.route(), c.body()) })
	}
	wg.Wait()

	assert.EqualValues(t, 2, race.arrivals.Load(), "both requests reached the engine call")
	statuses := []int{got[0].Status, got[1].Status}
	slices.Sort(statuses)
	require.Equal(t, []int{http.StatusOK, http.StatusConflict}, statuses, "bodies: %s | %s", got[0].Body, got[1].Body)
	for _, r := range got {
		if r.Status == http.StatusConflict {
			assert.Equal(t, "WORKFLOW_STEP_CONFLICT", r.Code(), "body: %s", r.Body)
		}
	}
	assert.Equal(t, 1, c.completions(), "the step was completed once")
}

func lifecycleStepsPath(tender, stage string) string {
	return "/api/v1/tenders/" + tender + "/workflows/" + stage + "/steps"
}

// lifecyclePendingStage starts a Stage the engine could not take yet, so it has no workflow instance.
func lifecyclePendingStage(t *testing.T, e *lcHTTP) (tender, stage string) {
	t.Helper()
	tender = e.accepted(t, "Tunnel")
	e.classified(t, tender)
	down := error(&portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"})
	e.engine.every = &down
	pending := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+tender+"/workflows", map[string]any{"workflow_id": e.workflow}).
		ok(t, http.StatusAccepted).JSON(t)
	stageJSON := pending["stage"].(map[string]any)
	require.Nil(t, stageJSON["workflow_instance_id"], "the Stage has no instance yet")
	return tender, stageJSON["id"].(string)
}

func TestStepListRoute_StageWithoutInstance_Returns200EmptyItems(t *testing.T) {
	e := newLCHTTP(t)
	tender, stage := lifecyclePendingStage(t, e)
	// An engine read without an instance filter would answer this step, so an empty list shows no read was made.
	e.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: uuid.New(), NodeKey: "Ops/Check", Status: "READY", Holders: []uuid.UUID{e.admin.UserID}}}

	got := e.api.do(e.admin, http.MethodGet, lifecycleStepsPath(tender, stage), nil).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, []any{}, got["items"], "an empty array, not null")
}

func TestStepListRoute_StageOfAnotherTenderOrTenant_Returns404(t *testing.T) {
	e := newLCHTTP(t)
	tender, _ := e.staged(t, "Bridge works")
	_, ownStage := e.staged(t, "Tunnel works")
	foreign := newLCHTTP(t)
	_, foreignStage := foreign.staged(t, "Bridge works")
	for _, stage := range []map[string]any{ownStage, foreignStage} {
		e.engine.steps = append(e.engine.steps, portlc.Step{ID: uuid.New(), InstanceID: uuid.MustParse(stage["workflow_instance_id"].(string)),
			NodeKey: "Ops/Check", Status: "READY"})
	}
	cases := []struct {
		name  string
		stage string
	}{
		{name: "a Stage that does not exist", stage: uuid.NewString()},
		{name: "a Stage of another Tender", stage: ownStage["id"].(string)},
		{name: "a Stage of another tenant", stage: foreignStage["id"].(string)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e.api.do(e.admin, http.MethodGet, lifecycleStepsPath(tender, tc.stage), nil).refused(t, http.StatusNotFound, "STAGE_NOT_FOUND")
		})
	}
}

func TestStepListRoute_DatabaseDown_Returns503(t *testing.T) {
	c := newLifecycleStepCompletion(t)
	closed := tenantPool(t, postgres.RoleApp)
	closed.Close()
	api := c.serve(t, lifecycleHTTPProfile, c.actions, lifecycleStageReadDown{Store: c.store, stages: pglc.NewStore(closed)})

	got := api.do(c.admin, http.MethodGet, lifecycleStepsPath(c.tender, c.stage), nil)

	got.refused(t, http.StatusServiceUnavailable, "TENDER_UNAVAILABLE")
	assert.Equal(t, float64(http.StatusServiceUnavailable), got.JSON(t)["status"])
}

func TestStepListRoute_StepWithNoActiveAssignment_ListsEmptyAssigneeIDs(t *testing.T) {
	e := newLCHTTP(t)
	tender, stage := e.staged(t, "Bridge works")
	instance := uuid.MustParse(stage["workflow_instance_id"].(string))
	e.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "Ops/Check", Status: "READY", RecordVersion: 4}}

	got := e.api.do(e.admin, http.MethodGet, lifecycleStepsPath(tender, stage["id"].(string)), nil).ok(t, http.StatusOK).Items(t)

	require.Len(t, got, 1)
	assert.Equal(t, []any{}, got[0]["assignee_user_ids"], "an empty array, not null")
}

func TestStepListRoute_InstanceWithNoOpenTask_Returns200EmptyItems(t *testing.T) {
	e := newLCHTTP(t)
	tender, stage := e.staged(t, "Bridge works")
	instance := stage["workflow_instance_id"].(string)
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		assert.Equal(t, "/api/v1/tasks", r.URL.Path, "no task is read for its holders")
		assert.Equal(t, instance, r.URL.Query().Get("instance_id"))
		_, _ = w.Write([]byte(`{"items":[` +
			`{"id":"` + uuid.NewString() + `","workflow_instance_id":"` + instance + `","node_key":"Ops/Check","status":"COMPLETED"},` +
			`{"id":"` + uuid.NewString() + `","workflow_instance_id":"` + instance + `","node_key":"Ops/Review","status":"CANCELLED"}]}`))
	}))
	t.Cleanup(srv.Close)
	exec := wfadapter.NewExecution(peer.New("workflow_execution", srv.URL, nil), time.Minute, time.Minute, time.Minute)

	ctrl := gomock.NewController(t)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), e.admin.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	standing := svclc.NewAccess(depts, mocks.NewMockGrants(ctrl), e.store)
	tenders := svclc.NewTenders(standing, e.store, pgevidence.NewLog(), postgres.NewOutbox(), write.NewRunner(e.tx, pgidem.NewStore()), openCrypto{})
	api := newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Tenders: tenders, Steps: svclc.NewSteps(tenders, exec, e.actions, nil, nil, nil, 0)}))

	got := api.do(e.admin, http.MethodGet, lifecycleStepsPath(tender, stage["id"].(string)), nil).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, []any{}, got["items"], "an empty array, not null")
	assert.Equal(t, int32(1), reads.Load(), "the list was read once")
}
