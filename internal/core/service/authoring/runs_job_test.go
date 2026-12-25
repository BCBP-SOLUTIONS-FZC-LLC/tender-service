package authoring

import (
	"context"
	"encoding/json"
	"errors"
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

// replayRig is the authoring runs job with mocks for everything up to the engine's answer. It has no key runner, so a
// replay that reaches its transaction fails the test.
type replayRig struct {
	a        *Authoring
	store    *authoringmocks.MockStore
	failures *lifecyclemocks.MockFailureStore
	reads    *authoringmocks.MockReadStore
	steps    *lifecyclemocks.MockStepActions
	tenant   uuid.UUID
	d        authoring.Deliverable
	instance uuid.UUID
}

func newReplayRig(t *testing.T) *replayRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &replayRig{
		store: authoringmocks.NewMockStore(ctrl), failures: lifecyclemocks.NewMockFailureStore(ctrl),
		reads: authoringmocks.NewMockReadStore(ctrl), steps: lifecyclemocks.NewMockStepActions(ctrl),
		tenant: uuid.New(), instance: uuid.New(),
	}
	prepare, review, approve := "Eng/Prep", "Eng/Review", "Eng/Approve"
	r.d = authoring.Deliverable{ID: uuid.New(), TenderID: uuid.New(), StageID: uuid.New(), Nodes: authoring.NodeKeys{Prepare: &prepare, Review: &review, Approve: &approve}}
	r.a = New(Deps{Tx: tx, Store: r.store, Reads: r.reads, FailureStore: r.failures, Steps: r.steps})
	return r
}

// record makes the unapplied step's record and has the store claim it. node is the task's node, target the node that
// must be live.
func (r *replayRig) record(t *testing.T, op, node, target string, actor uuid.UUID) lifecycle.Failure {
	t.Helper()
	section := uuid.New()
	rec := stepRecord{
		DeliverableID: r.d.ID, TaskID: uuid.New(), NodeKey: node, TargetNodeKey: target, ActorID: actor, ActorRoles: []string{"reviewer_role"},
		Key: "step-key", Fingerprint: "step-fingerprint", Sections: []stepSection{{SectionID: section, ContentVersionID: uuid.New()}},
		SealedComments: []stepComment{{SectionID: section, ID: uuid.New(), Protected: "vault:v1:sealed"}},
	}
	raw, err := json.Marshal(inputsOf(rec))
	require.NoError(t, err)
	return r.failure(op, raw)
}

func (r *replayRig) failure(op string, inputs []byte) lifecycle.Failure {
	tender, subject := r.d.TenderID, r.d.ID
	return lifecycle.Failure{ID: uuid.New(), TenantID: r.tenant, TenderID: &tender, Operation: op, SubjectID: &subject, Inputs: inputs}
}

// claim expects the job's claim to return the failures, and a read of each.
func (r *replayRig) claim(fs ...lifecycle.Failure) {
	refs := make([]portauth.Ref, len(fs))
	for i, f := range fs {
		refs[i] = portauth.Ref{TenantID: r.tenant, ID: f.ID}
		r.failures.EXPECT().Failure(gomock.Any(), r.tenant, f.ID).Return(f, nil)
	}
	r.store.EXPECT().ClaimUnappliedSteps(gomock.Any(), time.Minute, 10).Return(refs, nil)
}

func (r *replayRig) readsOfTheStep(instance *uuid.UUID) {
	r.reads.EXPECT().Deliverable(gomock.Any(), r.tenant, r.d.TenderID, r.d.ID).Return(r.d, nil).AnyTimes()
	r.reads.EXPECT().StageInstance(gomock.Any(), r.tenant, r.d.StageID).Return(instance, nil).AnyTimes()
}

func (r *replayRig) pass(t *testing.T) (changed, failed int) {
	t.Helper()
	changed, err := r.a.replayUnapplied(context.Background(), RunsConfig{Batch: 10, Lease: time.Minute, OnReplayFailed: func(n int) { failed = n }})
	require.NoError(t, err)
	return changed, failed
}

func assignedTo(user uuid.UUID, status string, closed bool) portlc.Task {
	a := portlc.Assignment{UserID: user, Active: !closed}
	if closed {
		a.CompletedAt = new(time.Now())
	}
	return portlc.Task{ID: uuid.New(), Status: status, Assignments: []portlc.Assignment{a}}
}

func TestReplayUnapplied_EngineDoesNotShowTheStepDone_LeavesTheRecordOpen(t *testing.T) {
	actor, other := uuid.New(), uuid.New()
	tests := []struct {
		name   string
		op     string
		node   string
		target string
		task   portlc.Task
		live   []string
	}{
		{"a completion whose task is still open", OpStepCompletionUnapplied, "Eng/Prep", "Eng/Review", assignedTo(actor, "READY", false), nil},
		{"a completion by another person", OpStepCompletionUnapplied, "Eng/Prep", "Eng/Review", assignedTo(other, "COMPLETED", true), []string{"Eng/Review"}},
		{"a deferral whose task shows a completion", OpStepDeferralUnapplied, "Eng/Review", "Eng/Prep", assignedTo(actor, "COMPLETED", true), []string{"Eng/Prep"}},
		{"a completion with the target node not live", OpStepCompletionUnapplied, "Eng/Prep", "Eng/Review", assignedTo(actor, "COMPLETED", true), []string{"Eng/Approve"}},
		{"a deferral with the return node not live", OpStepDeferralUnapplied, "Eng/Review", "Eng/Prep", assignedTo(actor, "DEFERRED", true), []string{"Eng/Review"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newReplayRig(t)
			f := r.record(t, tt.op, tt.node, tt.target, actor)
			r.claim(f)
			r.readsOfTheStep(&r.instance)
			r.steps.EXPECT().Task(gomock.Any(), gomock.Any(), gomock.Any()).Return(tt.task, nil)
			r.steps.EXPECT().InstanceView(gomock.Any(), gomock.Any(), r.instance).Return(portlc.InstanceView{LiveNodes: tt.live}, nil).AnyTimes()
			r.failures.EXPECT().PostponeFailure(gomock.Any(), f.TenantID, f.ID, unalignedWait).Return(nil)

			changed, failed := r.pass(t)

			assert.Zero(t, changed, "nothing is applied, so the record waits for an operator")
			assert.Zero(t, failed, "a step the engine does not show done is no failed replay")
		})
	}
}

func TestReplayUnapplied_EngineReadFails_CountsItAndTriesTheNextRecord(t *testing.T) {
	actor := uuid.New()
	r := newReplayRig(t)
	first := r.record(t, OpStepCompletionUnapplied, "Eng/Prep", "Eng/Review", actor)
	second := r.record(t, OpStepCompletionUnapplied, "Eng/Prep", "Eng/Review", actor)
	r.claim(first, second)
	r.readsOfTheStep(&r.instance)
	gomock.InOrder(
		r.steps.EXPECT().Task(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Task{}, errors.New("engine down")),
		r.steps.EXPECT().Task(gomock.Any(), gomock.Any(), gomock.Any()).Return(assignedTo(actor, "READY", false), nil),
	)
	r.failures.EXPECT().PostponeFailure(gomock.Any(), second.TenantID, second.ID, unalignedWait).Return(nil)

	changed, failed := r.pass(t)

	assert.Zero(t, changed)
	assert.Equal(t, 1, failed, "the failed read is counted and the pass goes on to the next record")
}

func TestReplayUnapplied_RecordWithNoReplayPayload_IsCountedAndLeftOpen(t *testing.T) {
	r := newReplayRig(t)
	old := r.failure(OpStepCompletionUnapplied, []byte(`{"deliverable_id":"`+r.d.ID.String()+`","task_id":"`+uuid.NewString()+`","node_key":"Eng/Prep","actor_id":"`+uuid.NewString()+`"}`))
	r.claim(old)
	r.readsOfTheStep(&r.instance)

	changed, failed := r.pass(t)

	assert.Zero(t, changed)
	assert.Equal(t, 1, failed, "a record written before the payload existed cannot be replayed")
}

func TestReplayUnapplied_ResolvedRecordOrAnotherOperation_IsSkipped(t *testing.T) {
	r := newReplayRig(t)
	resolved := r.record(t, OpStepCompletionUnapplied, "Eng/Prep", "Eng/Review", uuid.New())
	resolved.ResolvedAt = new(time.Now())
	other := r.failure(OpParticipationStep, []byte(`{}`))
	r.claim(resolved, other)

	changed, failed := r.pass(t)

	assert.Zero(t, changed)
	assert.Zero(t, failed, "a record another job owns, or one an operator resolved, is no concern of the replay")
}

func TestReplayUnapplied_UnalignedForceBack_AlignsTheDeliverableAndResolvesTheRecord(t *testing.T) {
	cases := []struct {
		name    string
		state   authoring.DeliverableState
		live    []string
		closed  bool
		resolve bool
		entries []string
	}{
		{"the live step is earlier", authoring.DeliverableAwaitingApproval, []string{"Eng/Prep"}, false, true,
			[]string{authoring.EntryReviewForced, authoring.EntryDeliverableMoved, lifecycle.EntryFailureResolve}},
		{"the Deliverable is aligned already", authoring.DeliverableInPreparation, []string{"Eng/Prep"}, false, true,
			[]string{lifecycle.EntryFailureResolve}},
		{"the live step is later", authoring.DeliverableInPreparation, []string{"Eng/Approve"}, false, false, nil},
		{"no step of the Deliverable is live", authoring.DeliverableAwaitingApproval, []string{"Ops/Prep"}, false, false, nil},
		{"the Tender is closed", authoring.DeliverableAwaitingApproval, []string{"Eng/Prep"}, true, false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newReplayRig(t)
			ctrl := gomock.NewController(t)
			r.d.State = tc.state
			f := r.failure(OpForceBackUnaligned, []byte(`{}`))
			r.claim(f)
			tender := lifecycle.Tender{ID: r.d.TenderID}
			if tc.closed {
				tender.TerminalAt = new(time.Unix(0, 0))
			}
			tenders, engine := lifecyclemocks.NewMockTenderAccess(ctrl), lifecyclemocks.NewMockWorkflowEngine(ctrl)
			artifacts, log, outbox := authoringmocks.NewMockArtifacts(ctrl), mocks.NewMockEvidenceLog(ctrl), mocks.NewMockOutbox(ctrl)
			r.a.d.Tenders, r.a.d.Engine, r.a.d.Artifacts, r.a.d.Evidence, r.a.d.Outbox = tenders, engine, artifacts, log, outbox
			r.store.EXPECT().DeliverableByID(gomock.Any(), r.tenant, r.d.ID).Return(r.d, nil)
			r.store.EXPECT().StageWorkflow(gomock.Any(), r.tenant, r.d.StageID).Return(uuid.New(), uuid.New(), &r.instance, nil)
			engine.EXPECT().Instance(gomock.Any(), r.tenant, r.instance).Return(portlc.Instance{LiveNodes: tc.live}, nil)
			tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.d.TenderID).Return(tender, nil).AnyTimes()
			r.failures.EXPECT().LockFailure(gomock.Any(), r.tenant, f.ID).Return(f, nil)
			r.store.EXPECT().LockDeliverable(gomock.Any(), r.tenant, r.d.TenderID, r.d.ID).Return(r.d, nil).AnyTimes()
			var entries []string
			log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
				entries = append(entries, d.EntryType)
				return evidence.Entry{Seq: 1}, nil
			}).AnyTimes()
			if len(tc.entries) > 1 {
				r.store.EXPECT().LockSections(gomock.Any(), r.tenant, r.d.ID).Return(nil, nil)
				artifacts.EXPECT().Void(gomock.Any(), r.tenant, r.d.TenderID, r.d.ID, KindEngineInitiated, gomock.Any(), gomock.Any()).Return(uuid.Nil, nil)
				r.store.EXPECT().MoveDeliverable(gomock.Any(), r.d, authoring.DeliverableInPreparation).Return(r.d, nil)
				outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
			}
			if tc.resolve {
				r.failures.EXPECT().ResolveFailure(gomock.Any(), r.tenant, f.ID, uuid.Nil, lifecycle.ResolutionReplayed).Return(f, nil)
			} else {
				r.failures.EXPECT().PostponeFailure(gomock.Any(), r.tenant, f.ID, unalignedWait).Return(nil)
			}

			changed, failed := r.pass(t)

			assert.Zero(t, failed)
			assert.Equal(t, tc.resolve, changed == 1)
			assert.Equal(t, tc.entries, entries, "no return rows are written (§7.3.26 item 8)")
		})
	}
}

func TestReplayUnapplied_ClaimFails_ReturnsTheError(t *testing.T) {
	r := newReplayRig(t)
	boom := errors.New("claim failed")
	r.store.EXPECT().ClaimUnappliedSteps(gomock.Any(), time.Minute, 10).Return(nil, boom)

	_, err := r.a.replayUnapplied(context.Background(), RunsConfig{Batch: 10, Lease: time.Minute})

	assert.ErrorIs(t, err, boom)
}

// runRig is one live run of the authoring runs job over mocks, with the reason the job ends it with.
type runRig struct {
	a     *Authoring
	gen   *authoringmocks.MockGeneration
	run   authoring.Run
	ref   portauth.Ref
	ended string
}

func newRunRig(t *testing.T) *runRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	store := authoringmocks.NewMockStore(ctrl)
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	cache := mocks.NewMockCache(ctrl)
	log := mocks.NewMockEvidenceLog(ctrl)
	generation := "gen-1"
	tenant := uuid.New()
	d := authoring.Deliverable{ID: uuid.New(), TenantID: tenant, TenderID: uuid.New()}
	r := &runRig{
		gen: authoringmocks.NewMockGeneration(ctrl),
		run: authoring.Run{ID: uuid.New(), TenantID: tenant, DeliverableID: d.ID, StartedBy: uuid.New(), GenerationID: &generation},
	}
	r.ref = portauth.Ref{TenantID: tenant, ID: r.run.ID}
	store.EXPECT().Run(gomock.Any(), tenant, r.run.ID).Return(r.run, nil).AnyTimes()
	store.EXPECT().DeliverableByID(gomock.Any(), tenant, d.ID).Return(d, nil).AnyTimes()
	tenders.EXPECT().Lock(gomock.Any(), tenant, d.TenderID).Return(lifecycle.Tender{ID: d.TenderID}, nil).AnyTimes()
	cache.EXPECT().Get(gomock.Any(), gomock.Any()).Return(nil, false).AnyTimes()
	store.EXPECT().EndRun(gomock.Any(), r.run, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, run authoring.Run, at time.Time, reason string) (authoring.Run, error) {
			r.ended = reason
			run.EndedAt, run.EndReason = &at, &reason
			return run, nil
		}).AnyTimes()
	log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil).AnyTimes()
	r.a = New(Deps{Tx: tx, Store: store, Tenders: tenders, Cache: cache, Evidence: log, Generation: r.gen})
	return r
}

func TestReadQuiet_UnreadableRun(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantEnded string
		wantQuiet int
	}{
		{"a run the subsystem no longer has ends as internal", errors.Join(portauth.ErrRunUnknown, errcode.New(errcode.GenerationNotFound, "")), authoring.EndInternal, 0},
		{"any other failed read leaves the run for the next pass", errcode.New(errcode.LlmUnavailable, ""), "", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRunRig(t)
			r.gen.EXPECT().Run(gomock.Any(), r.ref.TenantID, "gen-1").Return(portauth.RunState{}, tt.err)
			quiet := 0

			changed, err := r.a.readQuiet(context.Background(), r.ref, RunsConfig{QuietBound: time.Minute}, &quiet)

			require.NoError(t, err)
			assert.Equal(t, tt.wantEnded, r.ended)
			assert.Equal(t, tt.wantEnded != "", changed)
			assert.Equal(t, tt.wantQuiet, quiet)
		})
	}
}

func TestCancelClosed_EndsTheRunOnlyWhenTheSubsystemHasNothingLeftToCancel(t *testing.T) {
	unavailable := errcode.New(errcode.LlmUnavailable, "")
	tests := []struct {
		name string
		err  error
		ends bool
	}{
		{"an accepted cancel", nil, true},
		{"a run the subsystem no longer has", errors.Join(portauth.ErrRunUnknown, unavailable), true},
		{"a run the subsystem reports ended", errors.Join(portauth.ErrRunEnded, unavailable), true},
		{"an unreachable subsystem", unavailable, false},
		{"a quota refusal", errcode.New(errcode.GenerationQuotaExhausted, ""), false},
		{"a tenant that is not active", errcode.New(errcode.TenantNotActive, ""), false},
		{"an internal error", errcode.New(errcode.InternalError, ""), false},
		{"an error with no code", errors.New("boom"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRunRig(t)
			r.gen.EXPECT().CancelRun(gomock.Any(), r.ref.TenantID, gomock.Any(), "gen-1", "closure:"+r.run.ID.String()).Return(tt.err)

			changed, err := r.a.cancelClosed(context.Background(), r.ref)

			require.NoError(t, err)
			assert.Equal(t, tt.ends, changed)
			want := ""
			if tt.ends {
				want = authoring.EndCancelled
			}
			assert.Equal(t, want, r.ended)
		})
	}
}

// sweptKey is the one idempotency row of a sweep test.
type sweptKey struct {
	port.IdempotencyStore
	rec *idempotency.Record
}

func (k *sweptKey) Claim(_ context.Context, _ uuid.UUID, _, fingerprint string, lease *time.Time) (*idempotency.Record, error) {
	if k.rec == nil {
		k.rec = &idempotency.Record{Fingerprint: fingerprint, LeaseUntil: lease}
		return nil, nil
	}
	rec := *k.rec
	return &rec, nil
}

func (k *sweptKey) Lookup(context.Context, uuid.UUID, string) (*idempotency.Record, error) {
	if k.rec == nil {
		return nil, nil
	}
	rec := *k.rec
	return &rec, nil
}

func (k *sweptKey) Complete(_ context.Context, _ uuid.UUID, _ string, res idempotency.Result) error {
	k.rec.Result, k.rec.Pending = &res, ""
	return nil
}

func (k *sweptKey) Release(context.Context, uuid.UUID, string) error {
	k.rec = nil
	return nil
}

// sweepRig is the stale-lease sweep's repair of one Deliverable step over mocks.
type sweepRig struct {
	a                *Authoring
	store            *authoringmocks.MockStore
	reads            *authoringmocks.MockReadStore
	steps            *lifecyclemocks.MockStepActions
	crypto           *mocks.MockEncrypter
	tenders          *lifecyclemocks.MockTenderAccess
	artifacts        *authoringmocks.MockArtifacts
	failures         *lifecyclemocks.MockFailureRecorder
	keys             *sweptKey
	tenant, instance uuid.UUID
	d                authoring.Deliverable
	rec              stepRecord
	entries          []string
}

func newSweepRig(t *testing.T) *sweepRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &sweepRig{
		store: authoringmocks.NewMockStore(ctrl), reads: authoringmocks.NewMockReadStore(ctrl), steps: lifecyclemocks.NewMockStepActions(ctrl),
		crypto: mocks.NewMockEncrypter(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl), artifacts: authoringmocks.NewMockArtifacts(ctrl),
		failures: lifecyclemocks.NewMockFailureRecorder(ctrl), tenant: uuid.New(), instance: uuid.New(),
	}
	prepare, review := "Eng/Prep", "Eng/Review"
	r.d = authoring.Deliverable{
		ID: uuid.New(), TenderID: uuid.New(), StageID: uuid.New(), RecordVersion: 4, State: authoring.DeliverableInReview,
		Nodes: authoring.NodeKeys{Prepare: &prepare, Review: &review},
	}
	r.rec = stepRecord{DeliverableID: r.d.ID, TaskID: uuid.New(), ActorID: uuid.New(), Key: "step-key", Fingerprint: "step-fingerprint"}
	r.keys = &sweptKey{rec: &idempotency.Record{Fingerprint: r.rec.Fingerprint, Pending: "sealed-request", LeaseUntil: new(time.Unix(0, 0))}}
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		r.entries = append(r.entries, d.EntryType)
		return evidence.Entry{Seq: 1}, nil
	}).AnyTimes()
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	r.a = New(Deps{
		Tx: tx, Store: r.store, Reads: r.reads, Steps: r.steps, Crypto: r.crypto, Tenders: r.tenders, Artifacts: r.artifacts,
		Evidence: log, Outbox: outbox, Failures: r.failures, Writes: write.NewRunner(tx, r.keys),
	})
	return r
}

// request makes the stored request of the claim readable and the rows its repair reads.
func (r *sweepRig) request(t *testing.T) {
	t.Helper()
	raw, err := json.Marshal(r.rec)
	require.NoError(t, err)
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.tenant, []port.Protected{{Table: pendingTable, RowID: r.rec.TaskID, Ciphertext: "sealed-request"}}).
		Return([][]byte{raw}, nil).AnyTimes()
	r.store.EXPECT().DeliverableByID(gomock.Any(), r.tenant, r.d.ID).Return(r.d, nil).AnyTimes()
	r.reads.EXPECT().Deliverable(gomock.Any(), r.tenant, r.d.TenderID, r.d.ID).Return(r.d, nil).AnyTimes()
	r.reads.EXPECT().StageInstance(gomock.Any(), r.tenant, r.d.StageID).Return(&r.instance, nil).AnyTimes()
}

// moves expects the Deliverable to be locked and moved to the state.
func (r *sweepRig) moves(to authoring.DeliverableState) {
	// The move reads the Sections for files the scan has not cleared (§7.3.7 step 16).
	r.reads.EXPECT().Sections(gomock.Any(), r.tenant, r.d.ID, 0, sectionReadLimit).Return(nil, nil).AnyTimes()
	r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.d.TenderID).Return(lifecycle.Tender{ID: r.d.TenderID}, nil)
	r.store.EXPECT().LockDeliverable(gomock.Any(), r.tenant, r.d.TenderID, r.d.ID).Return(r.d, nil)
	r.store.EXPECT().MoveDeliverable(gomock.Any(), r.d, to).Return(r.d, nil)
}

func (r *sweepRig) live(node string) {
	r.steps.EXPECT().InstanceView(gomock.Any(), gomock.Any(), r.instance).Return(portlc.InstanceView{ID: r.instance, LiveNodes: []string{node}}, nil)
}

func (r *sweepRig) repair(resultType string) (port.StaleOutcome, error) {
	return r.a.RepairStale(context.Background(), port.StaleRow{TenantID: r.tenant, Key: r.rec.Key, ResultType: resultType, ResultID: r.rec.TaskID})
}

func TestRepairStale_SubmissionTheEngineAccepted_MovesTheDeliverableAndCompletesTheKey(t *testing.T) {
	r := newSweepRig(t)
	r.d.State = authoring.DeliverableInPreparation
	r.rec.NodeKey, r.rec.TargetNodeKey = "Eng/Prep", "Eng/Review"
	r.request(t)
	r.steps.EXPECT().Task(gomock.Any(), gomock.Any(), r.rec.TaskID).Return(assignedTo(r.rec.ActorID, "COMPLETED", true), nil)
	r.live("Eng/Review")
	r.moves(authoring.DeliverableInReview)

	outcome, err := r.repair("step_completion")

	require.NoError(t, err)
	assert.Equal(t, port.StaleRepaired, outcome)
	assert.Equal(t, []string{authoring.EntryDeliverableMoved}, r.entries)
	assert.Equal(t, &idempotency.Result{Status: 200, Type: resultDeliverable, ID: r.d.ID}, r.keys.rec.Result)
}

func TestRepairStale_ReviewStepTheEngineAccepted_RecordsTheOutcomeAndCompletesTheKey(t *testing.T) {
	cases := []struct {
		name, resultType, task, target string
		approved                       bool
		state                          authoring.DeliverableState
		section                        authoring.SectionState
		action                         string
	}{
		{"an approve that completes the review", "step_completion", "COMPLETED", "", true, authoring.DeliverableApproved, authoring.SectionApproved, StepCompleted},
		{"a return", "step_deferral", "DEFERRED", "Eng/Prep", false, authoring.DeliverableInPreparation, authoring.SectionDrafting, StepDeferred},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSweepRig(t)
			section := authoring.Section{ID: uuid.New(), State: authoring.SectionInReview, TierReached: authoring.TierPrepare,
				Tiers: []authoring.Tier{authoring.TierPrepare, authoring.TierReview}}
			version, outcomeID := uuid.New(), uuid.New()
			r.rec.NodeKey, r.rec.TargetNodeKey = "Eng/Review", tc.target
			r.rec.Sections = []stepSection{{SectionID: section.ID, ContentVersionID: version}}
			if !tc.approved {
				r.rec.SealedComments = []stepComment{{SectionID: section.ID, ID: uuid.New(), Protected: "vault:v1:sealed"}}
			}
			r.request(t)
			r.steps.EXPECT().Task(gomock.Any(), gomock.Any(), r.rec.TaskID).Return(assignedTo(r.rec.ActorID, tc.task, true), nil)
			if tc.target != "" {
				r.live(tc.target)
			}
			r.moves(tc.state)
			r.reads.EXPECT().Section(gomock.Any(), r.tenant, r.d.TenderID, section.ID).Return(section, nil).AnyTimes()
			r.store.EXPECT().LockSection(gomock.Any(), r.tenant, r.d.TenderID, section.ID).Return(section, nil)
			r.store.EXPECT().InsertOutcome(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, o authoring.ReviewOutcome) (authoring.ReviewOutcome, error) {
				assert.Equal(t, tc.approved, o.Approved)
				assert.Equal(t, r.rec.ActorID, o.ActorID, "the outcome is the recorded caller's")
				o.ID = outcomeID
				return o, nil
			})
			r.store.EXPECT().MoveSection(gomock.Any(), section, tc.section, gomock.Any()).Return(section, nil)
			if !tc.approved {
				r.store.EXPECT().InsertComment(gomock.Any(), gomock.Any()).Return(authoring.Comment{ID: uuid.New()}, nil)
				r.artifacts.EXPECT().Void(gomock.Any(), r.tenant, r.d.TenderID, r.d.ID, authoring.CauseReturned, gomock.Any(), gomock.Any()).Return(uuid.Nil, nil)
			}

			outcome, err := r.repair(tc.resultType)

			require.NoError(t, err)
			assert.Equal(t, port.StaleRepaired, outcome)
			assert.Equal(t, &idempotency.Result{Status: 200, Type: resultOutcome + ":" + tc.action, ID: outcomeID}, r.keys.rec.Result)
		})
	}
}

func TestRepairStale_TaskDoesNotShowTheStepDone_DeletesTheRow(t *testing.T) {
	for name, task := range map[string]portlc.Task{
		"still open":           assignedTo(uuid.New(), "READY", false),
		"completed by another": assignedTo(uuid.New(), "COMPLETED", true),
	} {
		t.Run(name, func(t *testing.T) {
			r := newSweepRig(t)
			r.rec.NodeKey = "Eng/Prep"
			r.request(t)
			r.steps.EXPECT().Task(gomock.Any(), gomock.Any(), r.rec.TaskID).Return(task, nil)

			outcome, err := r.repair("step_completion")

			require.NoError(t, err)
			assert.Equal(t, port.StaleReleased, outcome)
			assert.Nil(t, r.keys.rec, "a retry runs from the start")
			assert.Empty(t, r.entries)
		})
	}
}

func TestRepairStale_PeerGivesNoAnswer_KeepsTheRow(t *testing.T) {
	cases := map[string]func(t *testing.T, r *sweepRig){
		"the engine at the task": func(t *testing.T, r *sweepRig) {
			r.request(t)
			r.steps.EXPECT().Task(gomock.Any(), gomock.Any(), r.rec.TaskID).Return(portlc.Task{}, &portlc.EngineError{Kind: portlc.EngineUnavailable})
		},
		"the engine at the instance": func(t *testing.T, r *sweepRig) {
			r.request(t)
			r.steps.EXPECT().Task(gomock.Any(), gomock.Any(), r.rec.TaskID).Return(assignedTo(r.rec.ActorID, "COMPLETED", true), nil)
			r.steps.EXPECT().InstanceView(gomock.Any(), gomock.Any(), r.instance).Return(portlc.InstanceView{}, &portlc.EngineError{Kind: portlc.EngineUnavailable})
		},
		"the decryption peer": func(_ *testing.T, r *sweepRig) {
			r.crypto.EXPECT().Decrypt(gomock.Any(), r.tenant, gomock.Any()).Return(nil, errors.New("transit is down"))
		},
	}
	for name, arm := range cases {
		t.Run(name, func(t *testing.T) {
			r := newSweepRig(t)
			r.rec.NodeKey, r.rec.TargetNodeKey = "Eng/Prep", "Eng/Review"
			arm(t, r)

			outcome, err := r.repair("step_completion")

			require.Error(t, err)
			assert.Equal(t, port.StaleLeft, outcome)
			require.NotNil(t, r.keys.rec)
			assert.Nil(t, r.keys.rec.Result, "the row stays for the next pass")
		})
	}
}

func TestRepairStale_InstanceNotYetAtTheTarget_KeepsTheRow(t *testing.T) {
	r := newSweepRig(t)
	r.rec.NodeKey, r.rec.TargetNodeKey = "Eng/Prep", "Eng/Review"
	r.request(t)
	r.steps.EXPECT().Task(gomock.Any(), gomock.Any(), r.rec.TaskID).Return(assignedTo(r.rec.ActorID, "COMPLETED", true), nil)
	r.live("Eng/Prep")

	outcome, err := r.repair("step_completion")

	require.NoError(t, err)
	assert.Equal(t, port.StaleLeft, outcome)
	require.NotNil(t, r.keys.rec)
	assert.Nil(t, r.keys.rec.Result)
}

func TestRepairStale_TransactionFails_LeavesAFailureRecordInPlaceOfTheRow(t *testing.T) {
	arm := func(t *testing.T) *sweepRig {
		r := newSweepRig(t)
		r.d.State = authoring.DeliverableInPreparation
		r.rec.NodeKey, r.rec.TargetNodeKey = "Eng/Prep", "Eng/Review"
		r.request(t)
		r.steps.EXPECT().Task(gomock.Any(), gomock.Any(), r.rec.TaskID).Return(assignedTo(r.rec.ActorID, "COMPLETED", true), nil)
		r.live("Eng/Review")
		r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.d.TenderID).Return(lifecycle.Tender{}, errors.New("the write failed"))
		return r
	}

	t.Run("the record is stored", func(t *testing.T) {
		r := arm(t)
		r.failures.EXPECT().Record(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, f portlc.TerminalFailure) error {
			assert.Equal(t, OpStepCompletionUnapplied, f.Operation)
			assert.Equal(t, &r.d.ID, f.SubjectID)
			raw, err := json.Marshal(f.Inputs)
			require.NoError(t, err)
			var rec stepRecord
			require.NoError(t, json.Unmarshal(raw, &rec))
			assert.Equal(t, r.rec, rec, "the runs job replays the step from it")
			return nil
		})

		outcome, err := r.repair("step_completion")

		require.ErrorContains(t, err, "the write failed")
		assert.Equal(t, port.StaleLeft, outcome)
		assert.Nil(t, r.keys.rec, "the row would be recorded again at every pass")
	})

	t.Run("the record is not stored", func(t *testing.T) {
		r := arm(t)
		r.failures.EXPECT().Record(gomock.Any(), gomock.Any()).Return(errors.New("the database is down"))

		outcome, err := r.repair("step_completion")

		require.ErrorContains(t, err, "the write failed")
		assert.Equal(t, port.StaleLeft, outcome)
		assert.NotNil(t, r.keys.rec, "the row stays for the next pass")
	})
}

func TestRepairStale_RowAlreadyCompleted_AppliesNothing(t *testing.T) {
	stored := idempotency.Result{Status: 200, Type: resultDeliverable, ID: uuid.New()}

	t.Run("before the sweep read it", func(t *testing.T) {
		r := newSweepRig(t)
		r.keys.rec.Result = &stored

		outcome, err := r.repair("step_completion")

		require.NoError(t, err)
		assert.Equal(t, port.StaleLeft, outcome)
		assert.Empty(t, r.entries)
	})

	t.Run("by a client retry while the sweep read the task", func(t *testing.T) {
		r := newSweepRig(t)
		r.rec.NodeKey = "Eng/Prep"
		r.request(t)
		met := false
		r.steps.EXPECT().Task(gomock.Any(), gomock.Any(), r.rec.TaskID).DoAndReturn(func(context.Context, identity.Identity, uuid.UUID) (portlc.Task, error) {
			r.keys.rec.Result, met = &stored, true
			return assignedTo(r.rec.ActorID, "COMPLETED", true), nil
		})

		outcome, err := r.repair("step_completion")

		require.NoError(t, err)
		require.True(t, met, "the retry completed the row between the engine read and the repair")
		assert.Equal(t, port.StaleLeft, outcome)
		assert.Equal(t, &stored, r.keys.rec.Result)
		assert.Empty(t, r.entries)
	})
}
