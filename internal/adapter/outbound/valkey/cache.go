// Package valkey is the Valkey cache of LLD §11.
package valkey

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// Cache implements port.Cache. Every call is bounded by timeout, and a
// timeout or an error is reported as a miss (§11.1 rule 3).
type Cache struct {
	rdb     redis.UniversalClient
	timeout time.Duration
}

// New returns a cache over rdb.
func New(rdb redis.UniversalClient, timeout time.Duration) *Cache {
	return &Cache{rdb: rdb, timeout: timeout}
}

// Dial returns a client of the Valkey server at addr.
func Dial(addr, password string) *redis.Client {
	return redis.NewClient(&redis.Options{Addr: addr, Password: password})
}

// Get returns the value at key and whether it was found.
func (c *Cache) Get(ctx context.Context, key string) ([]byte, bool) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	v, err := c.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return nil, false
	}
	return v, true
}

// Set stores value at key for ttl. A failure is ignored: the source stays authoritative.
func (c *Cache) Set(ctx context.Context, key string, value []byte, ttl time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	_ = c.rdb.Set(ctx, key, value, ttl).Err()
}

// Delete removes the keys. A lost delete is healed by the key's time to live (§11.1 rule 4).
func (c *Cache) Delete(ctx context.Context, keys ...string) {
	if len(keys) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	_ = c.rdb.Del(ctx, keys...).Err()
}

// Ping checks the server, for readiness reporting.
func (c *Cache) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if err := c.rdb.Ping(ctx).Err(); err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	return nil
}
