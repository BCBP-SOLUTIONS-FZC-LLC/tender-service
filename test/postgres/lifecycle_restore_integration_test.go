//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/evidence"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// restoreEngine answers the instance reads of the instances a test names and fails every other one. It lists the
// instances a test names for a tenant, and none for any other.
type restoreEngine struct {
	portlc.WorkflowEngine
	status map[uuid.UUID]lifecycle.InstanceStatus
	live   map[uuid.UUID][]portlc.Instance
	// unlisted are the tenants whose list fails.
	unlisted map[uuid.UUID]bool
}

func (e *restoreEngine) Instance(_ context.Context, _, id uuid.UUID) (portlc.Instance, error) {
	s, ok := e.status[id]
	if !ok {
		return portlc.Instance{}, errors.New("engine unavailable")
	}
	return portlc.Instance{ID: id, Status: s}, nil
}

func (e *restoreEngine) ListLiveInstances(_ context.Context, tenantID uuid.UUID) ([]portlc.Instance, error) {
	if e.unlisted[tenantID] {
		return nil, &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "TOO_MANY_INSTANCES"}
	}
	return e.live[tenantID], nil
}

// restoreScope claims only the tenants a test names, through the real claim, so a run never touches the chains of the
// tenants other tests wrote in the shared database.
type restoreScope struct {
	*pglc.Store
	tenants []uuid.UUID
}

func (s restoreScope) ClaimRestoreTenants(ctx context.Context, after *uuid.UUID, limit int) ([]uuid.UUID, error) {
	var out []uuid.UUID
	for len(out) < limit {
		page, err := s.Store.ClaimRestoreTenants(ctx, after, 100)
		if err != nil {
			return nil, err
		}
		for _, id := range page {
			if slices.Contains(s.tenants, id) && len(out) < limit {
				out = append(out, id)
			}
		}
		if len(page) < 100 {
			break
		}
		after = &page[len(page)-1]
	}
	return out, nil
}

// TestClaimRestoreTenantsNamesEveryTenantWithAChainHeadOnce pages the claim as the job does. A tenant whose heads were
// last written long before the restore point is claimed, because RestoreApplied goes to every tenant chain (§20.6), and a
// tenant with several heads is claimed once.
func TestClaimRestoreTenantsNamesEveryTenantWithAChainHeadOnce(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	stale, many, fresh := uuid.New(), uuid.New(), uuid.New()
	for _, h := range []struct {
		tenant  uuid.UUID
		updated string
	}{
		{stale, "now() - interval '30 days'"}, {many, "now() - interval '20 days'"}, {many, "now() - interval '10 days'"},
		{many, "now() + interval '3 days'"}, {fresh, "now() + interval '3 days'"},
	} {
		_, err := db.Exec(ctx, `INSERT INTO chain_head (tenant_id, chain_key, last_seq, last_hash, updated_at)
			VALUES ($1, $2, 1, repeat('0', 64), `+h.updated+`)`, h.tenant, uuid.New())
		require.NoError(t, err)
	}
	store := pglc.NewStore(tenantPool(t, postgres.RoleLoop))

	claimed := map[uuid.UUID]int{}
	var after *uuid.UUID
	for {
		page, err := store.ClaimRestoreTenants(ctx, after, 2)
		require.NoError(t, err)
		for _, id := range page {
			claimed[id]++
		}
		if len(page) < 2 {
			break
		}
		after = &page[len(page)-1]
	}
	assert.Equal(t, 1, claimed[stale], "a tenant whose heads changed before the restore point is claimed")
	assert.Equal(t, 1, claimed[many], "a tenant with several chain heads is claimed once")
	assert.Equal(t, 1, claimed[fresh])
}

func TestRestoreReconciliationJob(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	// The restore point lies between the checkpoint anchors this test writes, so one of them is superseded.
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
	// The engine holds the running instance at its review node, past a Deliverable that is still in preparation. Another
	// Deliverable of the Stage is in review and aligned. The instance of a Stage of another tenant and one with a key
	// that is no Stage have no Stage in this tenant.
	otherTender := seedTender(t, db, noCopy, "active", nil)
	foreign := insertStage(t, noCopy, otherTender, "generic", true)
	deliverable := func(path ...string) uuid.UUID {
		id := uuid.New()
		_, err := db.Exec(ctx, `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version, eligibility,
			owning_department_id, prepare_node_key, review_node_key, approve_node_key)
			VALUES ($1, $2, $3, $4, $5, 'Bid', 'v1', 'not_generatable', $6, 'Eng/Prep', 'Eng/Review', 'Eng/Approve')`,
			id, withCopy, tender, running, "key-"+id.String(), uuid.New())
		require.NoError(t, err)
		for _, state := range path {
			_, err = db.Exec(ctx, `UPDATE deliverable SET state = $2::deliverable_state WHERE id = $1`, id, state)
			require.NoError(t, err)
		}
		return id
	}
	lagging := deliverable("in_preparation")
	deliverable("in_preparation", "in_review")
	deliverable("approved")
	stray := portlc.Instance{ID: uuid.New(), SubjectID: uuid.NewString(), BusinessKey: foreign.String(), Status: lifecycle.InstanceRunning}
	manual := portlc.Instance{ID: uuid.New(), SubjectID: tender.String(), BusinessKey: "manual-run", Status: lifecycle.InstanceRunning}
	engine := &restoreEngine{
		status:   map[uuid.UUID]lifecycle.InstanceStatus{instance(ended): lifecycle.InstanceCompleted, instance(running): lifecycle.InstancePaused},
		unlisted: map[uuid.UUID]bool{noCopy: true},
		live: map[uuid.UUID][]portlc.Instance{withCopy: {
			{ID: instance(running), SubjectID: tender.String(), BusinessKey: running.String(), Status: lifecycle.InstancePaused, LiveNodes: []string{"Eng/Review"}},
			stray, manual,
		}},
	}

	pool := tenantPool(t, postgres.RoleLoop)
	store := pglc.NewStore(pool)
	job := svclc.NewRestore(postgres.NewTransactor(pool), restoreScope{Store: store, tenants: []uuid.UUID{withCopy, noCopy, before}}, store, engine,
		pgevidence.NewLog(), nopLog{}, 2)
	start := dbNow(t)
	reports, err := job.RunOnce(ctx, point)
	require.NoError(t, err)
	finish := dbNow(t)

	byTenant := map[uuid.UUID]svclc.RestoreReport{}
	for _, r := range reports {
		byTenant[r.TenantID] = r
	}
	assert.Len(t, reports, 3, "every tenant with a chain head is visited once, those whose heads changed before the point too")
	require.Contains(t, byTenant, withCopy)
	require.Contains(t, byTenant, noCopy)
	require.Contains(t, byTenant, before)
	assert.True(t, byTenant[before].RestoreApplied)
	assert.False(t, byTenant[withCopy].EngineUnreadable)
	assert.True(t, byTenant[noCopy].EngineUnreadable, "a tenant whose instances the engine cannot list is reported")
	assert.Contains(t, byTenant[noCopy].EngineUnreadableReason, "TOO_MANY_INSTANCES")
	assert.True(t, byTenant[noCopy].RestoreApplied, "the evidence step runs although the engine could not be read")

	r := byTenant[withCopy]
	assert.Equal(t, 3, r.EngineInstances)
	assert.Equal(t, 2, r.StrayInstances, "the instance of another tenant's Stage and the one with no Stage key are listed")
	assert.Equal(t, []svclc.StrayInstance{
		{InstanceID: stray.ID, SubjectID: stray.SubjectID, BusinessKey: foreign.String(), Status: lifecycle.InstanceRunning},
		{InstanceID: manual.ID, SubjectID: tender.String(), BusinessKey: "manual-run", Status: lifecycle.InstanceRunning},
	}, r.StrayListed)
	assert.Equal(t, []svclc.BehindDeliverable{{
		DeliverableID: lagging, StageID: running, InstanceID: instance(running),
		State: authoring.DeliverableInPreparation, EngineState: authoring.DeliverableInReview,
	}}, r.BehindListed, "only the Deliverable in preparation is behind the review step")
	assert.Equal(t, 1, r.DeliverablesBehind)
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
	require.NotNil(t, requested, "a tenant whose heads changed before the point is reconciled as well")

	again, err := job.RunOnce(ctx, point)
	require.NoError(t, err)
	assert.Len(t, again, 3)
	for _, r := range again {
		assert.False(t, r.RestoreApplied, "a repeat run appends nothing for a tenant already reconciled")
		assert.False(t, r.CopyResyncRequested)
	}
	for _, tenant := range []uuid.UUID{withCopy, noCopy, before} {
		require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestoreApplied'`, tenant).Scan(&entries))
		assert.Equal(t, 1, entries, "one RestoreApplied entry in the chain of each tenant")
	}
}

// TestRestoreReconciliationRecomputesTheChainsOfEachRestoredTenantOnly recomputes through the claim of every chain, starting
// at the tenant. The tenant's own chain is intact after the run's RestoreApplied entry. A chain head with no entries behind
// it, as a restore leaves, is broken and in the report.
func TestRestoreReconciliationRecomputesTheChainsOfEachRestoredTenantOnly(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	point := dbNow(t)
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
	job := svclc.NewRestore(tx, restoreScope{Store: store, tenants: []uuid.UUID{restored, neighbour}}, store, &restoreEngine{},
		pgevidence.NewLog(), nopLog{}, 2).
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
