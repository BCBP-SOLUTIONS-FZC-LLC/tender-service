package port

import (
	"context"
	"errors"
	"time"
)

type Cache interface {
	Get(ctx context.Context, key string) ([]byte, bool)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration)
	Delete(ctx context.Context, keys ...string)
	GetMany(ctx context.Context, keys []string) map[string][]byte
	HashGet(ctx context.Context, key string, fields []string) map[string][]byte
	HashSet(ctx context.Context, key string, fields map[string][]byte, ttl time.Duration)
	// Lock takes key for ttl when no one holds it. A failed call holds nothing.
	Lock(ctx context.Context, key string, ttl time.Duration) bool
}

// Counter counts calls in a fixed window for the rate limiters (§11.10). The first call of a window sets its time to
// live.
type Counter interface {
	Incr(ctx context.Context, key string, ttl time.Duration) (int64, error)
}

// ErrCacheMiss is the answer of a checked read for a key the cache does not hold.
var ErrCacheMiss = errors.New("cache miss")

// CheckedCache is a cache that tells a failed read from a missing key, which Cache cannot. The Valkey cache is one.
type CheckedCache interface {
	GetChecked(ctx context.Context, key string) ([]byte, error)
	HashGetChecked(ctx context.Context, key string, fields []string) (map[string][]byte, error)
}

// CheckedManyCache is a cache that tells a failed read of several keys from keys it does not hold. The Valkey cache is one.
type CheckedManyCache interface {
	GetManyChecked(ctx context.Context, keys []string) (map[string][]byte, error)
}

// Results of a cache read of §11.1 rule 8.
const (
	CacheHit   = "hit"
	CacheMiss  = "miss"
	CacheStale = "stale"
	CacheError = "error"
)

// Families of §11.1 rule 8.
const (
	CacheDashboard         = "dashboard"
	CacheProfile           = "profile"
	CacheEntitlements      = "entitlements"
	CacheDepartments       = "departments"
	CacheSystemDepartments = "system_departments"
	CachePrincipal         = "principal"
	CacheRateLimit         = "ratelimit"
)

// Lookup reads key and says how the read ended: CacheHit, CacheMiss or CacheError. A cache that cannot tell a failed
// read from a missing key answers CacheMiss.
func Lookup(ctx context.Context, c Cache, key string) ([]byte, string) {
	if cc, ok := c.(CheckedCache); ok {
		v, err := cc.GetChecked(ctx, key)
		switch {
		case err == nil:
			return v, CacheHit
		case errors.Is(err, ErrCacheMiss):
			return nil, CacheMiss
		}
		return nil, CacheError
	}
	if v, ok := c.Get(ctx, key); ok {
		return v, CacheHit
	}
	return nil, CacheMiss
}

// LookupFields reads the fields of a hash and says whether the read failed. A cache that cannot tell answers
// CacheHit, and the caller counts each field it finds or misses.
func LookupFields(ctx context.Context, c Cache, key string, fields []string) (map[string][]byte, string) {
	if cc, ok := c.(CheckedCache); ok {
		v, err := cc.HashGetChecked(ctx, key, fields)
		if err != nil {
			return map[string][]byte{}, CacheError
		}
		return v, CacheHit
	}
	return c.HashGet(ctx, key, fields), CacheHit
}

// LookupMany reads several keys and says whether the read failed. A cache that cannot tell answers CacheHit, and a
// key it lacks is left out.
func LookupMany(ctx context.Context, c Cache, keys []string) (map[string][]byte, string) {
	if cc, ok := c.(CheckedManyCache); ok {
		v, err := cc.GetManyChecked(ctx, keys)
		if err != nil {
			return map[string][]byte{}, CacheError
		}
		return v, CacheHit
	}
	return c.GetMany(ctx, keys), CacheHit
}
