package authoring

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
)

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
