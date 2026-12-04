package ratelimit

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

type counter struct {
	n    map[string]int64
	err  error
	keys []string
	ttl  time.Duration
}

func (c *counter) Incr(_ context.Context, key string, ttl time.Duration) (int64, error) {
	c.keys, c.ttl = append(c.keys, key), ttl
	if c.err != nil {
		return 0, c.err
	}
	c.n[key]++
	return c.n[key], nil
}

func TestAllowCountsUserAndTenantWindows(t *testing.T) {
	c := &counter{n: map[string]int64{}}
	l := New(c)
	l.now = func() time.Time { return time.Date(2026, 12, 4, 10, 30, 45, 0, time.UTC) }
	tenant, user := uuid.New(), uuid.New()
	lim := Limit{PerUser: 2, PerTenant: 2}
	assert.NoError(t, l.Allow(context.Background(), tenant, user, "generation", lim))
	assert.NoError(t, l.Allow(context.Background(), tenant, user, "generation", lim))
	window := "1796380200"
	assert.Equal(t, "tnd:rl:"+tenant.String()+":generation:"+user.String()+":"+window, c.keys[0], "§11.10 key")
	assert.Equal(t, "tnd:rl:"+tenant.String()+":generation:tenant:"+window, c.keys[1])
	assert.Equal(t, 2*time.Minute, c.ttl)

	err := l.Allow(context.Background(), tenant, user, "generation", lim)
	e, ok := errcode.As(err)
	assert.True(t, ok)
	assert.Equal(t, errcode.RateLimited, e.Code, "a third call of the user is over the limit (§14.5 rule 3)")
	assert.Equal(t, 15*time.Second, e.RetryAfter, "the seconds left in the window")

	other := uuid.New()
	err = l.Allow(context.Background(), tenant, other, "generation", lim)
	e, _ = errcode.As(err)
	assert.Equal(t, errcode.RateLimited, e.Code, "the tenant's window is full too")
}

func TestAllowAdmitsOnCacheFailure(t *testing.T) {
	l := New(&counter{n: map[string]int64{}, err: errors.New("down")})
	assert.NoError(t, l.Allow(context.Background(), uuid.New(), uuid.New(), "generation", Limit{PerUser: 1, PerTenant: 1}), "§14.5 rule 4")
	var none *Limiter
	assert.NoError(t, none.Allow(context.Background(), uuid.New(), uuid.New(), "generation", Limit{}))
}
