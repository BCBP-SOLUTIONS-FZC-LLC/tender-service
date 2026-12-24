package authoring

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	authoringCancelKey     = "cancel-key"
	authoringCancelPrepare = "prepare-node"
	authoringCancelReview  = "review-node"
)

// authoringCancelEnv wires CancelRun over strict fakes: any call a case does not expect fails the test.
type authoringCancelEnv struct {
	svc            *Authoring
	store          *authoringmocks.MockStore
	reads          *authoringmocks.MockReadStore
	gen            *authoringmocks.MockGeneration
	tenders        *lifecyclemocks.MockTenderAccess
	engine         *lifecyclemocks.MockWorkflowEngine
	keys           *mocks.MockIdempotencyStore
	log            *mocks.MockEvidenceLog
	cache          *mocks.MockCache
	tenant, tender uuid.UUID
	deliverable    authoring.Deliverable
	run            authoring.Run
	starter        identity.Identity
	stranger       identity.Identity
	admin          identity.Identity
	stageInstance  uuid.UUID
	generationID   string
	appended       []evidence.Draft
}

func newAuthoringCancelEnv(t *testing.T) *authoringCancelEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	e := &authoringCancelEnv{
		store:         authoringmocks.NewMockStore(ctrl),
		reads:         authoringmocks.NewMockReadStore(ctrl),
		gen:           authoringmocks.NewMockGeneration(ctrl),
		tenders:       lifecyclemocks.NewMockTenderAccess(ctrl),
		engine:        lifecyclemocks.NewMockWorkflowEngine(ctrl),
		keys:          mocks.NewMockIdempotencyStore(ctrl),
		log:           mocks.NewMockEvidenceLog(ctrl),
		cache:         mocks.NewMockCache(ctrl),
		tenant:        uuid.New(),
		tender:        uuid.New(),
		stageInstance: uuid.New(),
		generationID:  "gen-1",
	}
	prepare, review := authoringCancelPrepare, authoringCancelReview
	e.deliverable = authoring.Deliverable{
		ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender, StageID: uuid.New(),
		Nodes: authoring.NodeKeys{Prepare: &prepare, Review: &review},
	}
	e.starter = identity.Identity{TenantID: e.tenant, UserID: uuid.New(), RequestID: "req-starter"}
	e.stranger = identity.Identity{TenantID: e.tenant, UserID: uuid.New(), RequestID: "req-stranger"}
	e.admin = identity.Identity{TenantID: e.tenant, UserID: uuid.New(), RequestID: "req-admin", Roles: []string{identity.RoleTenderAdmin}}
	e.run = authoring.Run{
		ID: uuid.New(), TenantID: e.tenant, DeliverableID: e.deliverable.ID, StartedBy: e.starter.UserID, RecordVersion: 3,
		GenerationID: &e.generationID,
	}
	e.svc = New(Deps{
		Tx: tx, Store: e.store, Reads: e.reads, Tenders: e.tenders, Engine: e.engine, Cache: e.cache, Evidence: e.log,
		Writes: write.NewRunner(tx, e.keys), Lease: time.Minute, Generation: e.gen,
	})
	return e
}

func (e *authoringCancelEnv) cancel(id identity.Identity, recordVersion int64) (RunView, error) {
	return e.svc.CancelRun(context.Background(), id, &write.Key{Value: authoringCancelKey, Fingerprint: "fp"}, e.tender, e.run.ID, recordVersion)
}

func (e *authoringCancelEnv) freshKey() {
	e.keys.EXPECT().Lookup(gomock.Any(), e.tenant, authoringCancelKey).Return(nil, nil)
}

func (e *authoringCancelEnv) loadsTender() {
	e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelEdit, true).Return(lifecycle.Tender{ID: e.tender}, nil)
}

// readsRun answers the run read of the checks and, when after is set, the read of the answer after the commit.
func (e *authoringCancelEnv) readsRun(r authoring.Run, after *authoring.Run) {
	e.store.EXPECT().Run(gomock.Any(), e.tenant, e.run.ID).Return(r, nil)
	e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.deliverable.ID).Return(e.deliverable, nil)
	if after != nil {
		e.store.EXPECT().Run(gomock.Any(), e.tenant, e.run.ID).Return(*after, nil)
	}
}

func (e *authoringCancelEnv) stageHasInstance(steps []portlc.Step, err error) {
	e.reads.EXPECT().StageInstance(gomock.Any(), e.tenant, e.deliverable.StageID).Return(&e.stageInstance, nil)
	e.engine.EXPECT().OpenSteps(gomock.Any(), gomock.Any(), &e.stageInstance, (*uuid.UUID)(nil)).Return(steps, err)
}

func (e *authoringCancelEnv) claims(n int) {
	e.keys.EXPECT().Claim(gomock.Any(), e.tenant, authoringCancelKey, "fp", gomock.Any()).Return(nil, nil).Times(n)
}

func (e *authoringCancelEnv) ended(r authoring.Run) authoring.Run {
	at, reason := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), authoring.EndCancelled
	r.EndedAt, r.EndReason, r.RecordVersion = &at, &reason, r.RecordVersion+1
	return r
}

func (e *authoringCancelEnv) appends() {
	e.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
			e.appended = append(e.appended, d)
			return evidence.Entry{}, nil
		})
}

func TestCancelRun_PermittedCaller_EndsTheRunAsCancelled(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		caller       func(e *authoringCancelEnv) identity.Identity
		holdsStep    bool
		hasGenerated bool
	}{
		{
			name:         "the starter who holds no step skips the holder check",
			caller:       func(e *authoringCancelEnv) identity.Identity { return e.starter },
			hasGenerated: true,
		},
		{
			name:         "a Tender Admin who did not start the run skips the holder check",
			caller:       func(e *authoringCancelEnv) identity.Identity { return e.admin },
			hasGenerated: true,
		},
		{
			name:         "the holder of a Prepare-tier open step cancels and is cached as holder",
			caller:       func(e *authoringCancelEnv) identity.Identity { return e.stranger },
			holdsStep:    true,
			hasGenerated: true,
		},
		{
			name:   "a run with no generation id ends locally without a peer call",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.starter },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringCancelEnv(t)
			id := tc.caller(e)
			if !tc.hasGenerated {
				e.run.GenerationID = nil
			}
			after := e.ended(e.run)
			e.freshKey()
			e.loadsTender()
			e.readsRun(e.run, &after)
			if tc.holdsStep {
				e.stageHasInstance([]portlc.Step{
					{NodeKey: authoringCancelReview, Status: "READY", Holders: []uuid.UUID{id.UserID}},
					{NodeKey: authoringCancelPrepare, Status: "READY", Holders: []uuid.UUID{id.UserID}},
				}, nil)
				e.cache.EXPECT().Set(gomock.Any(), StepHolderKey(e.tenant, e.deliverable.ID, id.UserID), []byte{byte(authoring.TierPrepare)}, stepHolderTTL)
			}
			if tc.hasGenerated {
				e.claims(2)
				e.gen.EXPECT().CancelRun(gomock.Any(), e.tenant, portauth.CallerOf(id), e.generationID, authoringCancelKey).Return(nil)
				e.store.EXPECT().EndRun(gomock.Any(), e.run, gomock.Any(), authoring.EndCancelled).Return(after, nil)
			} else {
				e.claims(1)
				e.store.EXPECT().EndStartingRun(gomock.Any(), e.run, gomock.Any(), authoring.EndCancelled).Return(after, nil)
			}
			e.appends()
			e.keys.EXPECT().Complete(gomock.Any(), e.tenant, authoringCancelKey,
				idempotency.Result{Status: 200, Type: resultRun, ID: e.run.ID}).Return(nil)

			got, err := e.cancel(id, e.run.RecordVersion)

			require.NoError(t, err)
			assert.Equal(t, authoring.RunEnded, got.State())
			require.NotNil(t, got.EndReason)
			assert.Equal(t, authoring.EndCancelled, *got.EndReason)
			require.Len(t, e.appended, 1)
			entry := e.appended[0]
			assert.Equal(t, entryRunEnded, entry.EntryType)
			assert.Equal(t, e.tender, entry.ChainKey)
			assert.Equal(t, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, entry.Actor)
			assert.Equal(t, id.RequestID, entry.TraceID)
		})
	}
}

func TestCancelRun_RefusedOrFailed_AnswersTheCodeAndChangesNothing(t *testing.T) {
	t.Parallel()
	boom := errors.New("database unavailable")
	at := func(n int64) *int64 { return &n }
	otherTier := func(user uuid.UUID) portlc.Step {
		return portlc.Step{NodeKey: authoringCancelReview, Status: "READY", Holders: []uuid.UUID{user}}
	}
	cases := []struct {
		name    string
		version *int64
		caller  func(e *authoringCancelEnv) identity.Identity
		setup   func(e *authoringCancelEnv)
		want    *errcode.Code
		wantErr error
	}{
		{
			name:   "a stranger whose steps are of another tier, not open, or held by others is not a step holder",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.stranger },
			setup: func(e *authoringCancelEnv) {
				e.loadsTender()
				e.readsRun(e.run, nil)
				e.stageHasInstance([]portlc.Step{
					otherTier(e.stranger.UserID),
					{NodeKey: authoringCancelPrepare, Status: "COMPLETED", Holders: []uuid.UUID{e.stranger.UserID}},
					{NodeKey: authoringCancelPrepare, Status: "READY", Holders: []uuid.UUID{uuid.New()}},
				}, nil)
			},
			want: &errcode.NotStepHolder,
		},
		{
			name:   "a stranger is a non-holder before the ended check, so an ended run still answers 403",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.stranger },
			setup: func(e *authoringCancelEnv) {
				e.loadsTender()
				e.readsRun(e.ended(e.run), nil)
				e.stageHasInstance(nil, nil)
			},
			want: &errcode.NotStepHolder,
		},
		{
			name:   "a stage with no instance holds no step",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.stranger },
			setup: func(e *authoringCancelEnv) {
				e.loadsTender()
				e.readsRun(e.run, nil)
				e.reads.EXPECT().StageInstance(gomock.Any(), e.tenant, e.deliverable.StageID).Return(nil, nil)
			},
			want: &errcode.NotStepHolder,
		},
		{
			name:   "an open-steps failure of the workflow engine answers unavailable",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.stranger },
			setup: func(e *authoringCancelEnv) {
				e.loadsTender()
				e.readsRun(e.run, nil)
				e.stageHasInstance(nil, boom)
			},
			want: &errcode.WorkflowEngineUnavailable,
		},
		{
			name:   "a grant below edit level on a restricted Tender is refused",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.starter },
			setup: func(e *authoringCancelEnv) {
				e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelEdit, true).
					Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))
			},
			want: &errcode.GrantLevelInsufficient,
		},
		{
			name:   "a Tender that does not exist in the tenant is not found before the run is read",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.starter },
			setup: func(e *authoringCancelEnv) {
				e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelEdit, true).
					Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
			},
			want: &errcode.TenderNotFound,
		},
		{
			name:   "a run id with no run row is not found",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.starter },
			setup: func(e *authoringCancelEnv) {
				e.loadsTender()
				e.store.EXPECT().Run(gomock.Any(), e.tenant, e.run.ID).Return(authoring.Run{}, authoring.ErrNotFound)
			},
			want: &errcode.AutomationRunNotFound,
		},
		{
			name:   "a run whose Deliverable is not on the path Tender is not found",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.starter },
			setup: func(e *authoringCancelEnv) {
				e.loadsTender()
				e.store.EXPECT().Run(gomock.Any(), e.tenant, e.run.ID).Return(e.run, nil)
				e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.deliverable.ID).Return(authoring.Deliverable{}, authoring.ErrNotFound)
			},
			want: &errcode.AutomationRunNotFound,
		},
		{
			name:   "an ended run is refused before the version check",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.starter },
			setup: func(e *authoringCancelEnv) {
				e.loadsTender()
				e.readsRun(e.ended(e.run), nil)
			},
			version: at(-7),
			want:    &errcode.AutomationRunEnded,
		},
		{
			name:    "record version zero conflicts with the run's version",
			caller:  func(e *authoringCancelEnv) identity.Identity { return e.starter },
			version: at(0),
			setup: func(e *authoringCancelEnv) {
				e.loadsTender()
				e.readsRun(e.run, nil)
			},
			want: &errcode.OptimisticLockConflict,
		},
		{
			name:    "a negative record version conflicts with the run's version",
			caller:  func(e *authoringCancelEnv) identity.Identity { return e.starter },
			version: at(-1),
			setup: func(e *authoringCancelEnv) {
				e.loadsTender()
				e.readsRun(e.run, nil)
			},
			want: &errcode.OptimisticLockConflict,
		},
		{
			name:   "a database error reading the run is not mistaken for not found",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.starter },
			setup: func(e *authoringCancelEnv) {
				e.loadsTender()
				e.store.EXPECT().Run(gomock.Any(), e.tenant, e.run.ID).Return(authoring.Run{}, boom)
			},
			wantErr: boom,
		},
		{
			name:   "a database error reading the Deliverable is not mistaken for not found",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.starter },
			setup: func(e *authoringCancelEnv) {
				e.loadsTender()
				e.store.EXPECT().Run(gomock.Any(), e.tenant, e.run.ID).Return(e.run, nil)
				e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.deliverable.ID).Return(authoring.Deliverable{}, boom)
			},
			wantErr: boom,
		},
		{
			name:   "an unreachable generation service leaves the run live and answers unavailable",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.starter },
			setup: func(e *authoringCancelEnv) {
				e.loadsTender()
				e.readsRun(e.run, nil)
				e.claims(1)
				e.gen.EXPECT().CancelRun(gomock.Any(), e.tenant, gomock.Any(), e.generationID, authoringCancelKey).
					Return(errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout")))
			},
			want: &errcode.LlmUnavailable,
		},
		{
			name:   "a run in Starting that another writer ends before the local end has ended",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.starter },
			setup: func(e *authoringCancelEnv) {
				e.run.GenerationID = nil
				e.loadsTender()
				e.readsRun(e.run, nil)
				e.claims(1)
				// No peer call and no evidence entry: the strict fakes would fail either.
				e.store.EXPECT().EndStartingRun(gomock.Any(), e.run, gomock.Any(), authoring.EndCancelled).Return(authoring.Run{}, authoring.ErrNotFound)
				e.store.EXPECT().Run(gomock.Any(), e.tenant, e.run.ID).Return(e.ended(e.run), nil)
			},
			want: &errcode.AutomationRunEnded,
		},
		{
			name:   "a failed end-run update after the peer cancel leaves the run live with no evidence entry",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.starter },
			setup: func(e *authoringCancelEnv) {
				e.loadsTender()
				e.readsRun(e.run, nil)
				e.claims(2)
				e.gen.EXPECT().CancelRun(gomock.Any(), e.tenant, gomock.Any(), e.generationID, authoringCancelKey).Return(nil)
				e.store.EXPECT().EndRun(gomock.Any(), e.run, gomock.Any(), authoring.EndCancelled).Return(authoring.Run{}, boom)
			},
			wantErr: boom,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringCancelEnv(t)
			e.freshKey()
			tc.setup(e)
			version := e.run.RecordVersion
			if tc.version != nil {
				version = *tc.version
			}

			_, err := e.cancel(tc.caller(e), version)

			require.Error(t, err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				_, mapped := errcode.As(err)
				assert.False(t, mapped, "a database error is passed on unmapped for the generic error answer")
				return
			}
			got, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, *tc.want, got.Code)
			assert.Equal(t, tc.want.Status(), got.Code.Status())
		})
	}
}

func TestCancelRun_StoredRefusalKey_RepeatsTheRefusal(t *testing.T) {
	t.Parallel()
	e := newAuthoringCancelEnv(t)
	e.keys.EXPECT().Lookup(gomock.Any(), e.tenant, authoringCancelKey).Return(&idempotency.Record{
		Fingerprint: "fp",
		Result:      &idempotency.Result{Status: 409, Type: resultRefusal + errcode.ReopenNotPossible.Name(), ID: e.run.ID},
	}, nil)
	e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelView, false).Return(lifecycle.Tender{ID: e.tender}, nil)

	_, err := e.cancel(e.starter, e.run.RecordVersion)

	got, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.ReopenNotPossible, got.Code, "the stored code answers, with no other read or write")
	assert.Equal(t, 409, got.Code.Status())
}

func TestCancelRun_RunTheSubsystemNoLongerHas_EndsItAsCancelled(t *testing.T) {
	t.Parallel()
	e := newAuthoringCancelEnv(t)
	after := e.ended(e.run)
	e.freshKey()
	e.loadsTender()
	e.readsRun(e.run, &after)
	e.claims(2)
	e.gen.EXPECT().CancelRun(gomock.Any(), e.tenant, portauth.CallerOf(e.starter), e.generationID, authoringCancelKey).
		Return(errors.Join(portauth.ErrRunUnknown, errcode.New(errcode.LlmUnavailable, "")))
	e.store.EXPECT().EndRun(gomock.Any(), e.run, gomock.Any(), authoring.EndCancelled).Return(after, nil)
	e.appends()
	e.keys.EXPECT().Complete(gomock.Any(), e.tenant, authoringCancelKey, idempotency.Result{Status: 200, Type: resultRun, ID: e.run.ID}).Return(nil)

	got, err := e.cancel(e.starter, e.run.RecordVersion)

	require.NoError(t, err, "an accepted cancel")
	assert.Equal(t, authoring.RunEnded, got.State())
}

func TestCancelStartingRuns_RunThatStartsBeforeItIsEnded_IsLeftToTheJob(t *testing.T) {
	t.Parallel()
	e := newAuthoringCancelEnv(t)
	starting := e.run
	starting.GenerationID = nil
	e.store.EXPECT().LiveRun(gomock.Any(), e.tenant, e.deliverable.ID).Return(starting, nil)
	e.store.EXPECT().EndStartingRun(gomock.Any(), starting, gomock.Any(), authoring.EndCancelled).Return(authoring.Run{}, authoring.ErrNotFound)

	require.NoError(t, e.svc.cancelStartingRuns(context.Background(), e.starter, e.deliverable))
	assert.Empty(t, e.appended, "the started run is the job's to cancel (§7.3.13 step 6)")
}

func TestCancelRun_RunStartedAfterItWasRead_CancelsItAtTheGenerationSubsystem(t *testing.T) {
	t.Parallel()
	e := newAuthoringCancelEnv(t)
	starting, started := e.run, e.run
	starting.GenerationID = nil
	after := e.ended(started)
	e.freshKey()
	e.loadsTender()
	e.store.EXPECT().Run(gomock.Any(), e.tenant, e.run.ID).Return(starting, nil)
	e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.deliverable.ID).Return(e.deliverable, nil)
	e.claims(3)
	e.store.EXPECT().EndStartingRun(gomock.Any(), starting, gomock.Any(), authoring.EndCancelled).Return(authoring.Run{}, authoring.ErrNotFound)
	e.store.EXPECT().Run(gomock.Any(), e.tenant, e.run.ID).Return(started, nil)
	e.gen.EXPECT().CancelRun(gomock.Any(), e.tenant, portauth.CallerOf(e.starter), e.generationID, authoringCancelKey).Return(nil)
	e.store.EXPECT().EndRun(gomock.Any(), started, gomock.Any(), authoring.EndCancelled).Return(after, nil)
	e.appends()
	e.keys.EXPECT().Complete(gomock.Any(), e.tenant, authoringCancelKey, idempotency.Result{Status: 200, Type: resultRun, ID: e.run.ID}).Return(nil)
	e.store.EXPECT().Run(gomock.Any(), e.tenant, e.run.ID).Return(after, nil)

	got, err := e.cancel(e.starter, starting.RecordVersion)

	require.NoError(t, err)
	assert.Equal(t, authoring.RunEnded, got.State())
	require.Len(t, e.appended, 1)
	assert.Equal(t, entryRunEnded, e.appended[0].EntryType)
}

const authoringStartKey = "start-key"

// authoringStartEnv wires StartRun over strict fakes: any call a case does not expect fails the test.
type authoringStartEnv struct {
	svc            *Authoring
	store          *authoringmocks.MockStore
	reads          *authoringmocks.MockReadStore
	gen            *authoringmocks.MockGeneration
	principals     *authoringmocks.MockPrincipals
	tenders        *lifecyclemocks.MockTenderAccess
	engine         *lifecyclemocks.MockWorkflowEngine
	keys           *mocks.MockIdempotencyStore
	log            *mocks.MockEvidenceLog
	cache          *mocks.MockCache
	ents           *mocks.MockEntitlementSource
	counter        *mocks.MockCounter
	tenant, tender uuid.UUID
	instance       uuid.UUID
	tenderRow      lifecycle.Tender
	deliverable    authoring.Deliverable
	preparator     identity.Identity
	admin          identity.Identity
	principal      portauth.Principal
	current        authoring.Run
	appended       []evidence.Draft
	counted        []string
}

func newAuthoringStartEnv(t *testing.T) *authoringStartEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	e := &authoringStartEnv{
		store:      authoringmocks.NewMockStore(ctrl),
		reads:      authoringmocks.NewMockReadStore(ctrl),
		gen:        authoringmocks.NewMockGeneration(ctrl),
		principals: authoringmocks.NewMockPrincipals(ctrl),
		tenders:    lifecyclemocks.NewMockTenderAccess(ctrl),
		engine:     lifecyclemocks.NewMockWorkflowEngine(ctrl),
		keys:       mocks.NewMockIdempotencyStore(ctrl),
		log:        mocks.NewMockEvidenceLog(ctrl),
		cache:      mocks.NewMockCache(ctrl),
		ents:       mocks.NewMockEntitlementSource(ctrl),
		counter:    mocks.NewMockCounter(ctrl),
		tenant:     uuid.New(),
		tender:     uuid.New(),
		instance:   uuid.New(),
		principal:  portauth.Principal{ID: uuid.New(), Status: "active"},
	}
	prepare := authoringCancelPrepare
	e.tenderRow = lifecycle.Tender{ID: e.tender, State: lifecycle.StateActive}
	e.deliverable = authoring.Deliverable{
		ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender, StageID: uuid.New(), Nodes: authoring.NodeKeys{Prepare: &prepare},
		Eligibility: authoring.Generatable, State: authoring.DeliverableNotStarted, ProfileVersion: "pv-1",
	}
	e.preparator = identity.Identity{TenantID: e.tenant, UserID: uuid.New(), RequestID: "req-preparator"}
	e.admin = identity.Identity{TenantID: e.tenant, UserID: uuid.New(), RequestID: "req-admin", Roles: []string{identity.RoleTenderAdmin}}
	e.svc = New(Deps{
		Tx: tx, Store: e.store, Reads: e.reads, Tenders: e.tenders, Engine: e.engine, Cache: e.cache, Evidence: e.log, Generation: e.gen,
		Principals: e.principals, Entitlements: e.ents, Limiter: ratelimit.New(e.counter), GenerationLimit: ratelimit.Limit{PerUser: 2, PerTenant: 10},
		Writes: write.NewRunner(tx, e.keys), Lease: time.Minute,
	})
	return e
}

func (e *authoringStartEnv) start(id identity.Identity) (RunView, bool, error) {
	return e.svc.StartRun(context.Background(), id, &write.Key{Value: authoringStartKey, Fingerprint: "fp"}, e.tender, e.deliverable.ID,
		RunStart{AutoRelease: true})
}

func (e *authoringStartEnv) runID() uuid.UUID {
	return uuid.NewSHA1(e.tenant, []byte("automation-run:"+authoringStartKey))
}

func (e *authoringStartEnv) freshKey() {
	e.keys.EXPECT().Lookup(gomock.Any(), e.tenant, authoringStartKey).Return(nil, nil)
}

func (e *authoringStartEnv) loadsTender() {
	e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelEdit, true).Return(e.tenderRow, nil)
}

func (e *authoringStartEnv) readsDeliverable() {
	e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.deliverable.ID).Return(e.deliverable, nil)
}

// holdsPrepare answers the engine's open steps with the user holding the Prepare step.
func (e *authoringStartEnv) holdsPrepare(user uuid.UUID) {
	e.reads.EXPECT().StageInstance(gomock.Any(), e.tenant, e.deliverable.StageID).Return(&e.instance, nil)
	e.engine.EXPECT().OpenSteps(gomock.Any(), gomock.Any(), &e.instance, (*uuid.UUID)(nil)).Return(
		[]portlc.Step{{NodeKey: authoringCancelPrepare, Status: "READY", Holders: []uuid.UUID{user}}}, nil)
}

func (e *authoringStartEnv) tenantActive() {
	e.ents.EXPECT().Get(gomock.Any(), e.tenant).Return(port.Entitlements{State: "active"}, nil)
}

func (e *authoringStartEnv) noLiveRun() {
	e.store.EXPECT().LiveRun(gomock.Any(), e.tenant, e.deliverable.ID).Return(authoring.Run{}, authoring.ErrNotFound)
}

func (e *authoringStartEnv) principalActive() {
	e.principals.EXPECT().Principal(gomock.Any(), e.tenant).Return(e.principal, nil)
}

// underLimit counts the user's and the tenant's window once each, both below the limit.
func (e *authoringStartEnv) underLimit() {
	e.counter.EXPECT().Incr(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, key string, _ time.Duration) (int64, error) {
			e.counted = append(e.counted, key)
			return 1, nil
		}).Times(2)
}

// checksPass is every read that precedes the claim; a holder is the non-admin whose Prepare step the engine reports.
func (e *authoringStartEnv) checksPass(holder *identity.Identity) {
	e.freshKey()
	e.loadsTender()
	e.readsDeliverable()
	if holder != nil {
		e.holdsPrepare(holder.UserID)
		e.cache.EXPECT().Set(gomock.Any(), StepHolderKey(e.tenant, e.deliverable.ID, holder.UserID), []byte{byte(authoring.TierPrepare)}, stepHolderTTL)
	}
	e.tenantActive()
	e.noLiveRun()
	e.principalActive()
	e.underLimit()
}

// claimsAndInserts is the claim transaction of a new key: the key row with its lease, the run in Starting and its entry.
func (e *authoringStartEnv) claimsAndInserts() {
	e.keys.EXPECT().Claim(gomock.Any(), e.tenant, authoringStartKey, "fp", gomock.Any()).Return(nil, nil).Times(2)
	e.store.EXPECT().InsertRun(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, r authoring.Run) (authoring.Run, error) {
		e.current = r
		return r, nil
	})
	e.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		e.appended = append(e.appended, d)
		return evidence.Entry{}, nil
	}).AnyTimes()
}

func (e *authoringStartEnv) readsCurrentRun(times int) {
	e.store.EXPECT().Run(gomock.Any(), e.tenant, e.runID()).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID) (authoring.Run, error) {
		return e.current, nil
	}).Times(times)
}

// peerAccepts answers the start call with a generation, stores its ids on the run and completes the key as created.
func (e *authoringStartEnv) peerAccepts(id identity.Identity, call *portauth.RunCall) {
	e.claimsAndInserts()
	e.gen.EXPECT().StartRun(gomock.Any(), e.tenant, portauth.CallerOf(id), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ portauth.Caller, c portauth.RunCall) (portauth.RunStarted, error) {
			*call = c
			return portauth.RunStarted{GenerationID: "gen-1", ArtefactID: "art-1"}, nil
		})
	e.readsCurrentRun(2)
	e.storesGeneration()
	e.keys.EXPECT().Complete(gomock.Any(), e.tenant, authoringStartKey,
		idempotency.Result{Status: 201, Type: resultRun, ID: e.runID()}).Return(nil)
}

func (e *authoringStartEnv) storesGeneration() {
	e.store.EXPECT().SetRunGeneration(gomock.Any(), gomock.Any(), "gen-1", "art-1").DoAndReturn(
		func(_ context.Context, r authoring.Run, gen, art string) (authoring.Run, error) {
			r.GenerationID, r.ArtefactID = &gen, &art
			e.current = r
			return r, nil
		})
}

func TestStartRun_RefusedBeforeTheClaim_AnswersTheCodeAndWritesNothing(t *testing.T) {
	t.Parallel()
	boom := errors.New("database unavailable")
	closedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		name    string
		caller  func(e *authoringStartEnv) identity.Identity
		setup   func(e *authoringStartEnv)
		want    *errcode.Code
		wantErr error
	}{
		{
			name:   "a grant below edit level on a restricted Tender is refused before the Deliverable is read",
			caller: func(e *authoringStartEnv) identity.Identity { return e.admin },
			setup: func(e *authoringStartEnv) {
				e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelEdit, true).
					Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))
			},
			want: &errcode.GrantLevelInsufficient,
		},
		{
			name:   "a caller with no grant on a restricted Tender finds no Tender",
			caller: func(e *authoringStartEnv) identity.Identity { return e.admin },
			setup: func(e *authoringStartEnv) {
				e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelEdit, true).
					Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
			},
			want: &errcode.TenderNotFound,
		},
		{
			name:   "a Deliverable unknown to the tenant and Tender is not found",
			caller: func(e *authoringStartEnv) identity.Identity { return e.admin },
			setup: func(e *authoringStartEnv) {
				e.loadsTender()
				e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.deliverable.ID).Return(authoring.Deliverable{}, authoring.ErrNotFound)
			},
			want: &errcode.DeliverableNotFound,
		},
		{
			name:   "a non-admin on a stage with no workflow instance holds no step",
			caller: func(e *authoringStartEnv) identity.Identity { return e.preparator },
			setup: func(e *authoringStartEnv) {
				e.loadsTender()
				e.readsDeliverable()
				e.reads.EXPECT().StageInstance(gomock.Any(), e.tenant, e.deliverable.StageID).Return(nil, nil)
			},
			want: &errcode.NotStepHolder,
		},
		{
			name:   "a stage-instance read failure is passed on, not treated as no instance",
			caller: func(e *authoringStartEnv) identity.Identity { return e.preparator },
			setup: func(e *authoringStartEnv) {
				e.loadsTender()
				e.readsDeliverable()
				e.reads.EXPECT().StageInstance(gomock.Any(), e.tenant, e.deliverable.StageID).Return(nil, boom)
			},
			wantErr: boom,
		},
		{
			name:   "a Tender with a terminal time is closed",
			caller: func(e *authoringStartEnv) identity.Identity { return e.admin },
			setup: func(e *authoringStartEnv) {
				e.tenderRow.TerminalAt = &closedAt
				e.loadsTender()
				e.readsDeliverable()
				e.tenantActive()
			},
			want: &errcode.TenderClosed,
		},
		{
			name:   "a Tender in a closed state is closed",
			caller: func(e *authoringStartEnv) identity.Identity { return e.admin },
			setup: func(e *authoringStartEnv) {
				e.tenderRow.State = lifecycle.StateLost
				e.loadsTender()
				e.readsDeliverable()
				e.tenantActive()
			},
			want: &errcode.TenderClosed,
		},
		{
			name:   "a user over the generation limit is refused with the window left, after every state check",
			caller: func(e *authoringStartEnv) identity.Identity { return e.admin },
			setup: func(e *authoringStartEnv) {
				e.loadsTender()
				e.readsDeliverable()
				e.tenantActive()
				e.noLiveRun()
				e.principalActive()
				e.counter.EXPECT().Incr(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, key string, _ time.Duration) (int64, error) {
						e.counted = append(e.counted, key)
						return 3, nil
					})
			},
			want: &errcode.RateLimited,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringStartEnv(t)
			e.freshKey()
			tc.setup(e)

			_, _, err := e.start(tc.caller(e))

			require.Error(t, err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				_, mapped := errcode.As(err)
				assert.False(t, mapped, "a store error is passed on unmapped for the generic error answer")
				return
			}
			got, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, *tc.want, got.Code)
			assert.Equal(t, tc.want.Status(), got.Code.Status())
			if *tc.want == errcode.RateLimited {
				require.Len(t, e.counted, 1)
				assert.Contains(t, e.counted[0], "tnd:rl:"+e.tenant.String()+":generation:"+e.admin.UserID.String()+":", "the limiter is keyed by tenant and user")
				assert.Positive(t, got.RetryAfter)
				assert.LessOrEqual(t, got.RetryAfter, time.Minute)
			}
		})
	}
}

func TestStartRun_NonAdminHolder_BypassesTheHolderCacheAndWritesIt(t *testing.T) {
	t.Parallel()
	e := newAuthoringStartEnv(t)
	e.checksPass(&e.preparator)
	var call portauth.RunCall
	e.peerAccepts(e.preparator, &call)

	got, started, err := e.start(e.preparator)

	require.NoError(t, err, "the strict cache fake has no Get, so a read of the holder answer fails the test")
	assert.True(t, started)
	assert.Equal(t, authoring.RunStarted, got.State())
	assert.Equal(t, e.runID(), call.RunID)
}

func TestStartRun_PeerCall_CarriesTheDeliverableAndTenderFieldsWhenSet(t *testing.T) {
	t.Parallel()
	skeleton, regime, structure := "offer_db", "eu_directive", "two_envelope"
	cases := []struct {
		name                    string
		skeleton, regime, strct *string
		want                    func(e *authoringStartEnv) portauth.RunCall
	}{
		{
			name:     "a Deliverable skeleton key, Tender regime and structure are sent",
			skeleton: &skeleton, regime: &regime, strct: &structure,
			want: func(e *authoringStartEnv) portauth.RunCall {
				return portauth.RunCall{
					RunID: e.runID(), TenderID: e.tender, DeliverableID: e.deliverable.ID, ProfileVersion: "pv-1",
					Capability: skeleton, Regime: regime, Structure: structure,
					Recipients: []authoring.Recipient{{Kind: "user", ID: e.admin.UserID}},
				}
			},
		},
		{
			name: "each is empty when unset",
			want: func(e *authoringStartEnv) portauth.RunCall {
				return portauth.RunCall{
					RunID: e.runID(), TenderID: e.tender, DeliverableID: e.deliverable.ID, ProfileVersion: "pv-1",
					Recipients: []authoring.Recipient{{Kind: "user", ID: e.admin.UserID}},
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringStartEnv(t)
			e.deliverable.SkeletonKey = tc.skeleton
			e.tenderRow.Regime, e.tenderRow.Structure = tc.regime, tc.strct
			e.checksPass(nil)
			var call portauth.RunCall
			e.peerAccepts(e.admin, &call)

			_, _, err := e.start(e.admin)

			require.NoError(t, err)
			assert.Equal(t, tc.want(e), call)
		})
	}
}

func TestStartRun_RestrictedTender_SendsOnlyTheUsersWithAGrant(t *testing.T) {
	t.Parallel()
	allowed, denied := uuid.New(), uuid.New()
	cases := []struct {
		name  string
		asked []authoring.Recipient
		want  func(e *authoringStartEnv) []authoring.Recipient
	}{
		{
			name:  "a user with no grant and a department are left out",
			asked: []authoring.Recipient{{Kind: "user", ID: denied}, {Kind: "department", ID: uuid.New()}, {Kind: "user", ID: allowed}},
			want: func(*authoringStartEnv) []authoring.Recipient {
				return []authoring.Recipient{{Kind: "user", ID: allowed}}
			},
		},
		{
			name:  "with none left the starter alone",
			asked: []authoring.Recipient{{Kind: "user", ID: denied}},
			want: func(e *authoringStartEnv) []authoring.Recipient {
				return []authoring.Recipient{{Kind: "user", ID: e.admin.UserID}}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringStartEnv(t)
			e.tenderRow.Restricted = true
			grants := mocks.NewMockGrants(gomock.NewController(t))
			grants.EXPECT().BatchCheck(gomock.Any(), e.tenant, gomock.Any()).DoAndReturn(
				func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
					out := make([]access.Grant, len(pairs))
					for i, p := range pairs {
						if p.UserID == allowed {
							out[i] = access.Grant{Level: access.LevelView}
						}
					}
					return out, nil
				})
			e.svc.d.Grants = grants
			e.checksPass(nil)
			var call portauth.RunCall
			e.peerAccepts(e.admin, &call)

			_, _, err := e.svc.StartRun(context.Background(), e.admin, &write.Key{Value: authoringStartKey, Fingerprint: "fp"},
				e.tender, e.deliverable.ID, RunStart{Recipients: tc.asked})

			require.NoError(t, err)
			assert.Equal(t, tc.want(e), call.Recipients)
			assert.Equal(t, tc.want(e), e.current.Recipients, "the stored run holds what was sent")
		})
	}
}

func TestStartRun_PeerRefuses_EndsTheRunAsStartFailedAndAnswersTheCode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		code errcode.Code
	}{
		{"the peer sees the Tender closed", errcode.TenderClosed},
		{"the peer sees the tenant not active", errcode.TenantNotActive},
		{"the peer refuses the input size", errcode.UserInputOverBudget},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringStartEnv(t)
			e.checksPass(nil)
			e.claimsAndInserts()
			refusal := errcode.Wrap(tc.code, "", errors.Join(portauth.ErrRefused, errors.New("peer refused")))
			e.gen.EXPECT().StartRun(gomock.Any(), e.tenant, portauth.CallerOf(e.admin), gomock.Any()).Return(portauth.RunStarted{}, refusal)
			e.readsCurrentRun(1)
			e.store.EXPECT().EndRun(gomock.Any(), gomock.Any(), gomock.Any(), authoring.EndStartFailed).DoAndReturn(
				func(_ context.Context, r authoring.Run, at time.Time, reason string) (authoring.Run, error) {
					r.EndedAt, r.EndReason = &at, &reason
					return r, nil
				})
			e.keys.EXPECT().Complete(gomock.Any(), e.tenant, authoringStartKey,
				idempotency.Result{Status: tc.code.Status(), Type: resultRefusal + tc.code.Name(), ID: e.runID()}).Return(nil)

			_, started, err := e.start(e.admin)

			got, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, tc.code, got.Code)
			assert.Equal(t, tc.code.Status(), got.Code.Status())
			assert.False(t, started)
			require.Len(t, e.appended, 2)
			assert.Equal(t, entryRunStart, e.appended[0].EntryType)
			ended := e.appended[1]
			assert.Equal(t, entryRunEnded, ended.EntryType)
			assert.Equal(t, authoring.EndStartFailed, ended.Payload["end_reason"])
			assert.Equal(t, sourcePerson, ended.Payload["source"])
			assert.Equal(t, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: e.admin.UserID}, ended.Actor)
		})
	}
}

func TestStartRun_RunCancelledWhileTheStartCallRan_CancelsTheNewGeneration(t *testing.T) {
	t.Parallel()
	e := newAuthoringStartEnv(t)
	e.checksPass(nil)
	e.claimsAndInserts()
	e.gen.EXPECT().StartRun(gomock.Any(), e.tenant, portauth.CallerOf(e.admin), gomock.Any()).Return(portauth.RunStarted{GenerationID: "gen-1", ArtefactID: "art-1"}, nil)
	cancelled := authoring.EndCancelled
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	e.store.EXPECT().Run(gomock.Any(), e.tenant, e.runID()).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID) (authoring.Run, error) {
		return e.current, nil
	})
	e.store.EXPECT().SetRunGeneration(gomock.Any(), gomock.Any(), "gen-1", "art-1").Return(authoring.Run{}, authoring.ErrNotFound)
	e.store.EXPECT().Run(gomock.Any(), e.tenant, e.runID()).DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID) (authoring.Run, error) {
		r := e.current
		r.EndedAt, r.EndReason = &at, &cancelled
		return r, nil
	}).Times(2)
	e.keys.EXPECT().Complete(gomock.Any(), e.tenant, authoringStartKey, idempotency.Result{Status: 201, Type: resultRun, ID: e.runID()}).Return(nil)
	e.gen.EXPECT().CancelRun(gomock.Any(), e.tenant, portauth.CallerOf(e.admin), "gen-1", "orphan:"+e.runID().String()).Return(nil)

	_, _, err := e.start(e.admin)

	require.NoError(t, err)
}

func TestStartRun_RunReadAfterThePeerCallFails_LeavesTheRunStartingAndTheKeyUnfinished(t *testing.T) {
	t.Parallel()
	boom := errors.New("database unavailable")
	e := newAuthoringStartEnv(t)
	e.checksPass(nil)
	e.claimsAndInserts()
	e.gen.EXPECT().StartRun(gomock.Any(), e.tenant, portauth.CallerOf(e.admin), gomock.Any()).Return(portauth.RunStarted{GenerationID: "gen-1", ArtefactID: "art-1"}, nil)
	e.store.EXPECT().Run(gomock.Any(), e.tenant, e.runID()).Return(authoring.Run{}, boom)

	_, _, err := e.start(e.admin)

	require.ErrorIs(t, err, boom, "no SetRunGeneration and no Complete are expected, so the run stays in Starting for reconciliation")
	_, mapped := errcode.As(err)
	assert.False(t, mapped, "an unmapped error answers 500 INTERNAL_ERROR")
}

const authoringReleaseKey = "release-key"

// authoringReleaseEnv is the cancel env with a Deliverable that has an owning department, answering ReleaseOutline.
func authoringReleaseEnv(t *testing.T) *authoringCancelEnv {
	t.Helper()
	e := newAuthoringCancelEnv(t)
	e.deliverable.OwningDepartmentID = uuid.New()
	return e
}

func authoringRelease(e *authoringCancelEnv, id identity.Identity, version int) (RunView, error) {
	return e.svc.ReleaseOutline(context.Background(), id, &write.Key{Value: authoringReleaseKey, Fingerprint: "fp"}, e.tender, e.deliverable.ID, version)
}

// authoringReleaseChecks answers the key lookup, the Tender load and the Deliverable and live-run reads that precede the peer call.
func authoringReleaseChecks(e *authoringCancelEnv, t lifecycle.Tender) {
	e.keys.EXPECT().Lookup(gomock.Any(), e.tenant, authoringReleaseKey).Return(nil, nil)
	e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelEdit, true).Return(t, nil)
	e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.deliverable.ID).Return(e.deliverable, nil)
	e.store.EXPECT().LiveRun(gomock.Any(), e.tenant, e.deliverable.ID).Return(e.run, nil)
}

func TestReleaseOutline_PermittedCaller_ReleasesWithTheCallersIdentityAndKey(t *testing.T) {
	t.Parallel()
	const version = 2
	cases := []struct {
		name   string
		caller func(e *authoringCancelEnv) identity.Identity
		state  lifecycle.State
	}{
		{
			name:   "a Tender Admin with no level in the owning department",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.admin },
			state:  lifecycle.StateActive,
		},
		{
			name:   "a Tender Admin on a Tender that is On hold, which the outline release does not refuse",
			caller: func(e *authoringCancelEnv) identity.Identity { return e.admin },
			state:  lifecycle.StateOnHold,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := authoringReleaseEnv(t)
			id := tc.caller(e)
			at, by, auto, v := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), id.UserID, false, version
			released := e.run
			released.OutlineVersion, released.OutlineReleasedBy, released.OutlineReleasedAt, released.OutlineAutomatic = &v, &by, &at, &auto
			authoringReleaseChecks(e, lifecycle.Tender{ID: e.tender, State: tc.state})
			e.keys.EXPECT().Claim(gomock.Any(), e.tenant, authoringReleaseKey, "fp", gomock.Any()).Return(nil, nil).Times(2)
			e.gen.EXPECT().ApproveOutline(gomock.Any(), e.tenant, portauth.CallerOf(id), e.generationID, version, authoringReleaseKey).Return(nil)
			e.store.EXPECT().ReleaseOutline(gomock.Any(), e.run, version, id.UserID, false).Return(released, nil)
			e.appends()
			e.keys.EXPECT().Complete(gomock.Any(), e.tenant, authoringReleaseKey,
				idempotency.Result{Status: 200, Type: resultRun, ID: e.run.ID}).Return(nil)
			e.store.EXPECT().Run(gomock.Any(), e.tenant, e.run.ID).Return(released, nil)

			got, err := authoringRelease(e, id, version)

			require.NoError(t, err)
			assert.Equal(t, authoring.RunOutlineReleased, got.State())
			require.Len(t, e.appended, 1)
			entry := e.appended[0]
			assert.Equal(t, entryOutline, entry.EntryType)
			assert.Equal(t, e.tender, entry.ChainKey)
			assert.Equal(t, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, entry.Actor)
			assert.Equal(t, version, entry.Payload["outline_version"])
			assert.Equal(t, id.UserID, entry.Payload["released_by"])
		})
	}
}

func TestReleaseOutline_RefusedOrFailed_AnswersTheCodeAndReleasesNothing(t *testing.T) {
	t.Parallel()
	const version = 2
	cases := []struct {
		name  string
		setup func(e *authoringCancelEnv)
		want  errcode.Code
	}{
		{
			name: "a restricted Tender whose grant is below edit level answers the gate's code",
			setup: func(e *authoringCancelEnv) {
				e.keys.EXPECT().Lookup(gomock.Any(), e.tenant, authoringReleaseKey).Return(nil, nil)
				e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))
			},
			want: errcode.GrantLevelInsufficient,
		},
		{
			name: "a Tender that is missing, of another tenant or hidden answers the gate's code",
			setup: func(e *authoringCancelEnv) {
				e.keys.EXPECT().Lookup(gomock.Any(), e.tenant, authoringReleaseKey).Return(nil, nil)
				e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
			},
			want: errcode.TenderNotFound,
		},
		{
			name: "the generation subsystem being down answers LLM_UNAVAILABLE and the run stays Started",
			setup: func(e *authoringCancelEnv) {
				authoringReleaseChecks(e, lifecycle.Tender{ID: e.tender, State: lifecycle.StateActive})
				e.keys.EXPECT().Claim(gomock.Any(), e.tenant, authoringReleaseKey, "fp", gomock.Any()).Return(nil, nil)
				e.gen.EXPECT().ApproveOutline(gomock.Any(), e.tenant, gomock.Any(), e.generationID, version, authoringReleaseKey).Return(errcode.New(errcode.LlmUnavailable, ""))
				e.gen.EXPECT().Run(gomock.Any(), e.tenant, e.generationID).Return(portauth.RunState{}, errcode.New(errcode.LlmUnavailable, ""))
			},
			want: errcode.LlmUnavailable,
		},
		{
			name: "a run that left Started after the state check answers OUTLINE_NOT_READY and appends no entry",
			setup: func(e *authoringCancelEnv) {
				authoringReleaseChecks(e, lifecycle.Tender{ID: e.tender, State: lifecycle.StateActive})
				e.keys.EXPECT().Claim(gomock.Any(), e.tenant, authoringReleaseKey, "fp", gomock.Any()).Return(nil, nil).Times(2)
				e.gen.EXPECT().ApproveOutline(gomock.Any(), e.tenant, gomock.Any(), e.generationID, version, authoringReleaseKey).Return(nil)
				e.store.EXPECT().ReleaseOutline(gomock.Any(), e.run, version, gomock.Any(), false).Return(authoring.Run{}, authoring.ErrNotFound)
			},
			want: errcode.OutlineNotReady,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := authoringReleaseEnv(t)
			tc.setup(e)

			_, err := authoringRelease(e, e.admin, version)

			got, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, tc.want, got.Code)
			assert.Equal(t, tc.want.Status(), got.Code.Status())
			assert.Empty(t, e.appended)
		})
	}
}

func TestReleaseOutline_ClosedTender_AnswersTenderClosedAndReadsNothingElse(t *testing.T) {
	t.Parallel()
	terminal := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		name   string
		tender lifecycle.Tender
	}{
		{"a Tender with terminal_at set", lifecycle.Tender{State: lifecycle.StateActive, TerminalAt: &terminal}},
		{"a Tender in a closed state", lifecycle.Tender{State: lifecycle.StateLost}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := authoringReleaseEnv(t)
			tc.tender.ID = e.tender
			e.keys.EXPECT().Lookup(gomock.Any(), e.tenant, authoringReleaseKey).Return(nil, nil)
			e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelEdit, true).Return(tc.tender, nil)

			_, err := authoringRelease(e, e.admin, 2)

			got, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, errcode.TenderClosed, got.Code, "no Deliverable, run or peer call follows: the mocks expect none")
		})
	}
}

func TestReleaseOutline_OutlineVersionStale_NamesTheCurrentOutlineVersionWhenTheRunIsReadable(t *testing.T) {
	t.Parallel()
	current := 3
	cases := []struct {
		name string
		run  portauth.RunState
		err  error
		want any
	}{
		{"the run names its outline version", portauth.RunState{OutlineState: "ready", OutlineVersion: &current}, nil, 3},
		{"the run holds no outline version", portauth.RunState{OutlineState: "pending"}, nil, nil},
		{"the run cannot be read", portauth.RunState{}, errcode.New(errcode.LlmUnavailable, ""), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := authoringReleaseEnv(t)
			authoringReleaseChecks(e, lifecycle.Tender{ID: e.tender, State: lifecycle.StateActive})
			e.keys.EXPECT().Claim(gomock.Any(), e.tenant, authoringReleaseKey, "fp", gomock.Any()).Return(nil, nil)
			e.gen.EXPECT().ApproveOutline(gomock.Any(), e.tenant, gomock.Any(), e.generationID, 2, authoringReleaseKey).Return(errcode.New(errcode.OutlineVersionStale, ""))
			e.gen.EXPECT().Run(gomock.Any(), e.tenant, e.generationID).Return(tc.run, tc.err)

			_, err := authoringRelease(e, e.admin, 2)

			got, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, errcode.OutlineVersionStale, got.Code)
			if tc.want == nil {
				assert.NotContains(t, got.Extensions, "current_outline_version")
				return
			}
			assert.Equal(t, tc.want, got.Extensions["current_outline_version"])
		})
	}
}

func TestGenerationProgress_IdWithPathCharacters_AnswersGenerationNotFoundWithoutCallingThePeer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		id   string
	}{
		{name: "a slash", id: "a/b"},
		{name: "a question mark", id: "a?x=1"},
		{name: "a parent-directory segment", id: "../runs"},
		{name: "a traversal that reaches another route", id: "..%2Fgenerations/other"},
		{name: "64 characters of path characters", id: strings.Repeat("/?.", 21) + "."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringCancelEnv(t)
			e.tenders.EXPECT().Load(gomock.Any(), e.starter, e.tender, access.LevelView, false).Return(lifecycle.Tender{ID: e.tender}, nil)
			e.store.EXPECT().RunByGeneration(gomock.Any(), e.tenant, tc.id).Return(authoring.Run{}, authoring.ErrNotFound)
			e.store.EXPECT().Citation(gomock.Any(), e.tenant, tc.id).Return(authoring.Citation{}, authoring.ErrNotFound)

			_, runID, err := e.svc.GenerationProgress(context.Background(), e.starter, e.tender, tc.id)

			got, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, errcode.GenerationNotFound, got.Code)
			assert.Nil(t, runID)
		})
	}
}

func TestGenerationProgress_LookupFails_ReturnsTheDatabaseErrorAndOnlyAnAbsentRowIsNotFound(t *testing.T) {
	t.Parallel()
	down := errors.New("database down")
	cases := []struct {
		name       string
		arrange    func(e *authoringCancelEnv)
		wantAbsent bool
	}{
		{name: "the run lookup fails", arrange: func(e *authoringCancelEnv) {
			e.store.EXPECT().RunByGeneration(gomock.Any(), e.tenant, "gen-1").Return(authoring.Run{}, down)
		}},
		{name: "the Deliverable of the run fails to read", arrange: func(e *authoringCancelEnv) {
			e.store.EXPECT().RunByGeneration(gomock.Any(), e.tenant, "gen-1").Return(e.run, nil)
			e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.run.DeliverableID).Return(authoring.Deliverable{}, down)
		}},
		{name: "the Deliverable of the run is not of the Tender", wantAbsent: true, arrange: func(e *authoringCancelEnv) {
			e.store.EXPECT().RunByGeneration(gomock.Any(), e.tenant, "gen-1").Return(e.run, nil)
			e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.run.DeliverableID).Return(authoring.Deliverable{}, authoring.ErrNotFound)
		}},
		{name: "the citation lookup fails", arrange: func(e *authoringCancelEnv) {
			e.store.EXPECT().RunByGeneration(gomock.Any(), e.tenant, "gen-1").Return(authoring.Run{}, authoring.ErrNotFound)
			e.store.EXPECT().Citation(gomock.Any(), e.tenant, "gen-1").Return(authoring.Citation{}, down)
		}},
		{name: "the Section of the citation fails to read", arrange: func(e *authoringCancelEnv) {
			c := authoring.Citation{SectionID: uuid.New()}
			e.store.EXPECT().RunByGeneration(gomock.Any(), e.tenant, "gen-1").Return(authoring.Run{}, authoring.ErrNotFound)
			e.store.EXPECT().Citation(gomock.Any(), e.tenant, "gen-1").Return(c, nil)
			e.reads.EXPECT().Section(gomock.Any(), e.tenant, e.tender, c.SectionID).Return(authoring.Section{}, down)
		}},
		{name: "the Section of the citation is not of the Tender", wantAbsent: true, arrange: func(e *authoringCancelEnv) {
			c := authoring.Citation{SectionID: uuid.New()}
			e.store.EXPECT().RunByGeneration(gomock.Any(), e.tenant, "gen-1").Return(authoring.Run{}, authoring.ErrNotFound)
			e.store.EXPECT().Citation(gomock.Any(), e.tenant, "gen-1").Return(c, nil)
			e.reads.EXPECT().Section(gomock.Any(), e.tenant, e.tender, c.SectionID).Return(authoring.Section{}, authoring.ErrNotFound)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringCancelEnv(t)
			e.tenders.EXPECT().Load(gomock.Any(), e.starter, e.tender, access.LevelView, false).Return(lifecycle.Tender{ID: e.tender}, nil)
			tc.arrange(e)

			_, runID, err := e.svc.GenerationProgress(context.Background(), e.starter, e.tender, "gen-1")

			assert.Nil(t, runID)
			if tc.wantAbsent {
				got, ok := errcode.As(err)
				require.True(t, ok)
				assert.Equal(t, errcode.GenerationNotFound, got.Code)
				return
			}
			require.ErrorIs(t, err, down)
			_, isCode := errcode.As(err)
			assert.False(t, isCode, "a database failure is no catalogue code, so the route answers INTERNAL_ERROR")
		})
	}
}
