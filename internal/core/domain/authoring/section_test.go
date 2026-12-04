package authoring_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
)

func TestSectionHighestTier(t *testing.T) {
	assert.Equal(t, authoring.Tier(0), authoring.Section{}.Highest(), "a Section that declares no tier has none")
	assert.Equal(t, authoring.Tier(3), authoring.Section{Tiers: []authoring.Tier{2, 3, 1}}.Highest())
	assert.True(t, authoring.Section{Tiers: []authoring.Tier{1, 2}}.Declares(authoring.TierReview))
	assert.False(t, authoring.Section{Tiers: []authoring.Tier{1, 2}}.Declares(authoring.TierApprove))
}
