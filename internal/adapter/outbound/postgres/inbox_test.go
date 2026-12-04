package postgres

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewInboxRefusesAStoreItCannotOpen(t *testing.T) {
	_, err := NewInbox(nil, "membership")
	assert.Error(t, err, "an inbox needs a pool")
	_, err = NewInbox(&pgcommon.Pool{}, "")
	assert.Error(t, err, "a consumer key is named")
}

func TestInboxProcessRefusesAnEventItCannotRoute(t *testing.T) {
	inbox, err := NewInbox(&pgcommon.Pool{}, "membership")
	require.NoError(t, err)
	var called bool
	handler := func(context.Context) error {
		called = true
		return nil
	}
	env := events.Envelope[json.RawMessage]{ID: uuid.NewString()}

	err = inbox.Process(context.Background(), "unknown", env, handler)
	assert.ErrorContains(t, err, `no store for consumer "unknown"`)

	env.TenantID = "not-a-tenant"
	err = inbox.Process(context.Background(), "membership", env, handler)
	assert.ErrorContains(t, err, "tenant of "+env.ID)
	assert.False(t, called, "no handler runs for an event that is refused")
}
