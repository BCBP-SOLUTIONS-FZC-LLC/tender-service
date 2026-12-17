package authoring

import (
	"context"
	"slices"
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
	view := func(version int64, nodes ...string) portlc.InstanceView {
		return portlc.InstanceView{ID: instance, RecordVersion: version, LiveNodes: nodes}
	}
	prepLive := func(v portlc.InstanceView) bool { return slices.Contains(v.LiveNodes, "Eng/Prep") }
	run := func(t *testing.T, reads []portlc.InstanceView, repeat bool) (portlc.InstanceView, int, error) {
		steps := lifecyclemocks.NewMockStepActions(gomock.NewController(t))
		var waits []time.Duration
		a := New(Deps{Steps: steps, Writes: noWait(t, &waits)})
		calls := 0
		steps.EXPECT().InstanceView(gomock.Any(), id, instance).DoAndReturn(func(context.Context, identity.Identity, uuid.UUID) (portlc.InstanceView, error) {
			calls++
			return reads[min(calls, len(reads))-1], nil
		}).AnyTimes()
		got, err := a.movedView(context.Background(), id, instance, before, prepLive, repeat)
		return got, calls, err
	}

	t.Run("waits through the empty state between the steps of the move", func(t *testing.T) {
		got, calls, err := run(t, []portlc.InstanceView{view(4, "Eng/Review"), view(4), view(5, "Eng/Prep")}, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"Eng/Prep"}, got.LiveNodes, "the empty read is no arrival (§7.3.12 step 3)")
		assert.Equal(t, 3, calls)
	})
	t.Run("waits through a version another branch raised while the old node is still live", func(t *testing.T) {
		got, calls, err := run(t, []portlc.InstanceView{view(5, "Eng/Review"), view(5, "Eng/Review"), view(6, "Eng/Prep")}, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"Eng/Prep"}, got.LiveNodes)
		assert.Equal(t, 3, calls)
	})
	t.Run("goes on with the last read when it changed and the node never arrived", func(t *testing.T) {
		got, _, err := run(t, []portlc.InstanceView{view(4, "Eng/Review"), view(4)}, false)
		require.NoError(t, err)
		assert.Empty(t, got.LiveNodes, "the caller answers it as misaligned")
	})
	t.Run("answers engine unavailable when nothing changed at all", func(t *testing.T) {
		_, _, err := run(t, []portlc.InstanceView{view(4, "Eng/Review")}, false)
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.WorkflowEngineUnavailable, e.Code)
	})
	t.Run("a repeat after the lease reads until the arrival and then takes the last read at the bound", func(t *testing.T) {
		got, calls, err := run(t, []portlc.InstanceView{view(4), view(5, "Eng/Prep")}, true)
		require.NoError(t, err)
		assert.Equal(t, []string{"Eng/Prep"}, got.LiveNodes)
		assert.Equal(t, 2, calls)
		got, _, err = run(t, []portlc.InstanceView{view(4, "Eng/Review")}, true)
		require.NoError(t, err, "an unchanged instance goes on too, which the caller answers as misaligned")
		assert.Equal(t, []string{"Eng/Review"}, got.LiveNodes)
	})
	t.Run("a failed read maps as a step action", func(t *testing.T) {
		steps := lifecyclemocks.NewMockStepActions(gomock.NewController(t))
		a := New(Deps{Steps: steps, Writes: noWait(t, new([]time.Duration))})
		steps.EXPECT().InstanceView(gomock.Any(), id, instance).Return(portlc.InstanceView{}, &portlc.EngineError{Code: "INSTANCE_NOT_FOUND"})
		_, err := a.movedView(context.Background(), id, instance, before, prepLive, false)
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
