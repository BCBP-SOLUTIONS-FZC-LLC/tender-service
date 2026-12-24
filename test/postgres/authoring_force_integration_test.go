//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	authoringhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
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
		if i+1 < len(nodes) {
			plan[i].Successors = []string{nodes[i+1]}
		}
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

// engineEventAligns makes the engine's ForceRouted event reach the inbox handler before the request continues: the
// handler aligns the Deliverable from the live nodes in its own transaction (§7.3.12 step 9). It reports whether it ran.
func (e *reviewEnv) engineEventAligns(t *testing.T, live ...string) *bool {
	t.Helper()
	ran := new(bool)
	pool := tenantPool(t, postgres.RoleApp)
	e.engine.onForceBack = func() {
		err := postgres.NewTransactor(pool).RunInTx(e.ctx, func(ctx context.Context) error {
			return e.svc.AlignFromEngine(ctx, e.id.TenantID, e.tender, e.stage, live, uuid.Nil)
		})
		require.NoError(t, err)
		*ran = true
	}
	return ran
}

func TestForceBackWhoseEventAlignedTheDeliverableFirstAnswersTheMoves(t *testing.T) {
	e := newReviewEnv(t)
	scope, _ := e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	ran := e.engineEventAligns(t, "Eng/Prep")
	rv := e.recordVersion(t)

	got, _, err := e.svc.ForceBack(e.ctx, e.id, &write.Key{Value: "fb-race", Fingerprint: "f"}, e.tender, e.deliverable, "Scope was wrong.", rv, false)

	require.NoError(t, err, "the handler's alignment is the request's own move, not a conflict (§7.3.12 step 6)")
	require.True(t, *ran, "the event reached the handler before the request's transaction")
	assert.Greater(t, e.recordVersion(t), rv)
	assert.Equal(t, authoring.DeliverableInPreparation, got.State)
	require.Len(t, got.Moves, 2, "the moves are those computed from the Sections read before the call")
	assert.Equal(t, scope, got.Moves[0].SectionID)
	assert.Equal(t, authoring.SectionDrafting, got.Moves[0].To)
	var forced []string
	rows, err := admin(t).Query(context.Background(), `SELECT payload->>'kind' FROM evidence_log WHERE chain_key = $1 AND entry_type = 'ReviewForced' ORDER BY seq`, e.tender)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var kind string
		require.NoError(t, rows.Scan(&kind))
		forced = append(forced, kind)
	}
	assert.Equal(t, []string{svcauth.KindEngineInitiated, svcauth.KindForceBack}, forced, "the request still appends its own ReviewForced with its kind")
}

func TestReopenWhoseEventAlignedTheDeliverableFirstAnswersTheMoves(t *testing.T) {
	e := newReviewEnv(t)
	scope, version := e.prepared(t)
	_, _, err := e.outcome(e.reviewer, "approve", scope, version, authoring.TierReview, true)
	require.NoError(t, err)
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	ran := e.engineEventAligns(t, "Eng/Prep")

	got, _, err := e.svc.ForceBack(e.ctx, e.id, &write.Key{Value: "ro-race", Fingerprint: "f"}, e.tender, e.deliverable, "Reopen.", e.recordVersion(t), true)

	require.NoError(t, err)
	require.True(t, *ran)
	assert.Equal(t, authoring.DeliverableInPreparation, got.State)
	assert.NotEmpty(t, got.Moves)
}

// approvedAfterApproval is an Approved Deliverable that went through its review and approve tiers.
func approvedAfterApproval(t *testing.T) *reviewEnv {
	t.Helper()
	e, d := awaitingApproval(t)
	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		_, err := e.svc.Approved(ctx, e.approver, d)
		return err
	}))
	require.Equal(t, "approved", authoringForceState(t, e))
	e.engine.steps = nil // the approve step is completed, so no step of the Deliverable is live
	return e
}

// authoringReopenLadder has the fake engine step back one node of nodes at each force-back, and the events of the first
// events calls reach the inbox handler before the request's transaction.
type authoringReopenLadder struct {
	portlc.StepActions
	t      *testing.T
	e      *reviewEnv
	nodes  []string
	events int
	calls  int
}

func (s *authoringReopenLadder) ForceBack(ctx context.Context, caller identity.Identity, inst portlc.InstanceView, key string) error {
	node := s.nodes[s.calls]
	s.e.engine.afterForce = []portlc.Step{s.e.step(node, s.e.preparator.UserID)}
	s.e.engine.onForceBack = nil
	if s.calls < s.events {
		s.e.engineEventAligns(s.t, node)
	}
	s.calls++
	return s.StepActions.ForceBack(ctx, caller, inst, key)
}

func (e *reviewEnv) forcedKinds(t *testing.T) []string {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT payload->>'kind' FROM evidence_log WHERE chain_key = $1 AND entry_type = 'ReviewForced' ORDER BY seq`, e.tender)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var kind string
		require.NoError(t, rows.Scan(&kind))
		out = append(out, kind)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestReopenWhoseEarlierEventsMovedTheDeliverableReachesPreparation(t *testing.T) {
	cases := []struct {
		name   string
		events int
	}{
		{"the first call's event left it Awaiting approval", 1},
		{"the second call's event left it In review", 2},
		{"the last call's event left it In preparation", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := approvedAfterApproval(t)
			ladder := &authoringReopenLadder{StepActions: e.engine, t: t, e: e, nodes: []string{"Eng/Approve", "Eng/Review", "Eng/Prep"}, events: tc.events}
			d := e.deps
			d.Steps = ladder

			got, _, err := svcauth.New(d).ForceBack(e.ctx, e.id, &write.Key{Value: "ro", Fingerprint: "f"}, e.tender, e.deliverable, "Reopen.", e.recordVersion(t), true)

			require.NoError(t, err, "the events of the reopening's own calls are no conflict (§7.3.12 step 9)")
			assert.Equal(t, 3, ladder.calls)
			assert.Equal(t, authoring.DeliverableInPreparation, got.State)
			assert.Equal(t, "in_preparation", authoringForceState(t, e))
			require.Len(t, got.Moves, 2)
			for _, m := range got.Moves {
				require.NotNil(t, m.From)
				assert.Equal(t, authoring.SectionApproved, *m.From, "the moves are those from the Sections read before the first call")
				assert.Equal(t, authoring.SectionDrafting, m.To)
			}
			kinds := append(slices.Repeat([]string{svcauth.KindEngineInitiated}, tc.events), svcauth.KindReopen)
			assert.Equal(t, kinds, e.forcedKinds(t), "each event reached the handler before the request's transaction")
		})
	}
}

func TestReopenWithAnotherChangeUnderTheLockStaysAConflict(t *testing.T) {
	e := approvedAfterApproval(t)
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	e.engine.onForceBack = func() {
		_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET record_version = record_version + 1 WHERE id = $1`, e.deliverable)
		require.NoError(t, err)
	}

	_, _, err := e.svc.ForceBack(e.ctx, e.id, &write.Key{Value: "ro", Fingerprint: "f"}, e.tender, e.deliverable, "Reopen.", e.recordVersion(t), true)

	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	assert.Equal(t, "approved", authoringForceState(t, e))
}

func TestForceBackFromApprovedLandsAtTheStepThatIsLiveAgain(t *testing.T) {
	cases := []struct {
		name string
		node string
		want authoring.DeliverableState
	}{
		{"the approve step", "Eng/Approve", authoring.DeliverableAwaitingApproval},
		{"the review step", "Eng/Review", authoring.DeliverableInReview},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := approvedAfterApproval(t)
			e.engine.afterForce = []portlc.Step{e.step(tc.node, e.preparator.UserID)}

			got, _, err := e.svc.ForceBack(e.ctx, e.id, &write.Key{Value: "fb", Fingerprint: "f"}, e.tender, e.deliverable, "Wrong.", e.recordVersion(t), false)

			require.NoError(t, err)
			assert.Equal(t, tc.want, got.State)
			assert.Equal(t, string(tc.want), authoringForceState(t, e), "the database takes the move")
		})
	}
}

func TestEngineForceRouteToTheApproveStepAlignsAnApprovedDeliverable(t *testing.T) {
	e := approvedAfterApproval(t)

	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		return e.svc.AlignFromEngine(ctx, e.id.TenantID, e.tender, e.stage, []string{"Eng/Approve"}, uuid.Nil)
	}))

	assert.Equal(t, "awaiting_approval", authoringForceState(t, e))
}

func TestAlignmentPassMovesAnApprovedDeliverableBackToItsLiveStep(t *testing.T) {
	e := approvedAfterApproval(t)
	leaseAlignmentsAwayFrom(t, e.id.TenantID)
	loop := tenantPool(t, postgres.RoleLoop)
	store := pgauth.NewStore(loop)
	e.engine.instanceLive = []string{"Eng/Approve"}
	svc := svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(loop), Store: ownAlignment{Store: store, tenant: e.id.TenantID}, Reads: store,
		Tenders: svclc.NewLockGate(pglc.NewStore(loop)), Engine: e.engine, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(loop), nil, nil, pgevidence.NewLog()),
	})

	n, err := svc.AlignmentPass(context.Background(), 50, time.Hour)

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, "awaiting_approval", authoringForceState(t, e))
	assert.Zero(t, authoringForceCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND actor_kind = 'person'
		AND actor_subject_id = '00000000-0000-0000-0000-000000000000'`, e.tender), "the job's entries name the job, not a person with no id")
	assert.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'DeliverableMoved'
		AND actor_sub_at_time = 'tender-service/authoring_alignment'`, e.tender))
}

func TestForceBackWithAnotherChangeUnderTheLockStaysAConflict(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	e.engine.onForceBack = func() {
		_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET record_version = record_version + 1 WHERE id = $1`, e.deliverable)
		require.NoError(t, err)
	}

	_, _, err := e.svc.ForceBack(e.ctx, e.id, &write.Key{Value: "fb-other", Fingerprint: "f"}, e.tender, e.deliverable, "Scope was wrong.", e.recordVersion(t), false)

	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "a version that differs while the Deliverable is not where the move puts it stays a conflict")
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

	// A move that lands on no step of the Deliverable answers REOPEN_NOT_POSSIBLE and leaves it Approved.
	e.writes.WithWaiter(func(context.Context, time.Duration) error { return nil })
	e.engine.afterForce = []portlc.Step{e.step("Eng/Elsewhere", e.reviewer.UserID)}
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

// authoringForceSteps counts the step actions the force-back route makes and fails the nth read of the instance.
type authoringForceSteps struct {
	portlc.StepActions
	mu       sync.Mutex
	forces   int
	views    int
	failView int
	// forceErr answers a force-back that never reaches the engine.
	forceErr error
}

func (s *authoringForceSteps) ForceBack(ctx context.Context, caller identity.Identity, inst portlc.InstanceView, key string) error {
	s.mu.Lock()
	s.forces++
	unsent := s.forceErr
	s.mu.Unlock()
	if unsent != nil {
		return unsent
	}
	return s.StepActions.ForceBack(ctx, caller, inst, key)
}

func (s *authoringForceSteps) InstanceView(ctx context.Context, caller identity.Identity, instanceID uuid.UUID) (portlc.InstanceView, error) {
	s.mu.Lock()
	s.views++
	fail := s.views == s.failView
	s.mu.Unlock()
	if fail {
		return portlc.InstanceView{}, &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	}
	return s.StepActions.InstanceView(ctx, caller, instanceID)
}

func (s *authoringForceSteps) forceCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.forces
}

// authoringForceCrypto is an encryption peer that cannot be reached.
type authoringForceCrypto struct{ port.Encrypter }

func (authoringForceCrypto) Encrypt(context.Context, uuid.UUID, string, uuid.UUID, []byte) (string, error) {
	return "", errcode.New(errcode.EncryptionUnavailable, "")
}

// authoringForceAPI is the real router over the Authoring service rebuilt on the environment's dependencies, changed by mutate.
func authoringForceAPI(t *testing.T, e *reviewEnv, mutate func(*svcauth.Deps)) *httpAPI {
	t.Helper()
	d := e.deps
	if mutate != nil {
		mutate(&d)
	}
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))
}

func authoringForcePath(e *reviewEnv, deliverable uuid.UUID) string {
	return "/api/v1/tenders/" + e.tender.String() + "/deliverables/" + deliverable.String() + "/force-back"
}

func authoringForceExec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func authoringForceCount(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func authoringForceRV(t *testing.T, e *reviewEnv) int64 {
	t.Helper()
	var rv int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT record_version FROM deliverable WHERE id = $1`, e.deliverable).Scan(&rv))
	return rv
}

func authoringForceState(t *testing.T, e *reviewEnv) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, e.deliverable).Scan(&s))
	return s
}

func authoringForceKeys(t *testing.T, e *reviewEnv) int {
	t.Helper()
	return authoringForceCount(t, `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1`, e.id.TenantID)
}

func authoringForceBody(rv int64) map[string]any {
	return map[string]any{"reason": "Scope was wrong.", "record_version": rv}
}

// authoringForceGate is the Tender gate of the environment over a grant source of the test's own.
func authoringForceGate(t *testing.T, e *reviewEnv, grants *mocks.MockGrants) svclc.Gate {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	depts := mocks.NewMockSystemDepartments(gomock.NewController(t))
	depts.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	store := pglc.NewStore(pool)
	return svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
}

// authoringForceRecorded checks that a force-back or reopening stored the moves it answered, and recorded them with the
// reason's hash in both entries and in the changed event (§7.3.12 steps 6 to 8).
func authoringForceRecorded(t *testing.T, e *reviewEnv, answered []any, from, to, kind, cause string) {
	t.Helper()
	require.NotEmpty(t, answered)
	var sections []any
	for _, m := range answered {
		move := m.(map[string]any)
		var state string
		var tier int
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, tier_reached FROM section WHERE id = $1`,
			uuid.MustParse(move["section_id"].(string))).Scan(&state, &tier))
		assert.Equal(t, move["to_state"], state)
		assert.EqualValues(t, move["tier_reached"], tier)
		sections = append(sections, move["section_id"])
	}
	forced := authoringIssueJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'ReviewForced'`, e.tender)
	require.Len(t, forced, 1)
	assert.Subset(t, forced[0], map[string]any{"deliverable_id": e.deliverable.String(), "kind": kind, "from_state": from, "to_state": to})
	moves, _ := forced[0]["moves"].([]any)
	require.Len(t, moves, len(answered))
	for _, m := range moves {
		assert.Contains(t, sections, m.(map[string]any)["section_id"])
		assert.Contains(t, m, "from_state")
		assert.Contains(t, m, "to_state")
		assert.Contains(t, m, "tier_reached")
	}
	moved := authoringIssueJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'DeliverableMoved'
		AND payload ->> 'cause' = $2`, e.tender, cause)
	require.Len(t, moved, 1)
	assert.Subset(t, moved[0], map[string]any{"from_state": from, "to_state": to})
	assert.ElementsMatch(t, sections, moved[0]["section_ids"])
	assert.Len(t, forced[0]["reason_hash"], 64)
	changed := authoringIssueJSONRows(t, `SELECT (payload::jsonb -> 'data')::text FROM outbox_events WHERE ordering_key = $1
		AND event_type = 'TenderDeliverableChanged' ORDER BY ordering_seq DESC LIMIT 1`, e.tender.String())
	require.Len(t, changed, 1)
	assert.Equal(t, to, changed[0]["state"])
}

func TestForceBackRoute_ForceableState_LandsTheDeliverableAtTheLiveStep(t *testing.T) {
	cases := []struct {
		name      string
		build     func(t *testing.T) *reviewEnv
		voided    bool
		node      string
		from, to  string
		sectionTo string
	}{
		{"an in-review Deliverable", func(t *testing.T) *reviewEnv {
			e := newReviewEnv(t)
			e.prepared(t)
			return e
		}, false, "Eng/Prep", "in_review", "in_preparation", "drafting"},
		{"an awaiting-approval Deliverable", func(t *testing.T) *reviewEnv {
			e, _ := awaitingApproval(t)
			return e
		}, false, "Eng/Prep", "awaiting_approval", "in_preparation", "drafting"},
		{"an awaiting-approval Deliverable that lands at Review", func(t *testing.T) *reviewEnv {
			e, _ := awaitingApproval(t)
			return e
		}, false, "Eng/Review", "awaiting_approval", "in_review", "in_review"},
		{"an approved Deliverable with a rendered artifact", func(t *testing.T) *reviewEnv {
			e, d := awaitingApproval(t)
			require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
				_, err := e.svc.Approved(ctx, e.approver, d)
				return err
			}))
			require.Equal(t, "approved", authoringForceState(t, e))
			require.Positive(t, authoringForceCount(t, `SELECT count(*) FROM artifact WHERE deliverable_id = $1 AND state = 'rendered'`, e.deliverable))
			return e
		}, true, "Eng/Prep", "approved", "in_preparation", "drafting"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.build(t)
			e.engine.afterForce = []portlc.Step{e.step(tc.node, e.preparator.UserID)}
			rv := authoringForceRV(t, e)

			got := authoringForceAPI(t, e, nil).keyed(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), authoringForceBody(rv)).
				ok(t, http.StatusOK).JSON(t)

			assert.Equal(t, tc.to, got["state"], "the state of the live step (§7.3.12 step 4)")
			assert.Greater(t, got["record_version"], float64(rv), "the move bumps the record version")
			assert.NotContains(t, got, "section_counts")
			moves, _ := got["section_moves"].([]any)
			require.NotEmpty(t, moves, "a Section above the step returns below it (§7.3.12 step 6)")
			for _, m := range moves {
				assert.Equal(t, tc.sectionTo, m.(map[string]any)["to_state"])
			}
			assert.Equal(t, tc.to, authoringForceState(t, e))
			authoringForceRecorded(t, e, moves, tc.from, tc.to, "force_back", "forced_back")
			if tc.voided {
				assert.Equal(t, true, got["artifact_voided"])
				assert.Zero(t, authoringForceCount(t, `SELECT count(*) FROM artifact WHERE deliverable_id = $1 AND state = 'rendered'`, e.deliverable),
					"the rendered artifact is voided (§7.3.12 step 7)")
				assert.Positive(t, authoringForceCount(t, `SELECT count(*) FROM artifact WHERE deliverable_id = $1 AND state = 'voided'`, e.deliverable))
			}
		})
	}
}

func TestForceBackRoute_TakeoverOfAForceBackThatNeverReachedTheEngine_SendsItAgain(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	steps := &authoringForceSteps{StepActions: e.engine, forceErr: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}}
	api := authoringForceAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })
	path, body := authoringForcePath(e, e.deliverable), authoringForceBody(authoringForceRV(t, e))
	api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", "unsent-force").refused(t, http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE")
	steps.forceErr = nil
	authoringForceExec(t, `UPDATE idempotency_key SET lease_until = to_timestamp(0) WHERE tenant_id = $1 AND idempotency_key = 'unsent-force'`, e.id.TenantID)

	got := api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", "unsent-force").ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "in_preparation", got["state"], "the step the engine never got is sent again (§7.3.12)")
	assert.Equal(t, 2, steps.forceCalls())
}

func TestForceBackRoute_NoSectionAboveTheStep_AnswersEmptyArraysNotNull(t *testing.T) {
	e := newReviewEnv(t)
	authoringForceExec(t, `UPDATE deliverable SET state = 'in_preparation', contributing_department_ids = '{}' WHERE id = $1`, e.deliverable)
	authoringForceExec(t, `UPDATE deliverable SET state = 'in_review' WHERE id = $1`, e.deliverable)
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}

	got := authoringForceAPI(t, e, nil).keyed(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), authoringForceBody(authoringForceRV(t, e))).
		ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, []any{}, got["section_moves"], "no Section sits above the step, so nothing moves")
	assert.Equal(t, []any{}, got["contributing_department_ids"], "the Deliverable has no contributing department")
	assert.Equal(t, "in_preparation", got["state"])
}

func TestForceBackRoute_Refused_AnswersTheProblemAndChangesNothing(t *testing.T) {
	type request struct {
		caller      identity.Identity
		deliverable uuid.UUID
	}
	cases := []struct {
		name    string
		status  int
		code    string
		arrange func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request
	}{
		{"a caller without the Tender Admin role", http.StatusForbidden, "ROLE_INSUFFICIENT", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			return request{e.preparator, e.deliverable}
		}},
		{"a Tender Admin with a grant below edit on a restricted Tender", http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT", func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request {
			authoringForceExec(t, `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			grants := mocks.NewMockGrants(gomock.NewController(t))
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, true).Return(access.Grant{Level: access.LevelView}, nil)
			d.Tenders = authoringForceGate(t, e, grants)
			return request{e.id, e.deliverable}
		}},
		{"a closed Tender", http.StatusConflict, "TENDER_CLOSED", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			authoringForceExec(t, `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, e.tender)
			return request{e.id, e.deliverable}
		}},
		{"a closed Tender and an unknown Deliverable", http.StatusConflict, "TENDER_CLOSED", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			authoringForceExec(t, `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, e.tender)
			return request{e.id, uuid.New()}
		}},
		{"a Tender on hold", http.StatusConflict, "TENDER_ON_HOLD", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			authoringForceExec(t, `UPDATE tender SET state = 'on_hold' WHERE id = $1`, e.tender)
			return request{e.id, e.deliverable}
		}},
		{"an In preparation Deliverable", http.StatusConflict, "DELIVERABLE_STATE_CONFLICT", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			authoringForceExec(t, `UPDATE deliverable SET state = 'in_preparation' WHERE id = $1`, e.deliverable)
			return request{e.id, e.deliverable}
		}},
		{"an abandoned Deliverable", http.StatusConflict, "DELIVERABLE_STATE_CONFLICT", func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
			authoringForceExec(t, `UPDATE deliverable SET state = 'abandoned' WHERE id = $1`, e.deliverable)
			return request{e.id, e.deliverable}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReviewEnv(t)
			e.prepared(t)
			e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
			steps := &authoringForceSteps{StepActions: e.engine}
			d := e.deps
			d.Steps = steps
			req := tc.arrange(t, e, &d)
			stateBefore, keysBefore, engineBefore, entriesBefore := authoringForceState(t, e), authoringForceKeys(t, e), e.engine.state(), len(entryTypes(t, e.tender))
			api := authoringForceAPI(t, e, func(out *svcauth.Deps) { *out = d })

			api.keyed(req.caller, http.MethodPost, authoringForcePath(e, req.deliverable), authoringForceBody(authoringForceRV(t, e))).refused(t, tc.status, tc.code)

			assert.Zero(t, steps.forceCalls(), "the engine's step is not moved")
			assert.Equal(t, engineBefore, e.engine.state())
			assert.Equal(t, keysBefore, authoringForceKeys(t, e), "no key is claimed")
			assert.Equal(t, stateBefore, authoringForceState(t, e))
			assert.Len(t, entryTypes(t, e.tender), entriesBefore, "no evidence entry is written")
		})
	}
}

func TestForceBackRoute_EngineMovedButTheFollowUpReadFails_RetryAfterTheLeaseFinishesWithoutForcingAgain(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	// The reads of the instance are the one before the move (1), the follow-up (2) and the retry's two (3, 4).
	steps := &authoringForceSteps{StepActions: e.engine, failView: 2}
	api := authoringForceAPI(t, e, func(d *svcauth.Deps) {
		d.Steps = steps
		d.Lease = time.Nanosecond
	})
	key := uuid.NewString()
	body := authoringForceBody(authoringForceRV(t, e))

	api.do(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), body, "Idempotency-Key", key).
		refused(t, http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE")
	assert.Equal(t, 1, steps.forceCalls(), "the engine's step has moved")
	assert.Equal(t, "in_review", authoringForceState(t, e), "no change to the Deliverable is committed")
	assert.NotContains(t, entryTypes(t, e.tender), "ReviewForced")

	got := api.do(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "in_preparation", got["state"])
	assert.Equal(t, 1, steps.forceCalls(), "the retry takes the key over and does not force the step again (§10.3 rule 7)")
	assert.Equal(t, 4, steps.views, "every read of the instance was made")
}

func TestForceBackRoute_LiveStepDoesNotAlign_AnswersMisalignedAndRecordsTheFailure(t *testing.T) {
	cases := []struct {
		name string
		live string
	}{
		{"a live step at no node of the Deliverable", "Eng/Elsewhere"},
		{"a landing the Deliverable's state does not allow", "Eng/Review"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newReviewEnv(t)
			e.prepared(t)
			e.engine.afterForce = []portlc.Step{e.step(tc.live, e.reviewer.UserID)}
			steps := &authoringForceSteps{StepActions: e.engine}
			api := authoringForceAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })

			api.keyed(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), authoringForceBody(authoringForceRV(t, e))).
				refused(t, http.StatusConflict, "DELIVERABLE_STEP_MISALIGNED")

			assert.Equal(t, 1, steps.forceCalls(), "the engine's step has already moved")
			assert.Equal(t, "in_review", authoringForceState(t, e), "the Deliverable is left as it was")
			assert.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1 AND operation = 'force_back_unaligned'
				AND subject_id = $2 AND error_code = 'DELIVERABLE_STEP_MISALIGNED'`, e.id.TenantID, e.deliverable), "a terminal failure is recorded (§7.3.12 step 4)")
		})
	}
}

func TestForceBackRoute_RepeatOfARefusedKey_AnswersTheSameRefusalWithoutForcingAgain(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Eng/Elsewhere", e.preparator.UserID)}
	steps := &authoringForceSteps{StepActions: e.engine}
	api := authoringForceAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })
	key := uuid.NewString()
	body := authoringForceBody(authoringForceRV(t, e))

	first := api.do(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), body, "Idempotency-Key", key)
	first.refused(t, http.StatusConflict, "DELIVERABLE_STEP_MISALIGNED")
	again := api.do(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), body, "Idempotency-Key", key)

	again.refused(t, http.StatusConflict, "DELIVERABLE_STEP_MISALIGNED")
	assert.Equal(t, 1, steps.forceCalls(), "the stored refusal answers the repeat (§10.3 rule 8)")
	assert.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1 AND operation = 'force_back_unaligned'`, e.id.TenantID),
		"the repeat records no second failure")
}

func TestForceBackRoute_EncryptionPeerFailsSealingTheReason_AnswersUnavailableBeforeAnythingMoves(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	steps := &authoringForceSteps{StepActions: e.engine}
	api := authoringForceAPI(t, e, func(d *svcauth.Deps) {
		d.Steps = steps
		d.Crypto = authoringForceCrypto{Encrypter: d.Crypto}
	})
	keysBefore, engineBefore := authoringForceKeys(t, e), e.engine.state()

	api.keyed(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), authoringForceBody(authoringForceRV(t, e))).
		refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")

	assert.Zero(t, steps.forceCalls(), "the engine's step is not moved")
	assert.Equal(t, engineBefore, e.engine.state())
	assert.Equal(t, keysBefore, authoringForceKeys(t, e), "the failure comes before the key is claimed")
	assert.Equal(t, "in_review", authoringForceState(t, e))
}

func TestForceBackRoute_DatabaseFailsInTheEffect_Answers500AndRollsEveryWriteBack(t *testing.T) {
	e := newReviewEnv(t)
	e.prepared(t)
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	f := newArmedFaults(t)
	api := authoringForceAPI(t, e, func(d *svcauth.Deps) { *d = faultyAuthoringDeps(f, *d) })
	rv := authoringForceRV(t, e)
	effect := []string{"Tenders.Lock", "Store.LockDeliverable", "Store.LockSections", "Store.MoveSection", "Artifacts.Void", "Store.MoveDeliverable",
		"Evidence.Append", "Outbox.Enqueue"}
	before := tenantRows(t, e.id.TenantID)

	var failed []string
	for call := 1; ; call++ {
		require.LessOrEqual(t, call, 100, "the request made more than 100 dependency calls")
		f.arm(call)
		resp := api.keyed(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), authoringForceBody(rv))
		name, fired := f.result()
		f.arm(0)
		if !fired {
			resp.ok(t, http.StatusOK)
			break
		}
		if !slices.Contains(effect, name) {
			continue
		}
		failed = append(failed, name)
		resp.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
		after := tenantRows(t, e.id.TenantID)
		for table, digest := range before {
			assert.Equal(t, digest, after[table], "a failed %s leaves nothing written to %s", name, table)
		}
	}
	for _, name := range effect {
		assert.Contains(t, failed, name, "the effect calls %s", name)
	}
}

// authoringReopenSteps counts the step actions of the reopen route, can fail the force-back with forceErr and the
// nth read of the instance.
type authoringReopenSteps struct {
	portlc.StepActions
	mu       sync.Mutex
	forces   int
	views    int
	failView int
	forceErr error
}

func (s *authoringReopenSteps) ForceBack(ctx context.Context, caller identity.Identity, inst portlc.InstanceView, key string) error {
	s.mu.Lock()
	s.forces++
	err := s.forceErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.StepActions.ForceBack(ctx, caller, inst, key)
}

func (s *authoringReopenSteps) InstanceView(ctx context.Context, caller identity.Identity, instanceID uuid.UUID) (portlc.InstanceView, error) {
	s.mu.Lock()
	s.views++
	fail := s.views == s.failView
	s.mu.Unlock()
	if fail {
		return portlc.InstanceView{}, &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	}
	return s.StepActions.InstanceView(ctx, caller, instanceID)
}

func (s *authoringReopenSteps) counts() (forces, views int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.forces, s.views
}

// authoringReopenEvidence fails the first append after fail is set.
type authoringReopenEvidence struct {
	port.EvidenceLog
	mu     sync.Mutex
	fail   bool
	failed int
}

func (l *authoringReopenEvidence) Append(ctx context.Context, d evidence.Draft) (evidence.Entry, error) {
	l.mu.Lock()
	fail := l.fail
	if fail {
		l.fail = false
		l.failed++
	}
	l.mu.Unlock()
	if fail {
		return evidence.Entry{}, fmt.Errorf("injected evidence failure")
	}
	return l.EvidenceLog.Append(ctx, d)
}

// authoringReopenOutbox fails every enqueue.
type authoringReopenOutbox struct{ port.Outbox }

func (authoringReopenOutbox) Enqueue(context.Context, ...port.Event) error {
	return fmt.Errorf("injected outbox failure")
}

// authoringReopenStore runs beforeLock just before the Deliverable's row lock is taken.
type authoringReopenStore struct {
	portauth.Store
	beforeLock func()
}

func (s authoringReopenStore) LockDeliverable(ctx context.Context, tenantID, tenderID, deliverableID uuid.UUID) (authoring.Deliverable, error) {
	s.beforeLock()
	return s.Store.LockDeliverable(ctx, tenantID, tenderID, deliverableID)
}

// authoringReopenEnv is an environment whose Deliverable is in the state, with the engine ready to hold the prepare
// step after a force-back.
func authoringReopenEnv(t *testing.T, state string) *reviewEnv {
	t.Helper()
	var e *reviewEnv
	if state == "awaiting_approval" {
		e, _ = awaitingApproval(t)
	} else {
		e = newReviewEnv(t)
		scope, version := e.prepared(t)
		switch state {
		case "approved":
			_, _, err := e.outcome(e.reviewer, "approve", scope, version, authoring.TierReview, true)
			require.NoError(t, err)
		case "in_review":
		default:
			authoringForceExec(t, `UPDATE deliverable SET state = $2::deliverable_state WHERE id = $1`, e.deliverable, state)
		}
	}
	require.Equal(t, state, authoringForceState(t, e))
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	return e
}

func authoringReopenPath(tender, deliverable uuid.UUID) string {
	return "/api/v1/tenders/" + tender.String() + "/deliverables/" + deliverable.String() + "/reopen"
}

// authoringReopenChanged counts the TenderDeliverableChanged events the Tender has queued.
func authoringReopenChanged(t *testing.T, e *reviewEnv) int {
	t.Helper()
	n := 0
	for _, typ := range outboxTypes(t, e.tender.String()) {
		if typ == authoring.EventDeliverableChanged {
			n++
		}
	}
	return n
}

func TestReopenRoute_ApprovedDeliverable_LandsAtPrepareAndEnqueuesOneChangedEvent(t *testing.T) {
	e, d := awaitingApproval(t)
	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		_, err := e.svc.Approved(ctx, e.approver, d)
		return err
	}))
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	// Sections that reached no tier: the reopening leaves them as they are.
	untouched := map[string]uuid.UUID{"not_started": uuid.New(), "abandoned": uuid.New()}
	for state, id := range untouched {
		position := 90
		if state == "abandoned" {
			position = 91
		}
		authoringForceExec(t, `INSERT INTO section (id, tenant_id, deliverable_id, tender_id, position, title, tiers, state)
			VALUES ($1, $2, $3, $4, $5, 'Extra', '{1,2}', 'not_started')`, id, e.id.TenantID, e.deliverable, e.tender, position)
		if state == "abandoned" {
			authoringForceExec(t, `UPDATE section SET state = 'abandoned' WHERE id = $1`, id)
		}
	}
	rv := authoringForceRV(t, e)
	eventsBefore := authoringReopenChanged(t, e)
	require.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM artifact WHERE deliverable_id = $1 AND state = 'rendered'`, e.deliverable))

	got := authoringForceAPI(t, e, nil).keyed(e.id, http.MethodPost, authoringReopenPath(e.tender, e.deliverable), authoringForceBody(rv)).
		ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "in_preparation", got["state"], "the prepare node is live (§7.3.12 step 4)")
	assert.Equal(t, "in_preparation", authoringForceState(t, e))
	assert.Equal(t, eventsBefore+1, authoringReopenChanged(t, e), "one TenderDeliverableChanged event is queued by the move")
	assert.Equal(t, true, got["artifact_voided"])
	assert.Zero(t, authoringForceCount(t, `SELECT count(*) FROM artifact WHERE deliverable_id = $1 AND state = 'rendered'`, e.deliverable))
	moves, _ := got["section_moves"].([]any)
	require.Len(t, moves, 2, "only the Sections that reached a tier move")
	for _, m := range moves {
		assert.Subset(t, m, map[string]any{"action": "reset", "from_state": "approved", "to_state": "drafting", "tier_reached": 0.0})
	}
	for state, id := range untouched {
		assert.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM section WHERE id = $1 AND state::text = '`+state+`' AND tier_reached = 0`, id), state)
	}
	authoringForceRecorded(t, e, moves, "approved", "in_preparation", "reopen", "reopened")
	voided := authoringIssueJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'ArtifactVoided'`, e.tender)
	require.Len(t, voided, 1)
	assert.Equal(t, "reopen", voided[0]["cause"])
}

func TestForceBackRoute_EngineRefusesTheStep_AnswersTheMappedRefusal(t *testing.T) {
	refused := func(code string) error { return &portlc.EngineError{Kind: portlc.EngineRefused, Code: code} }
	cases := []struct {
		name     string
		force    error
		failView bool
		status   int
		code     string
	}{
		{"a caller who is not the assignee", refused("NOT_ASSIGNEE"), false, http.StatusForbidden, "NOT_STEP_HOLDER"},
		{"a task the engine does not have", refused("TASK_NOT_FOUND"), false, http.StatusNotFound, "STEP_NOT_FOUND"},
		{"an instance the engine does not have", refused("INSTANCE_NOT_FOUND"), false, http.StatusNotFound, "STEP_NOT_FOUND"},
		{"an instance that cannot be read", nil, true, http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringReopenEnv(t, "approved")
			steps := &authoringReopenSteps{StepActions: e.engine, forceErr: tc.force}
			if tc.failView {
				steps.failView = 1
			}
			api := authoringForceAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })

			api.keyed(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), authoringForceBody(authoringForceRV(t, e))).
				refused(t, tc.status, tc.code)

			assert.Equal(t, "approved", authoringForceState(t, e))
			assert.NotContains(t, entryTypes(t, e.tender), "ReviewForced")
		})
	}
}

// authoringForceNoInstance answers every Stage as one with no workflow instance.
type authoringForceNoInstance struct{ portauth.Store }

func (s authoringForceNoInstance) StageWorkflow(ctx context.Context, tenantID, stageID uuid.UUID) (uuid.UUID, uuid.UUID, *uuid.UUID, error) {
	workflow, version, _, err := s.Store.StageWorkflow(ctx, tenantID, stageID)
	return workflow, version, nil, err
}

func TestForceBackRoute_StageWithNoInstance_Answers409AndKeepsNoKey(t *testing.T) {
	e := authoringReopenEnv(t, "approved")
	steps := &authoringReopenSteps{StepActions: e.engine}
	api := authoringForceAPI(t, e, func(d *svcauth.Deps) { d.Steps, d.Store = steps, authoringForceNoInstance{d.Store} })
	keys := authoringForceKeys(t, e)

	got := api.keyed(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), authoringForceBody(authoringForceRV(t, e)))

	got.refused(t, http.StatusConflict, "WORKFLOW_STEP_CONFLICT")
	assert.Contains(t, string(got.Body), "the Stage has no workflow instance")
	forces, views := steps.counts()
	assert.Zero(t, forces)
	assert.Zero(t, views)
	assert.Equal(t, keys, authoringForceKeys(t, e))
	assert.Equal(t, "approved", authoringForceState(t, e))
}

func TestReopenRoute_EventCannotBeQueued_RollsTheMoveBack(t *testing.T) {
	e := authoringReopenEnv(t, "approved")
	rv := authoringForceRV(t, e)
	eventsBefore, entriesBefore := authoringReopenChanged(t, e), len(entryTypes(t, e.tender))
	before := tenantRows(t, e.id.TenantID)
	api := authoringForceAPI(t, e, func(d *svcauth.Deps) { d.Outbox = authoringReopenOutbox{Outbox: d.Outbox} })

	api.keyed(e.id, http.MethodPost, authoringReopenPath(e.tender, e.deliverable), authoringForceBody(rv)).
		refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")

	assert.Equal(t, "approved", authoringForceState(t, e), "the state move commits with its event or not at all")
	assert.Equal(t, eventsBefore, authoringReopenChanged(t, e))
	assert.Len(t, entryTypes(t, e.tender), entriesBefore)
	after := tenantRows(t, e.id.TenantID)
	for table, digest := range before {
		assert.Equal(t, digest, after[table], "nothing is left written to %s", table)
	}
}

func TestReopenRoute_Refused_AnswersTheProblemAndChangesNothing(t *testing.T) {
	type request struct {
		caller      identity.Identity
		tender      uuid.UUID
		deliverable uuid.UUID
	}
	cases := []struct {
		name    string
		state   string
		status  int
		code    string
		arrange func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request
	}{
		{name: "a caller without the Tender Admin role", status: http.StatusForbidden, code: "ROLE_INSUFFICIENT",
			arrange: func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
				return request{e.preparator, e.tender, e.deliverable}
			}},
		{name: "a Tender that does not exist", status: http.StatusNotFound, code: "TENDER_NOT_FOUND",
			arrange: func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
				return request{e.id, uuid.New(), e.deliverable}
			}},
		{name: "a Tender Admin with a grant below edit on a restricted Tender", status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT",
			arrange: func(t *testing.T, e *reviewEnv, d *svcauth.Deps) request {
				authoringForceExec(t, `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
				grants := mocks.NewMockGrants(gomock.NewController(t))
				grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, true).Return(access.Grant{Level: access.LevelView}, nil)
				d.Tenders = authoringForceGate(t, e, grants)
				return request{e.id, e.tender, e.deliverable}
			}},
		{name: "a Deliverable id no Deliverable has", status: http.StatusNotFound, code: "DELIVERABLE_NOT_FOUND",
			arrange: func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request { return request{e.id, e.tender, uuid.New()} }},
		{name: "a Deliverable of another Tender", status: http.StatusNotFound, code: "DELIVERABLE_NOT_FOUND",
			arrange: func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
				return request{e.id, e.tender, newReviewEnv(t).deliverable}
			}},
		{name: "a closed Tender", status: http.StatusConflict, code: "TENDER_CLOSED",
			arrange: func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
				authoringForceExec(t, `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, e.tender)
				return request{e.id, e.tender, e.deliverable}
			}},
		{name: "a Tender on hold", status: http.StatusConflict, code: "TENDER_ON_HOLD",
			arrange: func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
				authoringForceExec(t, `UPDATE tender SET state = 'on_hold' WHERE id = $1`, e.tender)
				return request{e.id, e.tender, e.deliverable}
			}},
		{name: "an In preparation Deliverable", state: "in_preparation", status: http.StatusConflict, code: "DELIVERABLE_STATE_CONFLICT"},
		{name: "an In review Deliverable", state: "in_review", status: http.StatusConflict, code: "DELIVERABLE_STATE_CONFLICT"},
		{name: "an Awaiting approval Deliverable", state: "awaiting_approval", status: http.StatusConflict, code: "DELIVERABLE_STATE_CONFLICT"},
		{name: "an abandoned Deliverable", state: "abandoned", status: http.StatusConflict, code: "DELIVERABLE_STATE_CONFLICT"},
		{name: "a Stage with no workflow instance", status: http.StatusConflict, code: "WORKFLOW_STEP_CONFLICT",
			arrange: func(t *testing.T, e *reviewEnv, _ *svcauth.Deps) request {
				asReplica(t, "UPDATE stage SET workflow_instance_id = NULL, engine_applied = NULL WHERE id = '"+e.stage.String()+"'")
				return request{e.id, e.tender, e.deliverable}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := tc.state
			if state == "" {
				state = "approved"
			}
			e := authoringReopenEnv(t, state)
			steps := &authoringReopenSteps{StepActions: e.engine}
			d := e.deps
			d.Steps = steps
			req := request{e.id, e.tender, e.deliverable}
			if tc.arrange != nil {
				req = tc.arrange(t, e, &d)
			}
			engineBefore, keysBefore, entriesBefore, eventsBefore := e.engine.state(), authoringForceKeys(t, e), len(entryTypes(t, e.tender)), authoringReopenChanged(t, e)
			api := authoringForceAPI(t, e, func(out *svcauth.Deps) { *out = d })

			api.keyed(req.caller, http.MethodPost, authoringReopenPath(req.tender, req.deliverable), authoringForceBody(authoringForceRV(t, e))).
				refused(t, tc.status, tc.code)

			forces, _ := steps.counts()
			assert.Zero(t, forces, "the engine's step is not moved")
			assert.Equal(t, engineBefore, e.engine.state())
			assert.Equal(t, keysBefore, authoringForceKeys(t, e), "no key is claimed")
			assert.Equal(t, state, authoringForceState(t, e))
			assert.Len(t, entryTypes(t, e.tender), entriesBefore, "no evidence entry is written")
			assert.Equal(t, eventsBefore, authoringReopenChanged(t, e))
		})
	}
}

func TestReopenRoute_RecordVersion_ComparesEveryVersionBeforeTheEngineMoves(t *testing.T) {
	cases := []struct {
		name    string
		version func(current int64) int64
		status  int
		code    string
	}{
		{"zero is a stale version", func(int64) int64 { return 0 }, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT"},
		{"the current version passes", func(current int64) int64 { return current }, http.StatusOK, ""},
		{"a stale non-zero version conflicts", func(current int64) int64 { return current + 1 }, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringReopenEnv(t, "approved")
			steps := &authoringReopenSteps{StepActions: e.engine}
			current := authoringForceRV(t, e)
			require.NotZero(t, current)

			resp := authoringForceAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps }).
				keyed(e.id, http.MethodPost, authoringReopenPath(e.tender, e.deliverable), authoringForceBody(tc.version(current)))

			forces, _ := steps.counts()
			if tc.code == "" {
				resp.ok(t, tc.status)
				assert.Equal(t, "in_preparation", authoringForceState(t, e))
				assert.Equal(t, 1, forces)
				return
			}
			resp.refused(t, tc.status, tc.code)
			assert.Contains(t, string(resp.Body), `"current_record_version":`+fmt.Sprint(current), "the problem names the current version")
			assert.Zero(t, forces, "a refused request never moves the workflow")
			assert.Equal(t, "approved", authoringForceState(t, e), "the Deliverable is left as it was")
			assert.NotContains(t, entryTypes(t, e.tender), "ReviewForced")
		})
	}
}

func TestForceBackRoute_RecordVersion_ComparesEveryVersionBeforeTheEngineMoves(t *testing.T) {
	cases := []struct {
		name    string
		version func(current int64) int64
	}{
		{"zero is a stale version", func(int64) int64 { return 0 }},
		{"a stale non-zero version", func(current int64) int64 { return current + 1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringReopenEnv(t, "in_review")
			steps := &authoringReopenSteps{StepActions: e.engine}
			current := authoringForceRV(t, e)
			keysBefore, engineBefore := authoringForceKeys(t, e), e.engine.state()

			resp := authoringForceAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps }).
				keyed(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), authoringForceBody(tc.version(current)))

			resp.refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
			assert.Contains(t, string(resp.Body), `"current_record_version":`+fmt.Sprint(current), "the problem names the current version")
			forces, _ := steps.counts()
			assert.Zero(t, forces, "a refused request never moves the workflow")
			assert.Equal(t, engineBefore, e.engine.state())
			assert.Equal(t, keysBefore, authoringForceKeys(t, e), "no key is claimed")
			assert.Equal(t, "in_review", authoringForceState(t, e))
			assert.NotContains(t, entryTypes(t, e.tender), "ReviewForced")
		})
	}
}

func TestForceBackRoute_RecordVersionChangesBeforeTheLock_AnswersConflictFromTheLockedRow(t *testing.T) {
	e := authoringReopenEnv(t, "in_review")
	steps := &authoringReopenSteps{StepActions: e.engine}
	bumped := 0
	api := authoringForceAPI(t, e, func(d *svcauth.Deps) {
		d.Steps = steps
		d.Store = authoringReopenStore{Store: d.Store, beforeLock: func() {
			bumped++
			authoringForceExec(t, `UPDATE deliverable SET profile_version = profile_version || '.1' WHERE id = $1`, e.deliverable)
		}}
	})
	rv := authoringForceRV(t, e)

	resp := api.keyed(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), authoringForceBody(rv))

	resp.refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	assert.Equal(t, 1, bumped, "another writer changed the Deliverable between the first read and the lock")
	assert.Contains(t, string(resp.Body), `"current_record_version":`+fmt.Sprint(authoringForceRV(t, e)))
	assert.Equal(t, "in_review", authoringForceState(t, e))
	assert.NotContains(t, entryTypes(t, e.tender), "ReviewForced")
}

func TestForceBackRoute_DeliverableLeavesTheStateBeforeTheLock_StoresTheMisalignedRefusalAndRecordsTheFailure(t *testing.T) {
	e := authoringReopenEnv(t, "in_review")
	steps := &authoringReopenSteps{StepActions: e.engine}
	moved := 0
	api := authoringForceAPI(t, e, func(d *svcauth.Deps) {
		d.Steps = steps
		d.Store = authoringReopenStore{Store: d.Store, beforeLock: func() {
			moved++
			asReplica(t, `UPDATE deliverable SET state = 'in_preparation' WHERE id = '`+e.deliverable.String()+`'`)
		}}
	})
	key := uuid.NewString()
	body := authoringForceBody(authoringForceRV(t, e))
	failures := func() int {
		return authoringForceCount(t, `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1 AND operation = 'force_back_unaligned'
			AND subject_id = $2 AND error_code = 'DELIVERABLE_STEP_MISALIGNED'`, e.id.TenantID, e.deliverable)
	}

	api.do(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), body, "Idempotency-Key", key).
		refused(t, http.StatusConflict, "DELIVERABLE_STEP_MISALIGNED")

	assert.Equal(t, 1, moved, "the Deliverable changed between the first read and the lock")
	assert.Equal(t, 1, failures(), "the refusal under the lock records the terminal failure (§7.3.12 step 4)")
	assert.Equal(t, "in_preparation", authoringForceState(t, e), "the other writer's state stands")
	assert.NotContains(t, entryTypes(t, e.tender), "ReviewForced")

	api.do(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), body, "Idempotency-Key", key).
		refused(t, http.StatusConflict, "DELIVERABLE_STEP_MISALIGNED")

	forces, _ := steps.counts()
	assert.Equal(t, 1, forces, "the stored refusal answers the repeat (§10.3 rule 8)")
	assert.Equal(t, 1, moved)
	assert.Equal(t, 1, failures(), "the repeat records no second failure")
}

func TestForceBackRoute_ReplayOfAMoveThatVoidedAnArtifact_AnswersArtifactVoided(t *testing.T) {
	e, d := awaitingApproval(t)
	require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
		_, err := e.svc.Approved(ctx, e.approver, d)
		return err
	}))
	require.Positive(t, authoringForceCount(t, `SELECT count(*) FROM artifact WHERE deliverable_id = $1 AND state = 'rendered'`, e.deliverable))
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	api := authoringForceAPI(t, e, nil)
	key := uuid.NewString()
	body := authoringForceBody(authoringForceRV(t, e))

	first := api.do(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	again := api.do(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, true, first["artifact_voided"])
	assert.Equal(t, true, again["artifact_voided"], "a client that lost the first answer still learns the artifact was voided")
	assert.Equal(t, "in_preparation", again["state"])
}

func TestForceBackRoute_ReplayOfAMoveThatVoidedNoArtifact_AnswersArtifactNotVoided(t *testing.T) {
	e := authoringReopenEnv(t, "in_review")
	api := authoringForceAPI(t, e, nil)
	key := uuid.NewString()
	body := authoringForceBody(authoringForceRV(t, e))

	first := api.do(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	again := api.do(e.id, http.MethodPost, authoringForcePath(e, e.deliverable), body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, false, first["artifact_voided"])
	assert.Equal(t, false, again["artifact_voided"])
}

func TestReopenRoute_AdminWithNoUserId_RecordsTheJobAsTheActor(t *testing.T) {
	for _, action := range []string{"reopen", "force-back"} {
		t.Run(action, func(t *testing.T) {
			e := authoringReopenEnv(t, "approved")
			caller := e.id
			caller.UserID = uuid.Nil
			target := "/api/v1/tenders/" + e.tender.String() + "/deliverables/" + e.deliverable.String() + "/" + action

			authoringForceAPI(t, e, nil).keyed(caller, http.MethodPost, target, authoringForceBody(authoringForceRV(t, e))).ok(t, http.StatusOK)

			var kind, sub string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT actor_kind::text, coalesce(actor_sub_at_time, '') FROM evidence_log
				WHERE chain_key = $1 AND entry_type = 'ReviewForced'`, e.tender).Scan(&kind, &sub))
			assert.Equal(t, "system", kind)
			assert.True(t, strings.HasPrefix(sub, "tender-service/"), "the actor is the job built from the request id, got %q", sub)
		})
	}
}

func TestReopenRoute_EngineRefusesTheMove_AnswersTheMappedRefusal(t *testing.T) {
	refusal := func(kind portlc.EngineErrorKind, code string) error {
		return &portlc.EngineError{Kind: kind, Code: code}
	}
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"an engine that has no saved branch to go back to", refusal(portlc.EngineRefused, "FORCE_BACK_NO_SAVED_BRANCH"), http.StatusConflict, "REOPEN_NOT_POSSIBLE"},
		{"an engine that finds no target node", refusal(portlc.EngineRefused, "TARGET_NODE_NOT_FOUND"), http.StatusConflict, "REOPEN_NOT_POSSIBLE"},
		{"an engine whose instance moved", refusal(portlc.EngineRefused, "RECORD_VERSION_CONFLICT"), http.StatusConflict, "WORKFLOW_STEP_CONFLICT"},
		{"an engine that cannot be reached", refusal(portlc.EngineUnavailable, "UNAVAILABLE"), http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE"},
		{"an engine that answers a failure that is no engine answer", fmt.Errorf("connection reset"), http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE"},
		{"an engine that refuses the service's rights", refusal(portlc.EngineForbidden, "FORBIDDEN"), http.StatusInternalServerError, "INTERNAL_ERROR"},
		{"an engine answer the service does not map", refusal(portlc.EngineUnmapped, "SOMETHING_NEW"), http.StatusInternalServerError, "INTERNAL_ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringReopenEnv(t, "approved")
			steps := &authoringReopenSteps{StepActions: e.engine, forceErr: tc.err}
			api := authoringForceAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })

			api.keyed(e.id, http.MethodPost, authoringReopenPath(e.tender, e.deliverable), authoringForceBody(authoringForceRV(t, e))).
				refused(t, tc.status, tc.code)

			forces, _ := steps.counts()
			assert.Equal(t, 1, forces)
			assert.Equal(t, "approved", authoringForceState(t, e))
			assert.NotContains(t, entryTypes(t, e.tender), "ReviewForced")
		})
	}
}

func TestReopenRoute_PrepareStepNotReachedAfterTheMove_AnswersReopenNotPossibleAndRecordsTheFailure(t *testing.T) {
	cases := []struct {
		name   string
		live   string
		forces int
		state  string
	}{
		{"a live step at no node of the Deliverable", "Eng/Elsewhere", 1, "approved"},
		{"a live step at the review node that the engine does not leave", "Eng/Review", 2, "in_review"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringReopenEnv(t, "approved")
			e.writes.WithWaiter(func(context.Context, time.Duration) error { return nil })
			e.engine.afterForce = []portlc.Step{e.step(tc.live, e.reviewer.UserID)}
			steps := &authoringReopenSteps{StepActions: e.engine}
			api := authoringForceAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })

			api.keyed(e.id, http.MethodPost, authoringReopenPath(e.tender, e.deliverable), authoringForceBody(authoringForceRV(t, e))).
				refused(t, http.StatusConflict, "REOPEN_NOT_POSSIBLE")

			forces, _ := steps.counts()
			assert.Equal(t, tc.forces, forces)
			assert.Equal(t, tc.state, authoringForceState(t, e), "the Deliverable takes the state of its live step (§7.3.12 step 5)")
			assert.Equal(t, 1, authoringForceCount(t, `SELECT count(*) FROM terminal_failure WHERE tenant_id = $1 AND operation = 'force_back_unaligned'
				AND subject_id = $2 AND error_code = 'REOPEN_NOT_POSSIBLE'`, e.id.TenantID, e.deliverable))
		})
	}
}

func TestReopenRoute_DeliverableLeftApprovedBeforeTheLock_AnswersMisaligned(t *testing.T) {
	e := authoringReopenEnv(t, "approved")
	steps := &authoringReopenSteps{StepActions: e.engine}
	moved := 0
	api := authoringForceAPI(t, e, func(d *svcauth.Deps) {
		d.Steps = steps
		d.Store = authoringReopenStore{Store: d.Store, beforeLock: func() {
			moved++
			asReplica(t, `UPDATE deliverable SET state = 'in_preparation' WHERE id = '`+e.deliverable.String()+`'`)
		}}
	})

	api.keyed(e.id, http.MethodPost, authoringReopenPath(e.tender, e.deliverable), authoringForceBody(authoringForceRV(t, e))).
		refused(t, http.StatusConflict, "DELIVERABLE_STEP_MISALIGNED")

	assert.Equal(t, 1, moved, "the Deliverable changed between the first read and the lock")
	assert.Equal(t, "in_preparation", authoringForceState(t, e), "the other writer's state stands")
	assert.NotContains(t, entryTypes(t, e.tender), "ReviewForced")
}

func TestReopenRoute_RepeatOfAKey_AnswersTheFirstAnswerWithoutForcingAgain(t *testing.T) {
	cases := []struct {
		name   string
		live   string
		status int
		code   string
	}{
		{"a success", "Eng/Prep", http.StatusOK, ""},
		{"a stored refusal", "Eng/Elsewhere", http.StatusConflict, "REOPEN_NOT_POSSIBLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := authoringReopenEnv(t, "approved")
			e.engine.afterForce = []portlc.Step{e.step(tc.live, e.preparator.UserID)}
			steps := &authoringReopenSteps{StepActions: e.engine}
			api := authoringForceAPI(t, e, func(d *svcauth.Deps) { d.Steps = steps })
			key := uuid.NewString()
			body := authoringForceBody(authoringForceRV(t, e))
			path := authoringReopenPath(e.tender, e.deliverable)
			eventsBefore := authoringReopenChanged(t, e)

			first := api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key)
			again := api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key)

			if tc.code == "" {
				first.ok(t, tc.status)
				assert.Equal(t, "in_preparation", again.ok(t, tc.status).JSON(t)["state"])
				assert.Equal(t, eventsBefore+1, authoringReopenChanged(t, e), "the repeat queues no second event")
			} else {
				first.refused(t, tc.status, tc.code)
				again.refused(t, tc.status, tc.code)
			}
			forces, _ := steps.counts()
			assert.Equal(t, 1, forces, "the stored answer is replayed (§10.3 rule 8)")
		})
	}
}

func TestReopenRoute_EffectFailsAfterTheEngineMoved_RetryWithTheKeySkipsTheForceBack(t *testing.T) {
	e := authoringReopenEnv(t, "approved")
	steps := &authoringReopenSteps{StepActions: e.engine}
	log := &authoringReopenEvidence{EvidenceLog: e.deps.Evidence, fail: true}
	api := authoringForceAPI(t, e, func(d *svcauth.Deps) {
		d.Steps = steps
		d.Evidence = log
		d.Lease = time.Nanosecond
	})
	key := uuid.NewString()
	body := authoringForceBody(authoringForceRV(t, e))
	path := authoringReopenPath(e.tender, e.deliverable)

	api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	forces, _ := steps.counts()
	require.Equal(t, 1, forces, "the engine's step has moved")
	require.Equal(t, 1, log.failed, "the effect failed at its evidence entry")
	assert.Equal(t, "approved", authoringForceState(t, e), "no change to the Deliverable is committed")

	got := api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "in_preparation", got["state"])
	forces, views := steps.counts()
	assert.Equal(t, 1, forces, "the retry takes the key over and does not force the step again (§10.3 rule 7)")
	assert.Equal(t, 4, views, "each attempt reads the instance before; the first reads again until the target arrives, through the empty state")
}

func TestReopenRoute_InstanceReadFailsAfterTheMove_Answers503AndLeavesTheLeaseToExpire(t *testing.T) {
	e := authoringReopenEnv(t, "approved")
	steps := &authoringReopenSteps{StepActions: e.engine, failView: 2}
	api := authoringForceAPI(t, e, func(d *svcauth.Deps) {
		d.Steps = steps
		d.Lease = time.Hour
	})
	key := uuid.NewString()
	body := authoringForceBody(authoringForceRV(t, e))
	path := authoringReopenPath(e.tender, e.deliverable)

	api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key).refused(t, http.StatusServiceUnavailable, "WORKFLOW_ENGINE_UNAVAILABLE")

	forces, _ := steps.counts()
	assert.Equal(t, 1, forces, "the engine's step has moved")
	assert.Equal(t, "approved", authoringForceState(t, e))
	assert.NotContains(t, entryTypes(t, e.tender), "ReviewForced")
	api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key).refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")
	forces, _ = steps.counts()
	assert.Equal(t, 1, forces, "the key's lease is still held, so the repeat does not call the engine")
}

func TestReopenRoute_EncryptionPeerFailsSealingTheReason_AnswersUnavailableBeforeTheEngineMoves(t *testing.T) {
	e := authoringReopenEnv(t, "approved")
	steps := &authoringReopenSteps{StepActions: e.engine}
	api := authoringForceAPI(t, e, func(d *svcauth.Deps) {
		d.Steps = steps
		d.Crypto = authoringForceCrypto{Encrypter: d.Crypto}
	})
	keysBefore, engineBefore := authoringForceKeys(t, e), e.engine.state()

	api.keyed(e.id, http.MethodPost, authoringReopenPath(e.tender, e.deliverable), authoringForceBody(authoringForceRV(t, e))).
		refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")

	forces, _ := steps.counts()
	assert.Zero(t, forces, "the engine's step is not moved")
	assert.Equal(t, engineBefore, e.engine.state())
	assert.Equal(t, keysBefore, authoringForceKeys(t, e), "the failure comes before the key is claimed")
	assert.Equal(t, "approved", authoringForceState(t, e))
}
