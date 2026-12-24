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
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// approvalSweep is the approval reconciler of §7.4.14 on the loop role.
func approvalSweep(t *testing.T, e *approvalEnv) *write.Sweep {
	t.Helper()
	return approvalSweepWith(t, e, nil)
}

// approvalSweepWith is the sweep over the dependencies a test changes: what it passes the function is the loop role's set.
func approvalSweepWith(t *testing.T, e *approvalEnv, change func(*svcseal.ArtifactDeps)) *write.Sweep {
	t.Helper()
	loop := tenantPool(t, postgres.RoleLoop)
	deps := e.deps
	deps.Tx = postgres.NewTransactor(loop)
	deps.Store = pgseal.NewStore(loop)
	deps.Tenders = svclc.NewLockGate(pglc.NewStore(loop))
	if change != nil {
		change(&deps)
	}
	return write.NewSweep(pgidem.NewClaims(loop)).Repair(svcseal.NewArtifactService(deps), svcseal.ResultArtifactApproval)
}

// staleApproval leaves the approval half done: the sealed object stored, the artifact still rendered, and the key row's
// lease passed. The claim reads all tenants, so every other pending row is parked for a day.
func staleApproval(t *testing.T, e *approvalEnv, key string) {
	t.Helper()
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	_, _, err := e.approve(e.signer(), key)
	require.Equal(t, "WORKFLOW_ENGINE_UNAVAILABLE", codeName(t, err))
	require.Equal(t, "rendered", artifactState(t, e.artifact))
	makeStale(t, e.id.TenantID, key)
}

func makeStale(t *testing.T, tenant uuid.UUID, key string) {
	t.Helper()
	ctx := context.Background()
	_, err := admin(t).Exec(ctx, `UPDATE idempotency_key SET lease_until = now() + interval '1 day'
		WHERE NOT (tenant_id = $1 AND idempotency_key = $2) AND response_status IS NULL AND result_type IS NOT NULL`, tenant, key)
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `UPDATE idempotency_key SET lease_until = now() - interval '1 minute' WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key)
	require.NoError(t, err)
}

func keyRow(t *testing.T, tenant uuid.UUID, key string) (status *int, found bool) {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT response_status FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		require.NoError(t, rows.Scan(&status))
		found = true
	}
	return status, found
}

func TestApprovalReconcilerWritesTheApprovalOfATaskTheApproverCompleted(t *testing.T) {
	e := newApprovalEnv(t)
	step := e.approveStep().ID
	staleApproval(t, e, "r1")
	e.engine.completed = map[uuid.UUID]uuid.UUID{step: e.approver.UserID}

	res, err := approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
	require.NoError(t, err, "the reconciler completes no step: an engine that refuses completions is never asked")
	assert.Equal(t, 1, res.Repaired)
	assert.Equal(t, "sealed", artifactState(t, e.artifact), "§7.4.14 step 5")
	assert.Contains(t, entryTypes(t, e.tender), "ArtifactSealed")
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableApproved")
	var deliverable string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, e.deliverable).Scan(&deliverable))
	assert.Equal(t, "approved", deliverable)
	status, _ := keyRow(t, e.id.TenantID, "r1")
	require.NotNil(t, status)
	assert.Equal(t, 200, *status)

	got, replayed, err := e.approve(e.signer(), "r1")
	require.NoError(t, err)
	assert.True(t, replayed, "the approver's repeated key answers the repaired approval")
	assert.Equal(t, sealing.ArtifactSealed, got.Artifact.State)
	assert.Equal(t, 1, e.sealed.puts, "the reconciler stores no second object")

	res, err = approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Zero(t, res.Repaired+res.Left+res.Released, "a completed row is not claimed again")
}

func TestApprovalReconcilerWritesTheUnattachedAttemptOfAMovedStep(t *testing.T) {
	moved := []struct {
		name  string
		moved func(e *approvalEnv, step uuid.UUID)
	}{
		{"completed by another person", func(e *approvalEnv, step uuid.UUID) {
			e.engine.completed = map[uuid.UUID]uuid.UUID{step: uuid.New()}
		}},
		{"reassigned", func(e *approvalEnv, _ uuid.UUID) {
			e.approveStep().Holders = []uuid.UUID{uuid.New()}
		}},
	}
	for _, m := range moved {
		t.Run(m.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			staleApproval(t, e, "r2")
			m.moved(e, e.approveStep().ID)

			res, err := approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
			require.NoError(t, err)
			assert.Equal(t, 1, res.Repaired)
			assert.Equal(t, "unattached", artifactState(t, e.artifact), "§7.4.14 step 6")
			assert.Contains(t, entryTypes(t, e.tender), "ApprovalAttemptUnattached")
			assert.NotContains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableApproved")
			status, _ := keyRow(t, e.id.TenantID, "r2")
			require.NotNil(t, status)
			assert.Equal(t, 409, *status)
			_, replayed, err := e.approve(e.signer(), "r2")
			assert.True(t, replayed)
			assert.Equal(t, "STEP_ALREADY_COMPLETED", codeName(t, err))
		})
	}
}

func TestApprovalReconcilerLeavesATaskStillOpen(t *testing.T) {
	e := newApprovalEnv(t)
	staleApproval(t, e, "r3")

	res, err := approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Left, "§7.4.14 step 7")
	assert.Equal(t, "rendered", artifactState(t, e.artifact))
	status, found := keyRow(t, e.id.TenantID, "r3")
	assert.True(t, found)
	assert.Nil(t, status)

	e.engine.completeErr = nil
	makeStale(t, e.id.TenantID, "r3") // the claim held the row for its lease: the retry waits it out
	got, replayed, err := e.approve(e.signer(), "r3")
	require.NoError(t, err, "the approver's retry reuses the sealed object")
	assert.False(t, replayed)
	assert.Equal(t, sealing.ArtifactSealed, got.Artifact.State)
	assert.Equal(t, 1, e.sealed.puts)
}

func TestApprovalReconcilerReleasesAnApprovalWithNoSealedObject(t *testing.T) {
	e := newApprovalEnv(t)
	e.sealed.down = &unavailableError{}
	_, _, err := e.approve(e.signer(), "r4")
	require.Error(t, err)
	e.sealed.down = nil
	require.Zero(t, e.sealed.puts)
	makeStale(t, e.id.TenantID, "r4")

	res, err := approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Released, "no object under the key: the row goes so a retry runs from the start (§7.4.14 step 3)")
	_, found := keyRow(t, e.id.TenantID, "r4")
	assert.False(t, found)

	got, replayed, err := e.approve(e.signer(), "r4")
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, sealing.ArtifactSealed, got.Artifact.State)
}

func TestApprovalReconcilerCompletesTheRowOfAnArtifactThatIsNoLongerRendered(t *testing.T) {
	e := newApprovalEnv(t)
	_, _, err := e.approve(e.signer(), "r5")
	require.NoError(t, err)
	// A retry's effect committed, yet its first request's row never completed: the artifact is sealed, the row is pending.
	_, err = admin(t).Exec(context.Background(), `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, result_type, result_id, expires_at)
		VALUES ($1, 'r5-late', 'r5-late', now() - interval '1 minute', 'artifact_approval', $2, now() + interval '1 hour')`, e.id.TenantID, e.artifact)
	require.NoError(t, err)
	makeStale(t, e.id.TenantID, "r5-late")

	res, err := approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Repaired, "§7.4.14 step 2")
	status, _ := keyRow(t, e.id.TenantID, "r5-late")
	require.NotNil(t, status)
	assert.Equal(t, 200, *status)
	assert.Equal(t, 1, e.sealed.puts)
}

func TestApprovalReconcilerLeavesRowsOfATypeNoRepairTakes(t *testing.T) {
	e := newApprovalEnv(t)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, result_type, result_id, expires_at)
		VALUES ($1, 'other', 'other', now() - interval '1 minute', 'access_grant', $2, now() + interval '1 hour')`, e.id.TenantID, uuid.New())
	require.NoError(t, err)
	makeStale(t, e.id.TenantID, "other")

	res, err := approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Unhandled)
	_, found := keyRow(t, e.id.TenantID, "other")
	assert.True(t, found, "a row no repair is registered for is kept")
}

// beforeClaim runs a function once, just before the repair locks the idempotency row: the one point where another writer
// can complete or delete the row after the repair read it as pending (§8.6 rule 3).
type beforeClaim struct {
	port.IdempotencyStore
	before func()
}

func (b *beforeClaim) Claim(ctx context.Context, tenantID uuid.UUID, key, fingerprint string, lease *time.Time) (*idempotency.Record, error) {
	if f := b.before; f != nil {
		b.before = nil
		f()
	}
	return b.IdempotencyStore.Claim(ctx, tenantID, key, fingerprint, lease)
}

func TestApprovalRepairLocksTheRowBeforeItWrites(t *testing.T) {
	cases := []struct {
		name string
		// meanwhile is what another writer does to the row after the repair read it and before it locks it.
		meanwhile func(t *testing.T, e *approvalEnv, key string)
		// found is whether a row remains under the key, and status what it answers.
		found  bool
		status int
	}{
		{"a row the approver's retry completed meanwhile", func(t *testing.T, e *approvalEnv, key string) {
			e.engine.completeErr = nil
			makeStale(t, e.id.TenantID, key) // the claim held the row for its lease: the retry waits it out
			_, replayed, err := e.approve(e.signer(), key)
			require.NoError(t, err, "the retry reuses the sealed object and completes the approval")
			require.False(t, replayed)
		}, true, 200},
		{"a row deleted meanwhile", func(t *testing.T, e *approvalEnv, key string) {
			_, err := admin(t).Exec(context.Background(), `DELETE FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, e.id.TenantID, key)
			require.NoError(t, err)
		}, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			key := "locked"
			staleApproval(t, e, key)
			// The approver completed the task, so the repair goes on to write the approval.
			e.engine.completed = map[uuid.UUID]uuid.UUID{e.approveStep().ID: e.approver.UserID}
			sealedBefore := len(entriesOf(t, e.tender, "ArtifactSealed"))
			require.Zero(t, sealedBefore)
			happened := false
			hook := &beforeClaim{IdempotencyStore: e.deps.Idempotency}
			hook.before = func() {
				tc.meanwhile(t, e, key)
				happened = true
			}

			res, err := approvalSweepWith(t, e, func(d *svcseal.ArtifactDeps) { d.Idempotency = hook }).Run(context.Background(), 100, time.Minute)
			require.True(t, happened, "the other writer acted between the repair's read and its lock")
			require.NoError(t, err, "a row that moved meanwhile is no error")
			assert.Equal(t, 1, res.Left, "the repair leaves the row")
			assert.Zero(t, res.Repaired+res.Released)

			status, found := keyRow(t, e.id.TenantID, key)
			assert.Equal(t, tc.found, found, "the repair inserts no row where the other writer deleted it")
			if tc.found {
				require.NotNil(t, status)
				assert.Equal(t, tc.status, *status)
			}
			if tc.status == 200 {
				assert.Len(t, entriesOf(t, e.tender, "ArtifactSealed"), 1, "the approval is written once, by the retry")
				assert.Equal(t, 1, e.sealed.puts)
			} else {
				assert.Empty(t, entriesOf(t, e.tender, "ArtifactSealed"), "the repair writes nothing for a row that is gone")
				assert.Equal(t, "rendered", artifactState(t, e.artifact))
			}
			assert.Len(t, outboxOf(t, e.tender.String(), "TenderDeliverableApproved"), map[bool]int{true: 1, false: 0}[tc.status == 200])
		})
	}
}

// entriesOf lists the Tender's evidence entries of one type.
func entriesOf(t *testing.T, tender uuid.UUID, entryType string) []string {
	t.Helper()
	var out []string
	for _, s := range entryTypes(t, tender) {
		if s == entryType {
			out = append(out, s)
		}
	}
	return out
}

// outboxOf lists the events of one type held for the ordering key.
func outboxOf(t *testing.T, key, eventType string) []string {
	t.Helper()
	var out []string
	for _, s := range outboxTypes(t, key) {
		if s == eventType {
			out = append(out, s)
		}
	}
	return out
}

// taskReads answers the read of a task as a test sets it; every other call is the engine fake's.
type taskReads struct {
	*fakeEngine
	err error
}

func (r taskReads) Task(ctx context.Context, caller identity.Identity, taskID uuid.UUID) (portlc.Task, error) {
	if r.err != nil {
		return portlc.Task{}, r.err
	}
	return r.fakeEngine.Task(ctx, caller, taskID)
}

// failingContent refuses to read the content versions of an approval.
type failingContent struct {
	portauth.ApprovalHandoff
	err error
}

func (f failingContent) ContentVersions(context.Context, uuid.UUID, []uuid.UUID) (map[uuid.UUID]authoring.ContentVersion, error) {
	return nil, f.err
}

func TestApprovalRepairLeavesTheRowWhenTheApprovalCannotBeRead(t *testing.T) {
	forget := func(keys ...string) func(*testing.T, *approvalEnv) {
		return func(t *testing.T, e *approvalEnv) {
			e.sealed.mu.Lock()
			defer e.sealed.mu.Unlock()
			object := e.sealed.objects[sealing.SealedKey(e.id.TenantID, e.artifact)]
			for _, k := range keys {
				require.Contains(t, object.meta, k, "the sealed object carries %s", k)
				delete(object.meta, k)
			}
		}
	}
	engineDown := &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	contentDown := errors.New("content version read failed")
	cases := []struct {
		name string
		// spoil changes the sealed object or the dependencies the repair reads, after the approval stopped.
		spoil  func(t *testing.T, e *approvalEnv)
		change func(e *approvalEnv, d *svcseal.ArtifactDeps)
		err    string
	}{
		{"the sealed object names no approver", forget("approver"), nil, "names no approver"},
		{"the sealed object names no Tender", forget("tender-id"), nil, "names no Tender"},
		{"the sealed object names no task", forget("task-id"), nil, "names no task"},
		{"the sealed object names no authentication time", forget("auth-time"), nil, "names no authentication time"},
		{"the task read fails with an engine error other than TASK_NOT_FOUND", nil, func(e *approvalEnv, d *svcseal.ArtifactDeps) {
			d.Steps = taskReads{fakeEngine: e.engine, err: engineDown}
		}, "UNAVAILABLE"},
		{"the content versions cannot be read", nil, func(_ *approvalEnv, d *svcseal.ArtifactDeps) {
			d.Handoff = failingContent{ApprovalHandoff: d.Handoff, err: contentDown}
		}, contentDown.Error()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			staleApproval(t, e, "unreadable")
			e.engine.completed = map[uuid.UUID]uuid.UUID{e.approveStep().ID: e.approver.UserID}
			if tc.spoil != nil {
				tc.spoil(t, e)
			}
			sweep := approvalSweepWith(t, e, func(d *svcseal.ArtifactDeps) {
				if tc.change != nil {
					tc.change(e, d)
				}
			})

			res, err := sweep.Run(context.Background(), 100, time.Minute)
			require.Error(t, err, "the row's error is the run's")
			assert.ErrorContains(t, err, tc.err)
			assert.Equal(t, 1, res.Left)
			assert.Zero(t, res.Repaired+res.Released)
			status, found := keyRow(t, e.id.TenantID, "unreadable")
			assert.True(t, found, "the row stays for the next run")
			assert.Nil(t, status)
			assert.Equal(t, "rendered", artifactState(t, e.artifact), "nothing is written")
			assert.Empty(t, entriesOf(t, e.tender, "ArtifactSealed"))
		})
	}
}

func TestApprovalRepairCountsATaskTheEngineLacksAsMoved(t *testing.T) {
	e := newApprovalEnv(t)
	staleApproval(t, e, "lost-task")
	gone := &portlc.EngineError{Kind: portlc.EngineRefused, Code: "TASK_NOT_FOUND"}

	res, err := approvalSweepWith(t, e, func(d *svcseal.ArtifactDeps) { d.Steps = taskReads{fakeEngine: e.engine, err: gone} }).
		Run(context.Background(), 100, time.Minute)
	require.NoError(t, err, "a task the engine does not know is no error")
	assert.Equal(t, 1, res.Repaired)
	assert.Equal(t, "unattached", artifactState(t, e.artifact), "the step moved, so the attempt is written unattached (§7.4.14 step 6)")
	assert.Contains(t, entryTypes(t, e.tender), "ApprovalAttemptUnattached")
	status, _ := keyRow(t, e.id.TenantID, "lost-task")
	require.NotNil(t, status)
	assert.Equal(t, 409, *status)
}

// repairs is a repair that answers the outcomes a test sets for each row's key and records the rows it was given.
type repairs struct {
	mu    sync.Mutex
	calls []string
	do    func(row port.StaleRow) (port.StaleOutcome, error)
}

func (r *repairs) RepairStale(_ context.Context, row port.StaleRow) (port.StaleOutcome, error) {
	r.mu.Lock()
	r.calls = append(r.calls, row.Key)
	r.mu.Unlock()
	return r.do(row)
}

func (r *repairs) called() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

// deadClaims is a claim that fails.
type deadClaims struct{ err error }

func (d deadClaims) ClaimStale(context.Context, time.Duration, int) ([]port.StaleRow, error) {
	return nil, d.err
}

func TestSweepKeepsTheErrorOfARowItCannotRepairAndRepairsTheOthers(t *testing.T) {
	ctx := context.Background()
	tenant := uuid.New()
	keys := []string{"sweep-first", "sweep-failing", "sweep-last"}
	for i, k := range keys {
		_, err := admin(t).Exec(ctx, `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, result_type, result_id, expires_at)
			VALUES ($1, $2, $2, now() - make_interval(mins => $3), 'access_grant', $4, now() + interval '1 hour')`, tenant, k, 3-i, uuid.New())
		require.NoError(t, err)
	}
	makeStaleKeys(t, tenant, keys)
	errRepair := errors.New("repair failed")
	failing := true
	repair := &repairs{}
	repair.do = func(row port.StaleRow) (port.StaleOutcome, error) {
		if row.Key == "sweep-failing" && failing {
			return port.StaleLeft, errRepair
		}
		_, err := admin(t).Exec(ctx, `UPDATE idempotency_key SET response_status = 204, lease_until = NULL WHERE tenant_id = $1 AND idempotency_key = $2`, row.TenantID, row.Key)
		require.NoError(t, err)
		return port.StaleRepaired, nil
	}
	sweep := write.NewSweep(pgidem.NewClaims(tenantPool(t, postgres.RoleLoop))).Repair(repair, svclc.ResultAccessGrant)

	res, err := sweep.Run(ctx, 100, time.Hour)
	assert.ErrorIs(t, err, errRepair, "the failed row's error is the run's")
	assert.Equal(t, write.SweepResult{Repaired: 2, Left: 1}, res, "the rows after the failed one are still repaired")
	assert.ElementsMatch(t, keys, repair.called())

	_, err = sweep.Run(ctx, 100, time.Hour)
	require.NoError(t, err, "no other row of this tenant is stale")
	assert.Len(t, repair.called(), 3, "the failed row is held by its lease, so the next run does not claim it")

	failing = false
	makeStaleKeys(t, tenant, []string{"sweep-failing"})
	res, err = sweep.Run(ctx, 100, time.Hour)
	require.NoError(t, err)
	assert.Equal(t, write.SweepResult{Repaired: 1}, res, "the failed row is claimed again when its lease passes")
	assert.Equal(t, []string{"sweep-failing"}, repair.called()[3:])

	t.Run("a failed claim returns an empty result with the error", func(t *testing.T) {
		errClaim := errors.New("claim failed")
		untouched := &repairs{do: func(port.StaleRow) (port.StaleOutcome, error) { return port.StaleRepaired, nil }}
		res, err := write.NewSweep(deadClaims{err: errClaim}).Repair(untouched, svclc.ResultAccessGrant).Run(ctx, 100, time.Hour)
		assert.ErrorIs(t, err, errClaim)
		assert.Equal(t, write.SweepResult{}, res)
		assert.Empty(t, untouched.called())
	})
}

// approvalRepairer is the reconciler's repair over the dependencies of the loop role, with every port wrapped by f.
func approvalRepairer(t *testing.T, e *approvalEnv, f *faults) *svcseal.ArtifactService {
	t.Helper()
	loop := tenantPool(t, postgres.RoleLoop)
	deps := e.deps
	deps.Tx = postgres.NewTransactor(loop)
	deps.Store = pgseal.NewStore(loop)
	deps.Tenders = svclc.NewLockGate(pglc.NewStore(loop))
	faultDeps(t, f, &deps)
	return svcseal.NewArtifactService(deps)
}

func TestApprovalRepairReturnsEveryStoreAndPeerFailure(t *testing.T) {
	repair := func(t *testing.T, e *approvalEnv, f *faults, key string, id uuid.UUID) failureScenario {
		svc := approvalRepairer(t, e, f)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			_, err := svc.RepairStale(context.Background(), port.StaleRow{TenantID: e.id.TenantID, Key: key, ResultType: svcseal.ResultArtifactApproval, ResultID: id})
			return err
		}}
	}
	t.Run("a task the approver completed", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newApprovalEnv(t)
			step := e.approveStep().ID
			staleApproval(t, e, "r1")
			e.engine.completed = map[uuid.UUID]uuid.UUID{step: e.approver.UserID}
			return repair(t, e, f, "r1", e.artifact)
		}, nil, nil)
	})
	t.Run("a task completed by another person", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newApprovalEnv(t)
			step := e.approveStep().ID
			staleApproval(t, e, "r2")
			e.engine.completed = map[uuid.UUID]uuid.UUID{step: uuid.New()}
			return repair(t, e, f, "r2", e.artifact)
		}, nil, nil)
	})
	t.Run("an approval with no sealed object", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newApprovalEnv(t)
			e.sealed.down = &unavailableError{}
			_, _, err := e.approve(e.signer(), "r4")
			require.Error(t, err)
			e.sealed.down = nil
			makeStale(t, e.id.TenantID, "r4")
			return repair(t, e, f, "r4", e.artifact)
		}, nil, nil)
	})
	t.Run("an artifact that is no longer rendered", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newApprovalEnv(t)
			_, _, err := e.approve(e.signer(), "r5")
			require.NoError(t, err)
			_, err = admin(t).Exec(context.Background(), `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, result_type, result_id, expires_at)
				VALUES ($1, 'r5-late', 'r5-late', now() - interval '1 minute', 'artifact_approval', $2, now() + interval '1 hour')`, e.id.TenantID, e.artifact)
			require.NoError(t, err)
			makeStale(t, e.id.TenantID, "r5-late")
			return repair(t, e, f, "r5-late", e.artifact)
		}, nil, nil)
	})
}

func TestApprovalRepairReleasesTheRowOfAVoidedArtifact(t *testing.T) {
	e := newApprovalEnv(t)
	staleApproval(t, e, "r-void")
	asReplica(t, `UPDATE artifact SET state = 'voided' WHERE id = '`+e.artifact.String()+`'`)

	res, err := approvalSweep(t, e).Run(context.Background(), 100, time.Minute)

	require.NoError(t, err)
	assert.Equal(t, 1, res.Released, "a voided artifact is neither an approval nor an unattached attempt (§7.4.14 step 2)")
	_, found := keyRow(t, e.id.TenantID, "r-void")
	assert.False(t, found, "the approver's retry runs from the start")
}

func TestApprovalRepairReadsTheDeliverableRoleWithTheItemsTenant(t *testing.T) {
	e := newApprovalEnv(t)
	step := e.approveStep().ID
	staleApproval(t, e, "r-role")
	e.engine.completed = map[uuid.UUID]uuid.UUID{step: e.approver.UserID}
	starter := &plapStarter{sealed: e.sealed}

	res, err := approvalSweepWith(t, e, func(d *svcseal.ArtifactDeps) { d.PackageStages = starter }).
		Run(context.Background(), 100, time.Minute)

	require.NoError(t, err, "the role is read under row-level security, so the read names the tenant")
	assert.Equal(t, 1, res.Repaired)
	assert.Equal(t, "sealed", artifactState(t, e.artifact))
	assert.Empty(t, starter.started, "the Deliverable is not the package list")
}

func TestApprovalReconcilerOfAPackageListStartsThePackageWorkflows(t *testing.T) {
	e := newApprovalEnv(t)
	step := e.approveStep().ID
	staleApproval(t, e, "r-pl")
	e.engine.completed = map[uuid.UUID]uuid.UUID{step: e.approver.UserID}
	starter := &plapStarter{sealed: e.sealed}
	sweep := func() *write.Sweep {
		return approvalSweepWith(t, e, func(d *svcseal.ArtifactDeps) {
			d.Roles, d.PackageStages = &plapRoles{role: "package_list"}, starter
		})
	}

	starter.planErr = errcode.New(errcode.AutomationPrincipalUnavailable, "")
	res, err := sweep().Run(context.Background(), 100, time.Minute)
	assert.Equal(t, "AUTOMATION_PRINCIPAL_UNAVAILABLE", codeName(t, err), "the run reports the read that failed")
	assert.Equal(t, 1, res.Left, "a failed read leaves the item for the next run (§7.1.22 step 4)")
	assert.Equal(t, "rendered", artifactState(t, e.artifact))
	assert.Empty(t, starter.started)

	starter.planErr = nil
	makeStale(t, e.id.TenantID, "r-pl")
	res, err = sweep().Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Repaired)
	assert.Equal(t, "sealed", artifactState(t, e.artifact))
	assert.Equal(t, []any{"the plan"}, starter.started, "the writes of §7.4.13 steps 21 to 27 include the Stages (§7.4.14 step 5)")
}
