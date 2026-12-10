package entitlements

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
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

func memCache(t *testing.T) *mocks.MockCache {
	t.Helper()
	var mu sync.Mutex
	store := map[string][]byte{}
	c := mocks.NewMockCache(gomock.NewController(t))
	c.EXPECT().Get(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, k string) ([]byte, bool) {
		mu.Lock()
		defer mu.Unlock()
		v, ok := store[k]
		return v, ok
	}).AnyTimes()
	c.EXPECT().Set(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Do(func(_ context.Context, k string, v []byte, _ time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		store[k] = v
	}).AnyTimes()
	held := map[string]bool{}
	c.EXPECT().Lock(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, k string, _ time.Duration) bool {
		if held[k] {
			return false
		}
		held[k] = true
		return true
	}).AnyTimes()
	c.EXPECT().Delete(gomock.Any(), gomock.Any()).Do(func(_ context.Context, keys ...string) {
		for _, k := range keys {
			delete(store, k)
		}
	}).AnyTimes()
	return c
}

func TestEntitlementsCache(t *testing.T) {
	status, calls := http.StatusOK, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		assert.Equal(t, "iam-system", r.Header.Get("x-user-id"))
		_, _ = w.Write([]byte(`{"version":"4","plan":"pro","state":"active","feature_flags":["kti"],
			"limits":{"concurrent_tender_limit":{"value":12}}}`))
	}))
	defer srv.Close()
	c := New(peer.New("entitlements", srv.URL, nil), memCache(t), time.Second)
	now := time.Now()
	c.now, c.jitter = func() time.Time { return now }, func() float64 { return 0.5 }
	tenant := uuid.New()

	e, err := c.Get(context.Background(), tenant)
	require.NoError(t, err)
	assert.Equal(t, "pro", e.Plan)
	assert.True(t, e.Active())
	assert.Equal(t, 12, *e.ConcurrentTenderLimit)
	_, _ = c.Get(context.Background(), tenant)
	assert.Equal(t, 1, calls, "a fresh answer is served from the cache")

	status = http.StatusServiceUnavailable
	now = now.Add(5 * time.Minute)
	e, err = c.Get(context.Background(), tenant)
	require.NoError(t, err, "the last good answer serves through an outage")
	assert.Equal(t, "4", e.Version)
	now = now.Add(6 * time.Minute)
	_, err = c.Get(context.Background(), tenant)
	ec, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, "ENTITLEMENTS_UNAVAILABLE", ec.Code.Name(), "ten minutes after the fetch")

	status = http.StatusNotFound
	c.Invalidate(context.Background(), tenant)
	_, err = c.Get(context.Background(), tenant)
	ec, _ = errcode.As(err)
	assert.Equal(t, "TENANT_NOT_FOUND", ec.Code.Name(), "a tenant unknown to the platform")
}

// A request is counted once: a miss when the source is asked, a hit while the answer is fresh, a stale when the held
// answer is served past that, through the renewal or through an outage, an error when the cache read fails.
func TestEntitlementCacheRequestsAreCounted(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		_, _ = w.Write([]byte(`{"version":"4","plan":"pro","state":"active"}`))
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	c := New(peer.New("entitlements", srv.URL, nil), memCache(t), time.Second).WithMetrics(m)
	now := time.Now()
	c.now, c.jitter = func() time.Time { return now }, func() float64 { return 0.5 }
	tenant := uuid.New()
	gomock.InOrder(
		m.EXPECT().CacheRequest(port.CacheEntitlements, port.CacheMiss),  // nothing held
		m.EXPECT().CacheRequest(port.CacheEntitlements, port.CacheHit),   // fresh
		m.EXPECT().CacheRequest(port.CacheEntitlements, port.CacheMiss),  // past the renewal, the source answers
		m.EXPECT().CacheRequest(port.CacheEntitlements, port.CacheStale), // past the renewal, the source is down
		m.EXPECT().CacheRequest(port.CacheEntitlements, port.CacheMiss),  // past the last good answer
	)

	_, err := c.Get(context.Background(), tenant)
	require.NoError(t, err)
	_, err = c.Get(context.Background(), tenant)
	require.NoError(t, err)
	now = now.Add(5 * time.Minute)
	_, err = c.Get(context.Background(), tenant)
	require.NoError(t, err)
	now = now.Add(5 * time.Minute)
	status = http.StatusServiceUnavailable
	_, err = c.Get(context.Background(), tenant)
	require.NoError(t, err)
	now = now.Add(6 * time.Minute)
	_, err = c.Get(context.Background(), tenant)
	require.Error(t, err)
}

func TestEntitlementRenewalWindowServesStale(t *testing.T) {
	calls := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls <- struct{}{}
		_, _ = w.Write([]byte(`{"version":"4","plan":"pro","state":"active"}`))
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().CacheRequest(port.CacheEntitlements, port.CacheMiss)
	m.EXPECT().CacheRequest(port.CacheEntitlements, port.CacheStale)
	c := New(peer.New("entitlements", srv.URL, nil), memCache(t), time.Second).WithMetrics(m)
	now := time.Now()
	c.now, c.jitter = func() time.Time { return now }, func() float64 { return 0.5 }
	tenant := uuid.New()

	_, err := c.Get(context.Background(), tenant)
	require.NoError(t, err)
	<-calls
	now = now.Add(90 * time.Second)
	_, err = c.Get(context.Background(), tenant)
	require.NoError(t, err, "between one and two minutes the held answer is served")
	select {
	case <-calls:
	case <-time.After(30 * time.Second):
		t.Fatal("no background renewal")
	}
}

// errorCache is a cache whose reads fail.
type errorCache struct{ *mocks.MockCache }

func (errorCache) GetChecked(context.Context, string) ([]byte, error) { return nil, assert.AnError }
func (errorCache) HashGetChecked(context.Context, string, []string) (map[string][]byte, error) {
	return nil, assert.AnError
}

func TestEntitlementFailedCacheReadIsCountedAsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"version":"4","plan":"pro","state":"active"}`))
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().CacheRequest(port.CacheEntitlements, port.CacheError)
	c := New(peer.New("entitlements", srv.URL, nil), errorCache{memCache(t)}, time.Second).WithMetrics(m)

	e, err := c.Get(context.Background(), uuid.New())
	require.NoError(t, err, "a cache failure falls through to the source (§11.1 rule 3)")
	assert.Equal(t, "pro", e.Plan)
}

// A 404 is the mapped answer of a tenant unknown to the platform (§16.9). Any other refusal is unmapped.
func TestEntitlementsCountsARefusalThatIsNotMapped(t *testing.T) {
	tests := []struct {
		status  int
		code    string
		counted bool
		want    errcode.Code
	}{
		{status: http.StatusBadRequest, code: "bad_request", counted: true, want: errcode.InternalError},
		{status: http.StatusNotFound, code: "tenant_not_found", want: errcode.TenantNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"errorCode":"` + tt.code + `"}`))
			}))
			defer srv.Close()
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.counted {
				m.EXPECT().PeerUnmapped("entitlements", tt.code)
			}
			c := New(peer.New("entitlements", srv.URL, nil, peer.WithMetrics(m)), memCache(t), time.Second)

			_, err := c.Get(context.Background(), uuid.New())
			ec, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, tt.want, ec.Code)
		})
	}
}

func TestEntitlementsUnknownTenantIsAskedOnceAndNotCached(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errorCode":"tenant_not_found"}`))
	}))
	defer srv.Close()
	c := New(peer.New("entitlements", srv.URL, nil), memCache(t), time.Second)
	tenant := uuid.New()

	for range 2 {
		_, err := c.Get(context.Background(), tenant)
		ec, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.TenantNotFound, ec.Code)
		assert.False(t, ec.Code.Retryable())
	}
	assert.Equal(t, int32(2), calls.Load(), "each read asks once, with no retry and no cached answer")
}

func TestEntitlementsRenewal(t *testing.T) {
	plan, calls := "pro", make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls <- plan
		_, _ = w.Write([]byte(`{"version":"4","plan":"` + plan + `","state":"active"}`))
	}))
	defer srv.Close()
	c := New(peer.New("entitlements", srv.URL, nil), memCache(t), time.Second)
	now := time.Now()
	c.now, c.jitter = func() time.Time { return now }, func() float64 { return 0.5 }
	tenant := uuid.New()
	_, err := c.Get(context.Background(), tenant)
	require.NoError(t, err)
	<-calls

	plan, now = "enterprise", now.Add(90*time.Second)
	e, err := c.Get(context.Background(), tenant)
	require.NoError(t, err)
	assert.Equal(t, "pro", e.Plan, "between one and two minutes the held answer is served")
	select {
	case <-calls:
	case <-time.After(30 * time.Second):
		t.Fatal("no background renewal")
	}
	assert.Eventually(t, func() bool {
		e, _ := c.Get(context.Background(), tenant)
		return e.Plan == "enterprise"
	}, 30*time.Second, 20*time.Millisecond, "the renewed answer is served next")
	_, _ = c.Get(context.Background(), tenant)
	assert.Empty(t, calls, "one renewal under the lock")
}

func TestEntitlementsCorruptCacheEntryIsReadAgainAndRewritten(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"version":"4","plan":"pro","state":"active"}`))
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().CacheRequest(port.CacheEntitlements, port.CacheMiss).Times(1)
	cache := memCache(t)
	c := New(peer.New("entitlements", srv.URL, nil), cache, time.Second).WithMetrics(m)
	tenant := uuid.New()
	cache.Set(context.Background(), Key(tenant), []byte("not json"), time.Minute)

	e, err := c.Get(context.Background(), tenant)

	require.NoError(t, err)
	assert.Equal(t, "pro", e.Plan)
	assert.Equal(t, int32(1), calls.Load(), "the peer is read once")
	raw, ok := cache.Get(context.Background(), Key(tenant))
	require.True(t, ok)
	var rewritten cached
	require.NoError(t, json.Unmarshal(raw, &rewritten), "the entry is rewritten as an answer")
	assert.Equal(t, "4", rewritten.Answer.Version)
}
