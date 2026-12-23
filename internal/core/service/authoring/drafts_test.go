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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

const (
	authoringDiscardNode    = "prepare-node"
	authoringDiscardVersion = int64(4)
)

// authoringDiscardEnv wires DiscardDraft over strict fakes: a call a case does not expect fails the test.
type authoringDiscardEnv struct {
	svc            *Authoring
	store          *authoringmocks.MockStore
	reads          *authoringmocks.MockReadStore
	tenders        *lifecyclemocks.MockTenderAccess
	engine         *lifecyclemocks.MockWorkflowEngine
	cache          *mocks.MockCache
	tenant, tender uuid.UUID
	tenderRow      lifecycle.Tender
	section        authoring.Section
	deliverable    authoring.Deliverable
	department     uuid.UUID
	holder         identity.Identity
	admin          identity.Identity
	stageInstance  uuid.UUID
}

func newAuthoringDiscardEnv(t *testing.T) *authoringDiscardEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	e := &authoringDiscardEnv{
		store:         authoringmocks.NewMockStore(ctrl),
		reads:         authoringmocks.NewMockReadStore(ctrl),
		tenders:       lifecyclemocks.NewMockTenderAccess(ctrl),
		engine:        lifecyclemocks.NewMockWorkflowEngine(ctrl),
		cache:         mocks.NewMockCache(ctrl),
		tenant:        uuid.New(),
		tender:        uuid.New(),
		department:    uuid.New(),
		stageInstance: uuid.New(),
	}
	node := authoringDiscardNode
	e.tenderRow = lifecycle.Tender{ID: e.tender, State: lifecycle.StateActive}
	e.deliverable = authoring.Deliverable{
		ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender, StageID: uuid.New(), OwningDepartmentID: e.department,
		State: authoring.DeliverableInPreparation, Nodes: authoring.NodeKeys{Prepare: &node},
	}
	e.section = authoring.Section{
		ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender, DeliverableID: e.deliverable.ID,
		State: authoring.SectionDrafting, Tiers: []authoring.Tier{authoring.TierPrepare},
	}
	e.holder = identity.Identity{TenantID: e.tenant, UserID: uuid.New(), RequestID: "req-holder", Departments: map[uuid.UUID]identity.Level{e.department: identity.LevelPreparator}}
	e.admin = identity.Identity{TenantID: e.tenant, UserID: uuid.New(), RequestID: "req-admin", Roles: []string{identity.RoleTenderAdmin}}
	e.svc = New(Deps{Tx: tx, Store: e.store, Reads: e.reads, Tenders: e.tenders, Engine: e.engine, Cache: e.cache})
	return e
}

func (e *authoringDiscardEnv) discard(id identity.Identity) error {
	return e.svc.DiscardDraft(context.Background(), id, e.tender, e.section.ID, authoringDiscardVersion)
}

func (e *authoringDiscardEnv) loadsTender(id identity.Identity) {
	e.tenders.EXPECT().Load(gomock.Any(), id, e.tender, access.LevelEdit, true).Return(e.tenderRow, nil)
}

func (e *authoringDiscardEnv) readsTarget() {
	e.reads.EXPECT().Section(gomock.Any(), e.tenant, e.tender, e.section.ID).Return(e.section, nil)
	e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.section.DeliverableID).Return(e.deliverable, nil)
}

// holds makes the caller the holder of the open Prepare step and expects the positive answer to be cached.
func (e *authoringDiscardEnv) holds(id identity.Identity) {
	e.reads.EXPECT().StageInstance(gomock.Any(), e.tenant, e.deliverable.StageID).Return(&e.stageInstance, nil)
	e.engine.EXPECT().OpenSteps(gomock.Any(), id, &e.stageInstance, (*uuid.UUID)(nil)).Return(
		[]portlc.Step{{NodeKey: authoringDiscardNode, Status: "READY", Holders: []uuid.UUID{id.UserID}}}, nil)
	e.cache.EXPECT().Set(gomock.Any(), StepHolderKey(e.tenant, e.deliverable.ID, id.UserID), []byte{byte(authoring.TierPrepare)}, stepHolderTTL)
}

func authoringDiscardPtr() *int64 {
	v := authoringDiscardVersion
	return &v
}

func authoringDiscardCode(t *testing.T, err error) errcode.Code {
	t.Helper()
	got, ok := errcode.As(err)
	require.True(t, ok, "want a catalogue error, got %v", err)
	return got.Code
}

func TestDiscardDraft_TenderNotLoadable_AnswersTheLoaderRefusalAndReadsNothingElse(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want errcode.Code
	}{
		{"a Tender id that is no Tender", errcode.New(errcode.TenderNotFound, ""), errcode.TenderNotFound},
		{"a restricted Tender where the caller's grant is below Edit", errcode.New(errcode.GrantLevelInsufficient, ""), errcode.GrantLevelInsufficient},
		{"a restricted Tender where the caller has no grant", errcode.New(errcode.TenderNotFound, ""), errcode.TenderNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDiscardEnv(t)
			e.tenders.EXPECT().Load(gomock.Any(), e.admin, e.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, tc.err)

			err := e.discard(e.admin)

			assert.Equal(t, tc.want, authoringDiscardCode(t, err), "no Section read and no delete follow")
		})
	}
}

func TestDiscardDraft_SectionNotInTheTender_AnswersSectionNotFoundAndDeletesNothing(t *testing.T) {
	t.Parallel()
	e := newAuthoringDiscardEnv(t)
	e.loadsTender(e.admin)
	e.reads.EXPECT().Section(gomock.Any(), e.tenant, e.tender, e.section.ID).Return(authoring.Section{}, authoring.ErrNotFound)

	err := e.discard(e.admin)

	assert.Equal(t, errcode.SectionNotFound, authoringDiscardCode(t, err))
}

func TestDiscardDraft_TenderOfAnotherTenant_AnswersTenderNotFoundAndDeletesNothing(t *testing.T) {
	t.Parallel()
	e := newAuthoringDiscardEnv(t)
	stranger := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	e.tenders.EXPECT().Load(gomock.Any(), stranger, e.tender, access.LevelEdit, true).DoAndReturn(
		func(_ context.Context, id identity.Identity, _ uuid.UUID, _ access.Level, _ bool) (lifecycle.Tender, error) {
			if id.TenantID != e.tenant {
				return lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, "")
			}
			return e.tenderRow, nil
		})

	err := e.svc.DiscardDraft(context.Background(), stranger, e.tender, e.section.ID, authoringDiscardVersion)

	assert.Equal(t, errcode.TenderNotFound, authoringDiscardCode(t, err), "the strict store has no delete expected, so the draft is untouched")
}

func TestDiscardDraft_ClosedTender_AnswersTenderClosedAndDeletesNothing(t *testing.T) {
	t.Parallel()
	ended := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		name  string
		state lifecycle.State
		end   *time.Time
	}{
		{"a Tender in a closed state", lifecycle.StateLost, nil},
		{"a Tender with terminal_at set", lifecycle.StateActive, &ended},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDiscardEnv(t)
			e.tenderRow.State, e.tenderRow.TerminalAt = tc.state, tc.end
			e.loadsTender(e.admin)
			e.readsTarget()

			err := e.discard(e.admin)

			assert.Equal(t, errcode.TenderClosed, authoringDiscardCode(t, err))
		})
	}
}

func TestDiscardDraft_NonAdminWithoutAStepHolderAnswer_RefusesAndDeletesNothing(t *testing.T) {
	t.Parallel()
	dbDown := errors.New("stage instance read failed")
	cases := []struct {
		name     string
		instance func(e *authoringDiscardEnv) (*uuid.UUID, error)
		wantCode errcode.Code
		wantErr  error
	}{
		{"the stage has no instance", func(*authoringDiscardEnv) (*uuid.UUID, error) { return nil, nil }, errcode.NotStepHolder, nil},
		{"the stage-instance read fails in the database", func(*authoringDiscardEnv) (*uuid.UUID, error) { return nil, dbDown }, errcode.Code{}, dbDown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDiscardEnv(t)
			e.loadsTender(e.holder)
			e.readsTarget()
			instance, readErr := tc.instance(e)
			e.reads.EXPECT().StageInstance(gomock.Any(), e.tenant, e.deliverable.StageID).Return(instance, readErr)

			err := e.discard(e.holder)

			if tc.wantErr != nil {
				assert.Equal(t, tc.wantErr, err, "the read error passes through unwrapped, so it answers the shared 500")
				return
			}
			assert.Equal(t, tc.wantCode, authoringDiscardCode(t, err), "no engine call is made for a stage with no instance")
		})
	}
}

func TestDiscardDraft_AbandonedSection_AnswersSectionStateConflictAndDeletesNothing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		caller func(e *authoringDiscardEnv) identity.Identity
		holds  bool
		want   errcode.Code
	}{
		{"an admin", func(e *authoringDiscardEnv) identity.Identity { return e.admin }, false, errcode.SectionStateConflict},
		{"a step holder", func(e *authoringDiscardEnv) identity.Identity { return e.holder }, true, errcode.SectionStateConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDiscardEnv(t)
			e.section.State = authoring.SectionAbandoned
			caller := tc.caller(e)
			e.loadsTender(caller)
			e.readsTarget()
			if tc.holds {
				e.holds(caller)
			}

			err := e.discard(caller)

			assert.Equal(t, tc.want, authoringDiscardCode(t, err))
		})
	}
}

func TestDiscardDraft_AbandonedSectionAndNoStepHolder_AnswersNotStepHolderFirst(t *testing.T) {
	t.Parallel()
	e := newAuthoringDiscardEnv(t)
	e.section.State = authoring.SectionAbandoned
	e.loadsTender(e.holder)
	e.readsTarget()
	e.reads.EXPECT().StageInstance(gomock.Any(), e.tenant, e.deliverable.StageID).Return(nil, nil)

	err := e.discard(e.holder)

	assert.Equal(t, errcode.NotStepHolder, authoringDiscardCode(t, err), "the holder check runs before the section state check")
}

func TestDiscardDraft_DeliverableOrSectionStateThatBlocksASave_StillDeletesTheDraft(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		shape func(e *authoringDiscardEnv)
	}{
		{"the Deliverable is in review", func(e *authoringDiscardEnv) { e.deliverable.State = authoring.DeliverableInReview }},
		{"the Deliverable is approved", func(e *authoringDiscardEnv) { e.deliverable.State = authoring.DeliverableApproved }},
		{"the Section takes a file only", func(e *authoringDiscardEnv) { e.section.Tiers = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDiscardEnv(t)
			tc.shape(e)
			e.loadsTender(e.admin)
			e.readsTarget()
			e.store.EXPECT().Draft(gomock.Any(), e.tenant, e.section.ID).Return(authoring.Draft{SectionID: e.section.ID, RecordVersion: authoringDiscardVersion}, nil)
			e.store.EXPECT().DeleteDraft(gomock.Any(), e.tenant, e.section.ID, gomock.Eq(authoringDiscardPtr())).Return(true, nil)

			require.NoError(t, e.discard(e.admin))
		})
	}
}

func TestDiscardDraft_StepHolderWhoDidNotSaveTheDraft_DeletesItAtTheCurrentVersion(t *testing.T) {
	t.Parallel()
	e := newAuthoringDiscardEnv(t)
	e.loadsTender(e.holder)
	e.readsTarget()
	e.holds(e.holder)
	saver := uuid.New()
	e.store.EXPECT().Draft(gomock.Any(), e.tenant, e.section.ID).Return(
		authoring.Draft{SectionID: e.section.ID, SavedBy: saver, RecordVersion: authoringDiscardVersion}, nil)
	e.store.EXPECT().DeleteDraft(gomock.Any(), e.tenant, e.section.ID, gomock.Eq(authoringDiscardPtr())).Return(true, nil)

	require.NoError(t, e.discard(e.holder))
	assert.NotEqual(t, saver, e.holder.UserID)
}

func TestDiscardDraft_NonAdminBelowPreparatorInTheOwningDepartment_AnswersRoleInsufficientAndCallsNoPeer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		level func(e *authoringDiscardEnv) map[uuid.UUID]identity.Level
	}{
		{"a preparator of another department only", func(*authoringDiscardEnv) map[uuid.UUID]identity.Level {
			return map[uuid.UUID]identity.Level{uuid.New(): identity.LevelPreparator}
		}},
		{"a caller of no department", func(*authoringDiscardEnv) map[uuid.UUID]identity.Level { return nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDiscardEnv(t)
			caller := e.holder
			caller.Departments = tc.level(e)
			e.loadsTender(caller)
			e.readsTarget()

			err := e.discard(caller)

			assert.Equal(t, errcode.RoleInsufficient, authoringDiscardCode(t, err), "no step read and no delete follow")
		})
	}
}

func TestDraft_CallerIsNotTheStepHolder_AnswersNotStepHolderAndReadsNoDraft(t *testing.T) {
	t.Parallel()
	cases := map[string]func(e *authoringDiscardEnv, caller identity.Identity){
		"another user holds the step": func(e *authoringDiscardEnv, caller identity.Identity) {
			e.reads.EXPECT().StageInstance(gomock.Any(), e.tenant, e.deliverable.StageID).Return(&e.stageInstance, nil)
			e.engine.EXPECT().OpenSteps(gomock.Any(), caller, &e.stageInstance, (*uuid.UUID)(nil)).Return(
				[]portlc.Step{{NodeKey: authoringDiscardNode, Status: "READY", Holders: []uuid.UUID{uuid.New()}}}, nil)
		},
		"the Stage has no instance": func(e *authoringDiscardEnv, _ identity.Identity) {
			e.reads.EXPECT().StageInstance(gomock.Any(), e.tenant, e.deliverable.StageID).Return(nil, nil)
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDiscardEnv(t)
			caller := e.holder
			caller.Departments = map[uuid.UUID]identity.Level{e.department: identity.LevelReviewer}
			e.tenders.EXPECT().Load(gomock.Any(), caller, e.tender, access.LevelEdit, true).Return(e.tenderRow, nil)
			e.readsTarget()
			e.cache.EXPECT().Get(gomock.Any(), StepHolderKey(e.tenant, e.deliverable.ID, caller.UserID)).Return(nil, false)
			arrange(e, caller)

			_, err := e.svc.Draft(context.Background(), caller, e.tender, e.section.ID)

			assert.Equal(t, errcode.NotStepHolder, authoringDiscardCode(t, err), "a caller who shares the department sees no unsubmitted working text")
		})
	}
}

func TestDraft_ViewGrantOnly_AnswersTheGrantRefusalAndReadsNothingElse(t *testing.T) {
	t.Parallel()
	e := newAuthoringDiscardEnv(t)
	e.tenders.EXPECT().Load(gomock.Any(), e.holder, e.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))

	_, err := e.svc.Draft(context.Background(), e.holder, e.tender, e.section.ID)

	assert.Equal(t, errcode.GrantLevelInsufficient, authoringDiscardCode(t, err))
}

func TestDraft_StepHolderOrTenderAdmin_ReachesTheDraftRead(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		caller  func(e *authoringDiscardEnv) identity.Identity
		arrange func(e *authoringDiscardEnv, caller identity.Identity)
	}{
		{"the holder of the prepare step", func(e *authoringDiscardEnv) identity.Identity { return e.holder },
			func(e *authoringDiscardEnv, caller identity.Identity) {
				e.cache.EXPECT().Get(gomock.Any(), StepHolderKey(e.tenant, e.deliverable.ID, caller.UserID)).Return(nil, false)
				e.holds(caller)
			}},
		{"a holder answer that is cached, with no engine call", func(e *authoringDiscardEnv) identity.Identity { return e.holder },
			func(e *authoringDiscardEnv, caller identity.Identity) {
				e.cache.EXPECT().Get(gomock.Any(), StepHolderKey(e.tenant, e.deliverable.ID, caller.UserID)).Return([]byte{byte(authoring.TierPrepare)}, true)
			}},
		{"a Tender Admin who holds no step", func(e *authoringDiscardEnv) identity.Identity { return e.admin }, func(*authoringDiscardEnv, identity.Identity) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDiscardEnv(t)
			caller := tc.caller(e)
			e.tenders.EXPECT().Load(gomock.Any(), caller, e.tender, access.LevelEdit, true).Return(e.tenderRow, nil)
			e.readsTarget()
			tc.arrange(e, caller)
			e.store.EXPECT().Draft(gomock.Any(), e.tenant, e.section.ID).Return(authoring.Draft{}, authoring.ErrNotFound)

			_, err := e.svc.Draft(context.Background(), caller, e.tender, e.section.ID)

			assert.Equal(t, errcode.DraftNotFound, authoringDiscardCode(t, err), "the checks passed and the draft read ran")
		})
	}
}

func TestDiscardDraft_DraftGoneBetweenTheReadAndTheDelete_AnswersLockConflictNotNotFound(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		read func(e *authoringDiscardEnv)
		want errcode.Code
	}{
		{"another caller deletes it after the existence read", func(e *authoringDiscardEnv) {
			e.store.EXPECT().Draft(gomock.Any(), e.tenant, e.section.ID).Return(authoring.Draft{SectionID: e.section.ID, RecordVersion: authoringDiscardVersion}, nil)
			e.store.EXPECT().DeleteDraft(gomock.Any(), e.tenant, e.section.ID, gomock.Eq(authoringDiscardPtr())).Return(false, nil)
			e.store.EXPECT().Draft(gomock.Any(), e.tenant, e.section.ID).Return(authoring.Draft{}, authoring.ErrNotFound)
		}, errcode.OptimisticLockConflict},
		{"a repeat after the winner has deleted it", func(e *authoringDiscardEnv) {
			e.store.EXPECT().Draft(gomock.Any(), e.tenant, e.section.ID).Return(authoring.Draft{}, authoring.ErrNotFound)
		}, errcode.DraftNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDiscardEnv(t)
			e.loadsTender(e.admin)
			e.readsTarget()
			tc.read(e)

			err := e.discard(e.admin)

			assert.Equal(t, tc.want, authoringDiscardCode(t, err))
		})
	}
}

// authoringSaveEnv wires SaveDraft over strict fakes: a call a case does not expect fails the test.
type authoringSaveEnv struct {
	svc            *Authoring
	store          *authoringmocks.MockStore
	reads          *authoringmocks.MockReadStore
	tenders        *lifecyclemocks.MockTenderAccess
	cache          *mocks.MockCache
	crypto         *mocks.MockEncrypter
	tenant, tender uuid.UUID
	tenderRow      lifecycle.Tender
	section        authoring.Section
	deliverable    authoring.Deliverable
	caller         identity.Identity
}

func newAuthoringSaveEnv(t *testing.T) *authoringSaveEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	e := &authoringSaveEnv{
		store:   authoringmocks.NewMockStore(ctrl),
		reads:   authoringmocks.NewMockReadStore(ctrl),
		tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
		cache:   mocks.NewMockCache(ctrl),
		crypto:  mocks.NewMockEncrypter(ctrl),
		tenant:  uuid.New(),
		tender:  uuid.New(),
	}
	department := uuid.New()
	e.tenderRow = lifecycle.Tender{ID: e.tender, State: lifecycle.StateActive}
	e.deliverable = authoring.Deliverable{
		ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender, StageID: uuid.New(), OwningDepartmentID: department,
		State: authoring.DeliverableInPreparation,
	}
	e.section = authoring.Section{
		ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender, DeliverableID: e.deliverable.ID,
		State: authoring.SectionDrafting, Tiers: []authoring.Tier{authoring.TierPrepare},
	}
	e.caller = identity.Identity{TenantID: e.tenant, UserID: uuid.New(), RequestID: "req-save",
		Departments: map[uuid.UUID]identity.Level{department: identity.LevelPreparator}}
	e.svc = New(Deps{Tx: tx, Store: e.store, Reads: e.reads, Tenders: e.tenders, Cache: e.cache, Crypto: e.crypto})
	return e
}

func (e *authoringSaveEnv) save(text string, version int64) (DraftView, error) {
	return e.svc.SaveDraft(context.Background(), e.caller, e.tender, e.section.ID, text, version)
}

func (e *authoringSaveEnv) loadsTender() {
	e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender, access.LevelEdit, true).Return(e.tenderRow, nil)
}

func (e *authoringSaveEnv) readsTarget() {
	e.reads.EXPECT().Section(gomock.Any(), e.tenant, e.tender, e.section.ID).Return(e.section, nil)
	e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.section.DeliverableID).Return(e.deliverable, nil)
}

// cachedHolder answers the step-holder check from the cache, so no engine call is made.
func (e *authoringSaveEnv) cachedHolder() {
	e.cache.EXPECT().Get(gomock.Any(), StepHolderKey(e.tenant, e.deliverable.ID, e.caller.UserID)).Return([]byte{byte(authoring.TierPrepare)}, true)
}

func (e *authoringSaveEnv) encrypts(text string) {
	e.crypto.EXPECT().Encrypt(gomock.Any(), e.tenant, tableDraft, e.section.ID, []byte(text)).Return("protected", nil)
}

func authoringSaveRefusal(t *testing.T, err error, want errcode.Code, status int) {
	t.Helper()
	got, ok := errcode.As(err)
	require.True(t, ok, "want a catalogue error, got %v", err)
	assert.Equal(t, want, got.Code)
	assert.Equal(t, status, got.Code.Status())
}

func TestSaveDraft_TenderLoaderRefuses_AnswersTheRefusalAndReadsNothingElse(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		err    error
		want   errcode.Code
		status int
	}{
		{"a restricted Tender where the caller holds a View grant only", errcode.New(errcode.GrantLevelInsufficient, ""), errcode.GrantLevelInsufficient, 403},
		{"a Tender id that is no Tender or belongs to another tenant", errcode.New(errcode.TenderNotFound, ""), errcode.TenderNotFound, 404},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringSaveEnv(t)
			e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, tc.err)

			_, err := e.save("text", 0)

			authoringSaveRefusal(t, err, tc.want, tc.status)
		})
	}
}

func TestSaveDraft_SectionNotInTheCallersTender_AnswersSectionNotFoundAndWritesNothing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// scoped is the store's own answer: a Section row is found only under its own tenant.
		scoped func(e *authoringSaveEnv, tenant uuid.UUID) (authoring.Section, error)
	}{
		{"a Section that is no Section of the Tender", func(*authoringSaveEnv, uuid.UUID) (authoring.Section, error) {
			return authoring.Section{}, authoring.ErrNotFound
		}},
		{"a Section id of another tenant", func(e *authoringSaveEnv, tenant uuid.UUID) (authoring.Section, error) {
			if tenant != e.section.TenantID {
				return authoring.Section{}, authoring.ErrNotFound
			}
			return e.section, nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringSaveEnv(t)
			e.caller.TenantID = uuid.New()
			e.loadsTender()
			e.reads.EXPECT().Section(gomock.Any(), e.caller.TenantID, e.tender, e.section.ID).DoAndReturn(
				func(_ context.Context, tenant, _, _ uuid.UUID) (authoring.Section, error) {
					return tc.scoped(e, tenant)
				})

			_, err := e.save("text", 0)

			authoringSaveRefusal(t, err, errcode.SectionNotFound, 404)
		})
	}
}

func TestSaveDraft_ClosedTender_AnswersTenderClosedAndWritesNothing(t *testing.T) {
	t.Parallel()
	ended := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		name  string
		state lifecycle.State
		end   *time.Time
	}{
		{"a Tender in a closed state", lifecycle.StateLost, nil},
		{"a Tender with terminal_at set", lifecycle.StateActive, &ended},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringSaveEnv(t)
			e.tenderRow.State, e.tenderRow.TerminalAt = tc.state, tc.end
			e.loadsTender()
			e.readsTarget()

			_, err := e.save("text", 0)

			authoringSaveRefusal(t, err, errcode.TenderClosed, 409)
		})
	}
}

func TestSaveDraft_SectionAbandonedOrTakingAFileOnly_AnswersSectionStateConflictAndWritesNothing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		shape func(s *authoring.Section)
	}{
		{"an abandoned Section", func(s *authoring.Section) { s.State = authoring.SectionAbandoned }},
		{"a Section that declares no tiers", func(s *authoring.Section) { s.Tiers = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringSaveEnv(t)
			tc.shape(&e.section)
			e.loadsTender()
			e.readsTarget()
			e.cachedHolder()

			_, err := e.save("text", 0)

			authoringSaveRefusal(t, err, errcode.SectionStateConflict, 409)
		})
	}
}

func TestSaveDraft_VersionMatchesNoDraft_AnswersOptimisticLockConflict(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		version int64
		store   func(e *authoringSaveEnv, row authoring.Draft)
	}{
		{"a record version that matches no stored draft, stale or missing", 5, func(e *authoringSaveEnv, row authoring.Draft) {
			e.store.EXPECT().UpdateDraft(gomock.Any(), row).Return(authoring.Draft{}, authoring.ErrNotFound)
		}},
		{"version 0 where a draft already exists", 0, func(e *authoringSaveEnv, row authoring.Draft) {
			e.store.EXPECT().InsertDraft(gomock.Any(), row).Return(authoring.Draft{}, false, nil)
		}},
	}
	const current = int64(3)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringSaveEnv(t)
			e.loadsTender()
			e.readsTarget()
			e.cachedHolder()
			e.encrypts("text")
			tc.store(e, authoring.Draft{TenantID: e.tenant, SectionID: e.section.ID, SavedBy: e.caller.UserID, Protected: "protected", RecordVersion: tc.version})
			e.store.EXPECT().Draft(gomock.Any(), e.tenant, e.section.ID).Return(authoring.Draft{RecordVersion: current}, nil)

			_, err := e.save("text", tc.version)

			authoringSaveRefusal(t, err, errcode.OptimisticLockConflict, 409)
			got, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, current, got.Extensions["current_record_version"], "§10.3")
		})
	}
}
