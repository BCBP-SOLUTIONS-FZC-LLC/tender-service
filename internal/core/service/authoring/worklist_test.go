package authoring

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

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
			name: "two steps of one tier on one Deliverable's instance list the Deliverable once per step",
			steps: []portlc.Step{
				{ID: uuid.New(), NodeKey: "Eng/Prep", Status: "READY"},
				{ID: uuid.New(), NodeKey: "Eng/Prep", Status: "IN_PROGRESS"},
			},
			wire: func(engine *lifecyclemocks.MockWorkflowEngine, store *authoringmocks.MockReadStore, tenant, instance uuid.UUID, d authoring.Deliverable, steps []portlc.Step) {
				for i := range steps {
					steps[i].InstanceID = instance
				}
				engine.EXPECT().MyOpenSteps(gomock.Any(), gomock.Any()).Return(steps, true, nil)
				store.EXPECT().AwaitingByInstances(gomock.Any(), tenant, []uuid.UUID{instance}).Return([]portauth.WorkCandidate{
					{Deliverable: d, InstanceID: &instance, TenderTitle: "Tender"},
				}, nil)
			},
			wantSource: WorkSourceEngine,
			wantTasks:  2,
		},
		{
			name: "a caller with no departments, when the engine cannot be read, gets an empty department list",
			wire: func(engine *lifecyclemocks.MockWorkflowEngine, store *authoringmocks.MockReadStore, tenant, _ uuid.UUID, _ authoring.Deliverable, _ []portlc.Step) {
				engine.EXPECT().MyOpenSteps(gomock.Any(), gomock.Any()).Return(nil, false, assert.AnError)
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
			for _, s := range tc.steps {
				want = append(want, s.ID)
			}
			assert.ElementsMatch(t, want, tasks)
			assert.Nil(t, page.Next)
		})
	}
}
