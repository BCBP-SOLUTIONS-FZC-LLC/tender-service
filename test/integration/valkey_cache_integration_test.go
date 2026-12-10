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

func TestCacheLock(t *testing.T) {
	c := valkey.New(valkey.Dial(valkeyAddr, ""), time.Second)
	ctx := context.Background()
	assert.True(t, c.Lock(ctx, "tnd:entlock:t1", 2*time.Second), "a free lock is taken")
	assert.False(t, c.Lock(ctx, "tnd:entlock:t1", 2*time.Second), "a held lock is refused")
	assert.True(t, c.Lock(ctx, "tnd:entlock:t2", time.Second), "locks are per key")
	assert.Eventually(t, func() bool { return c.Lock(ctx, "tnd:entlock:t1", time.Second) }, 30*time.Second, 50*time.Millisecond,
		"the lock frees at its time to live")

	c.Set(ctx, "tnd:x", []byte("v"), time.Minute)
	got, ok := c.Get(ctx, "tnd:x")
	assert.True(t, ok)
	assert.Equal(t, []byte("v"), got)
}

func TestCacheManyAndDelete(t *testing.T) {
	c := valkey.New(valkey.Dial(valkeyAddr, ""), 10*time.Second)
	ctx := context.Background()
	a, b, missing := "tnd:many:"+uuid.NewString(), "tnd:many:"+uuid.NewString(), "tnd:many:"+uuid.NewString()
	c.Set(ctx, a, []byte("1"), time.Minute)
	c.Set(ctx, b, []byte("2"), time.Minute)

	assert.Equal(t, map[string][]byte{a: []byte("1"), b: []byte("2")}, c.GetMany(ctx, []string{a, missing, b}), "a missing key is left out")

	c.Delete(ctx, a, b)
	_, ok := c.Get(ctx, a)
	assert.False(t, ok, "a deleted key is a miss")
	assert.Empty(t, c.GetMany(ctx, []string{a, b}))
}

func TestCacheHashFieldsShareOneTimeToLive(t *testing.T) {
	rdb := valkey.Dial(valkeyAddr, "")
	c := valkey.New(rdb, 10*time.Second)
	ctx := context.Background()
	key := "tnd:hash:" + uuid.NewString()

	assert.Empty(t, c.HashGet(ctx, key, []string{"a"}), "an absent hash has no fields")
	c.HashSet(ctx, key, map[string][]byte{"a": []byte("1"), "b": []byte("2")}, time.Hour)
	assert.Equal(t, map[string][]byte{"a": []byte("1"), "b": []byte("2")}, c.HashGet(ctx, key, []string{"a", "b", "absent"}),
		"a missing field is left out")
	ttl, err := rdb.TTL(ctx, key).Result()
	require.NoError(t, err)
	assert.Greater(t, ttl, time.Duration(0), "the hash expires")
	assert.LessOrEqual(t, ttl, time.Hour)
}

func TestCacheCountKeepsItsFirstTimeToLive(t *testing.T) {
	rdb := valkey.Dial(valkeyAddr, "")
	c := valkey.New(rdb, 10*time.Second)
	ctx := context.Background()
	key := "tnd:rl:" + uuid.NewString()

	require.NoError(t, c.Ping(ctx))
	for want := int64(1); want <= 3; want++ {
		got, err := c.Incr(ctx, key, time.Hour)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	_, err := c.Incr(ctx, key, 48*time.Hour)
	require.NoError(t, err)
	ttl, err := rdb.TTL(ctx, key).Result()
	require.NoError(t, err)
	assert.Greater(t, ttl, time.Duration(0))
	assert.LessOrEqual(t, ttl, time.Hour, "a later count does not extend the window")
}
