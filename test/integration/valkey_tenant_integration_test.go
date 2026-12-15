//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
)

func TestCacheDeleteTenantRemovesEveryKeyThatCarriesTheTenant(t *testing.T) {
	c := valkey.New(valkey.Dial(valkeyAddr, ""), 10*time.Second)
	ctx := context.Background()
	tenant, other := uuid.New(), uuid.New()
	user := uuid.NewString()
	mine := []string{"tnd:ent:" + tenant.String(), "tnd:dash:" + tenant.String() + ":" + user, "tnd:rl:" + tenant.String() + ":upload_url:" + user + ":1"}
	theirs := "tnd:ent:" + other.String()
	for _, k := range append(mine, theirs) {
		c.Set(ctx, k, []byte("v"), time.Minute)
	}
	hash := "tnd:h:" + tenant.String()
	c.HashSet(ctx, hash, map[string][]byte{"f": []byte("v")}, time.Minute)

	require.NoError(t, c.DeleteTenant(ctx, tenant))

	for _, k := range mine {
		_, ok := c.Get(ctx, k)
		assert.False(t, ok, k)
	}
	assert.Empty(t, c.HashGet(ctx, hash, []string{"f"}))
	_, ok := c.Get(ctx, theirs)
	assert.True(t, ok, "another tenant's key stays")
	assert.NoError(t, c.DeleteTenant(ctx, tenant), "a tenant with no key counts as done")
}
