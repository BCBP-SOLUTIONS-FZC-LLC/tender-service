// Package ratelimit holds the service's own limiters on routes that start costly work (LLD §14.5, §11.10).
package ratelimit

import (
	"context"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

const ttl = 2 * time.Minute

// Limit is a limiter's calls per user and per tenant in one minute.
type Limit struct {
	PerUser   int64
	PerTenant int64
}

type Limiter struct {
	counter port.Counter
	now     func() time.Time
	metrics port.Metrics
}

func New(c port.Counter) *Limiter {
	return &Limiter{counter: c, now: time.Now, metrics: port.NopMetrics{}}
}

// WithMetrics sets where the limiter counts its cache requests (§11.1 rule 8).
func (l *Limiter) WithMetrics(m port.Metrics) *Limiter {
	l.metrics = m
	return l
}

// countResult is how a count ended as a cache request: the first count of a window creates its key.
func countResult(n int64, err error) string {
	switch {
	case err != nil:
		return port.CacheError
	case n == 1:
		return port.CacheMiss
	}
	return port.CacheHit
}

// Allow counts one call against the user's and the tenant's window of the named limiter. A count above the limit
// answers 429 RATE_LIMITED with the seconds left in the window; a cache failure admits the call (§14.5 rule 4).
func (l *Limiter) Allow(ctx context.Context, tenantID, userID uuid.UUID, name string, lim Limit) error {
	if l == nil || l.counter == nil {
		return nil
	}
	now := l.now()
	window := now.Truncate(time.Minute)
	prefix := "tnd:rl:" + tenantID.String() + ":" + name + ":"
	suffix := ":" + strconv.FormatInt(window.Unix(), 10)
	for _, c := range []struct {
		key, scope string
		max        int64
	}{{userID.String(), "user", lim.PerUser}, {"tenant", "tenant", lim.PerTenant}} {
		n, err := l.counter.Incr(ctx, prefix+c.key+suffix, ttl)
		l.metrics.CacheRequest(port.CacheRateLimit, countResult(n, err))
		if err == nil && c.max > 0 && n > c.max {
			l.metrics.RateLimited(name, c.scope)
			return errcode.New(errcode.RateLimited, "").WithRetryAfter(window.Add(time.Minute).Sub(now))
		}
	}
	return nil
}
