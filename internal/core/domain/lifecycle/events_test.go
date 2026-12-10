package lifecycle

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
)

func TestEventsAreAsyncAPIMessages(t *testing.T) {
	messages, err := apispec.Messages()
	require.NoError(t, err)
	for _, e := range Events {
		assert.True(t, messages[e], "%s is not a message of api/asyncapi.yaml", e)
	}
}
