package consumer

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInvalidateNamesTheKeysOfTheEvent(t *testing.T) {
	tenant := uuid.New()
	h := Invalidate(func(ev Event) []string { return []string{"tnd:" + ev.TenantID.String()} })
	require.NotNil(t, h.Apply)
	assert.Nil(t, h.Prepare)
	assert.Nil(t, h.After)

	keys, err := h.Apply(context.Background(), testEvent("X", tenant, `{}`), nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"tnd:" + tenant.String()}, keys, "the dispatcher deletes these after the commit")
}

func TestAcknowledgeChangesNothing(t *testing.T) {
	h := Acknowledge()
	keys, err := h.Apply(context.Background(), testEvent("X", uuid.New(), `{`), nil)
	require.NoError(t, err, "an acknowledged event is not even decoded")
	assert.Empty(t, keys)
}
