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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func workPrepare(t *testing.T) (*lifecyclemocks.MockWorkflowEngine, *authoringmocks.MockReadStore, *authoringmocks.MockArtifacts, *Reads) {
	t.Helper()
	ctrl := gomock.NewController(t)
	engine, store, artifacts := lifecyclemocks.NewMockWorkflowEngine(ctrl), authoringmocks.NewMockReadStore(ctrl), authoringmocks.NewMockArtifacts(ctrl)
	return engine, store, artifacts, NewReads(ReadsDeps{Store: store, Engine: engine, Artifacts: artifacts})
}

func workDeliverable(id uuid.UUID, state authoring.DeliverableState, nodes authoring.NodeKeys) authoring.Deliverable {
	return authoring.Deliverable{ID: id, TenderID: uuid.New(), State: state, Nodes: nodes}
}

func TestWorkItems_OwnStoreFailsAfterTheEngineAnswered_ReturnsTheErrorWithoutTheDepartmentList(t *testing.T) {
	t.Parallel()
	engine, store, _, r := workPrepare(t)
	tenant, instance := uuid.New(), uuid.New()
	engine.EXPECT().WorkListSteps(gomock.Any(), gomock.Any()).Return([]portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "Eng/Prep"}}, true, nil)
	store.EXPECT().AwaitingByInstances(gomock.Any(), tenant, []uuid.UUID{instance}).Return(nil, assert.AnError)

	_, err := r.WorkItems(context.Background(), identity.Identity{TenantID: tenant, UserID: uuid.New()}, 0, uuid.Nil, 50)

	assert.ErrorIs(t, err, assert.AnError, "no AwaitingByDepartments call follows: the mock has none expected")
}

func TestWorkItems_TwoReadyTasksOfOneDeliverable_ListThatDeliverableOnceAcrossPages(t *testing.T) {
	t.Parallel()
	engine, store, _, r := workPrepare(t)
	tenant, instance := uuid.New(), uuid.New()
	prepare := "Eng/Prep"
	first, second := uuid.MustParse("00000000-0000-7000-8000-000000000001"), uuid.MustParse("00000000-0000-7000-8000-000000000002")
	nodes := authoring.NodeKeys{Prepare: &prepare}
	instanceB := uuid.New()
	steps := []portlc.Step{
		{ID: uuid.New(), InstanceID: instance, NodeKey: prepare},
		{ID: uuid.New(), InstanceID: instance, NodeKey: prepare},
		{ID: uuid.New(), InstanceID: instanceB, NodeKey: prepare},
	}
	engine.EXPECT().WorkListSteps(gomock.Any(), gomock.Any()).Return(steps, true, nil).Times(3)
	store.EXPECT().AwaitingByInstances(gomock.Any(), tenant, []uuid.UUID{instance, instanceB}).Return([]portauth.WorkCandidate{
		{Deliverable: workDeliverable(first, authoring.DeliverableInPreparation, nodes), InstanceID: &instance},
		{Deliverable: workDeliverable(second, authoring.DeliverableInPreparation, nodes), InstanceID: &instanceB},
	}, nil).Times(3)
	store.EXPECT().Sections(gomock.Any(), tenant, gomock.Any(), 0, sectionReadLimit).Return(nil, nil).AnyTimes()
	caller := identity.Identity{TenantID: tenant, UserID: uuid.New()}

	whole, err := r.WorkItems(context.Background(), caller, 0, uuid.Nil, 2)
	require.NoError(t, err)
	require.Len(t, whole.Items, 2, "one item per Deliverable, not one per ready task")
	assert.Equal(t, []uuid.UUID{first, second}, []uuid.UUID{whole.Items[0].Deliverable.ID, whole.Items[1].Deliverable.ID})
	assert.Equal(t, steps[0].ID, *whole.Items[0].TaskID, "the first held step")
	assert.Nil(t, whole.Next)

	page1, err := r.WorkItems(context.Background(), caller, 0, uuid.Nil, 1)
	require.NoError(t, err)
	require.Len(t, page1.Items, 1)
	assert.Equal(t, first, page1.Items[0].Deliverable.ID)
	require.NotNil(t, page1.Next)
	assert.Equal(t, first, *page1.Next)

	page2, err := r.WorkItems(context.Background(), caller, 0, *page1.Next, 1)
	require.NoError(t, err)
	require.Len(t, page2.Items, 1, "the Deliverable of the cursor is not repeated and the next one is not dropped")
	assert.Equal(t, second, page2.Items[0].Deliverable.ID)
	assert.Nil(t, page2.Next)
}

func TestWorkItems_ApproveStep_CarriesTheRenderedArtifactAndOtherTiersCarryNone(t *testing.T) {
	t.Parallel()
	engine, store, artifacts, r := workPrepare(t)
	tenant := uuid.New()
	prepare, approve := "Eng/Prep", "Eng/Approve"
	forApproval := workDeliverable(uuid.MustParse("00000000-0000-7000-8000-000000000001"), authoring.DeliverableAwaitingApproval, authoring.NodeKeys{Approve: &approve})
	noArtifact := workDeliverable(uuid.MustParse("00000000-0000-7000-8000-000000000002"), authoring.DeliverableAwaitingApproval, authoring.NodeKeys{Approve: &approve})
	preparing := workDeliverable(uuid.MustParse("00000000-0000-7000-8000-000000000003"), authoring.DeliverableInPreparation, authoring.NodeKeys{Prepare: &prepare})
	instances := map[uuid.UUID]uuid.UUID{forApproval.ID: uuid.New(), noArtifact.ID: uuid.New(), preparing.ID: uuid.New()}
	var steps []portlc.Step
	var candidates []portauth.WorkCandidate
	var order []uuid.UUID
	for _, d := range []authoring.Deliverable{forApproval, noArtifact, preparing} {
		inst := instances[d.ID]
		node := approve
		if d.ID == preparing.ID {
			node = prepare
		}
		steps = append(steps, portlc.Step{ID: uuid.New(), InstanceID: inst, NodeKey: node})
		candidates = append(candidates, portauth.WorkCandidate{Deliverable: d, InstanceID: &inst})
		order = append(order, inst)
	}
	engine.EXPECT().WorkListSteps(gomock.Any(), gomock.Any()).Return(steps, true, nil)
	store.EXPECT().AwaitingByInstances(gomock.Any(), tenant, order).Return(candidates, nil)
	store.EXPECT().Sections(gomock.Any(), tenant, gomock.Any(), 0, sectionReadLimit).Return(nil, nil).AnyTimes()
	rendered := portauth.ArtifactSummary{ID: uuid.New(), State: "rendered", RenderedHash: "abc", RenderedAt: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)}
	artifacts.EXPECT().Live(gomock.Any(), tenant, []uuid.UUID{forApproval.ID, noArtifact.ID}).
		Return(map[uuid.UUID]portauth.ArtifactSummary{forApproval.ID: rendered}, nil)

	page, err := r.WorkItems(context.Background(), identity.Identity{TenantID: tenant, UserID: uuid.New()}, 0, uuid.Nil, 50)

	require.NoError(t, err)
	require.Len(t, page.Items, 3)
	require.NotNil(t, page.Items[0].Artifact)
	assert.Equal(t, rendered, *page.Items[0].Artifact)
	assert.Nil(t, page.Items[1].Artifact, "an approve item whose Deliverable has no rendered artifact")
	assert.Nil(t, page.Items[2].Artifact, "a prepare item")
}

func TestWorkItems_ArtifactReadFails_ReturnsTheError(t *testing.T) {
	t.Parallel()
	engine, store, artifacts, r := workPrepare(t)
	tenant, instance := uuid.New(), uuid.New()
	approve := "Eng/Approve"
	d := workDeliverable(uuid.New(), authoring.DeliverableAwaitingApproval, authoring.NodeKeys{Approve: &approve})
	engine.EXPECT().WorkListSteps(gomock.Any(), gomock.Any()).Return([]portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: approve}}, true, nil)
	store.EXPECT().AwaitingByInstances(gomock.Any(), tenant, []uuid.UUID{instance}).Return([]portauth.WorkCandidate{{Deliverable: d, InstanceID: &instance}}, nil)
	store.EXPECT().Sections(gomock.Any(), tenant, gomock.Any(), 0, sectionReadLimit).Return(nil, nil).AnyTimes()
	artifacts.EXPECT().Live(gomock.Any(), tenant, []uuid.UUID{d.ID}).Return(nil, assert.AnError)

	_, err := r.WorkItems(context.Background(), identity.Identity{TenantID: tenant, UserID: uuid.New()}, 0, uuid.Nil, 50)

	assert.ErrorIs(t, err, assert.AnError)
}

func TestDropUngrantedKeepsEveryGrantedRestrictedItem(t *testing.T) {
	tenders := ids(120)
	var items []WorkItem
	for _, tender := range tenders {
		items = append(items, WorkItem{Deliverable: authoring.Deliverable{ID: uuid.New(), TenderID: tender}, Step: authoring.TierReview, restricted: true})
	}
	items = append(items,
		WorkItem{Deliverable: authoring.Deliverable{ID: uuid.New(), TenderID: tenders[0]}, Step: authoring.TierApprove, restricted: true},
		WorkItem{Deliverable: authoring.Deliverable{ID: uuid.New(), TenderID: uuid.New()}, Step: authoring.TierReview},
		WorkItem{Deliverable: authoring.Deliverable{ID: uuid.New(), TenderID: uuid.New()}, Step: authoring.TierReview, restricted: true})
	g := newPeerGrants(tenders)
	r := &Reads{d: ReadsDeps{Grants: g}, now: time.Now}

	got := r.dropUngranted(context.Background(), identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, items)
	assert.Len(t, got, 122, "the 120 granted items, the second item of a granted Tender and the unrestricted item stay; the ungranted one goes")
	assert.Equal(t, []int{50, 50, 21}, g.sizes, "one pair per distinct restricted Tender, in batches the peer takes")
}

// A restricted item stays only with a live grant at the level of its step; a failed grant check leaves the items of
// ordinary Tenders.
func TestDropUngranted_RestrictedItemNeedsALiveGrantAtTheStepsLevel(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	cases := []struct {
		name  string
		step  authoring.Tier
		grant access.Grant
		fail  error
		kept  bool
	}{
		{name: "no grant", step: authoring.TierPrepare},
		{name: "a view grant on a prepare step", step: authoring.TierPrepare, grant: access.Grant{Level: access.LevelView}},
		{name: "an edit grant on a prepare step", step: authoring.TierPrepare, grant: access.Grant{Level: access.LevelEdit}, kept: true},
		{name: "an edit grant on an approve step", step: authoring.TierApprove, grant: access.Grant{Level: access.LevelEdit}},
		{name: "an expired grant", step: authoring.TierReview, grant: access.Grant{Level: access.LevelApprove, ExpiresAt: &past}},
		{name: "a failed grant check", step: authoring.TierReview, grant: access.Grant{Level: access.LevelApprove}, fail: errors.New("peer down")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := mocks.NewMockGrants(gomock.NewController(t))
			g.EXPECT().BatchCheck(gomock.Any(), gomock.Any(), gomock.Len(1)).Return([]access.Grant{tc.grant}, tc.fail)
			open := WorkItem{Deliverable: authoring.Deliverable{ID: uuid.New(), TenderID: uuid.New()}, Step: tc.step}
			closed := WorkItem{Deliverable: authoring.Deliverable{ID: uuid.New(), TenderID: uuid.New()}, Step: tc.step, restricted: true}
			want := []WorkItem{open}
			if tc.kept {
				want = []WorkItem{closed, open}
			}
			r := &Reads{d: ReadsDeps{Grants: g}, now: time.Now}

			got := r.dropUngranted(context.Background(), identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, []WorkItem{closed, open})

			assert.Equal(t, want, got)
		})
	}
}

func TestWorkItems_EngineStepsAndEmptyDepartments_ListsPerStepAndAnswersAnEmptyDepartmentList(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		wire       func(engine *lifecyclemocks.MockWorkflowEngine, store *authoringmocks.MockReadStore, tenant, instance uuid.UUID, deliverable authoring.Deliverable, steps []portlc.Step)
		steps      []portlc.Step
		wantSource string
		wantTasks  int
	}{
		{
			name: "two steps of one tier on one Deliverable's instance list the Deliverable once, with the first step",
			steps: []portlc.Step{
				{ID: uuid.New(), NodeKey: "Eng/Prep", Status: "READY"},
				{ID: uuid.New(), NodeKey: "Eng/Prep", Status: "IN_PROGRESS"},
			},
			wire: func(engine *lifecyclemocks.MockWorkflowEngine, store *authoringmocks.MockReadStore, tenant, instance uuid.UUID, d authoring.Deliverable, steps []portlc.Step) {
				for i := range steps {
					steps[i].InstanceID = instance
				}
				engine.EXPECT().WorkListSteps(gomock.Any(), gomock.Any()).Return(steps, true, nil)
				store.EXPECT().AwaitingByInstances(gomock.Any(), tenant, []uuid.UUID{instance}).Return([]portauth.WorkCandidate{
					{Deliverable: d, InstanceID: &instance, TenderTitle: "Tender"},
				}, nil)
			},
			wantSource: WorkSourceEngine,
			wantTasks:  1,
		},
		{
			name: "a caller with no departments, when the engine cannot be read, gets an empty department list",
			wire: func(engine *lifecyclemocks.MockWorkflowEngine, store *authoringmocks.MockReadStore, tenant, _ uuid.UUID, _ authoring.Deliverable, _ []portlc.Step) {
				engine.EXPECT().WorkListSteps(gomock.Any(), gomock.Any()).Return(nil, false, assert.AnError)
				store.EXPECT().AwaitingByDepartments(gomock.Any(), tenant, []uuid.UUID{}, workListLimit).Return(nil, nil)
			},
			wantSource: WorkSourceDepartment,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			engine, store := lifecyclemocks.NewMockWorkflowEngine(ctrl), authoringmocks.NewMockReadStore(ctrl)
			tenant, instance := uuid.New(), uuid.New()
			prepare := "Eng/Prep"
			d := authoring.Deliverable{ID: uuid.New(), TenderID: uuid.New(), State: authoring.DeliverableInPreparation, Nodes: authoring.NodeKeys{Prepare: &prepare}}
			tc.wire(engine, store, tenant, instance, d, tc.steps)
			store.EXPECT().Sections(gomock.Any(), tenant, d.ID, 0, sectionReadLimit).Return(nil, nil).AnyTimes()
			r := NewReads(ReadsDeps{Store: store, Engine: engine})

			page, err := r.WorkItems(context.Background(), identity.Identity{TenantID: tenant, UserID: uuid.New()}, 0, uuid.Nil, 50)

			require.NoError(t, err)
			assert.Equal(t, tc.wantSource, page.Source)
			require.Len(t, page.Items, tc.wantTasks)
			var tasks []uuid.UUID
			for _, w := range page.Items {
				assert.Equal(t, d.ID, w.Deliverable.ID)
				assert.Equal(t, authoring.TierPrepare, w.Step)
				tasks = append(tasks, *w.TaskID)
			}
			var want []uuid.UUID
			for _, s := range tc.steps[:tc.wantTasks] {
				want = append(want, s.ID)
			}
			assert.ElementsMatch(t, want, tasks)
			assert.Nil(t, page.Next)
		})
	}
}

func TestNeedingAction_OptionalSectionNobodySubmitted_IsNotCountedForAReviewer(t *testing.T) {
	_, store, _, r := workPrepare(t)
	tenant := uuid.New()
	w := WorkItem{Deliverable: authoring.Deliverable{ID: uuid.New()}, Step: authoring.TierReview}
	tiers := []authoring.Tier{authoring.TierPrepare, authoring.TierReview}
	store.EXPECT().Sections(gomock.Any(), tenant, w.Deliverable.ID, 0, sectionReadLimit).Return([]authoring.Section{
		{ID: uuid.New(), State: authoring.SectionDrafting, Tiers: tiers},
		{ID: uuid.New(), State: authoring.SectionNotStarted, Tiers: tiers},
		{ID: uuid.New(), State: authoring.SectionInReview, Tiers: tiers, TierReached: authoring.TierPrepare},
	}, nil)

	n, err := r.needingAction(context.Background(), tenant, w)

	require.NoError(t, err)
	assert.Equal(t, 1, n, "an optional Section counts only once submitted (§2.9.3)")
}

func TestNeedingAction_UnsubmittedSectionOnASecondPage_IsCounted(t *testing.T) {
	_, store, _, r := workPrepare(t)
	tenant := uuid.New()
	w := WorkItem{Deliverable: authoring.Deliverable{ID: uuid.New()}, Step: authoring.TierPrepare}
	late := authoring.Section{ID: uuid.New(), Position: sectionReadLimit + 1, Mandatory: true, State: authoring.SectionNotStarted}
	gomock.InOrder(
		store.EXPECT().Sections(gomock.Any(), tenant, w.Deliverable.ID, 0, sectionReadLimit).Return(numberedSections(1, sectionReadLimit), nil),
		store.EXPECT().Sections(gomock.Any(), tenant, w.Deliverable.ID, sectionReadLimit, sectionReadLimit).Return([]authoring.Section{late}, nil),
	)

	n, err := r.needingAction(context.Background(), tenant, w)

	require.NoError(t, err)
	assert.Equal(t, 1, n, "a Section past the first page still needs action")
}
