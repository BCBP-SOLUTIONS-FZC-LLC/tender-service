package authoring

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestAddendumQueueKeepsEveryGrantedRestrictedItemOfAFullPage(t *testing.T) {
	const limit = 100
	tenders := ids(limit + 1)
	rows := make([]authoring.AddendumItem, len(tenders))
	for i, tender := range tenders {
		rows[i] = authoring.AddendumItem{VersionID: uuid.New(), TenderID: tender, Restricted: true}
	}
	store := authoringmocks.NewMockStore(gomock.NewController(t))
	store.EXPECT().AddendumQueue(gomock.Any(), gomock.Any(), nil, gomock.Any(), gomock.Any(), limit+1).Return(rows, nil)
	g := newPeerGrants(tenders)
	a := New(Deps{Store: store, Grants: g})
	admin := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}

	items, next, err := a.AddendumQueue(context.Background(), admin, nil, AddendumCursor{}, limit)
	require.NoError(t, err)
	assert.Len(t, items, limit, "every restricted item the caller holds a grant on is listed")
	assert.NotNil(t, next)
	assert.Equal(t, []int{50, 50, 1}, g.sizes)
}

// authoringQuestionsEnv wires Questions over strict fakes: a call a case does not expect fails the test.
type authoringQuestionsEnv struct {
	svc    *Authoring
	store  *authoringmocks.MockStore
	tender *lifecyclemocks.MockTenderAccess
	engine *lifecyclemocks.MockWorkflowEngine
	id     identity.Identity
	tenant uuid.UUID
	id0    uuid.UUID
	now    time.Time
}

func newAuthoringQuestionsEnv(t *testing.T) *authoringQuestionsEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	e := &authoringQuestionsEnv{
		store: authoringmocks.NewMockStore(ctrl), tender: lifecyclemocks.NewMockTenderAccess(ctrl),
		engine: lifecyclemocks.NewMockWorkflowEngine(ctrl), tenant: uuid.New(), id0: uuid.New(),
		now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
	}
	e.id = identity.Identity{TenantID: e.tenant, UserID: uuid.New()}
	e.svc = New(Deps{Store: e.store, Tenders: e.tender, Engine: e.engine})
	e.svc.now = func() time.Time { return e.now }
	return e
}

func (e *authoringQuestionsEnv) loadsTender() {
	e.tender.EXPECT().Load(gomock.Any(), e.id, e.id0, access.LevelView, false).Return(lifecycle.Tender{ID: e.id0}, nil)
}

func (e *authoringQuestionsEnv) list(f portauth.QuestionFilter) ([]QuestionView, *uuid.UUID, error) {
	return e.svc.Questions(context.Background(), e.id, e.id0, f)
}

func authoringOpenQuestion(instance *uuid.UUID, node string) authoring.Question {
	return authoring.Question{ID: uuid.New(), NodeKey: node, State: authoring.QuestionOpen, InstanceID: instance}
}

func TestAuthoringQuestions_OpenQuestion_JoinsItsLiveTask(t *testing.T) {
	instance := uuid.New()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	cases := []struct {
		name        string
		steps       []portlc.Step
		wantTask    bool
		pick        int
		wantDue     *time.Time
		wantOverdue bool
	}{
		{name: "a READY step past due is overdue", steps: []portlc.Step{{NodeKey: "Fin/Ask", Status: "READY", DueAt: &past}},
			wantTask: true, wantDue: &past, wantOverdue: true},
		{name: "an IN_PROGRESS step past due is overdue", steps: []portlc.Step{{NodeKey: "Fin/Ask", Status: "IN_PROGRESS", DueAt: &past}},
			wantTask: true, wantDue: &past, wantOverdue: true},
		{name: "a step due later is not overdue", steps: []portlc.Step{{NodeKey: "Fin/Ask", Status: "READY", DueAt: &future}},
			wantTask: true, wantDue: &future},
		{name: "a step due exactly now is not overdue", steps: []portlc.Step{{NodeKey: "Fin/Ask", Status: "READY", DueAt: &now}},
			wantTask: true, wantDue: &now},
		{name: "a step with no due time is not overdue", steps: []portlc.Step{{NodeKey: "Fin/Ask", Status: "READY"}}, wantTask: true},
		{name: "a step of another node leaves the question without a task", steps: []portlc.Step{{NodeKey: "Fin/Other", Status: "READY", DueAt: &past}}},
		{name: "a COMPLETED step of the node leaves the question without a task", steps: []portlc.Step{{NodeKey: "Fin/Ask", Status: "COMPLETED", DueAt: &past}}},
		{name: "no open step leaves the question without a task"},
		{name: "the step of its node is picked among others", steps: []portlc.Step{
			{NodeKey: "Fin/Other", Status: "READY"}, {NodeKey: "Fin/Ask", Status: "COMPLETED"}, {NodeKey: "Fin/Ask", Status: "READY", DueAt: &past},
		}, wantTask: true, pick: 2, wantDue: &past, wantOverdue: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringQuestionsEnv(t)
			e.now = now
			steps := slices.Clone(tc.steps)
			for i := range steps {
				steps[i].ID = uuid.New()
			}
			e.loadsTender()
			e.store.EXPECT().Questions(gomock.Any(), e.tenant, e.id0, gomock.Any()).Return([]authoring.Question{authoringOpenQuestion(&instance, "Fin/Ask")}, nil)
			e.engine.EXPECT().OpenSteps(gomock.Any(), e.id, &instance, (*uuid.UUID)(nil)).Return(steps, nil)

			views, next, err := e.list(portauth.QuestionFilter{Limit: 10})
			require.NoError(t, err)
			assert.Nil(t, next)
			require.Len(t, views, 1)
			assert.Equal(t, tc.wantDue, views[0].DueAt)
			if !tc.wantTask {
				assert.Nil(t, views[0].TaskID)
				assert.Nil(t, views[0].Overdue, "with no task shown, whether it is overdue is unknown")
				return
			}
			require.NotNil(t, views[0].Overdue)
			assert.Equal(t, tc.wantOverdue, *views[0].Overdue)
			require.NotNil(t, views[0].TaskID)
			assert.Equal(t, steps[tc.pick].ID, *views[0].TaskID)
		})
	}
}

func TestAuthoringQuestions_OpenQuestionWithNoInstance_ReadsNoStepAndCarriesNoOverdue(t *testing.T) {
	e := newAuthoringQuestionsEnv(t)
	e.loadsTender()
	e.store.EXPECT().Questions(gomock.Any(), e.tenant, e.id0, gomock.Any()).Return([]authoring.Question{authoringOpenQuestion(nil, "Fin/Ask")}, nil)

	views, _, err := e.list(portauth.QuestionFilter{Limit: 10})

	require.NoError(t, err)
	require.Len(t, views, 1)
	assert.Nil(t, views[0].TaskID)
	assert.Nil(t, views[0].DueAt)
	assert.Nil(t, views[0].Overdue, "no task was read, so whether the question is overdue is unknown")
}

func TestAuthoringQuestions_SeveralOpenQuestions_ReadsEachInstanceOnce(t *testing.T) {
	e := newAuthoringQuestionsEnv(t)
	a, b := uuid.New(), uuid.New()
	taskB := uuid.New()
	rows := []authoring.Question{
		authoringOpenQuestion(&a, "Fin/Ask"), authoringOpenQuestion(&a, "Hse/Ask"), authoringOpenQuestion(&b, "Fin/Ask"),
	}
	e.loadsTender()
	e.store.EXPECT().Questions(gomock.Any(), e.tenant, e.id0, gomock.Any()).Return(rows, nil)
	e.engine.EXPECT().OpenSteps(gomock.Any(), e.id, &a, (*uuid.UUID)(nil)).Return(nil, nil).Times(1)
	e.engine.EXPECT().OpenSteps(gomock.Any(), e.id, &b, (*uuid.UUID)(nil)).Return([]portlc.Step{{ID: taskB, NodeKey: "Fin/Ask", Status: "READY"}}, nil).Times(1)

	views, _, err := e.list(portauth.QuestionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, views, 3)
	assert.Nil(t, views[0].TaskID)
	assert.Nil(t, views[1].TaskID, "an instance with no open step is cached as such, not read again")
	require.NotNil(t, views[2].TaskID)
	assert.Equal(t, taskB, *views[2].TaskID)
}

func TestAuthoringQuestions_Page_CutsAtTheLimit(t *testing.T) {
	ids3 := ids(3)
	rows := func(n int) []authoring.Question {
		out := make([]authoring.Question, n)
		for i := range out {
			out[i] = authoring.Question{ID: ids3[i], State: authoring.QuestionYes}
		}
		return out
	}
	cases := []struct {
		name     string
		limit    int
		returned int
		wantRows int
		wantNext *uuid.UUID
	}{
		{name: "more rows than the limit are cut and cursored on the last returned id", limit: 2, returned: 3, wantRows: 2, wantNext: &ids3[1]},
		{name: "an exact fit has no next page", limit: 3, returned: 3, wantRows: 3},
		{name: "fewer rows than the limit have no next page", limit: 3, returned: 1, wantRows: 1},
		{name: "a limit of 1 cuts to one row", limit: 1, returned: 2, wantRows: 1, wantNext: &ids3[0]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringQuestionsEnv(t)
			e.loadsTender()
			e.store.EXPECT().Questions(gomock.Any(), e.tenant, e.id0, portauth.QuestionFilter{Limit: tc.limit + 1}).Return(rows(tc.returned), nil)

			views, next, err := e.list(portauth.QuestionFilter{Limit: tc.limit})
			require.NoError(t, err)
			assert.Len(t, views, tc.wantRows)
			assert.Equal(t, tc.wantNext, next)
		})
	}
}

func TestAuthoringQuestions_Failure_StopsBeforeListing(t *testing.T) {
	cases := []struct {
		name      string
		loadErr   error
		storeErr  error
		wantError error
	}{
		{name: "a Tender the caller cannot view is not found", loadErr: errcode.New(errcode.TenderNotFound, ""), wantError: errcode.New(errcode.TenderNotFound, "")},
		{name: "a failed questions query is returned whole", storeErr: errors.New("connection lost")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringQuestionsEnv(t)
			if tc.loadErr != nil {
				e.tender.EXPECT().Load(gomock.Any(), e.id, e.id0, access.LevelView, false).Return(lifecycle.Tender{}, tc.loadErr)
			} else {
				e.loadsTender()
				e.store.EXPECT().Questions(gomock.Any(), e.tenant, e.id0, gomock.Any()).Return(nil, tc.storeErr)
			}

			views, next, err := e.list(portauth.QuestionFilter{Limit: 10})
			require.Error(t, err)
			assert.Nil(t, views)
			assert.Nil(t, next)
			if tc.storeErr != nil {
				assert.ErrorIs(t, err, tc.storeErr)
			}
			if tc.wantError != nil {
				assert.ErrorIs(t, err, tc.wantError)
			}
		})
	}
}

func TestAnswerQuestion_EngineReadFails_AnswersByTheKindOfTheFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range authoringEngineRefusals {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringQuestionsEnv(t)
			instance := uuid.New()
			q := authoring.Question{ID: uuid.New(), TenderID: e.id0, State: authoring.QuestionOpen, InstanceID: &instance, RecordVersion: 3}
			e.tender.EXPECT().Load(gomock.Any(), e.id, e.id0, access.LevelEdit, true).Return(lifecycle.Tender{ID: e.id0, State: lifecycle.StateActive}, nil)
			e.store.EXPECT().Question(gomock.Any(), e.tenant, q.ID).Return(q, nil)
			e.engine.EXPECT().OpenSteps(gomock.Any(), e.id, &instance, (*uuid.UUID)(nil)).Return(nil, tc.err)

			_, _, err := e.svc.AnswerQuestion(context.Background(), e.id, nil, e.id0, q.ID, true, 3)

			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.want, got.Code)
		})
	}
}

func TestAddendumQueue_RestrictedTender_KeepsOnlyCallersWithAViewGrant(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	cases := []struct {
		name     string
		grant    access.Grant
		checkErr error
		wantKept bool
	}{
		{name: "a caller with no grant", grant: access.Grant{}},
		{name: "a grant that expired", grant: access.Grant{Level: access.LevelView, ExpiresAt: &past}},
		{name: "a grant expiring exactly now", grant: access.Grant{Level: access.LevelView, ExpiresAt: &now}},
		{name: "a view grant that is still valid", grant: access.Grant{Level: access.LevelView, ExpiresAt: &future}, wantKept: true},
		{name: "an edit grant with no expiry", grant: access.Grant{Level: access.LevelEdit}, wantKept: true},
		{name: "a failed batch check omits the restricted item and gives no error", checkErr: errors.New("peer down")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			open := authoring.AddendumItem{VersionID: uuid.New(), TenderID: uuid.New()}
			restricted := authoring.AddendumItem{VersionID: uuid.New(), TenderID: uuid.New(), Restricted: true}
			store := authoringmocks.NewMockStore(ctrl)
			store.EXPECT().AddendumQueue(gomock.Any(), gomock.Any(), nil, gomock.Any(), gomock.Any(), 11).
				Return([]authoring.AddendumItem{open, restricted}, nil)
			grants := mocks.NewMockGrants(ctrl)
			var grant []access.Grant
			if tc.checkErr == nil {
				grant = []access.Grant{tc.grant}
			}
			grants.EXPECT().BatchCheck(gomock.Any(), gomock.Any(), gomock.Len(1)).Return(grant, tc.checkErr)
			a := New(Deps{Store: store, Grants: grants})
			a.now = func() time.Time { return now }
			admin := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}

			items, next, err := a.AddendumQueue(context.Background(), admin, nil, AddendumCursor{}, 10)
			require.NoError(t, err)
			assert.Nil(t, next)
			want := []uuid.UUID{open.VersionID}
			if tc.wantKept {
				want = append(want, restricted.VersionID)
			}
			var got []uuid.UUID
			for _, it := range items {
				got = append(got, it.VersionID)
			}
			assert.Equal(t, want, got, "an unrestricted Tender's item is always listed")
		})
	}
}

func TestAddendumQueue_FailedBatchCheck_OmitsEveryRestrictedItem(t *testing.T) {
	ctrl := gomock.NewController(t)
	open := authoring.AddendumItem{VersionID: uuid.New(), TenderID: uuid.New()}
	rows := []authoring.AddendumItem{
		{VersionID: uuid.New(), TenderID: uuid.New(), Restricted: true}, open,
		{VersionID: uuid.New(), TenderID: uuid.New(), Restricted: true},
	}
	store := authoringmocks.NewMockStore(ctrl)
	store.EXPECT().AddendumQueue(gomock.Any(), gomock.Any(), nil, gomock.Any(), gomock.Any(), 11).Return(rows, nil)
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().BatchCheck(gomock.Any(), gomock.Any(), gomock.Len(2)).Return(nil, errors.New("peer down"))
	a := New(Deps{Store: store, Grants: grants})
	admin := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}

	items, _, err := a.AddendumQueue(context.Background(), admin, nil, AddendumCursor{}, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, open.VersionID, items[0].VersionID)
}

func TestAddendumQueue_Page_CutsAtTheLimit(t *testing.T) {
	cases := []struct {
		name     string
		limit    int
		returned int
		wantRows int
		wantNext bool
	}{
		{name: "exactly the limit has no next page", limit: 3, returned: 3, wantRows: 3},
		{name: "one more than the limit has a next page", limit: 3, returned: 4, wantRows: 3, wantNext: true},
		{name: "a limit of 1 with two rows has a next page", limit: 1, returned: 2, wantRows: 1, wantNext: true},
		{name: "fewer than the limit has no next page", limit: 3, returned: 1, wantRows: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rows := make([]authoring.AddendumItem, tc.returned)
			for i := range rows {
				rows[i] = authoring.AddendumItem{VersionID: uuid.New(), ReceivedAt: time.Date(2026, 3, 1, 10, i, 0, 0, time.UTC)}
			}
			store := authoringmocks.NewMockStore(gomock.NewController(t))
			store.EXPECT().AddendumQueue(gomock.Any(), gomock.Any(), nil, gomock.Any(), gomock.Any(), tc.limit+1).Return(rows, nil)
			a := New(Deps{Store: store})
			admin := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}

			items, next, err := a.AddendumQueue(context.Background(), admin, nil, AddendumCursor{}, tc.limit)
			require.NoError(t, err)
			assert.Len(t, items, tc.wantRows)
			if !tc.wantNext {
				assert.Nil(t, next)
				return
			}
			require.NotNil(t, next)
			assert.Equal(t, rows[tc.wantRows-1].VersionID, next.ID, "the cursor is the last item kept")
			assert.Equal(t, rows[tc.wantRows-1].ReceivedAt, next.At)
		})
	}
}

func addendumRows(restricted bool, n int, from time.Time) []authoring.AddendumItem {
	rows := make([]authoring.AddendumItem, n)
	for i := range rows {
		rows[i] = authoring.AddendumItem{VersionID: uuid.New(), TenderID: uuid.New(), Restricted: restricted, ReceivedAt: from.Add(time.Duration(i) * time.Minute)}
	}
	return rows
}

func TestAddendumQueue_PageOfHiddenItems_RefillsFromFurtherRowsBeforeCutting(t *testing.T) {
	const limit = 2
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	hidden := addendumRows(true, limit+1, start)
	open := addendumRows(false, limit+1, start.Add(time.Hour))
	lastHidden := hidden[limit]
	store := authoringmocks.NewMockStore(gomock.NewController(t))
	gomock.InOrder(
		store.EXPECT().AddendumQueue(gomock.Any(), gomock.Any(), nil, time.Time{}, uuid.Nil, limit+1).Return(hidden, nil),
		store.EXPECT().AddendumQueue(gomock.Any(), gomock.Any(), nil, lastHidden.ReceivedAt, lastHidden.VersionID, limit+1).Return(open, nil),
	)
	a := New(Deps{Store: store, Grants: newPeerGrants(nil)})
	admin := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}

	items, next, err := a.AddendumQueue(context.Background(), admin, nil, AddendumCursor{}, limit)

	require.NoError(t, err)
	require.Len(t, items, limit, "the page is refilled from the rows after the hidden ones")
	assert.Equal(t, open[0].VersionID, items[0].VersionID)
	assert.Equal(t, open[1].VersionID, items[1].VersionID)
	require.NotNil(t, next, "a further visible row remains")
	assert.Equal(t, AddendumCursor{At: open[1].ReceivedAt, ID: open[1].VersionID}, *next, "the cursor is the last item shown")
}

func TestAddendumQueue_OnlyHiddenItemsToTheEnd_AnswersNoItemsAndNoNextCursor(t *testing.T) {
	const limit = 2
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	first := addendumRows(true, limit+1, start)
	second := addendumRows(true, 1, start.Add(time.Hour))
	store := authoringmocks.NewMockStore(gomock.NewController(t))
	gomock.InOrder(
		store.EXPECT().AddendumQueue(gomock.Any(), gomock.Any(), nil, time.Time{}, uuid.Nil, limit+1).Return(first, nil),
		store.EXPECT().AddendumQueue(gomock.Any(), gomock.Any(), nil, first[limit].ReceivedAt, first[limit].VersionID, limit+1).Return(second, nil),
	)
	a := New(Deps{Store: store, Grants: newPeerGrants(nil)})
	admin := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}

	items, next, err := a.AddendumQueue(context.Background(), admin, nil, AddendumCursor{}, limit)

	require.NoError(t, err)
	assert.Empty(t, items)
	assert.Nil(t, next, "the cursor is null only when the rows end")
}

func TestConfirmParticipationStepReadsBackUntilTheEngineAppliesTheCompletion(t *testing.T) {
	ctrl := gomock.NewController(t)
	steps, engine := lifecyclemocks.NewMockStepActions(ctrl), lifecyclemocks.NewMockWorkflowEngine(ctrl)
	store, tx := authoringmocks.NewMockStore(ctrl), mocks.NewMockTransactor(ctrl)
	var waits []time.Duration
	a := New(Deps{Steps: steps, Engine: engine, Store: store, Tx: tx, Writes: noWait(t, &waits)})
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	q := authoring.Question{ID: uuid.New(), State: authoring.QuestionYes}
	step := portlc.Step{ID: uuid.New(), Holders: []uuid.UUID{id.UserID}}
	steps.EXPECT().CompleteTask(gomock.Any(), id, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	gomock.InOrder(
		engine.EXPECT().SystemTask(gomock.Any(), id.TenantID, step.ID).Return(portlc.Task{ID: step.ID, Status: "READY"}, nil),
		engine.EXPECT().SystemTask(gomock.Any(), id.TenantID, step.ID).Return(portlc.Task{ID: step.ID, Status: "COMPLETED"}, nil),
	)
	tx.EXPECT().RunInTenantTx(gomock.Any(), id.TenantID, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) })
	store.EXPECT().SetQuestionStepCompleted(gomock.Any(), id.TenantID, q.ID).Return(nil)

	require.NoError(t, a.confirmParticipationStep(context.Background(), id, q, step), "the completion the engine applies later is confirmed (§7.3.29 step 12)")
	assert.Equal(t, []time.Duration{50 * time.Millisecond}, waits)
}
