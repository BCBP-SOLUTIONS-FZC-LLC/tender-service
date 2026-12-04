package port

import (
	"context"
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
