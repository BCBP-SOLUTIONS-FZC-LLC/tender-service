//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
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

// auditOf answers each tenant the entries a test names, oldest first as the client does, or a failure.
type auditOf struct {
	entries map[uuid.UUID][]portlc.AuditEntry
	failing map[uuid.UUID]bool
	from    time.Time
	types   []string
}

func (a *auditOf) TenantEntries(_ context.Context, tenantID uuid.UUID, from time.Time, types []string) ([]portlc.AuditEntry, error) {
	a.from, a.types = from, types
	if a.failing[tenantID] {
		return nil, errors.New("audit-log answered 503")
	}
	return a.entries[tenantID], nil
}

func auditRow(t *testing.T, id, entryType string, payload any) portlc.AuditEntry {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return portlc.AuditEntry{ID: id, EntryType: entryType, Metadata: raw}
}

// TestRestoreReplaysTheAuditLogUnderTheLoopRole runs the replay on the role the job runs under, so a missing grant on
// the Tender, the evidence log, the outbox, the privacy requests or the outcome record fails here (§20.6).
func TestRestoreReplaysTheAuditLogUnderTheLoopRole(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant, department := uuid.New(), uuid.New()
	point := dbNow(t)
	_, err := db.Exec(ctx, `INSERT INTO chain_head (tenant_id, chain_key, last_seq, last_hash, updated_at)
		VALUES ($1, $2, 1, repeat('0', 64), now())`, tenant, uuid.New())
	require.NoError(t, err)

	free := seedTender(t, db, tenant, "active", nil)
	_, err = db.Exec(ctx, `UPDATE tender SET shared_department_ids = ARRAY[$2]::uuid[] WHERE id = $1`, free, department)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `INSERT INTO tender_outcome (id, tenant_id, tender_id, chain_seq, final_state, closed_on)
		VALUES ($1, $2, $3, 1, 'lost', '2026-11-01')`, uuid.New(), tenant, free)
	require.NoError(t, err)
	already := seedTender(t, db, tenant, "active", nil)
	_, err = db.Exec(ctx, `UPDATE tender SET restricted = true, shared_department_ids = '{}' WHERE id = $1`, already)
	require.NoError(t, err)
	gone := uuid.New()

	subject, admins := uuid.New(), uuid.New()
	version := insertDocumentVersion(t, tenant, free)
	userReq := lifecycle.PrivacyRequest{ID: uuid.New(), SubjectKind: lifecycle.SubjectUser, SubjectUserID: &subject, Basis: ptr(lifecycle.BasisDataSubject),
		Reference: "TICKET-1", RequestedBy: admins, CreatedAt: point}
	versionReq := lifecycle.PrivacyRequest{ID: uuid.New(), SubjectKind: lifecycle.SubjectDocumentVersion, TenderID: &free, DocumentVersionID: &version,
		LegalDeterminationRef: ptr("LEGAL-2"), Basis: ptr(lifecycle.BasisLegalInstruction), Reference: "TICKET-2", RequestedBy: admins, CreatedAt: point}
	orphanVersion := uuid.New()
	orphanReq := versionReq
	orphanReq.ID, orphanReq.DocumentVersionID = uuid.New(), &orphanVersion
	unknownApplied := uuid.New()

	audit := &auditOf{entries: map[uuid.UUID][]portlc.AuditEntry{tenant: {
		auditRow(t, "a1", "tender.restricted", map[string]any{"tender_id": free, "chain_seq": 3}),
		auditRow(t, "a2", "tender.restricted", map[string]any{"tender_id": already, "chain_seq": 3}),
		auditRow(t, "a3", "tender.restricted", map[string]any{"tender_id": gone, "chain_seq": 3}),
		auditRow(t, "a4", "tender.erasure.requested", lifecycle.ErasureRequestedEvent(userReq)),
		auditRow(t, "a5", "tender.erasure.requested", lifecycle.ErasureRequestedEvent(versionReq)),
		auditRow(t, "a6", "tender.erasure.requested", lifecycle.ErasureRequestedEvent(orphanReq)),
		auditRow(t, "a7", "tender.erasure.applied", map[string]any{"request_id": userReq.ID, "subject_kind": "user", "counts": map[string]int{}}),
		auditRow(t, "a8", "tender.erasure.applied", map[string]any{"request_id": unknownApplied, "subject_kind": "user", "counts": map[string]int{}}),
		auditRow(t, "a9", "tender.tenant_key.destroyed", map[string]any{"key_name": "tender-tenant-x", "reason": "tenant_departure", "destroyed_at": "2026-12-03T08:00:00Z"}),
	}}}

	pool := tenantPool(t, postgres.RoleLoop)
	store := pglc.NewStore(pool)
	outcomes := svccomm.NewOutcomes(svccomm.OutcomeDeps{Store: pgcomm.NewStore(pool), Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox()})
	job := svclc.NewRestore(postgres.NewTransactor(pool), restoreScope{Store: store, tenants: []uuid.UUID{tenant}}, store, &restoreEngine{},
		pgevidence.NewLog(), nopLog{}, 2).WithAuditLog(audit, store, postgres.NewOutbox(), outcomes)

	reports, err := job.RunOnce(ctx, point)
	require.NoError(t, err)
	require.Len(t, reports, 1)
	r := reports[0]
	assert.Equal(t, point.Add(-5*time.Minute), audit.from)
	assert.Equal(t, []string{"tender.restricted", "tender.erasure.requested", "tender.erasure.applied", "tender.tenant_key.destruction_authorized",
		"tender.tenant_key.destroyed"}, audit.types)
	assert.Equal(t, 1, r.RestrictionsReplayed)
	assert.Equal(t, []svclc.ReplayFinding{{ID: gone.String(), Reason: "the Tender does not exist"}}, r.RestrictionsListed)
	assert.Equal(t, 2, r.ErasureRequestsReplayed)
	assert.Equal(t, []svclc.ReplayFinding{{ID: orphanReq.ID.String(), Reason: "the document version does not exist"}}, r.ErasureRequestsListed)
	assert.Equal(t, []svclc.ReplayFinding{{ID: unknownApplied.String(), Reason: "the database holds no request"}}, r.ErasuresListed)
	assert.Equal(t, []svclc.LostDeparture{{EntryID: "a9", KeyName: "tender-tenant-x", RecordedAt: "2026-12-03T08:00:00Z"}}, r.DeparturesListed)

	count := func(query string, args ...any) int {
		var n int
		require.NoError(t, db.QueryRow(ctx, query, args...).Scan(&n))
		return n
	}
	var restricted bool
	var shared []uuid.UUID
	require.NoError(t, db.QueryRow(ctx, `SELECT restricted, shared_department_ids FROM tender WHERE id = $1`, free).Scan(&restricted, &shared))
	assert.True(t, restricted)
	assert.Empty(t, shared)
	assert.Equal(t, 1, count(`SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestrictionApplied'
		AND actor_kind = 'system' AND actor_sub_at_time = 'tender-service/restore_reconciliation' AND (payload->>'retained_count')::int = 0`, free))
	assert.Equal(t, 1, count(`SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'DepartmentsUnshared'
		AND payload->>'department_id' = $2`, free, department.String()))
	assert.Zero(t, count(`SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestrictionApplied'`, already),
		"a Tender restricted already is left as it is")
	for _, ev := range []string{"TenderRestricted", "TenderDepartmentsChanged", "TenderOutcomeRecorded"} {
		assert.Equal(t, 1, count(`SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = $2`, free.String(), ev), ev)
	}
	assert.Equal(t, 1, count(`SELECT count(*) FROM tender_outcome WHERE tender_id = $1 AND restricted`, free), "the commercial hook marked the record")

	for _, req := range []lifecycle.PrivacyRequest{userReq, versionReq} {
		var state, reference string
		var by uuid.UUID
		require.NoError(t, db.QueryRow(ctx, `SELECT state::text, reference, requested_by_subject_id FROM privacy_request WHERE id = $1 AND tenant_id = $2`,
			req.ID, tenant).Scan(&state, &reference, &by), "the request keeps its original id")
		assert.Equal(t, "pending", state)
		assert.Equal(t, req.Reference, reference)
		assert.Equal(t, admins, by)
	}
	assert.Zero(t, count(`SELECT count(*) FROM privacy_request WHERE id = $1`, orphanReq.ID))
	assert.Equal(t, 2, count(`SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'ErasureRequested' AND payload->>'auth_time' = ''`, tenant))
	assert.Equal(t, 2, count(`SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderErasureRequested'`, tenant.String()))

	again, err := job.RunOnce(ctx, point)
	require.NoError(t, err)
	assert.Zero(t, again[0].RestrictionsReplayed+again[0].ErasureRequestsReplayed, "a second run finds everything in place")
	assert.Equal(t, 1, again[0].ErasuresUnresolved, "an applied erasure with no request is listed again")
	assert.Equal(t, 1, count(`SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestrictionApplied'`, free))
	assert.Equal(t, 2, count(`SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'ErasureRequested'`, tenant))
}

// TestRestoreWithAnUnreadableAuditLogStillRecomputesTheChains fails the tenant and says why, and the recompute runs.
// restoredState counts what each transaction of the restore job writes for a tenant with one Tender to restrict and one
// erasure request to file. The columns of one array are written together.
func restoredState(t *testing.T, tenant, tender uuid.UUID) (applied, restricted, filed []int) {
	t.Helper()
	read := func(query string, args ...any) []int {
		var out []int
		require.NoError(t, digestConn(t).QueryRow(context.Background(), query, args...).Scan(&out))
		return out
	}
	applied = read(`SELECT ARRAY[
		(SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestoreApplied'),
		(SELECT count(*) FROM company_copy_state WHERE tenant_id = $1 AND resync_requested_at IS NOT NULL)]::int[]`, tenant)
	restricted = read(`SELECT ARRAY[
		(SELECT count(*) FROM tender WHERE id = $1 AND restricted AND shared_department_ids = '{}'),
		(SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestrictionApplied'),
		(SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'DepartmentsUnshared'),
		(SELECT count(*) FROM tender_outcome WHERE tender_id = $1 AND restricted),
		(SELECT count(*) FROM outbox_events WHERE ordering_key = $1::text AND event_type = 'TenderRestricted'),
		(SELECT count(*) FROM outbox_events WHERE ordering_key = $1::text AND event_type = 'TenderOutcomeRecorded')]::int[]`, tender)
	filed = read(`SELECT ARRAY[
		(SELECT count(*) FROM privacy_request WHERE tenant_id = $1),
		(SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'ErasureRequested'),
		(SELECT count(*) FROM outbox_events WHERE ordering_key = $1::text AND event_type = 'TenderErasureRequested')]::int[]`, tenant)
	return applied, restricted, filed
}

// TestRestoreStepThatFailsIsUndoneWholeAndTheNextRunFinishesIt fails each dependency call of the job in turn, on a tenant
// of its own. Each of the job's transactions is then either complete or absent, and a run with no failure completes
// the tenant (§20.6).
func TestRestoreStepThatFailsIsUndoneWholeAndTheNextRunFinishesIt(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	point := dbNow(t)
	f := newArmedFaults(t)
	pool := tenantPool(t, postgres.RoleLoop)
	store := pglc.NewStore(pool)
	log := faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(f.ctrl), pgevidence.NewLog())
	outbox := faulty[port.Outbox](f, "Outbox", mocks.NewMockOutbox(f.ctrl), postgres.NewOutbox())
	tx := faulty[port.Transactor](f, "Tx", mocks.NewMockTransactor(f.ctrl), port.Transactor(postgres.NewTransactor(pool)))
	replay := faulty[portlc.RestoreReplayStore](f, "Replay", lifecyclemocks.NewMockRestoreReplayStore(f.ctrl), store)
	outcomes := svccomm.NewOutcomes(svccomm.OutcomeDeps{
		Store:    faulty[portcomm.OutcomeStore](f, "Outcomes", commercialmocks.NewMockOutcomeStore(f.ctrl), pgcomm.NewStore(pool)),
		Evidence: log, Outbox: outbox,
	})

	var failed []string
	for call := 1; ; call++ {
		require.Less(t, call, 200, "the job makes a bounded number of calls")
		tenant := uuid.New()
		tender := seedTender(t, db, tenant, "active", nil)
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO chain_head (tenant_id, chain_key, last_seq, last_hash, updated_at) VALUES ($1, $2, 1, repeat('0', 64), now())`,
				[]any{tenant, uuid.New()}},
			{`INSERT INTO company_copy_state (tenant_id) VALUES ($1)`, []any{tenant}},
			{`UPDATE tender SET shared_department_ids = ARRAY[$2]::uuid[] WHERE id = $1`, []any{tender, uuid.New()}},
			{`INSERT INTO tender_outcome (id, tenant_id, tender_id, chain_seq, final_state, closed_on) VALUES ($1, $2, $3, 1, 'lost', '2026-11-01')`,
				[]any{uuid.New(), tenant, tender}},
		} {
			_, err := db.Exec(ctx, q.sql, q.args...)
			require.NoError(t, err)
		}
		request := lifecycle.PrivacyRequest{ID: uuid.New(), SubjectKind: lifecycle.SubjectUser, SubjectUserID: ptr(uuid.New()),
			Basis: ptr(lifecycle.BasisDataSubject), Reference: "TICKET-1", RequestedBy: uuid.New(), CreatedAt: point}
		audit := &auditOf{entries: map[uuid.UUID][]portlc.AuditEntry{tenant: {
			auditRow(t, "a1", "tender.restricted", map[string]any{"tender_id": tender, "chain_seq": 3}),
			auditRow(t, "a2", "tender.erasure.requested", lifecycle.ErasureRequestedEvent(request)),
		}}}
		scoped := restoreScope{Store: store, tenants: []uuid.UUID{tenant}}
		job := svclc.NewRestore(tx, faulty[portlc.RestoreStore](f, "Store", lifecyclemocks.NewMockRestoreStore(f.ctrl), scoped), store,
			&restoreEngine{}, log, nopLog{}, 2).WithAuditLog(audit, replay, outbox, outcomes)

		f.arm(call)
		_, err := job.RunOnce(ctx, point)
		name, fired := f.result()
		f.arm(0)
		if fired {
			failed = append(failed, name)
			require.Error(t, err, "a failed %s leaves the tenant for another run", name)
			for step, counts := range stepsOf(restoredState(t, tenant, tender)) {
				assert.Len(t, slices.Compact(slices.Clone(counts)), 1, "a failed %s leaves %s complete or absent: %v", name, step, counts)
			}
			_, err = job.RunOnce(ctx, point)
		}
		require.NoError(t, err)
		applied, restricted, filed := restoredState(t, tenant, tender)
		assert.Equal(t, []int{1, 1}, applied, name)
		assert.Equal(t, []int{1, 1, 1, 1, 1, 1}, restricted, name)
		assert.Equal(t, []int{1, 1, 1}, filed, name)
		if !fired {
			break
		}
	}
	for _, call := range []string{"Store.RequestCopyResync", "Replay.Restrict", "Replay.InsertPrivacyRequest", "Evidence.Append", "Outbox.Enqueue"} {
		assert.Contains(t, failed, call)
	}
}

func stepsOf(applied, restricted, filed []int) map[string][]int {
	return map[string][]int{"the restore record": applied, "the restriction": restricted, "the erasure request": filed}
}

func TestRestoreWithAnUnreadableAuditLogStillRecomputesTheChains(t *testing.T) {
	ctx := context.Background()
	tenant := uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO chain_head (tenant_id, chain_key, last_seq, last_hash, updated_at)
		VALUES ($1, $2, 1, repeat('0', 64), now())`, tenant, uuid.New())
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleLoop)
	store := pglc.NewStore(pool)
	integrity := pgevidence.NewIntegrity(pool)
	tx := postgres.NewTransactor(pool)
	job := svclc.NewRestore(tx, restoreScope{Store: store, tenants: []uuid.UUID{tenant}}, store, &restoreEngine{}, pgevidence.NewLog(), nopLog{}, 2).
		WithAuditLog(&auditOf{failing: map[uuid.UUID]bool{tenant: true}}, store, postgres.NewOutbox()).
		WithChains(svcevidence.NewVerification(tx, integrity, integrity, port.NopMetrics{}, nopLog{}, 1))

	reports, err := job.RunOnce(ctx, dbNow(t))
	require.Error(t, err, "the run reports the failure, and the operator runs it again")
	require.Len(t, reports, 1)
	assert.True(t, reports[0].AuditLogUnreadable)
	assert.Equal(t, "audit-log answered 503", reports[0].AuditLogUnreadableReason)
	assert.Positive(t, reports[0].ChainsVerified, "the chains are recomputed all the same")
}

func ptr[T any](v T) *T { return &v }
