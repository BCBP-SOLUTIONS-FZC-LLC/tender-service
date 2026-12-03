package valkey

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// An unreachable server is a miss on every call, never an error to the
// caller (§11.1 rule 3); only the readiness ping reports it.
func TestUnreachableServerIsAMiss(t *testing.T) {
	c := New(Dial("127.0.0.1:1", ""), 50*time.Millisecond)
	ctx := context.Background()
	start := time.Now()

	_, ok := c.Get(ctx, "tnd:x")
	assert.False(t, ok)
	c.Set(ctx, "tnd:x", []byte("v"), time.Minute)
	c.Delete(ctx, "tnd:x")
	c.Delete(ctx)
	assert.Error(t, c.Ping(ctx))
	assert.Less(t, time.Since(start), 2*time.Second, "each call is bounded by the cache timeout")
}
