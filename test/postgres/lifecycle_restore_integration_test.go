//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/evidence"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// restoreEngine answers the instance reads of the instances a test names and fails every other one.
type restoreEngine struct {
	portlc.WorkflowEngine
	status map[uuid.UUID]lifecycle.InstanceStatus
}

func (e *restoreEngine) Instance(_ context.Context, _, id uuid.UUID) (portlc.Instance, error) {
	s, ok := e.status[id]
	if !ok {
		return portlc.Instance{}, errors.New("engine unavailable")
	}
	return portlc.Instance{ID: id, Status: s}, nil
}

func TestRestoreReconciliationJob(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	// The restore point lies ahead of every other test's rows, so the claim sees only the tenants this test writes
	// after it: chain heads inserted with an update time past the point.
	point := dbNow(t).Add(12 * time.Hour)
	touched := func(tenant uuid.UUID, updated string) uuid.UUID {
		chain := uuid.New()
		_, err := db.Exec(ctx, `INSERT INTO chain_head (tenant_id, chain_key, last_seq, last_hash, updated_at)
			VALUES ($1, $2, 1, repeat('0', 64), `+updated+`)`, tenant, chain)
		require.NoError(t, err)
		return chain
	}
	withCopy, noCopy, before := uuid.New(), uuid.New(), uuid.New()
	touched(withCopy, "now() + interval '1 day'")
	touched(noCopy, "now() + interval '1 day'")
	touched(before, "now()")
	_, err := db.Exec(ctx, `INSERT INTO company_copy_state (tenant_id) VALUES ($1), ($2)`, withCopy, before)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `INSERT INTO integrity_check (id, tenant_id, kind, started_at, finished_at, heads_hash, chain_count, anchor_ref, anchor_token)
		VALUES ($1, $3, 'tenant_checkpoint', now(), now() + interval '1 day', 'h', 1, 'serial-after', '\x01'),
		       ($2, $3, 'tenant_checkpoint', now(), now(), 'h', 1, 'serial-before', '\x01')`, uuid.New(), uuid.New(), withCopy)
	require.NoError(t, err)

	tender := seedTender(t, db, withCopy, "active", nil)
	ended, running, lost := insertStage(t, withCopy, tender, "bid_preparation", true), insertStage(t, withCopy, tender, "generic", true),
		insertStage(t, withCopy, tender, "tender_strategy", true)
	instance := func(stage uuid.UUID) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, db.QueryRow(ctx, `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&id))
		return id
	}
	engine := &restoreEngine{status: map[uuid.UUID]lifecycle.InstanceStatus{
		instance(ended): lifecycle.InstanceCompleted, instance(running): lifecycle.InstancePaused,
	}}

	pool := tenantPool(t, postgres.RoleLoop)
	store := pglc.NewStore(pool)
	job := svclc.NewRestore(postgres.NewTransactor(pool), store, store, engine, pgevidence.NewLog(), nopLog{}, 2)
	start := dbNow(t)
	reports, err := job.RunOnce(ctx, point)
	require.NoError(t, err)
	finish := dbNow(t)

	byTenant := map[uuid.UUID]svclc.RestoreReport{}
	for _, r := range reports {
		byTenant[r.TenantID] = r
	}
	require.Contains(t, byTenant, withCopy)
	require.Contains(t, byTenant, noCopy)
	assert.NotContains(t, byTenant, before, "a tenant whose chains changed before the point is not claimed")

	r := byTenant[withCopy]
	assert.True(t, r.RestoreApplied)
	assert.True(t, r.CopyResyncRequested)
	assert.Equal(t, 1, r.InstancesEnded)
	assert.Equal(t, 1, r.InstancesUnreadable)
	assert.Equal(t, []uuid.UUID{lost}, r.UnreadableStages)
	assert.True(t, r.SupersededAnchors == 1)
	assert.False(t, byTenant[noCopy].CopyResyncRequested, "a tenant with no copy state has nothing to resynchronise")
	assert.NotEmpty(t, r.NotCovered, "the report names what the reconciliation cannot read")

	var endedAt *time.Time
	var status *string
	require.NoError(t, db.QueryRow(ctx, `SELECT engine_ended_at, engine_status FROM stage WHERE id = $1`, ended).Scan(&endedAt, &status))
	require.NotNil(t, endedAt, "a Stage whose instance ended while the database was restored records the end")
	require.NoError(t, db.QueryRow(ctx, `SELECT engine_ended_at, engine_status FROM stage WHERE id = $1`, running).Scan(&endedAt, &status))
	assert.Nil(t, endedAt)
	require.NotNil(t, status)
	assert.Equal(t, "paused", *status, "the status is read again from the engine")
	require.NoError(t, db.QueryRow(ctx, `SELECT engine_ended_at, engine_status FROM stage WHERE id = $1`, lost).Scan(&endedAt, &status))
	assert.Nil(t, endedAt)
	assert.Nil(t, status, "an instance the engine does not answer for stays as it is")

	var entries int
	var anchors []any
	var restorePoint string
	require.NoError(t, db.QueryRow(ctx, `SELECT count(*), max(payload ->> 'restore_point'), (array_agg(payload -> 'superseded_anchors'))[1]
		FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestoreApplied'`, withCopy).Scan(&entries, &restorePoint, &anchors))
	assert.Equal(t, 1, entries, "RestoreApplied in the tenant chain")
	assert.Equal(t, point.UTC().Format(time.RFC3339Nano), restorePoint)
	assert.Equal(t, []any{"serial-after"}, anchors, "the anchors the restore superseded")

	var requested *time.Time
	require.NoError(t, db.QueryRow(ctx, `SELECT resync_requested_at FROM company_copy_state WHERE tenant_id = $1`, withCopy).Scan(&requested))
	require.NotNil(t, requested)
	assertDBTimeBetween(t, start, finish, 0, *requested, "resync_requested_at")
	require.NoError(t, db.QueryRow(ctx, `SELECT resync_requested_at FROM company_copy_state WHERE tenant_id = $1`, before).Scan(&requested))
	assert.Nil(t, requested)

	again, err := job.RunOnce(ctx, point)
	require.NoError(t, err)
	for _, r := range again {
		if r.TenantID == withCopy {
			assert.False(t, r.RestoreApplied, "a repeat run appends nothing for a tenant already reconciled")
			assert.False(t, r.CopyResyncRequested)
		}
	}
	require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestoreApplied'`, withCopy).Scan(&entries))
	assert.Equal(t, 1, entries)
}

// TestRestoreReconciliationRecomputesTheChainsOfEachRestoredTenantOnly recomputes through the claim of every chain, starting
// at the tenant. The tenant's own chain is intact after the run's RestoreApplied entry. A chain head with no entries behind
// it, as a restore leaves, is broken and in the report.
func TestRestoreReconciliationRecomputesTheChainsOfEachRestoredTenantOnly(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	// A restore point past the heads other tests wrote, so the claim sees only this test's tenants.
	point := dbNow(t).Add(36 * time.Hour)
	headless := func(tenant uuid.UUID) uuid.UUID {
		chain := uuid.New()
		_, err := db.Exec(ctx, `INSERT INTO chain_head (tenant_id, chain_key, last_seq, last_hash, updated_at)
			VALUES ($1, $2, 1, repeat('0', 64), now() + interval '2 days')`, tenant, chain)
		require.NoError(t, err)
		return chain
	}
	restored, neighbour := uuid.New(), uuid.New()
	brokenChain := headless(restored)
	headless(neighbour)

	pool := tenantPool(t, postgres.RoleLoop)
	store := pglc.NewStore(pool)
	integrity := pgevidence.NewIntegrity(pool)
	tx := postgres.NewTransactor(pool)
	job := svclc.NewRestore(tx, store, store, &restoreEngine{}, pgevidence.NewLog(), nopLog{}, 2).
		WithChains(svcevidence.NewVerification(tx, integrity, integrity, port.NopMetrics{}, nopLog{}, 1))

	reports, err := job.RunOnce(ctx, point)
	require.NoError(t, err, "a broken chain is a finding, not a failure of the run")
	byTenant := map[uuid.UUID]svclc.RestoreReport{}
	for _, r := range reports {
		byTenant[r.TenantID] = r
	}
	require.Contains(t, byTenant, restored)
	require.Contains(t, byTenant, neighbour)
	assert.Equal(t, 2, byTenant[restored].ChainsVerified, "the headless chain, and the tenant chain the RestoreApplied entry started")
	assert.Equal(t, 1, byTenant[restored].ChainsBroken)
	assert.Equal(t, 2, byTenant[neighbour].ChainsVerified)
	assert.Equal(t, 1, byTenant[neighbour].ChainsBroken)

	rows, err := db.Query(ctx, `SELECT chain_key, result::text FROM integrity_check WHERE tenant_id = $1 AND kind = 'chain_verification'`, restored)
	require.NoError(t, err)
	defer rows.Close()
	verdicts := map[uuid.UUID]string{}
	for rows.Next() {
		var chain uuid.UUID
		var result string
		require.NoError(t, rows.Scan(&chain, &result))
		verdicts[chain] = result
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[uuid.UUID]string{brokenChain: "broken", restored: "intact"}, verdicts,
		"one verdict per chain of the tenant, recorded in the tenant's own rows")
}
