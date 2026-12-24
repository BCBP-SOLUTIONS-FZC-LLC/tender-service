//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// ownRuns limits the claims of the run job to one tenant. The claim functions read every tenant's rows, so a pass of
// the job would otherwise act on the runs of any other test, with this test's generation subsystem.
type ownRuns struct {
	portauth.Store
	tenant uuid.UUID
}

func (o ownRuns) own(refs []portauth.Ref, err error) ([]portauth.Ref, error) {
	var mine []portauth.Ref
	for _, r := range refs {
		if r.TenantID == o.tenant {
			mine = append(mine, r)
		}
	}
	return mine, err
}

func (o ownRuns) ClaimStartingRuns(ctx context.Context, older, lease time.Duration, batch int) ([]portauth.Ref, error) {
	return o.own(o.Store.ClaimStartingRuns(ctx, older, lease, batch))
}

func (o ownRuns) ClaimStartedRuns(ctx context.Context, older, lease time.Duration, batch int) ([]portauth.Ref, error) {
	return o.own(o.Store.ClaimStartedRuns(ctx, older, lease, batch))
}

func (o ownRuns) ClaimRunsToCancel(ctx context.Context, lease time.Duration, batch int) ([]portauth.Ref, error) {
	return o.own(o.Store.ClaimRunsToCancel(ctx, lease, batch))
}

// ClaimUnappliedSteps claims with no lease, so the records of the tenants it skips stay claimable by their own tests.
func (o ownRuns) ClaimUnappliedSteps(ctx context.Context, _ time.Duration, batch int) ([]portauth.Ref, error) {
	return o.own(o.Store.ClaimUnappliedSteps(ctx, 0, batch))
}

// jobEnv is the run job of an automation environment. A zero lease lets the next pass claim a row again at once.
type jobEnv struct {
	*automationEnv
	deps svcauth.Deps
	cfg  svcauth.RunsConfig
}

func newJobEnv(t *testing.T) *jobEnv {
	t.Helper()
	e := newAutomationEnv(t, nil)
	loop := tenantPool(t, postgres.RoleLoop)
	reads := pgauth.NewStore(loop)
	deps := svcauth.Deps{
		Tx: postgres.NewTransactor(loop), Store: ownRuns{Store: reads, tenant: e.id.TenantID}, Reads: reads, Tenders: svclc.NewLockGate(pglc.NewStore(loop)),
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Cache: e.cache, Generation: e.gen,
	}
	return &jobEnv{automationEnv: e, deps: deps, cfg: svcauth.RunsConfig{
		Batch: 100000, Lease: 0, Interval: 5 * time.Minute, StartWindow: 10 * time.Minute, QuietBound: 30 * time.Minute,
	}}
}

func (j *jobEnv) pass(t *testing.T) int {
	t.Helper()
	n, err := svcauth.New(j.deps).RunsPass(context.Background(), j.cfg)
	require.NoError(t, err)
	return n
}

// run starts a run of the Deliverable with the starter's key.
func (j *jobEnv) run(t *testing.T, key string, auto bool) svcauth.RunView {
	t.Helper()
	v, _, err := j.svc.StartRun(j.ctx, j.preparator, &write.Key{Value: key, Fingerprint: key}, j.tender, j.deliverable, svcauth.RunStart{AutoRelease: auto})
	require.NoError(t, err)
	return v
}

func (j *jobEnv) age(t *testing.T, run uuid.UUID, by string) {
	t.Helper()
	_, err := digestConn(t).Exec(context.Background(), `UPDATE automation_run SET created_at = now() - $2::interval WHERE id = $1`, run, by)
	require.NoError(t, err)
}

func (j *jobEnv) reload(t *testing.T, run uuid.UUID) authoring.Run {
	t.Helper()
	r, err := j.store.Run(j.ctx, j.id.TenantID, run)
	require.NoError(t, err)
	return r
}

func TestRunsPassEndsARunByTheStateOfItsGeneration(t *testing.T) {
	j := newJobEnv(t)
	quota := "quota_exhausted"
	unknown := "planet_aligned"
	for _, c := range []struct {
		name   string
		state  portauth.RunState
		reason string
	}{
		{"complete", portauth.RunState{Status: "complete"}, authoring.EndCompleted},
		{"cancelled", portauth.RunState{Status: "cancelled"}, authoring.EndCancelled},
		{"failed with a known reason", portauth.RunState{Status: "failed", Reason: &quota}, "quota_exhausted"},
		{"failed with an unknown reason", portauth.RunState{Status: "failed", Reason: &unknown}, authoring.EndInternal},
		{"failed with no reason", portauth.RunState{Status: "failed"}, authoring.EndInternal},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := j.run(t, "run-"+c.name, true)
			j.gen.state = c.state
			assert.Equal(t, 1, j.pass(t))
			ended := j.reload(t, run.ID)
			require.NotNil(t, ended.EndReason)
			assert.Equal(t, c.reason, *ended.EndReason)
			assert.Equal(t, 0, j.pass(t), "an ended run is claimed no more")
		})
	}
	assert.Equal(t, 5, count(entryTypes(t, j.tender), "AutomationRunEnded"), "each run ends once")
	var named int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE chain_key = $1
		AND entry_type = 'AutomationRunEnded' AND actor_subject_id = $2 AND actor_sub_at_time = 'tender-service/authoring_runs'`,
		j.tender, j.principal).Scan(&named))
	assert.Equal(t, 5, named, "a run the job ends is recorded under its automation principal (§7.3.27)")
}

func TestRunsPassReleasesAReadyOutlineAutomatically(t *testing.T) {
	j := newJobEnv(t)
	run := j.run(t, "run-1", true)
	one := 1
	j.gen.state = portauth.RunState{Status: "running", OutlineState: "generating", OutlineVersion: &one}
	assert.Equal(t, 0, j.pass(t), "an outline that is not ready is left")
	j.gen.state = portauth.RunState{Status: "running", OutlineState: "ready"}
	assert.Equal(t, 0, j.pass(t), "a ready outline with no version is left")

	j.gen.state = portauth.RunState{Status: "running", OutlineState: "ready", OutlineVersion: &one}
	j.gen.approveErr = errors.New("the generation subsystem is down")
	assert.Equal(t, 0, j.pass(t), "an approval that fails leaves the outline for the next pass")
	assert.Nil(t, j.reload(t, run.ID).OutlineReleasedAt)

	j.gen.approveErr = nil
	assert.Equal(t, 1, j.pass(t))
	released := j.reload(t, run.ID)
	require.NotNil(t, released.OutlineAutomatic)
	assert.True(t, *released.OutlineAutomatic)
	assert.Equal(t, j.preparator.UserID, *released.OutlineReleasedBy, "released for the starter")
	assert.Equal(t, j.principal, j.gen.lastCaller.UserID, "under the automation principal (§7.3.18 step 6)")
	assert.Equal(t, 1, count(entryTypes(t, j.tender), "OutlineReleased"))
	assert.Equal(t, 0, j.pass(t), "a released outline waits for no more")
	j.endRuns(t)
}

func TestRunsPassKeepsARunWithRecentProgress(t *testing.T) {
	j := newJobEnv(t)
	run := j.run(t, "run-1", false)
	j.age(t, run.ID, "2 hours")
	j.gen.state = portauth.RunState{Status: "complete"}
	key := svcauth.ProgressKey(j.id.TenantID, run.ID)

	fresh, err := json.Marshal(map[string]any{"seq": 3, "at": time.Now()})
	require.NoError(t, err)
	j.cache.Set(j.ctx, key, fresh, time.Hour)
	assert.Equal(t, 0, j.pass(t), "progress within the quiet bound keeps a run from being read")
	assert.Nil(t, j.reload(t, run.ID).EndedAt)

	j.cache.Set(j.ctx, key, []byte("not json"), time.Hour)
	assert.Equal(t, 1, j.pass(t), "progress that cannot be read counts as none")
	assert.Equal(t, authoring.EndCompleted, *j.reload(t, run.ID).EndReason)

	again := j.run(t, "run-2", false)
	j.age(t, again.ID, "2 hours")
	stale, err := json.Marshal(map[string]any{"seq": 3, "at": time.Now().Add(-2 * time.Hour)})
	require.NoError(t, err)
	j.cache.Set(j.ctx, svcauth.ProgressKey(j.id.TenantID, again.ID), stale, time.Hour)
	assert.Equal(t, 1, j.pass(t), "progress older than the quiet bound is read")
	assert.Equal(t, authoring.EndCompleted, *j.reload(t, again.ID).EndReason)
}

func TestRunsPassCountsTheQuietRunsItLeavesLive(t *testing.T) {
	j := newJobEnv(t)
	var quiet []int
	j.cfg.OnQuiet = func(n int) { quiet = append(quiet, n) }
	run := j.run(t, "silent", false)
	j.age(t, run.ID, "2 hours")

	j.gen.state = portauth.RunState{Status: "running"}
	j.pass(t)
	assert.Equal(t, []int{1}, quiet, "a live run with no event past the bound is quiet (§7.3.26 item 4)")

	fresh, err := json.Marshal(map[string]any{"seq": 3, "at": time.Now()})
	require.NoError(t, err)
	j.cache.Set(j.ctx, svcauth.ProgressKey(j.id.TenantID, run.ID), fresh, time.Hour)
	j.pass(t)
	assert.Equal(t, []int{1, 0}, quiet, "a run with recent progress is not quiet, and the gauge is set again")

	j.cache.Set(j.ctx, svcauth.ProgressKey(j.id.TenantID, run.ID), []byte("not json"), time.Hour)
	j.gen.state = portauth.RunState{Status: "complete"}
	j.pass(t)
	assert.Equal(t, []int{1, 0, 0}, quiet, "a run the read ended is not left quiet")
}

func TestRunsPassCancelsTheRunsOfAClosedTender(t *testing.T) {
	j := newJobEnv(t)
	started := j.run(t, "started", false)
	closeTender(t, j.tender)
	cancels := j.gen.cancels

	j.gen.cancelErr = errcode.New(errcode.LlmUnavailable, "")
	assert.Equal(t, 0, j.pass(t), "a cancel the generation subsystem cannot take now is retried")
	assert.Nil(t, j.reload(t, started.ID).EndedAt)
	j.gen.cancelErr = errors.New("connection reset")
	assert.Equal(t, 0, j.pass(t), "so is a cancel that fails with no answer")
	assert.Nil(t, j.reload(t, started.ID).EndedAt)

	j.gen.cancelErr = nil
	assert.Equal(t, 1, j.pass(t))
	ended := j.reload(t, started.ID)
	require.NotNil(t, ended.EndedAt)
	assert.Equal(t, authoring.EndCancelled, *ended.EndReason)
	assert.Equal(t, cancels+3, j.gen.cancels)
	assert.Equal(t, 0, j.pass(t))
}

func TestRunsPassCancelsAStartingRunWithNoCall(t *testing.T) {
	j := newJobEnv(t)
	j.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
	starting := j.run(t, "starting", false)
	require.Equal(t, authoring.RunStarting, starting.State())
	j.gen.startErr = nil
	closeTender(t, j.tender)
	cancels := j.gen.cancels

	assert.Equal(t, 1, j.pass(t))
	ended := j.reload(t, starting.ID)
	assert.Equal(t, authoring.EndCancelled, *ended.EndReason)
	assert.Equal(t, cancels, j.gen.cancels, "a run that never started has nothing to cancel")
}

func TestRunsPassRepeatsAnUnansweredStart(t *testing.T) {
	j := newJobEnv(t)
	j.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
	starting := j.run(t, "starting", false)
	j.age(t, starting.ID, "6 minutes")

	assert.Equal(t, 0, j.pass(t), "a repeat that gets no answer leaves the run in Starting")
	assert.Equal(t, authoring.RunStarting, j.reload(t, starting.ID).State())

	j.gen.startErr = errcode.Wrap(errcode.GenerationQuotaExhausted, "", errors.Join(portauth.ErrRefused, errors.New("429")))
	assert.Equal(t, 1, j.pass(t), "a definitive refusal ends the run as start_failed")
	assert.Equal(t, authoring.EndStartFailed, *j.reload(t, starting.ID).EndReason)

	j.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
	late := j.run(t, "late", false)
	j.age(t, late.ID, "30 minutes")
	j.gen.startErr = nil
	startsBefore := j.gen.starts
	assert.Equal(t, 1, j.pass(t), "a run that waited past the start window is not repeated")
	assert.Equal(t, authoring.EndStartFailed, *j.reload(t, late.ID).EndReason)
	assert.Equal(t, startsBefore, j.gen.starts)
}

// sweepPass fails every dependency call of one pass of the job in turn. A pass acts in stages, so each run starts from a
// fixture that prepare makes anew when each is true, and from one fixture otherwise. A failed run ends in the injected
// error; the run no failure reaches answers wantChanged.
func (j *jobEnv) sweepPass(t *testing.T, name string, f *armedFaults, wantChanged int, each bool, prepare func(attempt int), check func()) []string {
	t.Helper()
	var failed []string
	t.Run(name, func(t *testing.T) {
		if !each {
			prepare(0)
		}
		svc := svcauth.New(faultyAuthoringDeps(f, j.deps))
		var changed int
		var answer error
		failed, answer = failEachCall(t, f, func(attempt int) error {
			if each {
				j.endRuns(t)
				prepare(attempt)
			}
			var err error
			changed, err = svc.RunsPass(context.Background(), j.cfg)
			return err
		}, nil)
		require.NoError(t, answer)
		assert.Equal(t, wantChanged, changed)
		check()
	})
	return failed
}

func TestRunsPassFailsOnAnyDependencyFailure(t *testing.T) {
	j := newJobEnv(t)
	// The reads and calls the job makes about a run, and the cancel and approval it sends, are answered by leaving the
	// run for the next pass; each is checked on its own above. The claim of unapplied steps runs after every other duty,
	// so failing it ends the pass after the run's work, and the replay of those steps has its own tests below.
	f := newArmedFaults(t)
	f.spare("Generation.Run", "Generation.ApproveOutline", "Generation.CancelRun", "Generation.StartRun", "Store.ClaimUnappliedSteps")

	var run svcauth.RunView
	failed := j.sweepPass(t, "completed", f, 1, true, func(attempt int) {
		run = j.run(t, fmt.Sprintf("completed-%d", attempt), true)
		j.gen.state = portauth.RunState{Status: "complete"}
	}, func() { assert.Equal(t, authoring.EndCompleted, *j.reload(t, run.ID).EndReason) })
	for _, call := range []string{"Store.ClaimStartingRuns", "Store.ClaimStartedRuns", "Store.ClaimRunsToCancel", "Tx.RunInTenantTx", "Store.Run",
		"Store.DeliverableByID", "Tenders.Lock", "Store.EndRun", "Evidence.Append"} {
		assert.Contains(t, failed, call)
	}

	one := 1
	failed = j.sweepPass(t, "outline", f, 1, true, func(attempt int) {
		run = j.run(t, fmt.Sprintf("outline-%d", attempt), true)
		j.gen.state = portauth.RunState{Status: "running", OutlineState: "ready", OutlineVersion: &one}
	}, func() { assert.NotNil(t, j.reload(t, run.ID).OutlineReleasedAt) })
	assert.Contains(t, failed, "Store.ReleaseOutline")
	j.endRuns(t)

	failed = j.sweepPass(t, "closed", f, 1, false, func(int) {
		run = j.run(t, "closed", false)
		closeTender(t, j.tender)
	}, func() { assert.Equal(t, authoring.EndCancelled, *j.reload(t, run.ID).EndReason) })
	assert.Contains(t, failed, "Store.EndRun")
}

func TestRunsPassFailsOnAnyDependencyFailureOfARepeatedStart(t *testing.T) {
	j := newJobEnv(t)
	j.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
	f := newArmedFaults(t)
	f.spare("Generation.Run", "Generation.ApproveOutline", "Generation.CancelRun", "Generation.StartRun")
	var run svcauth.RunView
	failed := j.sweepPass(t, "repeated", f, 1, true, func(attempt int) {
		j.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
		run = j.run(t, fmt.Sprintf("repeated-%d", attempt), false)
		j.age(t, run.ID, "6 minutes")
		j.gen.startErr = nil
	}, func() { assert.Equal(t, authoring.RunStarted, j.reload(t, run.ID).State()) })
	assert.Contains(t, failed, "Store.SetRunGeneration")

	fe := newArmedFaults(t)
	fe.spare("Generation.Run", "Generation.ApproveOutline", "Generation.CancelRun", "Generation.StartRun")
	j.endRuns(t)
	failed = j.sweepPass(t, "start-failed", fe, 1, true, func(attempt int) {
		j.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
		run = j.run(t, fmt.Sprintf("late-start-%d", attempt), false)
		j.age(t, run.ID, "30 minutes")
		j.gen.startErr = nil
	}, func() { assert.Equal(t, authoring.EndStartFailed, *j.reload(t, run.ID).EndReason) })
	assert.Contains(t, failed, "Store.EndRun")
}

// runsPass is one pass of the authoring runs job over a review environment, claiming only the environment's own
// records. It answers the records the pass applied and the ones it could not replay (§7.3.26 item 8).
func (e *reviewEnv) runsPass(t *testing.T) (applied, failed int) {
	t.Helper()
	loop := tenantPool(t, postgres.RoleLoop)
	store := pgauth.NewStore(loop)
	tx := postgres.NewTransactor(loop)
	job := svcauth.New(svcauth.Deps{
		Tx: tx, Store: ownRuns{Store: store, tenant: e.id.TenantID}, Reads: store, Tenders: svclc.NewLockGate(pglc.NewStore(loop)),
		Engine: e.engine, Steps: e.engine, FailureStore: pglc.NewStore(loop), Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
		Writes: write.NewRunner(tx, pgidem.NewStore()), Objects: e.objects, Crypto: openCrypto{}, Cache: e.cache,
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(loop), e.objects, openCrypto{}, pgevidence.NewLog()),
	})
	applied, err := job.RunsPass(context.Background(), svcauth.RunsConfig{
		Batch: 100, Lease: time.Minute, Interval: 5 * time.Minute, StartWindow: 10 * time.Minute, QuietBound: 30 * time.Minute,
		OnReplayFailed: func(n int) { failed = n },
	})
	require.NoError(t, err)
	return applied, failed
}

// afterTheEngineMoved makes the request's transaction fail once the engine has moved the step: a write to the row
// named slips in just before the Tender lock and raises its record version, which the request had read.
func (e *reviewEnv) afterTheEngineMoved(t *testing.T, table string, row uuid.UUID) *svcauth.Authoring {
	t.Helper()
	deps := e.deps
	deps.Tenders = &lockHook{TenderAccess: e.deps.Tenders, before: func() {
		authoringExec(t, `UPDATE `+table+` SET title = title || '.' WHERE id = $1`, row)
	}}
	return svcauth.New(deps)
}

// unappliedSubmission submits the Deliverable for review and fails the transaction after the engine completed the
// prepare task, which leaves an unapplied completion under key.
func (e *reviewEnv) unappliedSubmission(t *testing.T, key *write.Key) {
	t.Helper()
	_, _, err := e.submitDraft(t, e.section(t, "scope"), "Scope, with liquidated damages.", "s1")
	require.NoError(t, err)
	_, _, err = e.submitDraft(t, e.section(t, "method"), "Method.", "s2")
	require.NoError(t, err)
	e.engine.afterComplete = []portlc.Step{e.step("Eng/Review", e.reviewer.UserID)}

	_, _, err = e.afterTheEngineMoved(t, "deliverable", e.deliverable).SubmitForReview(e.ctx, e.preparator, key, e.tender, e.deliverable, e.recordVersion(t))

	require.Equal(t, "INTERNAL_ERROR", codeName(t, err), "the engine completed the step and the transaction refused")
	require.Equal(t, "in_preparation", authoringForceState(t, e), "the Tender side did not move")
}

func authoringRunsFailure(t *testing.T, e *reviewEnv, operation string) (resolution *string) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT resolution::text FROM terminal_failure WHERE tenant_id = $1 AND operation = $2`,
		e.id.TenantID, operation).Scan(&resolution))
	return resolution
}

func authoringRunsKeyStatus(t *testing.T, e *reviewEnv, key string) (status *int) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT response_status FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`,
		e.id.TenantID, key).Scan(&status))
	return status
}

func TestRunsPass_UnappliedSubmissionShownDoneByTheEngine_MovesTheDeliverableOnceAndTheClientsRetryAnswersIt(t *testing.T) {
	e := newReviewEnv(t)
	key := &write.Key{Value: "review", Fingerprint: "r"}
	e.unappliedSubmission(t, key)
	require.Nil(t, authoringRunsFailure(t, e, svcauth.OpStepCompletionUnapplied), "the record is open")

	applied, failed := e.runsPass(t)

	assert.Equal(t, 1, applied)
	assert.Zero(t, failed)
	assert.Equal(t, "in_review", authoringForceState(t, e), "the Tender side of the submission is applied (§7.3.26 item 8)")
	got := authoringRunsFailure(t, e, svcauth.OpStepCompletionUnapplied)
	require.NotNil(t, got)
	assert.Equal(t, "replayed", *got, "the record is resolved in the transaction that applied the move")
	status := authoringRunsKeyStatus(t, e, "review")
	require.NotNil(t, status)
	assert.Equal(t, 200, *status, "the key's row holds the result of the move")
	moves := count(entryTypes(t, e.tender), "DeliverableMoved")

	applied, failed = e.runsPass(t)

	assert.Zero(t, applied, "a resolved record is claimed no more")
	assert.Zero(t, failed)
	assert.Equal(t, moves, count(entryTypes(t, e.tender), "DeliverableMoved"), "a replay run twice applies once")

	moved, replayed, err := e.svc.SubmitForReview(e.ctx, e.preparator, key, e.tender, e.deliverable, e.recordVersion(t))

	require.NoError(t, err)
	assert.True(t, replayed, "the client's retry with the same key answers the stored result")
	assert.Equal(t, authoring.DeliverableInReview, moved.State)
	assert.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1`, e.id.TenantID), "the retry records no second failure")
}

func TestRunsPass_UnappliedCompletingApprove_AppliesTheOutcomeWithItsSealedComment(t *testing.T) {
	e := newReviewEnv(t)
	scope, method, scopeVersion, methodVersion := e.twoReviewed(t)
	_, _, err := e.record(t, e.svc, e.reviewer, "method-approve", method, methodVersion, authoring.TierReview, true)
	require.NoError(t, err)
	key := &write.Key{Value: "last-approve", Fingerprint: "la"}
	in := svcauth.OutcomeInput{
		Tier: authoring.TierReview, Approve: true, ContentVersionID: scopeVersion, SectionRecordVersion: authoringOutcomeRecordVersion(t, scope),
		Comments: []svcauth.CommentInput{{Body: "Reads well."}},
	}
	_, _, err = e.afterTheEngineMoved(t, "section", scope).RecordOutcome(e.ctx, e.reviewer, key, e.tender, scope, in)
	require.Equal(t, "INTERNAL_ERROR", codeName(t, err))
	require.Zero(t, authoringOutcomeCount(t, scope))

	applied, failed := e.runsPass(t)

	assert.Equal(t, 1, applied)
	assert.Zero(t, failed)
	assert.Equal(t, "approved", authoringForceState(t, e), "the review step's move is applied")
	assert.Equal(t, 1, authoringOutcomeCount(t, scope))
	assert.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM comment WHERE section_id = $1`, scope), "the comment is written from its sealed form")
	got := authoringRunsFailure(t, e, svcauth.OpStepCompletionUnapplied)
	require.NotNil(t, got)
	assert.Equal(t, "replayed", *got)

	res, replayed, err := e.svc.RecordOutcome(e.ctx, e.reviewer, key, e.tender, scope, in)

	require.NoError(t, err)
	assert.True(t, replayed, "the client's retry answers the stored result")
	assert.Equal(t, svcauth.StepCompleted, res.StepAction)
	assert.Equal(t, authoring.DeliverableApproved, res.DeliverableState)
	assert.Equal(t, 1, authoringOutcomeCount(t, scope), "the retry records no second outcome")
}

func TestRunsPass_UnappliedReturn_AppliesEveryReturnedSectionWithItsSealedComment(t *testing.T) {
	e := newReviewEnv(t)
	scope, method, scopeVersion, methodVersion := e.twoReviewed(t)
	e.engine.afterDefer = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	key := &write.Key{Value: "return", Fingerprint: "rt"}
	in := svcauth.OutcomeInput{
		Tier: authoring.TierReview, ContentVersionID: scopeVersion, SectionRecordVersion: authoringOutcomeRecordVersion(t, scope),
		Comments:          []svcauth.CommentInput{{Body: "Add the programme."}},
		AdditionalReturns: []svcauth.ReturnedSection{{SectionID: method, ContentVersionID: methodVersion, Comments: []svcauth.CommentInput{{Body: "And the method."}}}},
	}
	_, _, err := e.afterTheEngineMoved(t, "section", scope).RecordOutcome(e.ctx, e.reviewer, key, e.tender, scope, in)
	require.Equal(t, "INTERNAL_ERROR", codeName(t, err))

	applied, failed := e.runsPass(t)

	assert.Equal(t, 1, applied)
	assert.Zero(t, failed)
	assert.Equal(t, "in_preparation", authoringForceState(t, e), "the return's move is applied")
	assert.Equal(t, 2, authoringForceCount(t, `SELECT count(*) FROM review_outcome WHERE section_id IN ($1, $2) AND NOT approved`, scope, method), "each Section has its return")
	assert.Equal(t, 2, authoringForceCount(t, `SELECT count(*) FROM comment WHERE section_id IN ($1, $2)`, scope, method), "each comment is written from its sealed form")
	assert.Equal(t, 2, authoringForceCount(t, `SELECT count(*) FROM section WHERE id IN ($1, $2) AND state = 'drafting'`, scope, method))
	got := authoringRunsFailure(t, e, svcauth.OpStepDeferralUnapplied)
	require.NotNil(t, got)
	assert.Equal(t, "replayed", *got)

	res, replayed, err := e.svc.RecordOutcome(e.ctx, e.reviewer, key, e.tender, scope, in)

	require.NoError(t, err)
	assert.True(t, replayed, "the client's retry answers the stored result")
	assert.Equal(t, svcauth.StepDeferred, res.StepAction)
	assert.Len(t, res.Outcomes, 2)
}

func TestRunsPass_UnappliedStepNotShownDoneByTheEngine_LeavesTheRecordOpen(t *testing.T) {
	e := newReviewEnv(t)
	key := &write.Key{Value: "review", Fingerprint: "r"}
	e.unappliedSubmission(t, key)
	e.engine.completed = nil

	applied, failed := e.runsPass(t)

	assert.Zero(t, applied)
	assert.Zero(t, failed, "a step the engine does not show done is left for an operator, not counted as failed")
	assert.Nil(t, authoringRunsFailure(t, e, svcauth.OpStepCompletionUnapplied), "the record stays open")
	assert.Equal(t, "in_preparation", authoringForceState(t, e))
	assert.Nil(t, authoringRunsKeyStatus(t, e, "review"), "the key's row is not completed")
}

func TestRunsPass_ReplayTransactionFailsForOneRecord_LeavesItOpenAndReplaysTheNext(t *testing.T) {
	e := newReviewEnv(t)
	e.unappliedSubmission(t, &write.Key{Value: "review", Fingerprint: "r"})
	// An older record whose Section does not exist: the engine shows its task done, and its transaction fails.
	task := uuid.New()
	e.engine.completed[task] = e.reviewer.UserID
	bad, err := json.Marshal(map[string]any{
		"deliverable_id": e.deliverable, "task_id": task, "node_key": "Eng/Review", "actor_id": e.reviewer.UserID,
		"actor_departments": engDept.String() + ":reviewer", "idempotency_key": "bad", "idempotency_fingerprint": "b",
		"sections": []map[string]any{{"section_id": uuid.New(), "content_version_id": uuid.New()}},
	})
	require.NoError(t, err)
	authoringExec(t, `INSERT INTO terminal_failure (id, tenant_id, tender_id, operation, subject_id, inputs, attempts, error_code, last_attempt_at)
		VALUES ($1, $2, $3, 'step_completion_unapplied', $4, $5, 1, 'TRANSACTION_FAILED', now() - interval '1 hour')`,
		uuid.New(), e.id.TenantID, e.tender, e.deliverable, bad)

	applied, failed := e.runsPass(t)

	assert.Equal(t, 1, applied, "the pass goes on to the record after the one that failed")
	assert.Equal(t, 1, failed, "the failed replay is counted")
	assert.Equal(t, "in_review", authoringForceState(t, e))
	assert.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1 AND resolved_at IS NULL`, e.id.TenantID), "the failed record stays open")
	assert.Zero(t, authoringForceCount(t, `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = 'bad'`, e.id.TenantID),
		"the failed replay leaves no key row behind")
}

func TestRunsPass_UnalignedForceBack_IsAlignedOrLeftOutOfTheNextClaims(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	record := uuid.New()
	authoringExec(t, `INSERT INTO terminal_failure (id, tenant_id, tender_id, operation, subject_id, inputs, attempts, error_code, last_attempt_at)
		VALUES ($1, $2, $3, 'force_back_unaligned', $4, '{}', 1, 'DELIVERABLE_STEP_MISALIGNED', now())`, record, e.id.TenantID, e.tender, e.deliverable)
	waiting := func() int {
		return authoringForceCount(t, `SELECT count(*) FROM terminal_failure WHERE id = $1 AND resolved_at IS NULL
			AND job_lease_until > now() + interval '30 minutes'`, record)
	}
	e.engine.steps = nil

	applied, failed := e.runsPass(t)

	assert.Zero(t, applied)
	assert.Zero(t, failed)
	assert.Equal(t, 1, waiting(), "a record with no legal landing waits, so it is not claimed again at once")
	assert.Equal(t, "in_review", authoringForceState(t, e))

	authoringExec(t, `UPDATE terminal_failure SET job_lease_until = NULL WHERE id = $1`, record)
	e.engine.steps = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}

	applied, failed = e.runsPass(t)

	assert.Equal(t, 1, applied)
	assert.Zero(t, failed)
	assert.Equal(t, "in_preparation", authoringForceState(t, e), "the Deliverable follows the live step (§7.3.12 step 9)")
	got := authoringRunsFailure(t, e, svcauth.OpForceBackUnaligned)
	require.NotNil(t, got)
	assert.Equal(t, "replayed", *got)
	assert.Zero(t, authoringForceCount(t, `SELECT count(*) FROM review_outcome o JOIN section s ON s.id = o.section_id
		WHERE s.deliverable_id = $1 AND NOT o.approved`, e.deliverable), "no return row is written")
}

// ownStale limits the stale-lease claim to one tenant's rows.
type ownStale struct {
	port.StaleClaimer
	tenant uuid.UUID
}

// ClaimStale claims with no lease, so the rows of the tenants it skips stay claimable by their own tests.
func (o ownStale) ClaimStale(ctx context.Context, _ time.Duration, limit int) ([]port.StaleRow, error) {
	rows, err := o.StaleClaimer.ClaimStale(ctx, 0, limit)
	return slices.DeleteFunc(rows, func(r port.StaleRow) bool { return r.TenantID != o.tenant }), err
}

// stepRepair is the approval reconciler's repair of Deliverable steps over a review environment.
func (e *reviewEnv) stepRepair(t *testing.T) *svcauth.Authoring {
	t.Helper()
	loop := tenantPool(t, postgres.RoleLoop)
	store := pgauth.NewStore(loop)
	tx := postgres.NewTransactor(loop)
	return svcauth.New(svcauth.Deps{
		Tx: tx, Store: store, Reads: store, Tenders: svclc.NewLockGate(pglc.NewStore(loop)), Steps: e.engine, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), Writes: write.NewRunner(tx, pgidem.NewStore()), Objects: e.objects, Crypto: openCrypto{}, Cache: e.cache,
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(loop), e.objects, openCrypto{}, pgevidence.NewLog()),
	})
}

func (e *reviewEnv) sweep(t *testing.T) write.SweepResult {
	t.Helper()
	claims := ownStale{StaleClaimer: pgidem.NewClaims(tenantPool(t, postgres.RoleLoop)), tenant: e.id.TenantID}
	res, err := write.NewSweep(claims).Repair(e.stepRepair(t), svcauth.ResultStepCompletion, svcauth.ResultStepDeferral).
		Run(context.Background(), 1000, time.Minute)
	require.NoError(t, err)
	return res
}

// lapse ends the lease of an unfinished key by the database's clock.
func (e *reviewEnv) lapse(t *testing.T, key string) {
	t.Helper()
	authoringExec(t, `UPDATE idempotency_key SET lease_until = now() - interval '1 minute' WHERE tenant_id = $1 AND idempotency_key = $2`, e.id.TenantID, key)
}

// diedSubmission submits the Deliverable and stops after the engine completed the prepare task, as a process that dies
// there does: the read-back fails, so no transaction runs and no failure record is written.
func (e *reviewEnv) diedSubmission(t *testing.T, key *write.Key) {
	t.Helper()
	_, _, err := e.submitDraft(t, e.section(t, "scope"), "Scope, with liquidated damages.", "s1")
	require.NoError(t, err)
	_, _, err = e.submitDraft(t, e.section(t, "method"), "Method.", "s2")
	require.NoError(t, err)
	e.engine.afterComplete = []portlc.Step{e.step("Eng/Review", e.reviewer.UserID)}
	version := e.recordVersion(t)
	e.engine.taskErr = &portlc.EngineError{Kind: portlc.EngineUnavailable}
	_, _, err = e.svc.SubmitForReview(e.ctx, e.preparator, key, e.tender, e.deliverable, version)
	e.engine.taskErr = nil
	require.Equal(t, "WORKFLOW_ENGINE_UNAVAILABLE", codeName(t, err))
	require.Zero(t, authoringForceCount(t, `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1`, e.id.TenantID), "no failure is recorded")
	require.Equal(t, "in_preparation", authoringForceState(t, e), "the Tender side did not move")
}

func TestStaleSweep_SubmissionTheProcessNeverFinished_IsFinishedOnceFromTheStoredRequest(t *testing.T) {
	e := newReviewEnv(t)
	key := &write.Key{Value: "review", Fingerprint: "r"}
	e.diedSubmission(t, key)
	assert.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = 'review'
		AND result_type = 'step_completion' AND pending_protected IS NOT NULL AND response_status IS NULL`, e.id.TenantID),
		"the claim stores the request under a type the sweep lists (§7.3.1 rule 8, §8.6 rule 4)")
	moves := count(entryTypes(t, e.tender), "DeliverableMoved")
	changedEvents := func() int {
		return authoringForceCount(t, `SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND event_type LIKE '%TenderDeliverableChanged%'`, e.id.TenantID)
	}
	events := changedEvents()
	assert.Zero(t, e.sweep(t).Repaired, "a live lease is left to its request")
	e.lapse(t, key.Value)

	res := e.sweep(t)

	assert.Equal(t, 1, res.Repaired)
	assert.Equal(t, "in_review", authoringForceState(t, e))
	assert.Equal(t, moves+1, count(entryTypes(t, e.tender), "DeliverableMoved"), "the move has its evidence entry")
	assert.Equal(t, events+1, changedEvents(), "and its event")
	status := authoringRunsKeyStatus(t, e, "review")
	require.NotNil(t, status)
	assert.Equal(t, 200, *status)
	assert.Zero(t, e.sweep(t).Repaired, "a completed key is claimed no more")

	moved, replayed, err := e.svc.SubmitForReview(e.ctx, e.preparator, key, e.tender, e.deliverable, e.recordVersion(t))

	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, authoring.DeliverableInReview, moved.State)
}

func TestStaleSweep_MeetsAClientsRetry_TheStepIsAppliedOnce(t *testing.T) {
	e := newReviewEnv(t)
	key := &write.Key{Value: "review", Fingerprint: "r"}
	e.diedSubmission(t, key)
	e.lapse(t, key.Value)
	var task uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT result_id FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = 'review'`,
		e.id.TenantID).Scan(&task))
	moves := count(entryTypes(t, e.tender), "DeliverableMoved")
	sweep := e.stepRepair(t)
	var outcome port.StaleOutcome
	var swept error
	deps := e.deps
	// The retry has taken the lease over and reads the task; the sweep finishes the step before its transaction.
	deps.Steps = &taskHook{StepActions: e.engine, once: func() {
		outcome, swept = sweep.RepairStale(context.Background(), port.StaleRow{TenantID: e.id.TenantID, Key: key.Value, ResultType: svcauth.ResultStepCompletion, ResultID: task})
	}}

	moved, replayed, err := svcauth.New(deps).SubmitForReview(e.ctx, e.preparator, key, e.tender, e.deliverable, e.recordVersion(t))

	require.NoError(t, err)
	require.NoError(t, swept)
	require.Equal(t, port.StaleRepaired, outcome, "the sweep ran between the retry's read and its transaction")
	assert.True(t, replayed, "the retry finds the row completed")
	assert.Equal(t, authoring.DeliverableInReview, moved.State)
	assert.Equal(t, moves+1, count(entryTypes(t, e.tender), "DeliverableMoved"))
}

func TestStaleSweep_FailureRecordForTheSameRequest_AppliesTheStepOnceWhicheverJobComesFirst(t *testing.T) {
	for _, sweepFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("sweep first %t", sweepFirst), func(t *testing.T) {
			e := newReviewEnv(t)
			key := &write.Key{Value: "review", Fingerprint: "r"}
			e.unappliedSubmission(t, key)
			e.lapse(t, key.Value)
			moves := count(entryTypes(t, e.tender), "DeliverableMoved")

			if sweepFirst {
				assert.Equal(t, 1, e.sweep(t).Repaired)
				_, failed := e.runsPass(t)
				assert.Zero(t, failed)
			} else {
				applied, failed := e.runsPass(t)
				assert.Equal(t, 1, applied)
				assert.Zero(t, failed)
				assert.Zero(t, e.sweep(t).Repaired)
			}

			assert.Equal(t, "in_review", authoringForceState(t, e))
			assert.Equal(t, moves+1, count(entryTypes(t, e.tender), "DeliverableMoved"))
			got := authoringRunsFailure(t, e, svcauth.OpStepCompletionUnapplied)
			require.NotNil(t, got)
			assert.Equal(t, "replayed", *got)
		})
	}
}

// taskHook runs once ahead of the first task read.
type taskHook struct {
	portlc.StepActions
	once func()
}

func (h *taskHook) Task(ctx context.Context, id identity.Identity, taskID uuid.UUID) (portlc.Task, error) {
	if h.once != nil {
		once := h.once
		h.once = nil
		once()
	}
	return h.StepActions.Task(ctx, id, taskID)
}
