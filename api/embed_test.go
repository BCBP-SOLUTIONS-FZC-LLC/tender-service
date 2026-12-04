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

func TestOperations(t *testing.T) {
	ops, err := Operations()
	require.NoError(t, err)
	assert.Len(t, ops, 199, "the OpenAPI file of LLD 0.3 holds 199 operations")
	assert.True(t, ops["GET /api/v1/tenders"])
}

func TestOperationsIgnoresPathLevelKeysAndRejectsMalformedYAML(t *testing.T) {
	ops, err := operations([]byte("paths:\n  /x:\n    parameters: []\n    get: {}\n"))
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"GET /x": true}, ops)
	_, err = operations([]byte("paths: ["))
	assert.ErrorContains(t, err, "api/openapi.yaml")
}

func TestMessages(t *testing.T) {
	got, err := Messages()
	require.NoError(t, err)
	assert.True(t, got["TenderReceived"])
	assert.False(t, got["TenderRecorded"], "an evidence entry is no event")
	_, err = messages([]byte("components: ["))
	assert.Error(t, err)
}
