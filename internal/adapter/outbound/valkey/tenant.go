package valkey

import (
	"context"
	"sync"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var _ port.TenantCache = (*Cache)(nil)

const scanPage = 500

// DeleteTenant deletes every key of the service's namespace that carries the tenant id (LLD §19.6 destruction step 7). The
// scan runs on every primary of a cluster. A failed scan or delete is an error, so the step repeats.
func (c *Cache) DeleteTenant(ctx context.Context, tenantID uuid.UUID) error {
	pattern := "tnd:*" + tenantID.String() + "*"
	sweep := func(ctx context.Context, rdb redis.Cmdable) error {
		var cursor uint64
		for {
			ctx, cancel := context.WithTimeout(ctx, c.timeout)
			keys, next, err := rdb.Scan(ctx, cursor, pattern, scanPage).Result()
			if err == nil && len(keys) > 0 {
				err = rdb.Unlink(ctx, keys...).Err()
			}
			cancel()
			if err != nil {
				return err
			}
			if cursor = next; cursor == 0 {
				return nil
			}
		}
	}
	if cluster, ok := c.rdb.(*redis.ClusterClient); ok {
		var mu sync.Mutex
		var first error
		err := cluster.ForEachMaster(ctx, func(ctx context.Context, node *redis.Client) error {
			if err := sweep(ctx, node); err != nil {
				mu.Lock()
				defer mu.Unlock()
				if first == nil {
					first = err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		return first
	}
	return sweep(ctx, c.rdb)
}
