// Package valkey is the Valkey cache of LLD §11.
package valkey

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

type Cache struct {
	rdb     redis.UniversalClient
	timeout time.Duration
}

func New(rdb redis.UniversalClient, timeout time.Duration) *Cache {
	return &Cache{rdb: rdb, timeout: timeout}
}

func Dial(addr, password string) *redis.Client {
	return redis.NewClient(&redis.Options{Addr: addr, Password: password})
}

func (c *Cache) Get(ctx context.Context, key string) ([]byte, bool) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	v, err := c.rdb.Get(ctx, key).Bytes()
	if err != nil {
		return nil, false
	}
	return v, true
}

func (c *Cache) Set(ctx context.Context, key string, value []byte, ttl time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	_ = c.rdb.Set(ctx, key, value, ttl).Err()
}

func (c *Cache) Delete(ctx context.Context, keys ...string) {
	if len(keys) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	_ = c.rdb.Del(ctx, keys...).Err()
}

func (c *Cache) Lock(ctx context.Context, key string, ttl time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	ok, err := c.rdb.SetNX(ctx, key, "1", ttl).Result()
	return err == nil && ok
}

func (c *Cache) Incr(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	pipe := c.rdb.TxPipeline()
	n := pipe.Incr(ctx, key)
	pipe.ExpireNX(ctx, key, ttl)
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, err
	}
	return n.Val(), nil
}

func (c *Cache) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if err := c.rdb.Ping(ctx).Err(); err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	return nil
}

// HashGet reads the fields of a hash. A missing field or a failed read is left out.
func (c *Cache) HashGet(ctx context.Context, key string, fields []string) map[string][]byte {
	out := map[string][]byte{}
	if len(fields) == 0 {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	vals, err := c.rdb.HMGet(ctx, key, fields...).Result()
	if err != nil {
		return out
	}
	for i, v := range vals {
		if s, ok := v.(string); ok {
			out[fields[i]] = []byte(s)
		}
	}
	return out
}

// GetChecked reads a key and tells a failed read from a missing key.
func (c *Cache) GetChecked(ctx context.Context, key string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	v, err := c.rdb.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, port.ErrCacheMiss
	}
	return v, err
}

// HashGetChecked reads the fields of a hash and tells a failed read from missing fields, which are left out.
func (c *Cache) HashGetChecked(ctx context.Context, key string, fields []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	if len(fields) == 0 {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	vals, err := c.rdb.HMGet(ctx, key, fields...).Result()
	if err != nil {
		return nil, err
	}
	for i, v := range vals {
		if s, ok := v.(string); ok {
			out[fields[i]] = []byte(s)
		}
	}
	return out, nil
}

// HashSet writes fields of a hash and renews the key's time to live.
func (c *Cache) HashSet(ctx context.Context, key string, fields map[string][]byte, ttl time.Duration) {
	if len(fields) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	vals := make([]any, 0, 2*len(fields))
	for f, v := range fields {
		vals = append(vals, f, v)
	}
	pipe := c.rdb.TxPipeline()
	pipe.HSet(ctx, key, vals...)
	pipe.Expire(ctx, key, ttl)
	_, _ = pipe.Exec(ctx)
}

// GetMany reads several keys. A missing key or a failed read is left out.
func (c *Cache) GetMany(ctx context.Context, keys []string) map[string][]byte {
	out, err := c.GetManyChecked(ctx, keys)
	if err != nil {
		return map[string][]byte{}
	}
	return out
}

// GetManyChecked reads several keys and tells a failed read from missing keys, which are left out.
func (c *Cache) GetManyChecked(ctx context.Context, keys []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	if len(keys) == 0 {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	vals, err := c.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	for i, v := range vals {
		if s, ok := v.(string); ok {
			out[keys[i]] = []byte(s)
		}
	}
	return out, nil
}
