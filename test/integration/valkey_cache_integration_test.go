//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/valkey"
)

func TestCacheLock(t *testing.T) {
	c := valkey.New(valkey.Dial(valkeyAddr, ""), time.Second)
	ctx := context.Background()
	assert.True(t, c.Lock(ctx, "tnd:entlock:t1", 300*time.Millisecond), "a free lock is taken")
	assert.False(t, c.Lock(ctx, "tnd:entlock:t1", 300*time.Millisecond), "a held lock is refused")
	assert.True(t, c.Lock(ctx, "tnd:entlock:t2", time.Second), "locks are per key")
	assert.Eventually(t, func() bool { return c.Lock(ctx, "tnd:entlock:t1", time.Second) }, 2*time.Second, 50*time.Millisecond,
		"the lock frees at its time to live")

	c.Set(ctx, "tnd:x", []byte("v"), time.Minute)
	got, ok := c.Get(ctx, "tnd:x")
	assert.True(t, ok)
	assert.Equal(t, []byte("v"), got)
}
