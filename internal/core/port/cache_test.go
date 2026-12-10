package port

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// plainCache is a Cache that cannot tell a failed read from a missing key.
type plainCache struct{ values map[string][]byte }

func (c plainCache) Get(_ context.Context, k string) ([]byte, bool) {
	v, ok := c.values[k]
	return v, ok
}
func (plainCache) Set(context.Context, string, []byte, time.Duration) {}
func (plainCache) Delete(context.Context, ...string)                  {}
func (c plainCache) GetMany(_ context.Context, keys []string) map[string][]byte {
	out := map[string][]byte{}
	for _, k := range keys {
		if v, ok := c.values[k]; ok {
			out[k] = v
		}
	}
	return out
}
func (c plainCache) HashGet(_ context.Context, _ string, fields []string) map[string][]byte {
	out := map[string][]byte{}
	for _, f := range fields {
		if v, ok := c.values[f]; ok {
			out[f] = v
		}
	}
	return out
}
func (plainCache) HashSet(context.Context, string, map[string][]byte, time.Duration) {}
func (plainCache) Lock(context.Context, string, time.Duration) bool                  { return false }

// checkedCache answers its checked reads with err, else from values.
type checkedCache struct {
	plainCache
	err error
}

func (c checkedCache) GetChecked(_ context.Context, k string) ([]byte, error) {
	if c.err != nil {
		return nil, c.err
	}
	v, ok := c.values[k]
	if !ok {
		return nil, ErrCacheMiss
	}
	return v, nil
}

func (c checkedCache) HashGetChecked(ctx context.Context, k string, fields []string) (map[string][]byte, error) {
	if c.err != nil {
		return nil, c.err
	}
	return c.HashGet(ctx, k, fields), nil
}

func (c checkedCache) GetManyChecked(ctx context.Context, keys []string) (map[string][]byte, error) {
	if c.err != nil {
		return nil, c.err
	}
	return c.GetMany(ctx, keys), nil
}

func TestLookupTellsTheOutcomeOfARead(t *testing.T) {
	ctx := context.Background()
	values := map[string][]byte{"k": []byte("v")}

	v, res := Lookup(ctx, checkedCache{plainCache: plainCache{values}}, "k")
	assert.Equal(t, "v", string(v))
	assert.Equal(t, CacheHit, res)
	_, res = Lookup(ctx, checkedCache{plainCache: plainCache{values}}, "absent")
	assert.Equal(t, CacheMiss, res)
	v, res = Lookup(ctx, checkedCache{plainCache: plainCache{values}, err: errors.New("connection refused")}, "k")
	assert.Nil(t, v)
	assert.Equal(t, CacheError, res, "a failed read is no miss")

	v, res = Lookup(ctx, plainCache{values}, "k")
	assert.Equal(t, "v", string(v))
	assert.Equal(t, CacheHit, res)
	_, res = Lookup(ctx, plainCache{values}, "absent")
	assert.Equal(t, CacheMiss, res, "a cache that cannot tell reports a miss")
}

func TestLookupFieldsTellsAFailedRead(t *testing.T) {
	ctx := context.Background()
	values := map[string][]byte{"f1": []byte("a")}

	got, res := LookupFields(ctx, checkedCache{plainCache: plainCache{values}}, "h", []string{"f1", "f2"})
	assert.Equal(t, map[string][]byte{"f1": []byte("a")}, got)
	assert.Equal(t, CacheHit, res)
	got, res = LookupFields(ctx, checkedCache{plainCache: plainCache{values}, err: errors.New("timeout")}, "h", []string{"f1"})
	assert.Empty(t, got)
	assert.Equal(t, CacheError, res)

	got, res = LookupFields(ctx, plainCache{values}, "h", []string{"f1"})
	assert.Equal(t, map[string][]byte{"f1": []byte("a")}, got)
	assert.Equal(t, CacheHit, res)
}

func TestLookupManyTellsAFailedRead(t *testing.T) {
	ctx := context.Background()
	values := map[string][]byte{"k1": []byte("a")}

	got, res := LookupMany(ctx, checkedCache{plainCache: plainCache{values}}, []string{"k1", "k2"})
	assert.Equal(t, map[string][]byte{"k1": []byte("a")}, got)
	assert.Equal(t, CacheHit, res)
	got, res = LookupMany(ctx, checkedCache{plainCache: plainCache{values}, err: errors.New("timeout")}, []string{"k1"})
	assert.Empty(t, got)
	assert.Equal(t, CacheError, res, "a failed read is no empty answer")

	got, res = LookupMany(ctx, plainCache{values}, []string{"k1"})
	assert.Equal(t, map[string][]byte{"k1": []byte("a")}, got)
	assert.Equal(t, CacheHit, res)
}
