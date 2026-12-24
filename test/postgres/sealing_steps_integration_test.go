//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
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
	assert.Equal(t, e.id.UserID, e.engine.completed[step.ID], "a decision completed after approvals records the person who took it (§7.4.1)")
	assert.Equal(t, []uuid.UUID{step.ID}, e.engine.systemCompleted, "the step is completed through the internal route, as the system caller (§16.2.1)")
}

func TestLastApprovalWhoseStepCannotBeCompleted_StaysSealed(t *testing.T) {
	cases := []struct {
		name     string
		err      *portlc.EngineError
		failures []string
	}{
		{"an unavailable engine is left for the next attempt", &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}, nil},
		{"a refused completion is a terminal failure", &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_TASK_STATE"},
			[]string{"INVALID_TASK_STATE"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
			stage, _ := openDecisionStep(t, e)
			d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
			require.NoError(t, err)
			e.engine.completeErr = tc.err

			got, err := e.approve(e.approver(nil, identity.LevelApprover), "a1", d, nil)

			require.NoError(t, err)
			assert.Equal(t, sealing.DecisionSealed, got.State)
			assert.Nil(t, got.StepCompletedAt)
			assert.Equal(t, tc.failures, stepFailures(t, e.tender))
		})
	}
}

func TestStepTheDeciderAlreadyCompletedIsMarkedCompleted(t *testing.T) {
	for _, code := range []string{"INVALID_TASK_STATE", "TASK_NOT_FOUND"} {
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

func TestStepRetryOfADecisionWithAStoredTaskKeepsThatTaskID(t *testing.T) {
	e := newDecisionEnv(t, "")
	stage, step := openDecisionStep(t, e)
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
	require.NoError(t, err)
	stored := func() (id uuid.UUID) {
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT step_task_id FROM decision_record WHERE id = $1`, got.ID).Scan(&id))
		return id
	}
	require.Equal(t, step.ID, stored())

	reissued := uuid.New()
	e.engine.steps[0].ID = reissued
	e.engine.completeErr = nil
	done, err := e.svc.RetryStep(e.ctx, e.id.TenantID, got.ID)

	require.NoError(t, err)
	require.True(t, done)
	assert.Contains(t, e.engine.completed, reissued, "the retry completes the task that is open now")
	assert.Equal(t, step.ID, stored(), "the task id stored by the first attempt is not rewritten")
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
			done, err := e.svc.RetryStep(e.ctx, e.id.TenantID, got.ID)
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
		{"an invalid task state with the task completed by someone else is terminal", func(e *decisionEnv, step portlc.Step) {
			e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_TASK_STATE"}
			e.engine.completed = map[uuid.UUID]uuid.UUID{step.ID: other}
		}, []string{"INVALID_TASK_STATE"}},
		{"task not found is terminal", func(e *decisionEnv, _ portlc.Step) {
			e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "TASK_NOT_FOUND"}
			e.engine.taskErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "TASK_NOT_FOUND"}
		}, []string{"TASK_NOT_FOUND"}},
		{"a record version conflict is left for the next attempt", func(e *decisionEnv, _ portlc.Step) {
			e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "RECORD_VERSION_CONFLICT"}
		}, nil},
		{"an instance that takes no answer is left for the next attempt", func(e *decisionEnv, _ portlc.Step) {
			e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_INSTANCE_STATE"}
		}, nil},
		{"an invalid task state with a failing read-back is left for the next attempt", func(e *decisionEnv, _ portlc.Step) {
			e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_TASK_STATE"}
			e.engine.taskErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
		}, nil},
		{"an invalid task state with the task gone on the read-back is terminal", func(e *decisionEnv, _ portlc.Step) {
			e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_TASK_STATE"}
			e.engine.taskErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "TASK_NOT_FOUND"}
		}, []string{"INVALID_TASK_STATE"}},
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

// decisionStepJob is the decision step job of §7.4.9 step 8 on the loop role with the env's engine.
func decisionStepJob(t *testing.T, e *decisionEnv) *svcseal.Decisions {
	t.Helper()
	return decisionStepJobRecording(t, e, nil)
}

// decisionStepJobRecording is the job with the recorder a test names, or the one that writes the record when it is nil.
func decisionStepJobRecording(t *testing.T, e *decisionEnv, failures portlc.FailureRecorder) *svcseal.Decisions {
	t.Helper()
	loop := tenantPool(t, postgres.RoleLoop)
	store := pglc.NewStore(loop)
	if failures == nil {
		failures = svclc.NewRecorder(store, pgevidence.NewLog(), "decision_step")
	}
	return svcseal.NewDecisions(svcseal.DecisionDeps{
		Tx: postgres.NewTransactor(loop), Store: pgseal.NewStore(loop), Tenders: svclc.NewLockGate(store), Engine: e.engine, Steps: e.engine,
		Failures: failures,
	})
}

// sealedLongAgo makes a sealed decision a claimable item of the job: sealed the given age ago with no lease. Every
// other open decision is parked for a day, because the claim reads all tenants.
func sealedLongAgo(t *testing.T, decision uuid.UUID, age time.Duration) {
	t.Helper()
	ctx := context.Background()
	tx, err := admin(t).Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE decision_record SET step_lease_until = now() + interval '1 day' WHERE id <> $1 AND step_completed_at IS NULL`, decision)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE decision_record SET sealed_at = now() - make_interval(secs => $2), step_lease_until = NULL WHERE id = $1`, decision, age.Seconds())
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
}

// unconfirmedDecision takes a bid decision whose step completion the engine did not confirm, then lets the engine answer.
func unconfirmedDecision(t *testing.T, e *decisionEnv, age time.Duration) (svcseal.Decision, portlc.Step) {
	t.Helper()
	stage, step := openDecisionStep(t, e)
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
	require.NoError(t, err)
	require.Nil(t, got.StepCompletedAt)
	e.engine.completeErr = nil
	sealedLongAgo(t, got.ID, age)
	return got, step
}

func TestDecisionStepJobCompletesTheStepWithTheDeciderIdentity(t *testing.T) {
	e := newDecisionEnv(t, "")
	d, step := unconfirmedDecision(t, e, time.Minute)
	job := decisionStepJob(t, e)

	n, err := job.StepsPass(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "a sealed decision older than 30 seconds is claimed and completed (§7.4.9 step 8)")
	assert.Equal(t, e.id.UserID, e.engine.completed[step.ID], "the job sends the decider's identity")
	got, err := e.svc.Get(e.ctx, e.id, e.tender, d.ID)
	require.NoError(t, err)
	assert.NotNil(t, got.StepCompletedAt)
	assert.Equal(t, sealing.DecisionSealed, got.State, "the step completion time is the only write on a sealed decision (§7.4.9 step 11)")

	n, err = job.StepsPass(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Zero(t, n, "a completed decision is not claimed again")
}

func TestDecisionStepJobLeavesAFreshOrLeasedDecision(t *testing.T) {
	e := newDecisionEnv(t, "")
	d, step := unconfirmedDecision(t, e, 5*time.Second)
	job := decisionStepJob(t, e)

	n, err := job.StepsPass(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Zero(t, n, "a decision sealed less than 30 seconds ago is left to the inline attempt")
	assert.NotContains(t, e.engine.completed, step.ID)

	sealedLongAgo(t, d.ID, time.Minute)
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	n, err = job.StepsPass(context.Background(), 100, time.Hour)
	require.NoError(t, err)
	assert.Zero(t, n, "an unavailable engine leaves the decision for the next attempt (§7.4.9 step 7)")
	assert.Empty(t, stepFailures(t, e.tender))

	e.engine.completeErr = nil
	n, err = job.StepsPass(context.Background(), 100, time.Hour)
	require.NoError(t, err)
	assert.Zero(t, n, "the claim holds the decision until its lease passes")
	assert.NotContains(t, e.engine.completed, step.ID)
}

func TestDecisionStepJobLeavesADecisionOfAStageWithNoStep(t *testing.T) {
	e := newDecisionEnv(t, "")
	d, _ := unconfirmedDecision(t, e, 25*time.Hour)
	asReplica(t, `UPDATE decision_record SET step_key = NULL WHERE id = '`+d.ID.String()+`'`)

	_, err := decisionStepJob(t, e).StepsPass(context.Background(), 100, time.Minute)

	require.NoError(t, err)
	var leased *time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT step_lease_until FROM decision_record WHERE id = $1`, d.ID).Scan(&leased))
	assert.Nil(t, leased, "a decision that names no step is not claimed (§7.4.9)")
	assert.Empty(t, stepFailures(t, e.tender), "no failure is recorded for a step that never existed")
}

func TestDecisionStepJobEndsTheRetriesAfterTwentyFourHours(t *testing.T) {
	e := newDecisionEnv(t, "")
	_, step := unconfirmedDecision(t, e, 25*time.Hour)
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	job := decisionStepJob(t, e)

	n, err := job.StepsPass(context.Background(), 100, time.Second)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, []string{"RETRY_WINDOW_ELAPSED"}, stepFailures(t, e.tender), "a decision incomplete 24 hours after its seal gets the record (§7.4.9 step 9)")

	e.engine.completeErr = nil
	_, err = admin(t).Exec(context.Background(), `UPDATE decision_record SET step_lease_until = NULL WHERE tender_id = $1`, e.tender)
	require.NoError(t, err)
	n, err = job.StepsPass(context.Background(), 100, time.Second)
	require.NoError(t, err)
	assert.Zero(t, n, "the job skips the decision from then on")
	assert.NotContains(t, e.engine.completed, step.ID)
	assert.Len(t, stepFailures(t, e.tender), 1)
}

func TestDecisionStepJobCompletesALateDecisionWhenTheEngineAnswers(t *testing.T) {
	e := newDecisionEnv(t, "")
	_, step := unconfirmedDecision(t, e, 25*time.Hour)

	n, err := decisionStepJob(t, e).StepsPass(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the last attempt before the window ends still completes the step")
	assert.Equal(t, e.id.UserID, e.engine.completed[step.ID])
	assert.Empty(t, stepFailures(t, e.tender))
}

func TestDecisionStepJobRecordsARefusalOnce(t *testing.T) {
	e := newDecisionEnv(t, "")
	unconfirmedDecision(t, e, time.Minute)
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_TASK_STATE"}
	job := decisionStepJob(t, e)

	_, err := job.StepsPass(context.Background(), 100, time.Second)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE decision_record SET step_lease_until = NULL WHERE tender_id = $1`, e.tender)
	require.NoError(t, err)
	_, err = job.StepsPass(context.Background(), 100, time.Second)
	require.NoError(t, err)
	assert.Equal(t, []string{"INVALID_TASK_STATE"}, stepFailures(t, e.tender), "a refusal no retry can change stops the retries (§7.4.9 step 6)")
}

// refusingRecorder refuses to write a terminal-failure record, as a database that fails the insert does.
type refusingRecorder struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (r *refusingRecorder) Record(context.Context, portlc.TerminalFailure) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return r.err
}

func TestDecisionStepJobLeavesTheDecisionPendingWhenItsFailureRecordCannotBeWritten(t *testing.T) {
	unavailable := &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	refused := &portlc.EngineError{Kind: portlc.EngineInvalidState, Code: "INVALID_TASK_STATE"}
	cases := []struct {
		name string
		// age is how long ago the decision was sealed, refusal what the engine answers to the completion, and code the
		// record the next run writes.
		age     time.Duration
		refusal *portlc.EngineError
		code    string
		// writes is how many records the first run tried to write. A refusal whose record fails leaves the decision
		// pending, so a decision past the retry window also gets the record of that window.
		writes int
	}{
		{"the retry window has elapsed", 25 * time.Hour, unavailable, "RETRY_WINDOW_ELAPSED", 1},
		{"the engine refuses the completion for good", time.Minute, refused, "INVALID_TASK_STATE", 1},
		{"the engine refuses it for good after the retry window", 25 * time.Hour, refused, "INVALID_TASK_STATE", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionEnv(t, "")
			unconfirmedDecision(t, e, tc.age)
			e.engine.completeErr = tc.refusal
			refusing := &refusingRecorder{err: errors.New("terminal failure insert failed")}

			n, err := decisionStepJobRecording(t, e, refusing).StepsPass(context.Background(), 100, time.Second)
			require.NoError(t, err, "a record that cannot be written is no error of the run")
			assert.Zero(t, n)
			assert.Equal(t, tc.writes, refusing.calls, "the job tried to write the record")
			assert.Empty(t, stepFailures(t, e.tender), "no record, so the decision is not stopped")

			// The next run takes the decision again and, with the write working, ends its retries with the record.
			_, err = admin(t).Exec(context.Background(), `UPDATE decision_record SET step_lease_until = NULL WHERE tender_id = $1`, e.tender)
			require.NoError(t, err)
			n, err = decisionStepJob(t, e).StepsPass(context.Background(), 100, time.Second)
			require.NoError(t, err)
			assert.Zero(t, n)
			assert.Equal(t, []string{tc.code}, stepFailures(t, e.tender), "the next run tries again and writes the record")
		})
	}
}

func TestReplayStepOfADecisionWhoseStepIsCompleteMakesNoAttempt(t *testing.T) {
	e, d, step := refusedDecisionStep(t)
	e.engine.completeErr = nil
	done, err := e.svc.RetryStep(e.ctx, e.id.TenantID, d.ID)
	require.NoError(t, err)
	require.True(t, done, "the step is confirmed completed before the replay")
	// Anything the replay asked of the engine now would leave a new terminal-failure record.
	delete(e.engine.completed, step.ID)
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}

	require.NoError(t, e.svc.ReplayStep(e.ctx, e.id.TenantID, d.ID))
	assert.NotContains(t, e.engine.completed, step.ID, "no completion is attempted")
	assert.Equal(t, []string{"INVALID_TASK_STATE"}, stepFailures(t, e.tender), "and no new record is written")
}
