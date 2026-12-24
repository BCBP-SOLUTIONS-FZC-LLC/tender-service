package lifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func readBackSteps(t *testing.T, waits *[]time.Duration) (*Steps, *lifecyclemocks.MockStepActions) {
	t.Helper()
	ctrl := gomock.NewController(t)
	actions := lifecyclemocks.NewMockStepActions(ctrl)
	runner := write.NewRunner(mocks.NewMockTransactor(ctrl), mocks.NewMockIdempotencyStore(ctrl)).WithWaiter(
		func(_ context.Context, d time.Duration) error { *waits = append(*waits, d); return nil })
	return &Steps{t: &Tenders{writes: runner}, actions: actions}, actions
}

func TestReadBackWaitsForTheEngineToApplyTheCompletion(t *testing.T) {
	var waits []time.Duration
	s, actions := readBackSteps(t, &waits)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	step := uuid.New()
	done := time.Now()
	gomock.InOrder(
		actions.EXPECT().Task(gomock.Any(), id, step).Return(portlc.Task{ID: step, Status: "READY"}, nil),
		actions.EXPECT().Task(gomock.Any(), id, step).Return(portlc.Task{ID: step, Status: "COMPLETED", Assignments: []portlc.Assignment{{UserID: id.UserID, CompletedAt: &done}}}, nil),
	)

	task, completed, err := s.readBack(context.Background(), id, step)

	require.NoError(t, err)
	assert.True(t, completed, "a 202 the engine applies later is a completion (§7.1.24 step 7)")
	assert.Equal(t, "COMPLETED", task.Status)
	assert.Equal(t, []time.Duration{50 * time.Millisecond}, waits)
}

func TestReadBackOfATaskAnotherCompletedIsNotCompleted(t *testing.T) {
	var waits []time.Duration
	s, actions := readBackSteps(t, &waits)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	step := uuid.New()
	done := time.Now()
	actions.EXPECT().Task(gomock.Any(), id, step).Return(portlc.Task{ID: step, Status: "COMPLETED", Assignments: []portlc.Assignment{{UserID: uuid.New(), CompletedAt: &done}}}, nil)

	_, completed, err := s.readBack(context.Background(), id, step)

	require.NoError(t, err)
	assert.False(t, completed)
	assert.Empty(t, waits)
}

func TestReadBackOfATaskWithOtherHoldersSettlesOnTheCallersOwnAssignment(t *testing.T) {
	var waits []time.Duration
	s, actions := readBackSteps(t, &waits)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	step := uuid.New()
	done := time.Now()
	actions.EXPECT().Task(gomock.Any(), id, step).Return(portlc.Task{ID: step, Status: "READY", Assignments: []portlc.Assignment{
		{UserID: id.UserID, CompletedAt: &done}, {UserID: uuid.New(), Active: true}}}, nil)

	task, completed, err := s.readBack(context.Background(), id, step)

	require.NoError(t, err)
	assert.False(t, completed, "the task stays open until every holder finished")
	assert.Equal(t, "READY", task.Status)
	assert.Empty(t, waits, "the caller's assignment is the engine's first write, so the read-back need not wait")
}

func TestReadBackOfATaskStillOpenAtTheBoundAnswersEngineUnavailable(t *testing.T) {
	var waits []time.Duration
	s, actions := readBackSteps(t, &waits)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	step := uuid.New()
	actions.EXPECT().Task(gomock.Any(), id, step).Return(portlc.Task{ID: step, Status: "IN_PROGRESS"}, nil).AnyTimes()

	_, completed, err := s.readBack(context.Background(), id, step)

	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.WorkflowEngineUnavailable, e.Code, "the retry with the key replays and reads the task back again")
	assert.False(t, completed)
}

func TestStepFailureAnswersTheEngineAnswers(t *testing.T) {
	unmapped := errcode.Wrap(errcode.InternalError, "", assert.AnError)
	tests := []struct {
		name string
		err  error
		want errcode.Code
	}{
		{name: "an answer the table does not name", err: &portlc.EngineError{Kind: portlc.EngineUnmapped, Code: "BAD_QUERY", Err: unmapped}, want: errcode.InternalError},
		{name: "an unnamed answer with no kind of its own", err: &portlc.EngineError{Kind: portlc.EngineUnmapped, Code: "BAD_QUERY"}, want: errcode.InternalError},
		{name: "the service's rights", err: &portlc.EngineError{Kind: portlc.EngineForbidden, Code: "FORBIDDEN"}, want: errcode.InternalError},
		{name: "a step that moved", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "RECORD_VERSION_CONFLICT"}, want: errcode.WorkflowStepConflict},
		{name: "a force-back with no step to return to", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "FORCE_BACK_NO_SAVED_BRANCH"}, want: errcode.WorkflowStepConflict},
		{name: "a force target the workflow cannot run", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "TARGET_NODE_NOT_FOUND"}, want: errcode.WorkflowStepConflict},
		{name: "a key the engine still runs", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "IDEMPOTENCY_KEY_REPLAY"}, want: errcode.IdempotencyKeyInFlight},
		{name: "an override map the engine refuses", err: &portlc.EngineError{Kind: portlc.EngineRefused, Code: "OVERRIDE_MAP_INVALID"}, want: errcode.OverrideMapInvalid},
		{name: "a receive-step answer on a step action", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "WAIT_NOT_FOUND"}, want: errcode.InternalError},
		{name: "a receive-step refusal on a step action", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "NOT_WAITING"}, want: errcode.InternalError},
		{name: "a refusal the step actions do not map", err: &portlc.EngineError{Kind: portlc.EngineRefused, Code: "VERSION_NOT_FOUND"}, want: errcode.InternalError},
		{name: "an outage", err: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}, want: errcode.WorkflowEngineUnavailable},
		{name: "a caller who is not the assignee", err: &portlc.EngineError{Kind: portlc.EngineForbidden, Code: "NOT_ASSIGNEE"}, want: errcode.NotStepHolder},
		{name: "a task the engine does not know", err: &portlc.EngineError{Kind: portlc.EngineRefused, Code: "TASK_NOT_FOUND"}, want: errcode.StepNotFound},
		{name: "an instance the engine does not know", err: &portlc.EngineError{Kind: portlc.EngineRefused, Code: "INSTANCE_NOT_FOUND"}, want: errcode.StepNotFound},
		{name: "an ineligible assignee", err: &portlc.EngineError{Kind: portlc.EngineRefused, Code: "ASSIGNEE_INELIGIBLE"}, want: errcode.AssigneeIneligible},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, ok := errcode.As(stepFailure(tt.err))
			require.True(t, ok)
			assert.Equal(t, tt.want, e.Code)
		})
	}
}

func TestStepFailureOfAnIneligibleAssigneeCarriesTheNodes(t *testing.T) {
	e, ok := errcode.As(stepFailure(&portlc.EngineError{Kind: portlc.EngineRefused, Code: "ASSIGNEE_INELIGIBLE", NodeKeys: []string{"review", "approve"}}))
	require.True(t, ok)
	assert.Equal(t, errcode.AssigneeIneligible, e.Code)
	assert.Equal(t, []string{"review", "approve"}, e.Extensions["node_keys"])

	e, ok = errcode.As(stepFailure(&portlc.EngineError{Kind: portlc.EngineRefused, Code: "ASSIGNEE_INELIGIBLE"}))
	require.True(t, ok)
	assert.NotContains(t, e.Extensions, "node_keys")
}
