//go:build integration

package postgres_test

import (
	"context"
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
	e.svc = svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: e.store, Reads: e.store, Tenders: svclc.NewGate(e.tenders), Engine: e.engine,
		Steps: e.engine, Catalog: planCatalog{nodes: plan}, Failures: svclc.NewRecorder(pglc.NewStore(pool), pgevidence.NewLog(), "authoring"),
		Grants: e.grants, Profiles: e.profiles, Objects: e.objects, Crypto: openCrypto{}, Cache: e.cache, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), Writes: e.writes, Lease: 10 * time.Second, FileMaxBytes: 1 << 30,
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(pool), e.objects, openCrypto{}, pgevidence.NewLog()),
	})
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

func TestAlignmentPass(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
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
