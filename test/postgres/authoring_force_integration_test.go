//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// planCatalog serves a published version's nodes in plan order.
type planCatalog struct{ nodes []portlc.Node }

func (c planCatalog) Workflow(context.Context, identity.Identity, uuid.UUID) (portlc.Workflow, error) {
	return portlc.Workflow{}, nil
}

func (c planCatalog) Nodes(context.Context, identity.Identity, uuid.UUID, uuid.UUID) ([]portlc.Node, error) {
	return c.nodes, nil
}

func (e *reviewEnv) withCatalog(t *testing.T, nodes ...string) {
	t.Helper()
	plan := make([]portlc.Node, len(nodes))
	for i, n := range nodes {
		plan[i] = portlc.Node{Key: n}
	}
	pool := tenantPool(t, postgres.RoleApp)
	e.deps = svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: e.store, Reads: e.store, Tenders: svclc.NewGate(e.tenders), Engine: e.engine,
		Steps: e.engine, Catalog: planCatalog{nodes: plan}, Failures: svclc.NewRecorder(pglc.NewStore(pool), pgevidence.NewLog(), "authoring"),
		Grants: e.grants, Profiles: e.profiles, Objects: e.objects, Crypto: openCrypto{}, Cache: e.cache, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), Writes: e.writes, Lease: 10 * time.Second, FileMaxBytes: 1 << 30,
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(pool), e.objects, openCrypto{}, pgevidence.NewLog()),
	}
	e.svc = svcauth.New(e.deps)
}

func (e *reviewEnv) recordVersion(t *testing.T) int64 {
	t.Helper()
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	return d.RecordVersion
}

func TestForceBackAlignsTheDeliverable(t *testing.T) {
	e := newReviewEnv(t)
	scope, _ := e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}

	_, _, err := e.svc.ForceBack(e.ctx, e.preparator, &write.Key{Value: "fb0", Fingerprint: "f"}, e.tender, e.deliverable, "wrong", e.recordVersion(t), false)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "force routes are a Tender Admin's (§7.3.12 step 1)")
	got, _, err := e.svc.ForceBack(e.ctx, e.id, &write.Key{Value: "fb", Fingerprint: "f"}, e.tender, e.deliverable, "Scope was wrong.", e.recordVersion(t), false)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableInPreparation, got.State, "the prepare node live: In review to In preparation (§7.3.12 step 4)")
	require.Len(t, got.Moves, 2, "every Section above tier 0 returns to Drafting (§7.3.12 step 6)")
	assert.Equal(t, scope, got.Moves[0].SectionID)
	assert.Equal(t, authoring.SectionDrafting, got.Moves[0].To)
	assert.Contains(t, entryTypes(t, e.tender), "ReviewForced")

	_, _, err = e.svc.ForceBack(e.ctx, e.id, &write.Key{Value: "fb2", Fingerprint: "f2"}, e.tender, e.deliverable, "again", e.recordVersion(t), false)
	assert.Equal(t, "DELIVERABLE_STATE_CONFLICT", codeName(t, err), "In preparation cannot be forced back")
	_, _, err = e.svc.ForceBack(e.ctx, e.id, &write.Key{Value: "ro", Fingerprint: "ro"}, e.tender, e.deliverable, "reopen", e.recordVersion(t), true)
	assert.Equal(t, "DELIVERABLE_STATE_CONFLICT", codeName(t, err), "only an Approved Deliverable reopens")
}

func TestForceBackToAnUnalignedStepIsRefused(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Eng/Elsewhere", e.preparator.UserID)}
	_, _, err := e.svc.ForceBack(e.ctx, e.id, &write.Key{Value: "fb", Fingerprint: "f"}, e.tender, e.deliverable, "x", e.recordVersion(t), false)
	assert.Equal(t, "DELIVERABLE_STEP_MISALIGNED", codeName(t, err), "no node of the Deliverable live (§7.3.12 step 4)")
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableInReview, d.State, "every row is left unchanged")
}

func TestAbandonForcesTheWorkflowPastTheDeliverable(t *testing.T) {
	e := newReviewEnv(t)
	e.withCatalog(t, "Eng/Prep", "Eng/Review", "Ops/Next")
	scope, _ := e.prepared(t)
	_, err := e.svc.SaveDraft(e.ctx, e.preparator, e.tender, e.section(t, "method"), "a draft", 0)
	assert.Error(t, err, "In review takes no draft")
	e.engine.afterForce = []portlc.Step{e.step("Ops/Next", uuid.New())}

	got, _, err := e.svc.Abandon(e.ctx, e.id, &write.Key{Value: "ab", Fingerprint: "a"}, e.tender, e.deliverable, "Not needed.", e.recordVersion(t))
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableAbandoned, got.State)
	s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	assert.Equal(t, authoring.SectionAbandoned, s.State, "every Section moves to Abandoned (§7.3.13 step 4)")
	types := outboxTypes(t, e.tender.String())
	assert.Contains(t, types, "TenderDeliverableAbandoned")
	_, _, err = e.svc.Abandon(e.ctx, e.id, &write.Key{Value: "ab2", Fingerprint: "a2"}, e.tender, e.deliverable, "again", got.RecordVersion)
	assert.Equal(t, "DELIVERABLE_ABANDONED", codeName(t, err))
}

func TestEngineForceBackAlignsTheDeliverables(t *testing.T) {
	e := newReviewEnv(t)
	scope, _ := e.prepared(t)
	pool := tenantPool(t, postgres.RoleApp)
	err := postgres.NewTransactor(pool).RunInTx(e.ctx, func(ctx context.Context) error {
		return e.svc.AlignFromEngine(ctx, e.id.TenantID, e.tender, e.stage, []string{"Eng/Prep"}, uuid.Nil)
	})
	require.NoError(t, err)
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableInPreparation, d.State, "the engine's force-back aligns from the live instance (§7.3.12 step 9)")
	s, err := e.reads.Section(e.ctx, e.id, e.tender, scope)
	require.NoError(t, err)
	assert.Equal(t, authoring.SectionDrafting, s.State)

	err = postgres.NewTransactor(pool).RunInTx(e.ctx, func(ctx context.Context) error {
		return e.svc.AlignFromEngine(ctx, e.id.TenantID, e.tender, e.stage, []string{"Eng/Prep"}, uuid.Nil)
	})
	require.NoError(t, err, "an aligned Deliverable changes nothing")
}

// leaseAlignmentsAwayFrom leases every other tenant's Deliverables away from the alignment job for the hour, with the
// database's clock. The claim takes a batch across tenants, so rows earlier tests left behind could fill it.
func leaseAlignmentsAwayFrom(t *testing.T, tenant uuid.UUID) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET alignment_lease_until = now() + interval '1 hour'
		WHERE tenant_id <> $1 AND (alignment_lease_until IS NULL OR alignment_lease_until <= now())`, tenant)
	require.NoError(t, err)
}

func TestAlignmentPass(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	leaseAlignmentsAwayFrom(t, e.id.TenantID)
	loop := tenantPool(t, postgres.RoleLoop)
	store := pgauth.NewStore(loop)
	e.engine.instanceLive = []string{"Eng/Prep"}
	svc := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(loop), Store: store, Reads: store, Tenders: svclc.NewLockGate(pglc.NewStore(loop)), Engine: e.engine,
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Artifacts: svcseal.NewArtifacts(pgseal.NewStore(loop), nil, nil, pgevidence.NewLog()),
	})
	n, err := svc.AlignmentPass(context.Background(), 50, time.Hour)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, 1, "a Deliverable whose live step is earlier than its state is aligned (§7.3.26 item 7)")
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableInPreparation, d.State)
}

func TestForceBackFailsWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	tenant := e.id.TenantID
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	f := newArmedFaults(t)
	svc := e.failing(f)

	var got svcauth.Forced
	failed := sweepInSubtest(t, "force-back", f, tenant, func(attempt int) error {
		var err error
		got, _, err = svc.ForceBack(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("fb-%d", attempt), Fingerprint: "f"}, e.tender, e.deliverable, "Scope was wrong.", e.recordVersion(t), false)
		return err
	})
	for _, call := range []string{"Store.StageWorkflow", "Steps.InstanceView", "Crypto.Encrypt", "Steps.ForceBack", "Store.LockSections", "Store.MoveSection", "Artifacts.Void", "Evidence.Append"} {
		assert.Contains(t, failed, call)
	}
	assert.Equal(t, authoring.DeliverableInPreparation, got.State)

	// The key answers again from the stored move, whose Deliverable is read back.
	fr := newArmedFaults(t)
	svcR := e.failing(fr)
	failed = sweepInSubtest(t, "replay", fr, tenant, func(int) error {
		_, replayed, err := svcR.ForceBack(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("fb-%d", len(failed)+1), Fingerprint: "f"}, e.tender, e.deliverable, "Scope was wrong.", 1, false)
		require.True(t, replayed || err != nil)
		return err
	})
	assert.Contains(t, failed, "Reads.Deliverable")
}

func TestReopenFailsWholeAndRefusesWhenThePrepareStepIsNotLive(t *testing.T) {
	e := newReviewEnv(t)
	scope, version := e.prepared(t)
	_, _, err := e.outcome(e.reviewer, "approve", scope, version, authoring.TierReview, true)
	require.NoError(t, err)
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	require.Equal(t, authoring.DeliverableApproved, d.State)
	tenant := e.id.TenantID
	f := newArmedFaults(t)
	svc := e.failing(f)

	// An engine that cannot take the move back answers REOPEN_NOT_POSSIBLE, with the engine's answer as the cause.
	e.engine.afterForce = []portlc.Step{e.step("Eng/Review", e.reviewer.UserID)}
	refused := sweepRefusal(t, "not-live", f, tenant, "REOPEN_NOT_POSSIBLE", func(attempt int) error {
		_, _, err := svc.ForceBack(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("ro-nl-%d", attempt), Fingerprint: "f"}, e.tender, e.deliverable, "Reopen.", d.RecordVersion, true)
		return err
	})
	assert.Contains(t, refused, "Steps.ForceBack")

	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	var got svcauth.Forced
	failed := sweepInSubtest(t, "reopen", f, tenant, func(attempt int) error {
		var err error
		got, _, err = svc.ForceBack(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("ro-%d", attempt), Fingerprint: "f"}, e.tender, e.deliverable, "Reopen.", d.RecordVersion, true)
		return err
	})
	assert.Contains(t, failed, "Steps.ForceBack")
	assert.Equal(t, authoring.DeliverableInPreparation, got.State, "an Approved Deliverable reopens to preparation")
}

func TestForceBackToAnUnalignedStepFailsWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Eng/Elsewhere", e.preparator.UserID)}
	f := newArmedFaults(t)
	svc := e.failing(f)
	failed := sweepRefusal(t, "misaligned", f, e.id.TenantID, "DELIVERABLE_STEP_MISALIGNED", func(attempt int) error {
		_, _, err := svc.ForceBack(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("fb-%d", attempt), Fingerprint: "f"}, e.tender, e.deliverable, "x", e.recordVersion(t), false)
		return err
	})
	assert.Contains(t, failed, "Failures.Record", "the refusal keeps a terminal failure record")
}

func TestEngineAlignmentFailsWholeOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	tenant := e.id.TenantID
	f := newArmedFaults(t)
	svc := e.failing(f)
	align := func(live ...string) func(int) error {
		return func(int) error {
			return e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
				return svc.AlignFromEngine(ctx, tenant, e.tender, e.stage, live, uuid.Nil)
			})
		}
	}
	failed := sweepInSubtest(t, "open", f, tenant, align("Eng/Prep"))
	for _, call := range []string{"Store.LockOpenDeliverablesOfStage", "Store.ApprovedDeliverablesOfStage", "Store.LockSections", "Store.MoveSection", "Artifacts.Void"} {
		assert.Contains(t, failed, call)
	}
	d, err := e.reads.Deliverable(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableInPreparation, d.State)

	// An Approved Deliverable is aligned from the Approved set as well.
	a2 := newReviewEnv(t)
	scope2, version2 := a2.prepared(t)
	_, _, err = a2.outcome(a2.reviewer, "approve", scope2, version2, authoring.TierReview, true)
	require.NoError(t, err)
	f2 := newArmedFaults(t)
	svc2 := a2.failing(f2)
	failed = sweepInSubtest(t, "approved", f2, a2.id.TenantID, func(int) error {
		return a2.deps.Tx.RunInTx(a2.ctx, func(ctx context.Context) error {
			return svc2.AlignFromEngine(ctx, a2.id.TenantID, a2.tender, a2.stage, []string{"Eng/Prep"}, uuid.Nil)
		})
	})
	assert.Contains(t, failed, "Store.ApprovedDeliverablesOfStage")
	d, err = a2.reads.Deliverable(a2.ctx, a2.id, a2.tender, a2.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableInPreparation, d.State)
}

// ownAlignment limits the claim of the alignment job to one tenant; the claim reads every tenant's rows.
type ownAlignment struct {
	portauth.Store
	tenant uuid.UUID
}

func (o ownAlignment) ClaimAlignment(ctx context.Context, batch int, lease time.Duration) ([]portauth.Ref, error) {
	refs, err := o.Store.ClaimAlignment(ctx, batch, lease)
	var mine []portauth.Ref
	for _, r := range refs {
		if r.TenantID == o.tenant {
			mine = append(mine, r)
		}
	}
	return mine, err
}

func TestAlignmentPassFailsOnAnyDependencyFailure(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	leaseAlignmentsAwayFrom(t, e.id.TenantID)
	loop := tenantPool(t, postgres.RoleLoop)
	store := pgauth.NewStore(loop)
	e.engine.instanceLive = []string{"Eng/Prep"}
	deps := svcauth.Deps{
		Tx: postgres.NewTransactor(loop), Store: ownAlignment{Store: store, tenant: e.id.TenantID}, Reads: store,
		Tenders: svclc.NewLockGate(pglc.NewStore(loop)), Engine: e.engine, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(loop), nil, nil, pgevidence.NewLog()),
	}
	f := newArmedFaults(t)
	// An instance that cannot be read leaves the Deliverable for the next run.
	f.spare("Engine.Instance")
	svc := svcauth.New(faultyAuthoringDeps(f, deps))
	var aligned int
	// The claim stamps the Deliverable with its lease, so the rows are not compared.
	failed, answer := failEachCall(t, f, func(int) error {
		var err error
		aligned, err = svc.AlignmentPass(context.Background(), 50, 0)
		return err
	}, nil)
	require.NoError(t, answer)
	for _, call := range []string{"Store.ClaimAlignment", "Store.DeliverableByID", "Store.StageWorkflow", "Store.LockSections", "Evidence.Append"} {
		assert.Contains(t, failed, call)
	}
	assert.Equal(t, 1, aligned)

	e2 := newReviewEnv(t)
	e2.prepared(t)
	leaseAlignmentsAwayFrom(t, e2.id.TenantID)
	e2.engine.instanceLive = []string{"Eng/Prep"}
	deps.Store = ownAlignment{Store: store, tenant: e2.id.TenantID}
	deps.Engine = e2.engine
	unread := newArmedFaults(t)
	svcU := svcauth.New(faultyAuthoringDeps(unread, deps))
	err := failNamedCallAs(t, unread, "Engine.Instance", false, func() error {
		n, err := svcU.AlignmentPass(context.Background(), 50, 0)
		assert.Zero(t, n)
		return err
	})
	require.NoError(t, err, "an unreadable instance is no failure of the pass")
	d, err := e2.reads.Deliverable(e2.ctx, e2.id, e2.tender, e2.deliverable)
	require.NoError(t, err)
	assert.Equal(t, authoring.DeliverableInReview, d.State, "and leaves the Deliverable as it was")
}
