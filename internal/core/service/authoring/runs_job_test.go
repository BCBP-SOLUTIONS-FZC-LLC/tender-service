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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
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
	unaligned := r.failure(OpForceBackUnaligned, []byte(`{}`))
	r.claim(resolved, unaligned)

	changed, failed := r.pass(t)

	assert.Zero(t, changed)
	assert.Zero(t, failed, "a record the alignment pass owns, or one an operator resolved, is no concern of the replay")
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
