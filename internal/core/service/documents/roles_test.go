package documents

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

func TestRetryOutcomeNamesTheResultOfAReindexRequest(t *testing.T) {
	assert.Equal(t, "success", retryOutcome(nil))
	assert.Equal(t, "failure", retryOutcome(errcode.New(errcode.TenderNotFound, "")), "§13.4 ingestion answered with a refusal")
	assert.Equal(t, "error", retryOutcome(assert.AnError), "§13.4 the call itself failed")
}
