package documents

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKeysPostAwardRequirements_NoFieldNamesThem_AnswersNoRequirement(t *testing.T) {
	got, err := (&Keys{}).PostAwardRequirements(context.Background(), uuid.New(), uuid.New())

	require.NoError(t, err)
	assert.Empty(t, got, "no Key Tender Information field is named for the post-award securities (LLD §7.6.6 step 1)")
}
