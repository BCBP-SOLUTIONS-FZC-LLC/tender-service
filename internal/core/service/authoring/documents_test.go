package authoring

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
)

func TestNodeOwned_QuestionBeyondTheFirstPage_IsOwned(t *testing.T) {
	ctrl := gomock.NewController(t)
	reads, store := authoringmocks.NewMockReadStore(ctrl), authoringmocks.NewMockStore(ctrl)
	tenant, tender, stage := uuid.New(), uuid.New(), uuid.New()
	first := make([]authoring.Question, gapPage)
	for i := range first {
		first[i] = authoring.Question{ID: uuid.New(), NodeKey: "Other/Node"}
	}
	last := first[len(first)-1].ID
	reads.EXPECT().DeliverablesOfStage(gomock.Any(), tenant, stage).Return(nil, nil)
	gomock.InOrder(
		store.EXPECT().Questions(gomock.Any(), tenant, tender, portauth.QuestionFilter{StageID: &stage, Limit: gapPage}).Return(first, nil),
		store.EXPECT().Questions(gomock.Any(), tenant, tender, portauth.QuestionFilter{StageID: &stage, After: last, Limit: gapPage}).
			Return([]authoring.Question{{ID: uuid.New(), NodeKey: "Ops/Answer"}}, nil),
	)
	a := New(Deps{Reads: reads, Store: store})

	owned, err := a.NodeOwned(context.Background(), tenant, tender, stage, "Ops/Answer")

	require.NoError(t, err)
	assert.True(t, owned)
}

func TestNodeOwned_NodeOfNoQuestion_ReadsEveryPageAndIsFree(t *testing.T) {
	ctrl := gomock.NewController(t)
	reads, store := authoringmocks.NewMockReadStore(ctrl), authoringmocks.NewMockStore(ctrl)
	tenant, tender, stage := uuid.New(), uuid.New(), uuid.New()
	first := make([]authoring.Question, gapPage)
	for i := range first {
		first[i] = authoring.Question{ID: uuid.New(), NodeKey: "Other/Node"}
	}
	reads.EXPECT().DeliverablesOfStage(gomock.Any(), tenant, stage).Return(nil, nil)
	gomock.InOrder(
		store.EXPECT().Questions(gomock.Any(), tenant, tender, portauth.QuestionFilter{StageID: &stage, Limit: gapPage}).Return(first, nil),
		store.EXPECT().Questions(gomock.Any(), tenant, tender, portauth.QuestionFilter{StageID: &stage, After: first[len(first)-1].ID, Limit: gapPage}).
			Return([]authoring.Question{{ID: uuid.New(), NodeKey: "Other/Node"}}, nil),
	)
	a := New(Deps{Reads: reads, Store: store})

	owned, err := a.NodeOwned(context.Background(), tenant, tender, stage, "Ops/Answer")

	require.NoError(t, err)
	assert.False(t, owned)
}
