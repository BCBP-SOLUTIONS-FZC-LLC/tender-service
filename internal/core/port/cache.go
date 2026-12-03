package port

import (
	"context"
	"time"
)

// Cache is the Valkey cache of LLD §11. A timeout or an error is a miss and is
// never an error to the caller (§11.1 rule 3), so Get reports only whether a value was found.
type Cache interface {
	Get(ctx context.Context, key string) ([]byte, bool)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration)
	Delete(ctx context.Context, keys ...string)
}
