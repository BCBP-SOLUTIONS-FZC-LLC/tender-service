package ratelimit

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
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

// Each count is a cache request: a miss when it creates its window's key, a hit when the key was there, an error when
// the cache fails (§14.5 rule 4).
func TestAllowCountsItsCacheRequests(t *testing.T) {
	m := mocks.NewMockMetrics(gomock.NewController(t))
	l := New(&counter{n: map[string]int64{}}).WithMetrics(m)
	l.now = func() time.Time { return time.Date(2026, 12, 4, 10, 30, 45, 0, time.UTC) }
	tenant, user := uuid.New(), uuid.New()
	gomock.InOrder(
		m.EXPECT().CacheRequest(port.CacheRateLimit, port.CacheMiss).Times(2), // the first call opens both windows
		m.EXPECT().CacheRequest(port.CacheRateLimit, port.CacheHit).Times(2),  // the second finds them
	)

	require.NoError(t, l.Allow(context.Background(), tenant, user, "generation", Limit{PerUser: 5, PerTenant: 5}))
	require.NoError(t, l.Allow(context.Background(), tenant, user, "generation", Limit{PerUser: 5, PerTenant: 5}))
}

func TestAllowCountsAFailedCountAsAnError(t *testing.T) {
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().CacheRequest(port.CacheRateLimit, port.CacheError).Times(2)
	l := New(&counter{n: map[string]int64{}, err: errors.New("down")}).WithMetrics(m)

	assert.NoError(t, l.Allow(context.Background(), uuid.New(), uuid.New(), "generation", Limit{PerUser: 1, PerTenant: 1}))
}

// A refusal counts once, under the scope whose window was full: the user's is read first.
func TestAllowCountsARefusalByScope(t *testing.T) {
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().CacheRequest(port.CacheRateLimit, gomock.Any()).AnyTimes()
	gomock.InOrder(
		m.EXPECT().RateLimited("generation", "user").Times(1),
		m.EXPECT().RateLimited("generation", "tenant").Times(1),
	)
	l := New(&counter{n: map[string]int64{}}).WithMetrics(m)
	l.now = func() time.Time { return time.Date(2026, 12, 4, 10, 30, 45, 0, time.UTC) }
	tenant, user := uuid.New(), uuid.New()
	ctx := context.Background()

	require.NoError(t, l.Allow(ctx, tenant, user, "generation", Limit{PerUser: 1, PerTenant: 2}))
	require.Error(t, l.Allow(ctx, tenant, user, "generation", Limit{PerUser: 1, PerTenant: 2}), "the user's window is full")
	require.NoError(t, l.Allow(ctx, tenant, uuid.New(), "generation", Limit{PerUser: 1, PerTenant: 2}))
	require.Error(t, l.Allow(ctx, tenant, uuid.New(), "generation", Limit{PerUser: 1, PerTenant: 2}), "the tenant's window is full")
}

func TestAllowAdmitsOnCacheFailure(t *testing.T) {
	l := New(&counter{n: map[string]int64{}, err: errors.New("down")})
	assert.NoError(t, l.Allow(context.Background(), uuid.New(), uuid.New(), "generation", Limit{PerUser: 1, PerTenant: 1}), "§14.5 rule 4")
	var none *Limiter
	assert.NoError(t, none.Allow(context.Background(), uuid.New(), uuid.New(), "generation", Limit{}))
}
