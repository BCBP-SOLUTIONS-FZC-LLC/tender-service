//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// openDecisionStep makes a Stage with an instance whose BidDecision step the decider holds.
func openDecisionStep(t *testing.T, e *decisionEnv) (stage uuid.UUID, step portlc.Step) {
	t.Helper()
	stage = insertStage(t, e.id.TenantID, e.tender, "bid_no_bid", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
	step = portlc.Step{ID: uuid.New(), InstanceID: instance, NodeKey: "BidDecision", RecordVersion: 2, Holders: []uuid.UUID{e.id.UserID}}
	e.engine.steps = []portlc.Step{step}
	return stage, step
}

func stepFailures(t *testing.T, tender uuid.UUID) []string {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT error_code FROM terminal_failure WHERE tender_id = $1 AND operation = 'decision_step_completion'`, tender)
	require.NoError(t, err)
	defer rows.Close()
	var codes []string
	for rows.Next() {
		var c string
		require.NoError(t, rows.Scan(&c))
		codes = append(codes, c)
	}
	return codes
}

func TestSealedDecisionCompletesItsStepInline(t *testing.T) {
	e := newDecisionEnv(t, "")
	stage, step := openDecisionStep(t, e)
	got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
	require.NoError(t, err)
	assert.NotNil(t, got.StepCompletedAt, "a confirmed completion sets the step completion time (§7.4.9 step 5)")
	assert.Equal(t, e.id.UserID, e.engine.completed[step.ID], "the decider completes the step")
	assert.Empty(t, stepFailures(t, e.tender))

	noStep, _, err := e.take("withdraw", svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw"})
	require.NoError(t, err)
	assert.Nil(t, noStep.StepCompletedAt, "a decision with no step key completes nothing")
}

func TestUnreachableEngineLeavesTheStepForTheNextAttempt(t *testing.T) {
	e := newDecisionEnv(t, "")
	stage, step := openDecisionStep(t, e)
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
	require.NoError(t, err, "the decision stays sealed (§7.4.9 step 11)")
	assert.Equal(t, sealing.DecisionSealed, got.State)
	assert.Nil(t, got.StepCompletedAt)
	assert.Empty(t, stepFailures(t, e.tender), "an unavailable engine is retried, not recorded (§7.4.9 step 7)")
	assert.NotContains(t, e.engine.completed, step.ID)
}

func TestRefusedStepCompletionIsATerminalFailure(t *testing.T) {
	e := newDecisionEnv(t, "")
	stage, _ := openDecisionStep(t, e)
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_TASK_STATE"}
	got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
	require.NoError(t, err)
	assert.Nil(t, got.StepCompletedAt)
	assert.Equal(t, []string{"INVALID_TASK_STATE"}, stepFailures(t, e.tender), "§7.4.9 step 6")
}

func TestLastApprovalCompletesTheStepWithTheDeciderIdentity(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
	stage, step := openDecisionStep(t, e)
	d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionAwaiting, d.State)
	assert.NotContains(t, e.engine.completed, step.ID, "an awaiting decision completes nothing")

	approver := e.approver(nil, identity.LevelApprover)
	got, err := e.approve(approver, "a1", d, nil)
	require.NoError(t, err)
	assert.NotNil(t, got.StepCompletedAt)
	assert.Equal(t, e.id.UserID, e.engine.completed[step.ID], "a decision completed after approvals sends the headers of the person who took it (§7.4.1)")
}
