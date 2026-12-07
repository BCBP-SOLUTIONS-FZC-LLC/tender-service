package lifecycle

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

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
