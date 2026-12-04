package authoring_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
)

func TestFailureReasonKeepsAKnownReasonAndFoldsTheRestIntoInternal(t *testing.T) {
	assert.Equal(t, "quota_exhausted", authoring.FailureReason("quota_exhausted"))
	assert.Equal(t, "gate_expired", authoring.FailureReason("gate_expired"))
	assert.Equal(t, authoring.EndInternal, authoring.FailureReason("disk_on_fire"))
	assert.Equal(t, authoring.EndInternal, authoring.FailureReason(""))
}
