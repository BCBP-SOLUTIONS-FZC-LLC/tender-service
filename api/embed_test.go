package apispec

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmbeddedContractsArePresent(t *testing.T) {
	assert.Contains(t, string(OpenAPI), "openapi:")
	assert.Contains(t, string(AsyncAPI), "asyncapi:")
}

func TestPhasesCoverEveryOperationOnce(t *testing.T) {
	ops, err := Phases()
	require.NoError(t, err)

	perPhase := map[int]int{}
	seen := map[string]bool{}
	for _, op := range ops {
		assert.False(t, seen[op.Op], "operation %s listed twice", op.Op)
		seen[op.Op] = true
		assert.NotEmpty(t, op.ID, op.Op)
		assert.NotEmpty(t, op.Section, op.Op)
		perPhase[op.Phase]++
	}
	// LLD §1.3: phase 1 is the pilot core, phase 2 general availability,
	// phase 3 the routes that wait on other teams.
	assert.Equal(t, map[int]int{1: 138, 2: 55, 3: 6}, perPhase)
}

func TestPhasesRejectsMalformedYAML(t *testing.T) {
	saved := phasesYAML
	t.Cleanup(func() { phasesYAML = saved })
	phasesYAML = []byte("operations: [")
	_, err := Phases()
	assert.ErrorContains(t, err, "api/phases.yaml")
}
