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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestMovedView(t *testing.T) {
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	instance := uuid.New()
	before := portlc.InstanceView{RecordVersion: 4, LiveNodes: []string{"Eng/Review"}}
	view := func(nodes ...string) portlc.InstanceView {
		return portlc.InstanceView{ID: instance, RecordVersion: 4, LiveNodes: nodes}
	}

	t.Run("waits while the engine still shows the nodes it held before", func(t *testing.T) {
		steps := lifecyclemocks.NewMockStepActions(gomock.NewController(t))
		var waits []time.Duration
		a := New(Deps{Steps: steps, Writes: noWait(t, &waits)})
		gomock.InOrder(
			steps.EXPECT().InstanceView(gomock.Any(), id, instance).Return(view("Eng/Review"), nil).Times(2),
			steps.EXPECT().InstanceView(gomock.Any(), id, instance).Return(view("Eng/Prep"), nil),
		)
		got, err := a.movedView(context.Background(), id, instance, before, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"Eng/Prep"}, got.LiveNodes)
		assert.Len(t, waits, 2)
	})
	t.Run("settles on a later record version even when the nodes read the same", func(t *testing.T) {
		steps := lifecyclemocks.NewMockStepActions(gomock.NewController(t))
		a := New(Deps{Steps: steps, Writes: noWait(t, new([]time.Duration))})
		later := view("Eng/Review")
		later.RecordVersion = 5
		steps.EXPECT().InstanceView(gomock.Any(), id, instance).Return(later, nil)
		got, err := a.movedView(context.Background(), id, instance, before, false)
		require.NoError(t, err)
		assert.Equal(t, int64(5), got.RecordVersion, "a move the engine applied raises its record version (§16.2.1)")
	})
	t.Run("answers engine unavailable when the nodes never change", func(t *testing.T) {
		steps := lifecyclemocks.NewMockStepActions(gomock.NewController(t))
		var waits []time.Duration
		a := New(Deps{Steps: steps, Writes: noWait(t, &waits)})
		steps.EXPECT().InstanceView(gomock.Any(), id, instance).Return(view("Eng/Review"), nil).AnyTimes()
		_, err := a.movedView(context.Background(), id, instance, before, false)
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.WorkflowEngineUnavailable, e.Code)
	})
	t.Run("a repeat after the lease reads once and takes what it shows", func(t *testing.T) {
		steps := lifecyclemocks.NewMockStepActions(gomock.NewController(t))
		var waits []time.Duration
		a := New(Deps{Steps: steps, Writes: noWait(t, &waits)})
		steps.EXPECT().InstanceView(gomock.Any(), id, instance).Return(view("Eng/Review"), nil)
		got, err := a.movedView(context.Background(), id, instance, before, true)
		require.NoError(t, err)
		assert.Equal(t, []string{"Eng/Review"}, got.LiveNodes)
		assert.Empty(t, waits)
	})
	t.Run("a failed read maps as a step action", func(t *testing.T) {
		steps := lifecyclemocks.NewMockStepActions(gomock.NewController(t))
		a := New(Deps{Steps: steps, Writes: noWait(t, new([]time.Duration))})
		steps.EXPECT().InstanceView(gomock.Any(), id, instance).Return(portlc.InstanceView{}, &portlc.EngineError{Code: "INSTANCE_NOT_FOUND"})
		_, err := a.movedView(context.Background(), id, instance, before, false)
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.StepNotFound, e.Code)
	})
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
