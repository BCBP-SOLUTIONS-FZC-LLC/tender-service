package authoring

import (
	"context"
	"errors"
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
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// completedKeyService is an Authoring service whose key "k" is finished with the given resource. Only the Tender access
// and, when named, the Store are wired: any other read of the stored result fails the test.
func completedKeyService(t *testing.T, tenant, resource uuid.UUID) (*Authoring, *lifecyclemocks.MockTenderAccess, *authoringmocks.MockStore) {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	keys.EXPECT().Lookup(gomock.Any(), tenant, "k").Return(&idempotency.Record{Fingerprint: "f",
		Result: &idempotency.Result{Status: 201, Type: "stored", ID: resource}}, nil)
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	store := authoringmocks.NewMockStore(ctrl)
	return New(Deps{Tx: tx, Tenders: tenders, Store: store, Writes: write.NewRunner(tx, keys)}), tenders, store
}

func TestReplayOfACompletedKeyChecksAccess(t *testing.T) {
	ctx := context.Background()
	tenant, tender, part, version := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	id := identity.Identity{TenantID: tenant, UserID: uuid.New()}
	key := &write.Key{Value: "k", Fingerprint: "f"}
	routes := map[string]func(a *Authoring) error{
		"submit a draft": func(a *Authoring) error {
			_, _, err := a.SubmitDraft(ctx, id, key, tender, part, Submission{})
			return err
		},
		"submit a generation": func(a *Authoring) error {
			_, _, err := a.SubmitGeneration(ctx, id, key, tender, part, Submission{})
			return err
		},
		"submit for review": func(a *Authoring) error {
			_, _, err := a.SubmitForReview(ctx, id, key, tender, part, 1)
			return err
		},
		"force back": func(a *Authoring) error {
			_, _, err := a.ForceBack(ctx, id, key, tender, part, "r", 1, false)
			return err
		},
		"reopen": func(a *Authoring) error {
			_, _, err := a.ForceBack(ctx, id, key, tender, part, "r", 1, true)
			return err
		},
		"move the profile": func(a *Authoring) error {
			_, _, err := a.MoveProfile(ctx, id, key, tender, part, "2", "r", 1)
			return err
		},
		"abandon": func(a *Authoring) error {
			_, _, err := a.Abandon(ctx, id, key, tender, part, "r", 1)
			return err
		},
		"start a run": func(a *Authoring) error {
			_, _, err := a.StartRun(ctx, id, key, tender, part, RunStart{})
			return err
		},
		"release an outline": func(a *Authoring) error {
			_, err := a.ReleaseOutline(ctx, id, key, tender, part, 1)
			return err
		},
		"cancel a run": func(a *Authoring) error {
			_, err := a.CancelRun(ctx, id, key, tender, part, 1)
			return err
		},
		"answer a participation question": func(a *Authoring) error {
			_, _, err := a.AnswerQuestion(ctx, id, key, tender, part, true, 1)
			return err
		},
		"record a review outcome": func(a *Authoring) error {
			_, _, err := a.RecordOutcome(ctx, id, key, tender, part, OutcomeInput{Tier: authoring.TierReview, Approve: true})
			return err
		},
		"promote to the library": func(a *Authoring) error {
			_, _, err := a.PromoteToLibrary(ctx, id, key, tender, part, version, PromotionRequest{})
			return err
		},
	}
	for name, call := range routes {
		t.Run(name, func(t *testing.T) {
			a, tenders, _ := completedKeyService(t, tenant, version)
			tenders.EXPECT().Load(gomock.Any(), id, tender, access.LevelView, false).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))

			err := call(a)

			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, errcode.TenderNotFound, got.Code)
		})
	}
	t.Run("view access is enough for the stored answer", func(t *testing.T) {
		a, tenders, store := completedKeyService(t, tenant, version)
		tenders.EXPECT().Load(gomock.Any(), id, tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender}, nil)
		store.EXPECT().Question(gomock.Any(), tenant, version).Return(authoring.Question{ID: version, TenderID: tender}, nil)

		view, step, err := a.AnswerQuestion(ctx, id, key, tender, part, true, 1)

		require.NoError(t, err)
		assert.Equal(t, version, view.ID)
		assert.Equal(t, StepPending, step)
	})
}

// peerBatchLimit is the most pairs the Tender ACL Service takes in one batch check (§16.3).
const peerBatchLimit = 50

// peerGrants answers a batch check as the peer does: it refuses a batch above its limit and gives the pairs whose
// Tender is in granted the approve level.
type peerGrants struct {
	granted map[uuid.UUID]bool
	sizes   []int
}

func (g *peerGrants) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{}, errors.New("unused")
}

func (g *peerGrants) BatchCheck(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
	g.sizes = append(g.sizes, len(pairs))
	if len(pairs) > peerBatchLimit {
		return nil, errors.New("batch above the peer's limit")
	}
	out := make([]access.Grant, len(pairs))
	for i, p := range pairs {
		if g.granted[p.TenderID] {
			out[i] = access.Grant{Level: access.LevelApprove}
		}
	}
	return out, nil
}

func newPeerGrants(tenders []uuid.UUID) *peerGrants {
	g := &peerGrants{granted: map[uuid.UUID]bool{}}
	for _, t := range tenders {
		g.granted[t] = true
	}
	return g
}

func ids(n int) []uuid.UUID {
	out := make([]uuid.UUID, n)
	for i := range out {
		out[i] = uuid.New()
	}
	return out
}

func TestBatchCheckSplitsAtThePeerLimitAndKeepsTheOrder(t *testing.T) {
	tenders := ids(120)
	var granted []uuid.UUID
	pairs := make([]port.GrantPair, len(tenders))
	for i, tender := range tenders {
		pairs[i] = port.GrantPair{TenderID: tender, UserID: uuid.New()}
		if i%2 == 0 {
			granted = append(granted, tender)
		}
	}
	g := newPeerGrants(granted)

	got, err := batchCheck(context.Background(), g, uuid.New(), pairs)
	require.NoError(t, err)
	assert.Equal(t, []int{50, 50, 20}, g.sizes)
	require.Len(t, got, len(pairs))
	for i, grant := range got {
		assert.Equal(t, i%2 == 0, grant.Level == access.LevelApprove, "pair %d", i)
	}

	none, err := batchCheck(context.Background(), g, uuid.New(), nil)
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestTarget_UnknownTender_AnswersTenderNotFoundAndReadsNothingElse(t *testing.T) {
	t.Parallel()
	e := newAuthoringDraftEnv(t)
	e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))

	body, err := e.request(GenerationRequest{Prompt: "p"})

	assert.Nil(t, body)
	got, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.TenderNotFound, got.Code, "no Section read, no limiter count and no peer call follow")
}

func TestTarget_SectionNotInTheTender_AnswersSectionNotFoundAndCallsNoPeer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want errcode.Code
	}{
		{"the Section read finds no row for the tenant and Tender", authoring.ErrNotFound, errcode.SectionNotFound},
		{"another read failure passes through unmapped", errcode.New(errcode.InternalError, ""), errcode.InternalError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDraftEnv(t)
			e.loadsTender(1)
			e.reads.EXPECT().Section(gomock.Any(), e.tenant, e.tender, e.section.ID).Return(authoring.Section{}, tc.err)

			body, err := e.request(GenerationRequest{Prompt: "p"})

			assert.Nil(t, body)
			got, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, tc.want, got.Code)
		})
	}
}

// authoringEngineRefusals are the failures of an engine read with the answer each maps to (§16.1.5 rule 4).
var authoringEngineRefusals = []struct {
	name string
	err  error
	want errcode.Code
}{
	{"a transport failure", errors.New("connection reset"), errcode.WorkflowEngineUnavailable},
	{"an engine that cannot be reached", &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}, errcode.WorkflowEngineUnavailable},
	{"a refusal the engine's 5xx carries", &portlc.EngineError{Kind: portlc.EngineRefused, Code: "INTERNAL"}, errcode.WorkflowEngineUnavailable},
	{"an answer the service does not map", &portlc.EngineError{Kind: portlc.EngineUnmapped, Code: "SOMETHING_NEW"}, errcode.InternalError},
	{"a refusal of the service's rights", &portlc.EngineError{Kind: portlc.EngineForbidden, Code: "FORBIDDEN"}, errcode.InternalError},
}

func TestSteps_EngineReadFails_AnswersByTheKindOfTheFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range authoringEngineRefusals {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			reads, engine := authoringmocks.NewMockReadStore(ctrl), lifecyclemocks.NewMockWorkflowEngine(ctrl)
			a := New(Deps{Reads: reads, Engine: engine})
			id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
			d := authoring.Deliverable{ID: uuid.New(), StageID: uuid.New()}
			instance := uuid.New()
			reads.EXPECT().StageInstance(gomock.Any(), id.TenantID, d.StageID).Return(&instance, nil)
			engine.EXPECT().OpenSteps(gomock.Any(), id, &instance, (*uuid.UUID)(nil)).Return(nil, tc.err)

			_, err := a.steps(context.Background(), id, d)

			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.want, got.Code)
		})
	}
}

func TestRecipientsConfirmEveryHolderOfARestrictedTender(t *testing.T) {
	tender := lifecycle.Tender{ID: uuid.New(), Restricted: true}
	holders := ids(120)
	g := &peerGrants{granted: map[uuid.UUID]bool{tender.ID: true}}
	a := New(Deps{Grants: g})
	steps := []portlc.Step{{Holders: holders[:70]}, {Holders: holders[70:]}}

	got := a.recipients(context.Background(), identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, tender, authoring.Deliverable{}, steps)
	assert.Len(t, got, len(holders), "a restricted Tender names its holders only, and every one of them")
}

func TestPersonNamesAUserAsThePersonAndAnythingElseAsItsJob(t *testing.T) {
	user := uuid.New()
	job := evidence.JobActor("req-1")
	principal := job
	principal.SubjectID = user
	cases := map[string]struct {
		id   identity.Identity
		want evidence.Actor
	}{
		"a user":                             {identity.Identity{UserID: user, RequestID: "req-1"}, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: user}},
		"no user":                            {identity.Identity{RequestID: "req-1"}, job},
		"a system identity with no user":     {identity.Identity{System: true, RequestID: "req-1"}, job},
		"a system identity with a principal": {identity.Identity{System: true, UserID: user, RequestID: "req-1"}, principal},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.want, person(c.id))
		})
	}
}

// A Section event follows §6.2.3.1: each holder once and never the caller, and on a restricted Tender only holders with
// a live grant, with no department entry.
func TestRecipientsOfASectionEvent(t *testing.T) {
	actor, granted, ungranted, expired := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	id := identity.Identity{TenantID: uuid.New(), UserID: actor}
	d := authoring.Deliverable{OwningDepartmentID: uuid.New()}
	steps := []portlc.Step{{Holders: []uuid.UUID{actor, granted, ungranted}}, {Holders: []uuid.UUID{granted, expired}}}
	past := time.Now().Add(-time.Hour)
	grants := map[uuid.UUID]access.Grant{granted: {Level: access.LevelView}, expired: {Level: access.LevelEdit, ExpiresAt: &past}}
	user := func(u uuid.UUID) map[string]any { return map[string]any{"kind": "user", "id": u.String()} }
	cases := []struct {
		name       string
		restricted bool
		fail       error
		want       []map[string]any
	}{
		{name: "an ordinary Tender names the department and every other holder once", want: []map[string]any{
			{"kind": "department", "id": d.OwningDepartmentID.String()}, user(granted), user(ungranted), user(expired),
		}},
		{name: "a restricted Tender names the holders with a live grant", restricted: true, want: []map[string]any{user(granted)}},
		{name: "a restricted Tender whose grant check fails names nobody", restricted: true, fail: errors.New("peer down"),
			want: []map[string]any{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := mocks.NewMockGrants(gomock.NewController(t))
			if tc.restricted {
				g.EXPECT().BatchCheck(gomock.Any(), id.TenantID, gomock.Any()).DoAndReturn(
					func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
						out := make([]access.Grant, len(pairs))
						for i, p := range pairs {
							out[i] = grants[p.UserID]
						}
						return out, tc.fail
					})
			}

			got := New(Deps{Grants: g}).recipients(context.Background(), id, lifecycle.Tender{ID: uuid.New(), Restricted: tc.restricted}, d, steps)

			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSteps_EngineReadRefused_AnswersByTheKindOfTheRefusal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want errcode.Code
	}{
		{"a transport error", errors.New("connection reset"), errcode.WorkflowEngineUnavailable},
		{"an engine that is unavailable", &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "HTTP_503"}, errcode.WorkflowEngineUnavailable},
		{"a refusal the table does not map", &portlc.EngineError{Kind: portlc.EngineUnmapped, Code: "SOMETHING_NEW"}, errcode.InternalError},
		{"a refusal of the service's own rights", &portlc.EngineError{Kind: portlc.EngineForbidden, Code: "FORBIDDEN"}, errcode.InternalError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			reads, engine := authoringmocks.NewMockReadStore(ctrl), lifecyclemocks.NewMockWorkflowEngine(ctrl)
			tenant, instance := uuid.New(), uuid.New()
			d := authoring.Deliverable{ID: uuid.New(), StageID: uuid.New()}
			reads.EXPECT().StageInstance(gomock.Any(), tenant, d.StageID).Return(&instance, nil)
			engine.EXPECT().OpenSteps(gomock.Any(), gomock.Any(), &instance, nil).Return(nil, tc.err)
			a := New(Deps{Reads: reads, Engine: engine})

			_, err := a.steps(context.Background(), identity.Identity{TenantID: tenant, UserID: uuid.New()}, d)

			got, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, tc.want, got.Code)
		})
	}
}
