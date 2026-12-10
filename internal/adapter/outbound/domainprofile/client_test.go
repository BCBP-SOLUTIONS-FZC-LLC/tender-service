package domainprofile

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

type fakeCache struct {
	store map[string][]byte
	ttl   map[string]time.Duration
}

func mapCache(t *testing.T) (*mocks.MockCache, *fakeCache) {
	t.Helper()
	f := &fakeCache{store: map[string][]byte{}, ttl: map[string]time.Duration{}}
	c := mocks.NewMockCache(gomock.NewController(t))
	c.EXPECT().Get(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, k string) ([]byte, bool) {
		v, ok := f.store[k]
		return v, ok
	}).AnyTimes()
	c.EXPECT().Set(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Do(func(_ context.Context, k string, v []byte, ttl time.Duration) {
		f.store[k], f.ttl[k] = v, ttl
	}).AnyTimes()
	c.EXPECT().Delete(gomock.Any(), gomock.Any()).Do(func(_ context.Context, keys ...string) {
		for _, k := range keys {
			delete(f.store, k)
		}
	}).AnyTimes()
	return c, f
}

type peerStub struct {
	mu      sync.Mutex
	queries []string
	status  int
	version string
	code    string
}

func (s *peerStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, r.URL.RawQuery)
	if r.Header.Get("x-user-id") != "iam-system" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch s.status {
	case http.StatusOK:
		_, _ = w.Write([]byte(`{"version":"` + s.version + `","taxonomy":{"document_roles":["itt"]}}`))
	case http.StatusBadRequest, http.StatusNotFound:
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(s.status)
		_, _ = w.Write([]byte(`{"errorCode":"` + s.code + `"}`))
	default:
		w.WriteHeader(s.status)
	}
}

func (s *peerStub) set(status int, version string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.version = status, version
}

func setup(t *testing.T, opts ...peer.Option) (*Client, *peerStub, *fakeCache, *time.Time, uuid.UUID) {
	t.Helper()
	stub := &peerStub{status: http.StatusOK, version: "v1"}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	cache, fake := mapCache(t)
	c := New(peer.New("domain_profile", srv.URL, nil, opts...), cache, time.Second)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	return c, stub, fake, &now, uuid.New()
}

func TestLatest(t *testing.T) {
	c, stub, fake, now, tenant := setup(t)
	ctx := context.Background()

	p, err := c.Latest(ctx, tenant)
	require.NoError(t, err)
	assert.Equal(t, "v1", p.Version)
	assert.True(t, p.HasRole("itt"))
	assert.Equal(t, []string{""}, stub.queries, "no cached version, so no held_version")
	assert.Equal(t, hardTTL, fake.ttl[LatestKey(tenant)])

	_, err = c.Latest(ctx, tenant)
	require.NoError(t, err)
	assert.Len(t, stub.queries, 1, "a fresh cache hit makes no call")

	*now = now.Add(softTTL + time.Second)
	stub.set(http.StatusNotModified, "")
	p, err = c.Latest(ctx, tenant)
	require.NoError(t, err)
	assert.Equal(t, "v1", p.Version)
	assert.Equal(t, []string{"", "held_version=v1"}, stub.queries, "after the soft expiry the held version is sent alone")
	_, err = c.Latest(ctx, tenant)
	require.NoError(t, err)
	assert.Len(t, stub.queries, 2, "the 304 renewed the soft time to live")

	*now = now.Add(softTTL + time.Second)
	stub.set(http.StatusOK, "v2")
	p, err = c.Latest(ctx, tenant)
	require.NoError(t, err)
	assert.Equal(t, "v2", p.Version, "a new body replaces the cached one")
	p, _ = c.Latest(ctx, tenant)
	assert.Equal(t, "v2", p.Version)
	assert.Len(t, stub.queries, 3)
}

// errorCache is a cache whose reads fail.
type errorCache struct{ *mocks.MockCache }

func (errorCache) GetChecked(context.Context, string) ([]byte, error) { return nil, assert.AnError }
func (errorCache) HashGetChecked(context.Context, string, []string) (map[string][]byte, error) {
	return nil, assert.AnError
}

// A request is counted once: a hit inside the soft time to live, a miss when the source is asked, a stale when the held
// body is served past the soft time to live because the source is down, an error when the cache read fails.
func TestCacheRequestsAreCounted(t *testing.T) {
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().ProfileResolution(gomock.Any(), gomock.Any()).AnyTimes()
	c, stub, _, now, tenant := setup(t)
	c.WithMetrics(m)
	ctx := context.Background()
	gomock.InOrder(
		m.EXPECT().CacheRequest(port.CacheProfile, port.CacheMiss),  // nothing held
		m.EXPECT().CacheRequest(port.CacheProfile, port.CacheHit),   // within the soft time to live
		m.EXPECT().CacheRequest(port.CacheProfile, port.CacheMiss),  // past it, the source answers 304
		m.EXPECT().CacheRequest(port.CacheProfile, port.CacheStale), // past it, the source is down
		m.EXPECT().CacheRequest(port.CacheProfile, port.CacheMiss),  // past the hard time to live, nothing is served
		m.EXPECT().CacheRequest(port.CacheProfile, port.CacheMiss),  // a pinned version not held
		m.EXPECT().CacheRequest(port.CacheProfile, port.CacheHit),   // the pinned version held
	)

	_, err := c.Latest(ctx, tenant)
	require.NoError(t, err)
	_, err = c.Latest(ctx, tenant)
	require.NoError(t, err)
	*now = now.Add(softTTL + time.Second)
	stub.set(http.StatusNotModified, "")
	_, err = c.Latest(ctx, tenant)
	require.NoError(t, err)
	*now = now.Add(softTTL + time.Second)
	stub.set(http.StatusServiceUnavailable, "")
	_, err = c.Latest(ctx, tenant)
	require.NoError(t, err)
	*now = now.Add(hardTTL)
	_, err = c.Latest(ctx, tenant)
	require.Error(t, err)

	stub.set(http.StatusOK, "v2")
	_, err = c.Pinned(ctx, tenant, "v2")
	require.NoError(t, err)
	_, err = c.Pinned(ctx, tenant, "v2")
	require.NoError(t, err)
}

// A resolution is timed once whatever its answer, under cache when no call went to the Domain Profile Service and
// origin when one did, a refused or failed call and a 304 included.
func TestResolutionIsTimedBySource(t *testing.T) {
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().CacheRequest(port.CacheProfile, gomock.Any()).AnyTimes()
	c, stub, _, now, tenant := setup(t)
	c.WithMetrics(m)
	ctx := context.Background()
	gomock.InOrder(
		m.EXPECT().ProfileResolution("origin", gomock.Any()), // nothing held
		m.EXPECT().ProfileResolution("cache", gomock.Any()),  // within the soft time to live
		m.EXPECT().ProfileResolution("origin", gomock.Any()), // past it, the source answers 304
		m.EXPECT().ProfileResolution("origin", gomock.Any()), // past it, the source is down and the cache serves
		m.EXPECT().ProfileResolution("origin", gomock.Any()), // a pinned version not held
		m.EXPECT().ProfileResolution("cache", gomock.Any()),  // the pinned version held
		m.EXPECT().ProfileResolution("origin", gomock.Any()), // a pinned version the source refuses
	)

	_, err := c.Latest(ctx, tenant)
	require.NoError(t, err)
	_, err = c.Latest(ctx, tenant)
	require.NoError(t, err)
	*now = now.Add(softTTL + time.Second)
	stub.set(http.StatusNotModified, "")
	_, err = c.Latest(ctx, tenant)
	require.NoError(t, err)
	*now = now.Add(softTTL + time.Second)
	stub.set(http.StatusServiceUnavailable, "")
	_, err = c.Latest(ctx, tenant)
	require.NoError(t, err)

	stub.set(http.StatusOK, "v2")
	_, err = c.Pinned(ctx, tenant, "v2")
	require.NoError(t, err)
	_, err = c.Pinned(ctx, tenant, "v2")
	require.NoError(t, err)
	stub.set(http.StatusServiceUnavailable, "")
	_, err = c.Pinned(ctx, tenant, "v3")
	require.Error(t, err)
}

func TestFailedCacheReadIsCountedAsAnError(t *testing.T) {
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().ProfileResolution(gomock.Any(), gomock.Any()).AnyTimes()
	m.EXPECT().CacheRequest(port.CacheProfile, port.CacheError).Times(2)
	c, _, _, _, tenant := setup(t)
	cache, _ := mapCache(t)
	c.cache = errorCache{cache}
	c.WithMetrics(m)

	p, err := c.Latest(context.Background(), tenant)
	require.NoError(t, err, "a cache failure falls through to the source (§11.1 rule 3)")
	assert.Equal(t, "v1", p.Version)
	_, err = c.Pinned(context.Background(), tenant, "v1")
	require.NoError(t, err)
}

func TestLatestOutage(t *testing.T) {
	c, stub, _, now, tenant := setup(t)
	ctx := context.Background()
	_, err := c.Latest(ctx, tenant)
	require.NoError(t, err)

	stub.set(http.StatusServiceUnavailable, "")
	*now = now.Add(softTTL + time.Second)
	p, err := c.Latest(ctx, tenant)
	require.NoError(t, err)
	assert.Equal(t, "v1", p.Version, "the cache serves within the hard time to live")

	*now = now.Add(hardTTL)
	_, err = c.Latest(ctx, tenant)
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.ProfileUnresolvable, e.Code)
}

func TestLatestUncached(t *testing.T) {
	c, stub, _, _, tenant := setup(t)
	stub.set(http.StatusServiceUnavailable, "")
	_, err := c.Latest(context.Background(), tenant)
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.ProfileUnresolvable, e.Code)

	stub.set(http.StatusBadRequest, "")
	stub.code = "BAD"
	_, err = c.Latest(context.Background(), tenant)
	e, _ = errcode.As(err)
	assert.Equal(t, errcode.InternalError, e.Code, "a 400 is an internal error")

	stub.set(http.StatusNotFound, "")
	_, err = c.Latest(context.Background(), tenant)
	e, _ = errcode.As(err)
	assert.Equal(t, errcode.InternalError, e.Code, "a 404 on a latest read is not a missing version")
}

// §16.12 maps a 400 and a 404 on a pinned read. A 404 on a latest read is a code no mapping covers.
func TestRefusalsAreCountedWhenUnmapped(t *testing.T) {
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().PeerUnmapped("domain_profile", "TENANT_UNKNOWN")
	c, stub, _, _, tenant := setup(t, peer.WithMetrics(m))

	stub.set(http.StatusBadRequest, "")
	stub.code = "BAD"
	_, err := c.Latest(context.Background(), tenant)
	e, _ := errcode.As(err)
	assert.Equal(t, errcode.InternalError, e.Code, "a 400 is mapped, so it is not counted")

	stub.set(http.StatusNotFound, "")
	stub.code = "PROFILE_VERSION_NOT_FOUND"
	_, err = c.Pinned(context.Background(), tenant, "v9")
	e, _ = errcode.As(err)
	assert.Equal(t, errcode.ProfileVersionNotFound, e.Code, "a missing pinned version is mapped, so it is not counted")

	stub.code = "TENANT_UNKNOWN"
	_, err = c.Latest(context.Background(), tenant)
	e, _ = errcode.As(err)
	assert.Equal(t, errcode.InternalError, e.Code)
}

func TestLatestUndecodable(t *testing.T) {
	c, stub, _, _, tenant := setup(t)
	stub.set(http.StatusOK, "v1")
	stub.mu.Lock()
	stub.version = `x","taxonomy":[1],"y":"`
	stub.mu.Unlock()
	_, err := c.Latest(context.Background(), tenant)
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.InternalError, e.Code)
}

func TestLatest_CorruptCacheEntry_IsAMissAndTheSourceIsAsked(t *testing.T) {
	m := mocks.NewMockMetrics(gomock.NewController(t))
	c, stub, fake, _, tenant := setup(t)
	c.WithMetrics(m)
	fake.store[LatestKey(tenant)] = []byte("not json")
	m.EXPECT().CacheRequest(port.CacheProfile, port.CacheMiss)
	m.EXPECT().ProfileResolution(gomock.Any(), gomock.Any()).AnyTimes()

	p, err := c.Latest(context.Background(), tenant)

	require.NoError(t, err)
	assert.Equal(t, "v1", p.Version)
	assert.Equal(t, []string{""}, stub.queries, "the unreadable entry holds no version, so no held_version is sent")
	assert.True(t, json.Valid(fake.store[LatestKey(tenant)]), "the fetched profile replaces the corrupt entry")
}

func TestPinned(t *testing.T) {
	c, stub, fake, _, tenant := setup(t)
	ctx := context.Background()
	key := pinnedKey(tenant, "v1")

	p, err := c.Pinned(ctx, tenant, "v1")
	require.NoError(t, err)
	assert.Equal(t, "v1", p.Version)
	assert.Equal(t, []string{"version=v1"}, stub.queries, "a pinned read sends version and never held_version")
	assert.Equal(t, pinnedTTL, fake.ttl[key])

	fake.ttl[key] = time.Hour
	_, err = c.Pinned(ctx, tenant, "v1")
	require.NoError(t, err)
	assert.Len(t, stub.queries, 1, "a cached pinned version makes no call")
	assert.Equal(t, pinnedTTL, fake.ttl[key], "the read renews the time to live")
}

func TestPinnedFailures(t *testing.T) {
	c, stub, fake, _, tenant := setup(t)
	ctx := context.Background()

	stub.set(http.StatusNotFound, "")
	stub.code = "PROFILE_VERSION_NOT_FOUND"
	_, err := c.Pinned(ctx, tenant, "v9")
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.ProfileVersionNotFound, e.Code)

	stub.set(http.StatusBadRequest, "")
	_, err = c.Pinned(ctx, tenant, "v9")
	e, _ = errcode.As(err)
	assert.Equal(t, errcode.InternalError, e.Code)

	stub.set(http.StatusServiceUnavailable, "")
	_, err = c.Pinned(ctx, tenant, "v9")
	e, _ = errcode.As(err)
	assert.Equal(t, errcode.ProfileUnresolvable, e.Code)

	fake.store[pinnedKey(tenant, "v8")] = []byte(`{`)
	stub.set(http.StatusOK, "v8")
	p, err := c.Pinned(ctx, tenant, "v8")
	require.NoError(t, err, "an undecodable cached value is fetched again")
	assert.Equal(t, "v8", p.Version)

	stub.mu.Lock()
	stub.version = `x","taxonomy":[1],"y":"`
	stub.mu.Unlock()
	_, err = c.Pinned(ctx, tenant, "v7")
	e, _ = errcode.As(err)
	assert.Equal(t, errcode.InternalError, e.Code)
}

func TestInvalidate(t *testing.T) {
	c, stub, fake, _, tenant := setup(t)
	ctx := context.Background()
	_, err := c.Latest(ctx, tenant)
	require.NoError(t, err)
	_, err = c.Pinned(ctx, tenant, "v1")
	require.NoError(t, err)

	c.Invalidate(ctx, nil)
	assert.Contains(t, fake.store, LatestKey(tenant), "an event with no tenant is not scanned for")

	c.Invalidate(ctx, &tenant)
	assert.NotContains(t, fake.store, LatestKey(tenant))
	assert.Contains(t, fake.store, pinnedKey(tenant, "v1"), "a pinned key is not deleted (§11.3)")

	_, err = c.Latest(ctx, tenant)
	require.NoError(t, err)
	assert.Equal(t, []string{"", "version=v1", ""}, stub.queries)
}
