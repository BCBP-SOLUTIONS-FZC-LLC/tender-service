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

func TestStepTheDeciderAlreadyCompletedIsMarkedCompleted(t *testing.T) {
	for _, code := range []string{"INVALID_TASK_STATE", "TASK_NOT_FOUND", "NOT_ASSIGNEE"} {
		t.Run(code, func(t *testing.T) {
			e := newDecisionEnv(t, "")
			stage, step := openDecisionStep(t, e)
			e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: code}
			e.engine.completed = map[uuid.UUID]uuid.UUID{step.ID: e.id.UserID}
			got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
			require.NoError(t, err)
			assert.NotNil(t, got.StepCompletedAt, "a task the decider completed earlier completes the step (§7.4.9 step 6)")
			assert.Empty(t, stepFailures(t, e.tender))
		})
	}
}

func TestStepGoneFromTheOpenListIsReadFromItsStoredTask(t *testing.T) {
	other := uuid.New()
	tests := []struct {
		name string
		// forgotten clears the stored task id, as a decision sealed before the id was stored; completer is who the engine
		// records for the task before the next attempt.
		forgotten bool
		completer *uuid.UUID
		completed bool
		failures  []string
	}{
		{"completed by the decider", false, nil, true, nil},
		{"completed by someone else", false, &other, false, []string{"INVALID_TASK_STATE"}},
		{"no stored task", true, nil, false, []string{"INVALID_TASK_STATE"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newDecisionEnv(t, "")
			stage, step := openDecisionStep(t, e)
			decider := e.id.UserID
			e.engine.completeAs = &other
			got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
			require.NoError(t, err)
			require.Nil(t, got.StepCompletedAt, "the first attempt's completion is not confirmed")
			if tt.forgotten {
				tx, err := admin(t).Begin(context.Background())
				require.NoError(t, err)
				_, err = tx.Exec(context.Background(), `SET LOCAL session_replication_role = replica`)
				require.NoError(t, err)
				_, err = tx.Exec(context.Background(), `UPDATE decision_record SET step_task_id = NULL WHERE id = $1`, got.ID)
				require.NoError(t, err)
				require.NoError(t, tx.Commit(context.Background()))
			}

			e.engine.completeAs = nil
			e.engine.completed = map[uuid.UUID]uuid.UUID{step.ID: decider}
			if tt.completer != nil {
				e.engine.completed[step.ID] = *tt.completer
			}
			done, err := e.svc.RetryStep(e.ctx, e.id, got.ID)
			require.NoError(t, err)
			assert.Equal(t, tt.completed, done)
			again, err := e.svc.Get(e.ctx, e.id, e.tender, got.ID)
			require.NoError(t, err)
			assert.Equal(t, tt.completed, again.StepCompletedAt != nil, "the step of a task the decider completed is marked completed (TS-Q61)")
			if tt.failures == nil {
				assert.Empty(t, stepFailures(t, e.tender))
			} else {
				assert.Equal(t, tt.failures, stepFailures(t, e.tender))
			}
		})
	}
}

func TestStepCompletionByAnotherPersonEndsOrWaits(t *testing.T) {
	other := uuid.New()
	tests := []struct {
		name string
		// arrange sets what the engine answers to the completion and to the read-back of the task.
		arrange  func(e *decisionEnv, step portlc.Step)
		failures []string
	}{
		{"not assignee with the task already completed is terminal", func(e *decisionEnv, step portlc.Step) {
			e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "NOT_ASSIGNEE"}
			e.engine.completed = map[uuid.UUID]uuid.UUID{step.ID: other}
		}, []string{"NOT_ASSIGNEE"}},
		{"task not found is terminal", func(e *decisionEnv, _ portlc.Step) {
			e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "TASK_NOT_FOUND"}
		}, []string{"TASK_NOT_FOUND"}},
		{"not assignee with the task still open is left for the next attempt", func(e *decisionEnv, _ portlc.Step) {
			e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "NOT_ASSIGNEE"}
		}, nil},
		{"a read-back that shows another completer is left for the next attempt", func(e *decisionEnv, _ portlc.Step) {
			e.engine.completeAs = &other
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newDecisionEnv(t, "")
			stage, step := openDecisionStep(t, e)
			tt.arrange(e, step)
			got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
			require.NoError(t, err, "the decision stays sealed whatever the engine answered (§7.4.9 step 11)")
			assert.Equal(t, sealing.DecisionSealed, got.State)
			assert.Nil(t, got.StepCompletedAt, "no completion of the accountable person is confirmed (§7.4.9 step 5)")
			if tt.failures == nil {
				assert.Empty(t, stepFailures(t, e.tender))
			} else {
				assert.Equal(t, tt.failures, stepFailures(t, e.tender), "§7.4.9 step 6")
			}
		})
	}
}
