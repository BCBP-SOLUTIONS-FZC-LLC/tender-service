package valkey

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestUnreachableServerIsAMiss(t *testing.T) {
	c := New(Dial("127.0.0.1:1", ""), 50*time.Millisecond)
	ctx := context.Background()
	start := time.Now()

	_, ok := c.Get(ctx, "tnd:x")
	assert.False(t, ok)
	c.Set(ctx, "tnd:x", []byte("v"), time.Minute)
	c.Delete(ctx, "tnd:x")
	c.Delete(ctx)
	assert.Empty(t, c.GetMany(ctx, []string{"tnd:a", "tnd:b"}))
	assert.Empty(t, c.HashGet(ctx, "tnd:h", []string{"f"}))
	c.HashSet(ctx, "tnd:h", map[string][]byte{"f": []byte("v")}, time.Minute)
	assert.Empty(t, c.GetMany(ctx, nil))
	assert.False(t, c.Lock(ctx, "tnd:lock", time.Second), "a failed call holds nothing")
	_, err := c.Incr(ctx, "tnd:rl:x", time.Minute)
	assert.Error(t, err, "a failed count reports its error so the limiter admits the call")
	assert.Error(t, c.Ping(ctx))
	assert.Less(t, time.Since(start), 2*time.Second, "each call is bounded by the cache timeout")
}
