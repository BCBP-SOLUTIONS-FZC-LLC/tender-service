package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func TestEnqueueOnceNeedsATransaction(t *testing.T) {
	ok, err := NewOutbox().EnqueueOnce(context.Background(), uuid.New(), port.Event{Type: "TenderDeadlineApproaching"})
	assert.ErrorIs(t, err, ErrNoTx)
	assert.False(t, ok)
}
