//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
)

func TestCacheDeleteTenantSweepsEveryScanPageAndLeavesOtherKeys(t *testing.T) {
	rdb := valkey.Dial(valkeyAddr, "")
	c := valkey.New(rdb, 10*time.Second)
	ctx := context.Background()
	tenant, other := uuid.New(), uuid.New()
	const seeded = 1200
	for i := range seeded {
		c.Set(ctx, fmt.Sprintf("tnd:sweep:%s:%d", tenant, i), []byte("v"), time.Minute)
	}
	otherKey := "tnd:sweep:" + other.String()
	outsideKey := "other:sweep:" + tenant.String()
	c.Set(ctx, otherKey, []byte("v"), time.Minute)
	c.Set(ctx, outsideKey, []byte("v"), time.Minute)
	before, err := rdb.Keys(ctx, "*"+tenant.String()+"*").Result()
	require.NoError(t, err)
	require.Len(t, before, seeded+1, "the tenant's keys span more than one scan page of 500, and one key is outside the namespace")

	require.NoError(t, c.DeleteTenant(ctx, tenant))

	after, err := rdb.Keys(ctx, "*"+tenant.String()+"*").Result()
	require.NoError(t, err)
	assert.Equal(t, []string{outsideKey}, after, "only the key outside the tnd: namespace still carries the tenant id")
	_, ok := c.Get(ctx, otherKey)
	assert.True(t, ok, "another tenant's key stays")
}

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

// The download counters of an export are keyed by the export id, so the tenant's sweep leaves them to their time to
// live (LLD §19.6).
func TestCacheDeleteTenantLeavesACounterKeyedByAnotherId(t *testing.T) {
	c := valkey.New(valkey.Dial(valkeyAddr, ""), 10*time.Second)
	ctx := context.Background()
	tenant, export := uuid.New(), uuid.New()
	counter := "tnd:rl:" + export.String() + ":export_download:tenant:1"
	c.Set(ctx, counter, []byte("1"), time.Minute)

	require.NoError(t, c.DeleteTenant(ctx, tenant))

	_, ok := c.Get(ctx, counter)
	assert.True(t, ok)
}
