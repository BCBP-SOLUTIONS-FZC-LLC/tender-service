package sealing

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// stepEnv wires a decision's step completion over strict fakes: any call a case does not expect fails the test, so a
// read through the person's routes, which the decider has no role for, fails it.
type stepEnv struct {
	svc      *Decisions
	engine   *lifecyclemocks.MockWorkflowEngine
	steps    *lifecyclemocks.MockStepActions
	store    *sealingmocks.MockDecisionStore
	failures *lifecyclemocks.MockFailureRecorder
	waits    []time.Duration
	d        sealing.Decision
	instance uuid.UUID
	task     uuid.UUID
}

func newStepEnv(t *testing.T) *stepEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := portmocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	e := &stepEnv{
		engine: lifecyclemocks.NewMockWorkflowEngine(ctrl), steps: lifecyclemocks.NewMockStepActions(ctrl),
		store: sealingmocks.NewMockDecisionStore(ctrl), failures: lifecyclemocks.NewMockFailureRecorder(ctrl),
		instance: uuid.New(), task: uuid.New(),
	}
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	stage, key := uuid.New(), "Tender/Bid"
	e.d = sealing.Decision{
		ID: uuid.New(), TenantID: uuid.New(), TenderID: uuid.New(), Kind: sealing.KindBid, State: sealing.DecisionSealed, Outcome: "go",
		StageID: &stage, StepKey: &key, AccountableID: uuid.New(),
	}
	tenders.EXPECT().Stage(gomock.Any(), e.d.TenantID, e.d.TenderID, stage).Return(lifecycle.Stage{InstanceID: &e.instance}, nil).AnyTimes()
	runner := write.NewRunner(tx, portmocks.NewMockIdempotencyStore(ctrl)).WithWaiter(
		func(_ context.Context, d time.Duration) error { e.waits = append(e.waits, d); return nil })
	e.svc = NewDecisions(DecisionDeps{Tx: tx, Tenders: tenders, Engine: e.engine, Steps: e.steps, Store: e.store, Failures: e.failures, Writes: runner})
	return e
}

// open is the instance read with the decision's step open.
func (e *stepEnv) open() portlc.Instance {
	return portlc.Instance{ID: e.instance, Tasks: []portlc.Step{{ID: e.task, NodeKey: *e.d.StepKey, Status: "READY", RecordVersion: 3}}}
}

func (e *stepEnv) task1(status string, by uuid.UUID) portlc.Task {
	done := time.Now()
	return portlc.Task{ID: e.task, Status: status, Assignments: []portlc.Assignment{{UserID: by, CompletedAt: &done}}}
}

// expectFailure expects one terminal-failure record with the code.
func (e *stepEnv) expectFailure(t *testing.T, code string) {
	t.Helper()
	e.failures.EXPECT().Record(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, f portlc.TerminalFailure) error {
		assert.Equal(t, code, f.ErrorCode)
		assert.Equal(t, opDecisionStep, f.Operation)
		return nil
	})
}

func TestAttemptStepCompletesAsTheSystemCallerAndReadsBackWithoutARole(t *testing.T) {
	e := newStepEnv(t)
	e.engine.EXPECT().Instance(gomock.Any(), e.d.TenantID, e.instance).Return(e.open(), nil)
	e.store.EXPECT().SetStepTask(gomock.Any(), e.d.TenantID, e.d.ID, e.task).Return(nil)
	e.steps.EXPECT().CompleteTaskAs(gomock.Any(), gomock.Any(), gomock.Any(), map[string]any{"bid_decision": "go"}, gomock.Any()).Return(nil)
	gomock.InOrder(
		e.engine.EXPECT().SystemTask(gomock.Any(), e.d.TenantID, e.task).Return(e.task1("READY", e.d.AccountableID), nil),
		e.engine.EXPECT().SystemTask(gomock.Any(), e.d.TenantID, e.task).Return(e.task1("COMPLETED", e.d.AccountableID), nil),
	)
	e.store.EXPECT().SetStepCompleted(gomock.Any(), e.d.TenantID, e.d.ID, gomock.Any()).Return(nil)

	assert.Equal(t, stepCompleted, e.svc.attemptStep(context.Background(), e.d), "the engine applies the 202 later (§16.2.1)")
	assert.Equal(t, []time.Duration{50 * time.Millisecond}, e.waits)
}

func TestAttemptStepLeavesTheDecisionWhenAReadFails(t *testing.T) {
	down := &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	forbidden := &portlc.EngineError{Kind: portlc.EngineForbidden, Code: "FORBIDDEN"}
	t.Run("the instance read", func(t *testing.T) {
		e := newStepEnv(t)
		e.engine.EXPECT().Instance(gomock.Any(), e.d.TenantID, e.instance).Return(portlc.Instance{}, forbidden)
		assert.Equal(t, stepPending, e.svc.attemptStep(context.Background(), e.d), "a failed read is never a terminal failure")
	})
	t.Run("the task read of a step that is gone", func(t *testing.T) {
		e := newStepEnv(t)
		task := e.task
		e.d.StepTaskID = &task
		e.engine.EXPECT().Instance(gomock.Any(), e.d.TenantID, e.instance).Return(portlc.Instance{ID: e.instance}, nil)
		e.engine.EXPECT().SystemTask(gomock.Any(), e.d.TenantID, e.task).Return(portlc.Task{}, down)
		assert.Equal(t, stepPending, e.svc.attemptStep(context.Background(), e.d))
	})
	t.Run("the task read after a refusal", func(t *testing.T) {
		e := newStepEnv(t)
		e.engine.EXPECT().Instance(gomock.Any(), e.d.TenantID, e.instance).Return(e.open(), nil)
		e.store.EXPECT().SetStepTask(gomock.Any(), e.d.TenantID, e.d.ID, e.task).Return(nil)
		e.steps.EXPECT().CompleteTaskAs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&portlc.EngineError{Code: "INVALID_TASK_STATE"})
		e.engine.EXPECT().SystemTask(gomock.Any(), e.d.TenantID, e.task).Return(portlc.Task{}, forbidden)
		assert.Equal(t, stepPending, e.svc.attemptStep(context.Background(), e.d))
	})
	t.Run("the task still open at the bound after the completion", func(t *testing.T) {
		e := newStepEnv(t)
		e.engine.EXPECT().Instance(gomock.Any(), e.d.TenantID, e.instance).Return(e.open(), nil)
		e.store.EXPECT().SetStepTask(gomock.Any(), e.d.TenantID, e.d.ID, e.task).Return(nil)
		e.steps.EXPECT().CompleteTaskAs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		e.engine.EXPECT().SystemTask(gomock.Any(), e.d.TenantID, e.task).Return(e.task1("READY", e.d.AccountableID), nil).AnyTimes()
		assert.Equal(t, stepPending, e.svc.attemptStep(context.Background(), e.d))
	})
}

func TestAttemptStepOfAStepNoLongerOpen(t *testing.T) {
	task := func(e *stepEnv) { id := e.task; e.d.StepTaskID = &id }
	gone := &portlc.EngineError{Code: "TASK_NOT_FOUND"}
	cases := []struct {
		name  string
		setup func(e *stepEnv)
		want  stepOutcome
		code  string
	}{
		{"no task was remembered", func(e *stepEnv) {}, stepStopped, "INVALID_TASK_STATE"},
		{"the decider completed it", func(e *stepEnv) {
			task(e)
			e.engine.EXPECT().SystemTask(gomock.Any(), e.d.TenantID, e.task).Return(e.task1("COMPLETED", e.d.AccountableID), nil)
			e.store.EXPECT().SetStepCompleted(gomock.Any(), e.d.TenantID, e.d.ID, gomock.Any()).Return(nil)
		}, stepCompleted, ""},
		{"someone else completed it", func(e *stepEnv) {
			task(e)
			e.engine.EXPECT().SystemTask(gomock.Any(), e.d.TenantID, e.task).Return(e.task1("COMPLETED", uuid.New()), nil)
		}, stepStopped, "INVALID_TASK_STATE"},
		{"the engine no longer holds it", func(e *stepEnv) {
			task(e)
			e.engine.EXPECT().SystemTask(gomock.Any(), e.d.TenantID, e.task).Return(portlc.Task{}, gone)
		}, stepStopped, "INVALID_TASK_STATE"},
		{"the task still reads as open", func(e *stepEnv) {
			task(e)
			e.engine.EXPECT().SystemTask(gomock.Any(), e.d.TenantID, e.task).Return(e.task1("READY", e.d.AccountableID), nil)
		}, stepPending, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newStepEnv(t)
			e.engine.EXPECT().Instance(gomock.Any(), e.d.TenantID, e.instance).Return(portlc.Instance{ID: e.instance}, nil)
			c.setup(e)
			if c.code != "" {
				e.expectFailure(t, c.code)
			}
			assert.Equal(t, c.want, e.svc.attemptStep(context.Background(), e.d))
		})
	}
}

func TestAttemptStepRefusedByTheEngine(t *testing.T) {
	cases := []struct {
		name string
		read func(e *stepEnv)
		want stepOutcome
		code string
	}{
		{"completed by the decider", func(e *stepEnv) {
			e.engine.EXPECT().SystemTask(gomock.Any(), e.d.TenantID, e.task).Return(e.task1("COMPLETED", e.d.AccountableID), nil)
			e.store.EXPECT().SetStepCompleted(gomock.Any(), e.d.TenantID, e.d.ID, gomock.Any()).Return(nil)
		}, stepCompleted, ""},
		{"ended by someone else", func(e *stepEnv) {
			e.engine.EXPECT().SystemTask(gomock.Any(), e.d.TenantID, e.task).Return(e.task1("COMPLETED", uuid.New()), nil)
		}, stepStopped, "INVALID_TASK_STATE"},
		{"gone", func(e *stepEnv) {
			e.engine.EXPECT().SystemTask(gomock.Any(), e.d.TenantID, e.task).Return(portlc.Task{}, &portlc.EngineError{Code: "TASK_NOT_FOUND"})
		}, stepStopped, "INVALID_TASK_STATE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newStepEnv(t)
			e.engine.EXPECT().Instance(gomock.Any(), e.d.TenantID, e.instance).Return(e.open(), nil)
			e.store.EXPECT().SetStepTask(gomock.Any(), e.d.TenantID, e.d.ID, e.task).Return(nil)
			e.steps.EXPECT().CompleteTaskAs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&portlc.EngineError{Code: "INVALID_TASK_STATE"})
			c.read(e)
			if c.code != "" {
				e.expectFailure(t, c.code)
			}
			assert.Equal(t, c.want, e.svc.attemptStep(context.Background(), e.d))
		})
	}
	t.Run("another answer leaves the decision", func(t *testing.T) {
		e := newStepEnv(t)
		e.engine.EXPECT().Instance(gomock.Any(), e.d.TenantID, e.instance).Return(e.open(), nil)
		e.store.EXPECT().SetStepTask(gomock.Any(), e.d.TenantID, e.d.ID, e.task).Return(nil)
		e.steps.EXPECT().CompleteTaskAs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(assert.AnError)
		require.Equal(t, stepPending, e.svc.attemptStep(context.Background(), e.d))
	})
}
