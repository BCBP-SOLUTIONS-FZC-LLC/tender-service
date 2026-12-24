package lifecycle

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

func TestHoldReasonsReadTheTextOfTheArray(t *testing.T) {
	text := func(s string) *string { return &s }

	assert.Nil(t, holdReasons(nil))
	assert.Nil(t, holdReasons(text("{}")))
	assert.Equal(t, []lifecycle.HoldReason{"unreadable", "matches_tender"}, holdReasons(text("{unreadable,matches_tender}")))
}
