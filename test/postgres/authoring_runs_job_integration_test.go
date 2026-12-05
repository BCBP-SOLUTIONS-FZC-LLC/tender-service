//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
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
	// run for the next pass; each is checked on its own above.
	f := newArmedFaults(t)
	f.spare("Generation.Run", "Generation.ApproveOutline", "Generation.CancelRun", "Generation.StartRun")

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
