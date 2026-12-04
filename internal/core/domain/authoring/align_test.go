package authoring_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
)

func TestLanding(t *testing.T) {
	assert.Equal(t, authoring.DeliverableInPreparation, authoring.LandingState(authoring.TierPrepare))
	assert.Equal(t, authoring.DeliverableAwaitingApproval, authoring.LandingState(authoring.TierApprove))
	assert.True(t, authoring.LegalLanding(authoring.DeliverableAwaitingApproval, authoring.DeliverableInPreparation))
	assert.True(t, authoring.LegalLanding(authoring.DeliverableApproved, authoring.DeliverableInPreparation))
	assert.False(t, authoring.LegalLanding(authoring.DeliverableApproved, authoring.DeliverableInReview),
		"Approved lands only in preparation (§7.3.12 step 4)")
	assert.False(t, authoring.LegalLanding(authoring.DeliverableInReview, authoring.DeliverableInReview))
}

func TestAlignSections(t *testing.T) {
	sec := func(state authoring.SectionState, reached authoring.Tier, tiers ...authoring.Tier) authoring.Section {
		return authoring.Section{ID: uuid.New(), State: state, TierReached: reached, Tiers: tiers}
	}
	reviewed := sec(authoring.SectionApproved, 2, 1, 2)
	threeTiers := sec(authoring.SectionInReview, 2, 1, 2, 3)
	untouched := sec(authoring.SectionDrafting, 0, 1, 2)
	moves := authoring.AlignSections([]authoring.Section{reviewed, threeTiers, untouched}, authoring.TierReview)
	require.Len(t, moves, 2, "a Section already below the held step keeps its state")
	assert.Equal(t, authoring.SectionInReview, moves[0].To, "the review step held: tier 1, so In review again (§7.3.12 step 6)")
	assert.Equal(t, authoring.Tier(1), moves[0].TierReached)
	assert.Equal(t, authoring.SectionInReview, moves[1].To)

	moves = authoring.AlignSections([]authoring.Section{threeTiers}, authoring.TierApprove)
	assert.Empty(t, moves, "tier reached 2 is the largest declared tier below the approve step")
	moves = authoring.AlignSections([]authoring.Section{reviewed}, authoring.TierPrepare)
	require.Len(t, moves, 1)
	assert.Equal(t, authoring.Tier(0), moves[0].TierReached, "no declared tier below the prepare step")
	assert.Equal(t, authoring.SectionDrafting, moves[0].To)
}

func TestProfileMove(t *testing.T) {
	key := func(s string) *string { return &s }
	typ := authoring.SectionDescriptive
	cur := []authoring.ProfileSection{
		{Section: authoring.Section{ID: uuid.New(), EntryKey: key("scope"), Title: "Scope", State: authoring.SectionApproved, TierReached: 2, Tiers: []authoring.Tier{1, 2}}},
		{Section: authoring.Section{ID: uuid.New(), EntryKey: key("risk"), Title: "Risk", State: authoring.SectionInReview, TierReached: 1, Tiers: []authoring.Tier{1, 2}}},
		{Section: authoring.Section{ID: uuid.New(), EntryKey: key("old"), Title: "Old", State: authoring.SectionNotStarted, Tiers: []authoring.Tier{1}}},
		{Section: authoring.Section{ID: uuid.New(), EntryKey: key("kept"), Title: "Kept", State: authoring.SectionDrafting, Tiers: []authoring.Tier{1}}, Content: true},
	}
	next := []authoring.SectionPlan{
		{EntryKey: key("scope"), Title: "Scope of works", Type: &typ, Tiers: []authoring.Tier{1, 2, 3}, Mandatory: true},
		{EntryKey: key("risk"), Title: "Risk", Type: &typ, Tiers: []authoring.Tier{1}, Mandatory: true},
		{EntryKey: key("new"), Title: "New", Type: &typ, Tiers: []authoring.Tier{1, 2}},
	}
	nodes := authoring.NodeKeys{Prepare: key("p"), Review: key("r"), Approve: key("a")}
	plan, err := authoring.PlanProfileMove(cur, next, nodes)
	require.NoError(t, err)
	actions := map[string]string{}
	for _, m := range plan.Moves {
		actions[m.Title] = m.Action
	}
	assert.Equal(t, "moved_to_review", actions["Scope of works"], "an added tier above tier reached returns an Approved Section to review")
	assert.Equal(t, "approved", actions["Risk"], "tier reached is now the highest declared tier")
	assert.Equal(t, "abandoned", actions["Old"], "an empty Section whose entry is gone")
	assert.Equal(t, "unchanged", actions["Kept"], "a Section with content whose entry is gone stays")
	assert.Equal(t, "added", actions["New"])

	_, err = authoring.PlanProfileMove(cur, next, authoring.NodeKeys{Prepare: key("p"), Review: key("r")})
	assert.ErrorIs(t, err, authoring.ErrMissingNodeKey, "a new tier with no node key refuses the move (§7.3.14 step 5)")
}
