package authoring_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
)

func TestAfterContent(t *testing.T) {
	sec := func(state authoring.SectionState, tiers ...authoring.Tier) authoring.Section {
		return authoring.Section{State: state, Tiers: tiers}
	}
	cases := []struct {
		name  string
		s     authoring.Section
		state authoring.SectionState
		tier  authoring.Tier
	}{
		{"first version, prepare only", sec(authoring.SectionNotStarted, 1), authoring.SectionApproved, 1},
		{"first version, review declared", sec(authoring.SectionNotStarted, 1, 2), authoring.SectionInReview, 1},
		{"drafting, approve declared", sec(authoring.SectionDrafting, 1, 3), authoring.SectionInReview, 1},
		{"approved, prepare only, stays approved", sec(authoring.SectionApproved, 1), authoring.SectionApproved, 1},
		{"approved, higher tier, back to review", sec(authoring.SectionApproved, 1, 2, 3), authoring.SectionInReview, 1},
		{"in review keeps its state", sec(authoring.SectionInReview, 1, 2), authoring.SectionInReview, 1},
		{"receipt and file", sec(authoring.SectionNotStarted), authoring.SectionApproved, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state, tier := authoring.AfterContent(c.s)
			assert.Equal(t, c.state, state)
			assert.Equal(t, c.tier, tier)
		})
	}
}

func TestNamedFacts(t *testing.T) {
	missing, named := authoring.NamedFacts("The Liquidated Damages cap is 10%; the warranty_period runs two years.",
		[]string{"liquidated_damages", "warranty_period", "retention"})
	assert.Equal(t, []string{"retention"}, missing)
	assert.Equal(t, []string{"liquidated_damages", "warranty_period"}, named,
		"a fact key is named by its words or by the key itself, in any case")
}
