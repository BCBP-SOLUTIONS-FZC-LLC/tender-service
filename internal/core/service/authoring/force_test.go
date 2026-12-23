package authoring

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestMovedView(t *testing.T) {
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	instance := uuid.New()
	before := portlc.InstanceView{RecordVersion: 4, LiveNodes: []string{"Eng/Review"}}
	view := func(version int64, nodes ...string) portlc.InstanceView {
		return portlc.InstanceView{ID: instance, RecordVersion: version, LiveNodes: nodes}
	}
	prepLive := func(v portlc.InstanceView) bool { return slices.Contains(v.LiveNodes, "Eng/Prep") }
	run := func(t *testing.T, reads []portlc.InstanceView, repeat bool) (portlc.InstanceView, int, error) {
		steps := lifecyclemocks.NewMockStepActions(gomock.NewController(t))
		var waits []time.Duration
		a := New(Deps{Steps: steps, Writes: noWait(t, &waits)})
		calls := 0
		steps.EXPECT().InstanceView(gomock.Any(), id, instance).DoAndReturn(func(context.Context, identity.Identity, uuid.UUID) (portlc.InstanceView, error) {
			calls++
			return reads[min(calls, len(reads))-1], nil
		}).AnyTimes()
		got, err := a.movedView(context.Background(), id, instance, before, prepLive, repeat)
		return got, calls, err
	}

	t.Run("waits through the empty state between the steps of the move", func(t *testing.T) {
		got, calls, err := run(t, []portlc.InstanceView{view(4, "Eng/Review"), view(4), view(5, "Eng/Prep")}, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"Eng/Prep"}, got.LiveNodes, "the empty read is no arrival (§7.3.12 step 3)")
		assert.Equal(t, 3, calls)
	})
	t.Run("waits through a version another branch raised while the old node is still live", func(t *testing.T) {
		got, calls, err := run(t, []portlc.InstanceView{view(5, "Eng/Review"), view(5, "Eng/Review"), view(6, "Eng/Prep")}, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"Eng/Prep"}, got.LiveNodes)
		assert.Equal(t, 3, calls)
	})
	t.Run("goes on with the last read when it changed and the node never arrived", func(t *testing.T) {
		got, _, err := run(t, []portlc.InstanceView{view(4, "Eng/Review"), view(4)}, false)
		require.NoError(t, err)
		assert.Empty(t, got.LiveNodes, "the caller answers it as misaligned")
	})
	t.Run("answers engine unavailable when nothing changed at all", func(t *testing.T) {
		_, _, err := run(t, []portlc.InstanceView{view(4, "Eng/Review")}, false)
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.WorkflowEngineUnavailable, e.Code)
	})
	t.Run("a repeat after the lease reads until the arrival and then takes the last read at the bound", func(t *testing.T) {
		got, calls, err := run(t, []portlc.InstanceView{view(4), view(5, "Eng/Prep")}, true)
		require.NoError(t, err)
		assert.Equal(t, []string{"Eng/Prep"}, got.LiveNodes)
		assert.Equal(t, 2, calls)
		got, _, err = run(t, []portlc.InstanceView{view(4, "Eng/Review")}, true)
		require.NoError(t, err, "an unchanged instance goes on too, which the caller answers as misaligned")
		assert.Equal(t, []string{"Eng/Review"}, got.LiveNodes)
	})
	t.Run("a failed read maps as a step action", func(t *testing.T) {
		steps := lifecyclemocks.NewMockStepActions(gomock.NewController(t))
		a := New(Deps{Steps: steps, Writes: noWait(t, new([]time.Duration))})
		steps.EXPECT().InstanceView(gomock.Any(), id, instance).Return(portlc.InstanceView{}, &portlc.EngineError{Code: "INSTANCE_NOT_FOUND"})
		_, err := a.movedView(context.Background(), id, instance, before, prepLive, false)
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.StepNotFound, e.Code)
	})
}

// reopenKeys is an idempotency store holding the one key of a test.
type reopenKeys struct {
	port.IdempotencyStore
	rec *idempotency.Record
}

func (k *reopenKeys) Claim(_ context.Context, _ uuid.UUID, _, fingerprint string, lease *time.Time) (*idempotency.Record, error) {
	if k.rec == nil {
		k.rec = &idempotency.Record{Fingerprint: fingerprint, LeaseUntil: lease}
		return nil, nil
	}
	rec := *k.rec
	return &rec, nil
}

func (k *reopenKeys) TakeOver(_ context.Context, _ uuid.UUID, _ string, lease time.Time) error {
	k.rec.LeaseUntil = &lease
	return nil
}

func (k *reopenKeys) Complete(_ context.Context, _ uuid.UUID, _ string, res idempotency.Result) error {
	k.rec.Result = &res
	return nil
}

func (k *reopenKeys) Lookup(context.Context, uuid.UUID, string) (*idempotency.Record, error) {
	return k.rec, nil
}

func (k *reopenKeys) SetPending(_ context.Context, _ uuid.UUID, _, resultType string, resultID uuid.UUID) error {
	k.rec.ActsOnType, k.rec.ActsOnID = resultType, resultID
	return nil
}

// lapse ends the lease of an unfinished key, as the passing of time does.
func (k *reopenKeys) lapse() {
	past := time.Unix(0, 0)
	k.rec.LeaseUntil = &past
}

func TestForcedMovesRefuseATenderClosedOrPutOnHoldUnderTheLock(t *testing.T) {
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	d := authoring.Deliverable{ID: uuid.New(), TenantID: id.TenantID, TenderID: uuid.New(), RecordVersion: 3, State: authoring.DeliverableApproved}
	closed := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	align := func(kind string) func(*Authoring) error {
		return func(a *Authoring) error {
			_, err := a.align(context.Background(), id, d, d.RecordVersion, authoring.TierPrepare, kind, uuid.New(), nil, nil)
			return err
		}
	}
	moves := map[string]func(*Authoring) error{
		"force-back": align(KindForceBack),
		"reopen":     align(KindReopen),
		"abandon": func(a *Authoring) error {
			_, _, err := a.abandon(context.Background(), id, d, d.RecordVersion, uuid.New(), nil)
			return err
		},
	}
	tenders := []struct {
		name string
		got  lifecycle.Tender
		want errcode.Code
	}{
		{"closed", lifecycle.Tender{ID: d.TenderID, TerminalAt: &closed}, errcode.TenderClosed},
		{"on hold", lifecycle.Tender{ID: d.TenderID, State: lifecycle.StateOnHold}, errcode.TenderOnHold},
	}
	for name, move := range moves {
		for _, tt := range tenders {
			t.Run(name+" "+tt.name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				access := lifecyclemocks.NewMockTenderAccess(ctrl)
				access.EXPECT().Lock(gomock.Any(), id.TenantID, d.TenderID).Return(tt.got, nil)
				// The store has no expected call: the refusal comes before any read or write of the Deliverable.
				a := New(Deps{Tenders: access, Store: authoringmocks.NewMockStore(ctrl)})

				e, ok := errcode.As(move(a))
				require.True(t, ok)
				assert.Equal(t, tt.want, e.Code)
			})
		}
	}
}

func TestAlignFromEngineLocksTheTenderBeforeItsDeliverables(t *testing.T) {
	ctrl := gomock.NewController(t)
	tenant, tender, stage := uuid.New(), uuid.New(), uuid.New()
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	store := authoringmocks.NewMockStore(ctrl)
	gomock.InOrder(
		tenders.EXPECT().Lock(gomock.Any(), tenant, tender).Return(lifecycle.Tender{ID: tender}, nil),
		store.EXPECT().LockOpenDeliverablesOfStage(gomock.Any(), tenant, stage).Return(nil, nil),
		store.EXPECT().ApprovedDeliverablesOfStage(gomock.Any(), tenant, stage).Return(nil, nil),
	)
	a := New(Deps{Tenders: tenders, Store: store})

	require.NoError(t, a.AlignFromEngine(context.Background(), tenant, tender, stage, nil, uuid.New()))
}

func TestAlignmentPassLeavesADeliverableThatChangedDuringTheEngineRead(t *testing.T) {
	ctrl := gomock.NewController(t)
	tenant, instance := uuid.New(), uuid.New()
	review := "Eng/Review"
	prepare := "Eng/Prep"
	d := authoring.Deliverable{ID: uuid.New(), TenantID: tenant, TenderID: uuid.New(), StageID: uuid.New(), RecordVersion: 3,
		State: authoring.DeliverableAwaitingApproval, Nodes: authoring.NodeKeys{Prepare: &prepare, Review: &review}}
	// A person moved the Deliverable while the instance was read, so the read answers a step the row no longer follows.
	changed := d
	changed.RecordVersion = 4
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	store := authoringmocks.NewMockStore(ctrl)
	ref := portauth.Ref{TenantID: tenant, ID: d.ID}
	store.EXPECT().ClaimAlignment(gomock.Any(), 1, time.Minute).Return([]portauth.Ref{ref}, nil)
	store.EXPECT().DeliverableByID(gomock.Any(), tenant, d.ID).Return(d, nil)
	store.EXPECT().StageWorkflow(gomock.Any(), tenant, d.StageID).Return(uuid.New(), uuid.New(), &instance, nil)
	store.EXPECT().LockDeliverable(gomock.Any(), tenant, d.TenderID, d.ID).Return(changed, nil)
	engine := lifecyclemocks.NewMockWorkflowEngine(ctrl)
	engine.EXPECT().Instance(gomock.Any(), tenant, instance).Return(portlc.Instance{LiveNodes: []string{prepare}}, nil)
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().Lock(gomock.Any(), tenant, d.TenderID).Return(lifecycle.Tender{ID: d.TenderID}, nil)
	a := New(Deps{Tx: tx, Store: store, Engine: engine, Tenders: tenders})

	aligned, err := a.AlignmentPass(context.Background(), 1, time.Minute)

	require.NoError(t, err)
	assert.Zero(t, aligned)
}

type forcedCall struct {
	key     string
	version int64
}

// reopenRig is the reopening of an Approved Deliverable over mocks. The engine shows live[n] once n force-backs applied.
type reopenRig struct {
	a        *Authoring
	id       identity.Identity
	d        authoring.Deliverable
	instance uuid.UUID
	keys     *reopenKeys
	live     [][]string
	applied  int
	calls    []forcedCall
	// unapplied makes the engine accept a force-back and not apply it.
	unapplied bool
	// refuse is the answer of the force-back with that number, counted from 1.
	refuse map[int]error
	// failRead is the number of the instance read that fails, counted from 1.
	failRead, reads int
	failures        []portlc.TerminalFailure
}

func reopenNodes(review, approve bool) authoring.NodeKeys {
	prepareKey, reviewKey, approveKey := "Eng/Prep", "Eng/Review", "Eng/Approve"
	n := authoring.NodeKeys{Prepare: &prepareKey}
	if review {
		n.Review = &reviewKey
	}
	if approve {
		n.Approve = &approveKey
	}
	return n
}

func newReopenRig(t *testing.T, nodes authoring.NodeKeys, live ...[]string) *reopenRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &reopenRig{
		id:       identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}},
		d:        authoring.Deliverable{ID: uuid.New(), TenderID: uuid.New(), StageID: uuid.New(), Nodes: nodes, State: authoring.DeliverableApproved, RecordVersion: 7},
		instance: uuid.New(), keys: &reopenKeys{}, live: append([][]string{nil}, live...),
	}
	section := authoring.Section{ID: uuid.New(), State: authoring.SectionApproved, TierReached: authoring.TierPrepare, Tiers: []authoring.Tier{authoring.TierPrepare}}
	for _, tier := range []authoring.Tier{authoring.TierReview, authoring.TierApprove} {
		if nodes.Of(tier) != nil {
			section.TierReached, section.Tiers = tier, append(section.Tiers, tier)
		}
	}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().Load(gomock.Any(), gomock.Any(), r.d.TenderID, gomock.Any(), gomock.Any()).
		Return(lifecycle.Tender{ID: r.d.TenderID, State: lifecycle.StateActive}, nil).AnyTimes()
	tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), r.d.TenderID).Return(lifecycle.Tender{ID: r.d.TenderID}, nil).AnyTimes()
	current := func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (authoring.Deliverable, error) { return r.d, nil }
	reads := authoringmocks.NewMockReadStore(ctrl)
	reads.EXPECT().Deliverable(gomock.Any(), r.id.TenantID, r.d.TenderID, r.d.ID).DoAndReturn(current).AnyTimes()
	reads.EXPECT().Sections(gomock.Any(), r.id.TenantID, r.d.ID, 0, gomock.Any()).Return([]authoring.Section{section}, nil).AnyTimes()
	store := authoringmocks.NewMockStore(ctrl)
	store.EXPECT().StageWorkflow(gomock.Any(), r.id.TenantID, r.d.StageID).Return(uuid.New(), uuid.New(), &r.instance, nil).AnyTimes()
	store.EXPECT().LockDeliverable(gomock.Any(), r.id.TenantID, r.d.TenderID, r.d.ID).DoAndReturn(current).AnyTimes()
	store.EXPECT().LockSections(gomock.Any(), r.id.TenantID, r.d.ID).Return([]authoring.Section{section}, nil).AnyTimes()
	store.EXPECT().MoveSection(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(section, nil).AnyTimes()
	store.EXPECT().MoveDeliverable(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, d authoring.Deliverable, to authoring.DeliverableState) (authoring.Deliverable, error) {
			r.d.State, r.d.RecordVersion = to, d.RecordVersion+1
			return r.d, nil
		}).AnyTimes()
	steps := lifecyclemocks.NewMockStepActions(ctrl)
	steps.EXPECT().InstanceView(gomock.Any(), r.id, r.instance).DoAndReturn(
		func(context.Context, identity.Identity, uuid.UUID) (portlc.InstanceView, error) {
			r.reads++
			if r.reads == r.failRead {
				return portlc.InstanceView{}, &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
			}
			at := min(r.applied, len(r.live)-1)
			return portlc.InstanceView{ID: r.instance, RecordVersion: int64(1 + r.applied), LiveNodes: r.live[at]}, nil
		}).AnyTimes()
	steps.EXPECT().ForceBack(gomock.Any(), r.id, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ identity.Identity, v portlc.InstanceView, key string) error {
			// The engine answers a key it has accepted without moving again.
			accepted := slices.ContainsFunc(r.calls, func(c forcedCall) bool { return c.key == key })
			r.calls = append(r.calls, forcedCall{key: key, version: v.RecordVersion})
			if err := r.refuse[len(r.calls)]; err != nil {
				return err
			}
			if !accepted && !r.unapplied {
				r.applied++
			}
			return nil
		}).AnyTimes()
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("sealed", nil).AnyTimes()
	artifacts := authoringmocks.NewMockArtifacts(ctrl)
	artifacts.EXPECT().Void(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(uuid.Nil, nil).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 1}, nil).AnyTimes()
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	failures := lifecyclemocks.NewMockFailureRecorder(ctrl)
	failures.EXPECT().Record(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, f portlc.TerminalFailure) error {
		r.failures = append(r.failures, f)
		return nil
	}).AnyTimes()
	writes := write.NewRunner(tx, r.keys).WithWaiter(func(context.Context, time.Duration) error { return nil })
	r.a = New(Deps{Tx: tx, Store: store, Reads: reads, Tenders: tenders, Steps: steps, Crypto: crypto, Artifacts: artifacts,
		Evidence: log, Outbox: outbox, Failures: failures, Writes: writes, Lease: time.Minute})
	return r
}

func (r *reopenRig) reopen() (Forced, error) {
	f, _, err := r.a.ForceBack(context.Background(), r.id, &write.Key{Value: "k", Fingerprint: "f"}, r.d.TenderID, r.d.ID, "Reopen.", 7, true)
	return f, err
}

// call is the force-back sent while the tier is held, to the instance at the version.
func (r *reopenRig) call(held authoring.Tier, version int64) forcedCall {
	return forcedCall{key: fmt.Sprintf("force-back-%s-k-%d", r.instance, held), version: version}
}

func assertCode(t *testing.T, err error, want errcode.Code) {
	t.Helper()
	got, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, want, got.Code)
}

var (
	atApprove = []string{"Eng/Approve"}
	atReview  = []string{"Eng/Review"}
	atPrepare = []string{"Eng/Prep"}
	elsewhere = []string{"Ops/Prep"}
)

func TestReopen_EachTierShape_ForcesBackUntilThePrepareStepIsLive(t *testing.T) {
	cases := []struct {
		name  string
		nodes authoring.NodeKeys
		live  [][]string
		held  []authoring.Tier
	}{
		{"review and approve tiers", reopenNodes(true, true), [][]string{atApprove, atReview, atPrepare}, []authoring.Tier{0, 3, 2}},
		{"an approve tier only", reopenNodes(false, true), [][]string{atApprove, atPrepare}, []authoring.Tier{0, 3}},
		{"a review tier only", reopenNodes(true, false), [][]string{atReview, atPrepare}, []authoring.Tier{0, 2}},
		{"the prepare tier only", reopenNodes(false, false), [][]string{atPrepare}, []authoring.Tier{0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newReopenRig(t, tc.nodes, tc.live...)

			got, err := r.reopen()

			require.NoError(t, err)
			assert.Equal(t, authoring.DeliverableInPreparation, got.State)
			assert.Len(t, got.Moves, 1)
			var want []forcedCall
			for i, held := range tc.held {
				want = append(want, r.call(held, int64(i+1)))
			}
			assert.Equal(t, want, r.calls, "one call a step, with the version just read and a key for the tier held (§7.3.12 step 5)")
			assert.Empty(t, r.failures)
		})
	}
}

func TestReopen_RefusalOfTheFirstCall_AnswersNotPossibleAndRecordsNothing(t *testing.T) {
	r := newReopenRig(t, reopenNodes(true, true))
	r.refuse = map[int]error{1: &portlc.EngineError{Code: "FORCE_BACK_NO_SAVED_BRANCH"}}

	_, err := r.reopen()

	assertCode(t, err, errcode.ReopenNotPossible)
	assert.Len(t, r.calls, 1)
	assert.Empty(t, r.failures)
	assert.Equal(t, authoring.DeliverableApproved, r.d.State)
}

func TestReopen_WorkflowMovedButPrepareNotReached_AnswersNotPossibleAndFollowsTheLiveStep(t *testing.T) {
	refused := func(code string) map[int]error { return map[int]error{2: &portlc.EngineError{Code: code}} }
	cases := []struct {
		name   string
		live   [][]string
		refuse map[int]error
		calls  int
		state  authoring.DeliverableState
	}{
		{"the second call has no step to return to", [][]string{atApprove}, refused("FORCE_BACK_NO_SAVED_BRANCH"), 2,
			authoring.DeliverableAwaitingApproval},
		{"the second call meets another version", [][]string{atReview}, refused("RECORD_VERSION_CONFLICT"), 2, authoring.DeliverableInReview},
		{"the engine does not step the Deliverable back", [][]string{atApprove, atApprove}, nil, 2, authoring.DeliverableAwaitingApproval},
		{"the landing is another Deliverable's step", [][]string{elsewhere}, nil, 1, authoring.DeliverableApproved},
		{"no step of the Deliverable is live after the second call", [][]string{atApprove, elsewhere}, nil, 2, authoring.DeliverableApproved},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newReopenRig(t, reopenNodes(true, true), tc.live...)
			r.refuse = tc.refuse

			_, err := r.reopen()

			assertCode(t, err, errcode.ReopenNotPossible)
			assert.Len(t, r.calls, tc.calls)
			assert.Equal(t, tc.state, r.d.State, "the Deliverable takes the state of its live step (§7.3.12 step 5)")
			require.Len(t, r.failures, 1)
			assert.Equal(t, OpForceBackUnaligned, r.failures[0].Operation)
			assert.Equal(t, errcode.ReopenNotPossible.Name(), r.failures[0].ErrorCode)

			_, err = r.reopen()
			assertCode(t, err, errcode.ReopenNotPossible)
			assert.Len(t, r.calls, tc.calls, "the stored refusal answers the repeat")
			assert.Len(t, r.failures, 1)
		})
	}
}

func TestReopen_EngineUnreachableAtALaterCall_KeepsTheKeyForARetry(t *testing.T) {
	r := newReopenRig(t, reopenNodes(true, true), atApprove)
	r.refuse = map[int]error{2: &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}}

	_, err := r.reopen()

	assertCode(t, err, errcode.WorkflowEngineUnavailable)
	assert.Nil(t, r.keys.rec.Result, "no answer is stored, so a retry goes on")
	assert.Empty(t, r.failures)
	assert.Equal(t, authoring.DeliverableApproved, r.d.State)
}

func TestForcedMove_EngineAcceptsButShowsNoChange_AnswersUnavailableAndTheRepeatReadsAgain(t *testing.T) {
	cases := []struct {
		name   string
		reopen bool
		from   authoring.DeliverableState
		live   [][]string
	}{
		{"reopen", true, authoring.DeliverableApproved, [][]string{nil, atReview, atPrepare}},
		{"force-back", false, authoring.DeliverableInReview, [][]string{atReview, atPrepare}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newReopenRig(t, reopenNodes(true, false))
			r.d.State, r.live, r.unapplied = tc.from, tc.live, true
			move := func() (Forced, error) {
				f, _, err := r.a.ForceBack(context.Background(), r.id, &write.Key{Value: "k", Fingerprint: "f"}, r.d.TenderID, r.d.ID,
					"Back.", 7, tc.reopen)
				return f, err
			}

			_, err := move()

			assertCode(t, err, errcode.WorkflowEngineUnavailable)
			assert.Nil(t, r.keys.rec.Result, "no answer is stored")
			assert.Empty(t, r.failures)
			assert.Equal(t, tc.from, r.d.State, "nothing moves")

			r.unapplied, r.applied = false, 1
			r.keys.lapse()
			reads := r.reads
			got, err := move()

			require.NoError(t, err)
			assert.Greater(t, r.reads, reads)
			assert.Equal(t, authoring.DeliverableInPreparation, got.State)
		})
	}
}

func TestReopen_RepeatAfterTheLease_GoesOnFromTheStepTheEngineShows(t *testing.T) {
	t.Run("the lease ended between two calls", func(t *testing.T) {
		r := newReopenRig(t, reopenNodes(true, true), atApprove, atReview, atPrepare)
		r.failRead = 2
		_, err := r.reopen()
		assertCode(t, err, errcode.WorkflowEngineUnavailable)
		require.Equal(t, []forcedCall{r.call(0, 1)}, r.calls)

		r.keys.lapse()
		got, err := r.reopen()

		require.NoError(t, err)
		assert.Equal(t, authoring.DeliverableInPreparation, got.State)
		assert.Equal(t, []forcedCall{r.call(0, 1), r.call(authoring.TierApprove, 2), r.call(authoring.TierReview, 3)}, r.calls,
			"no step is moved twice")
	})
	t.Run("the first call had landed on no step of the Deliverable", func(t *testing.T) {
		// The engine answers the key it has seen without moving again, so the instance read stays as it is.
		r := newReopenRig(t, reopenNodes(true, true), elsewhere)
		r.failRead = 2
		_, err := r.reopen()
		assertCode(t, err, errcode.WorkflowEngineUnavailable)

		r.keys.lapse()
		_, err = r.reopen()

		assertCode(t, err, errcode.ReopenNotPossible)
		require.Len(t, r.failures, 1)
	})
	t.Run("the prepare step was already reached", func(t *testing.T) {
		r := newReopenRig(t, reopenNodes(true, true), atApprove, atReview, atPrepare)
		r.failRead = 4
		_, err := r.reopen()
		assertCode(t, err, errcode.WorkflowEngineUnavailable)
		require.Len(t, r.calls, 3)

		r.keys.lapse()
		got, err := r.reopen()

		require.NoError(t, err)
		assert.Equal(t, authoring.DeliverableInPreparation, got.State)
		assert.Len(t, r.calls, 3, "the engine is not called again")
	})
}

// interrupted is a reopening that stopped after its first call, with the Deliverable then moved by the engine's event.
func interrupted(t *testing.T, moved authoring.DeliverableState) *reopenRig {
	t.Helper()
	r := newReopenRig(t, reopenNodes(true, true), atApprove, atReview, atPrepare)
	r.failRead = 2
	_, err := r.reopen()
	assertCode(t, err, errcode.WorkflowEngineUnavailable)
	r.d.State, r.d.RecordVersion = moved, 8
	return r
}

func TestReopen_RepeatAfterTheEventsMovedTheDeliverable_IsAccepted(t *testing.T) {
	for _, moved := range []authoring.DeliverableState{authoring.DeliverableAwaitingApproval, authoring.DeliverableInReview} {
		t.Run(string(moved), func(t *testing.T) {
			r := interrupted(t, moved)
			r.keys.lapse()

			got, err := r.reopen()

			require.NoError(t, err)
			assert.Equal(t, authoring.DeliverableInPreparation, got.State, "the repeat finishes the reopening (§7.3.12 step 1)")
		})
	}
}

func TestReopen_RepeatThatCannotFinishFromTheMovedState_AnswersNotPossible(t *testing.T) {
	r := interrupted(t, authoring.DeliverableInReview)
	r.live = [][]string{nil, atReview}
	r.refuse = map[int]error{2: &portlc.EngineError{Kind: portlc.EngineRefused, Code: "FORCE_BACK_NO_SAVED_BRANCH"}}
	r.keys.lapse()

	_, err := r.reopen()

	assertCode(t, err, errcode.ReopenNotPossible)
	require.Len(t, r.failures, 1)
	assert.Equal(t, authoring.DeliverableInReview, r.d.State)
}

func TestReopen_FromALaterState_IsRefusedUnlessItRepeatsALapsedRequest(t *testing.T) {
	cases := map[string]func(r *reopenRig){
		"the lease is live": func(*reopenRig) {},
		"a new key":         func(r *reopenRig) { r.keys.rec = nil },
	}
	for name, arm := range cases {
		t.Run(name, func(t *testing.T) {
			r := interrupted(t, authoring.DeliverableAwaitingApproval)
			arm(r)

			_, err := r.reopen()

			assertCode(t, err, errcode.DeliverableStateConflict)
			assert.Len(t, r.calls, 1, "the engine is not called again")
		})
	}
}

func TestMoveFacts_EachMove_ListsOnlyTheFactsItHas(t *testing.T) {
	t.Parallel()
	section := uuid.New()
	approved := authoring.SectionApproved
	cases := []struct {
		name string
		move authoring.SectionMove
		want map[string]any
	}{
		{
			name: "a reset move with a known state before it omits the action",
			move: authoring.SectionMove{SectionID: section, From: &approved, To: authoring.SectionDrafting, Action: "reset", TierReached: 0},
			want: map[string]any{"section_id": section.String(), "to_state": "drafting", "tier_reached": 0, "from_state": "approved"},
		},
		{
			name: "a move with no action omits it",
			move: authoring.SectionMove{SectionID: section, From: &approved, To: authoring.SectionInReview, TierReached: 1},
			want: map[string]any{"section_id": section.String(), "to_state": "in_review", "tier_reached": 1, "from_state": "approved"},
		},
		{
			name: "a move with no known state before it omits from_state",
			move: authoring.SectionMove{SectionID: section, To: authoring.SectionDrafting, Action: "reset"},
			want: map[string]any{"section_id": section.String(), "to_state": "drafting", "tier_reached": 0},
		},
		{
			name: "an action other than reset is kept",
			move: authoring.SectionMove{SectionID: section, To: authoring.SectionDrafting, Action: "returned_to_drafting"},
			want: map[string]any{"section_id": section.String(), "to_state": "drafting", "tier_reached": 0, "action": "returned_to_drafting"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := moveFacts([]authoring.SectionMove{tc.move})
			assert.Equal(t, []any{tc.want}, got)
		})
	}
}

func TestMoveFacts_NoMoves_ListsAnEmptyArrayNotNull(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		moves []authoring.SectionMove
	}{
		{"a nil list of moves", nil},
		{"an empty list of moves", []authoring.SectionMove{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := moveFacts(tc.moves)
			assert.NotNil(t, got)
			assert.Empty(t, got)
		})
	}
}

func TestSectionIDs_MovesWithAndWithoutASection_ListsTheSectionsInOrder(t *testing.T) {
	t.Parallel()
	first, second := uuid.New(), uuid.New()
	cases := []struct {
		name  string
		moves []authoring.SectionMove
		want  []uuid.UUID
	}{
		{"every move names a section", []authoring.SectionMove{{SectionID: first}, {SectionID: second}}, []uuid.UUID{first, second}},
		{"a move with no section is left out", []authoring.SectionMove{{SectionID: first}, {}, {SectionID: second}}, []uuid.UUID{first, second}},
		{"no moves", nil, []uuid.UUID{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, sectionIDs(tc.moves))
		})
	}
}
