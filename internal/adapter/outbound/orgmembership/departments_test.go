package orgmembership

import (
	"context"
	"net/http"
	"net/http/httptest"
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

func mapCache(t *testing.T) *mocks.MockCache {
	t.Helper()
	store := map[string][]byte{}
	c := mocks.NewMockCache(gomock.NewController(t))
	c.EXPECT().Get(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, k string) ([]byte, bool) {
		v, ok := store[k]
		return v, ok
	}).AnyTimes()
	c.EXPECT().Set(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Do(func(_ context.Context, k string, v []byte, _ time.Duration) {
		store[k] = v
	}).AnyTimes()
	return c
}

// A names read is counted once: a miss when the source is asked, a hit while the names are fresh, a stale when the last
// good map serves after a failed read, an error when the cache read fails.
func TestNamesCacheRequestsAreCounted(t *testing.T) {
	tenant, roads := uuid.New(), uuid.New()
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"department_id":"` + roads.String() + `","name":"Roads","is_active":true}]}`))
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	gomock.InOrder(
		m.EXPECT().CacheRequest(port.CacheDepartments, port.CacheMiss),
		m.EXPECT().CacheRequest(port.CacheDepartments, port.CacheHit),
		m.EXPECT().CacheRequest(port.CacheDepartments, port.CacheStale),
		m.EXPECT().CacheRequest(port.CacheDepartments, port.CacheMiss),
	)
	d := NewDepartments(peer.New("org_membership", srv.URL, nil), mapCache(t), time.Second).WithMetrics(m)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return now }

	d.Names(context.Background(), tenant)
	d.Names(context.Background(), tenant)
	now = now.Add(5 * time.Minute)
	down.Store(true)
	assert.Equal(t, "Roads", d.Names(context.Background(), tenant)[roads])
	now = now.Add(10 * time.Minute)
	assert.Empty(t, d.Names(context.Background(), tenant))
}

func TestNamesLastGoodMapServesForTenMinutesFromTheFetch(t *testing.T) {
	tenant, roads := uuid.New(), uuid.New()
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"department_id":"` + roads.String() + `","name":"Roads","is_active":true}]}`))
	}))
	defer srv.Close()
	store := map[string][]byte{}
	var ttl time.Duration
	c := mocks.NewMockCache(gomock.NewController(t))
	c.EXPECT().Get(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, k string) ([]byte, bool) {
		v, ok := store[k]
		return v, ok
	}).AnyTimes()
	c.EXPECT().Set(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Do(func(_ context.Context, k string, v []byte, d time.Duration) {
		store[k], ttl = v, d
	}).AnyTimes()
	d := NewDepartments(peer.New("org_membership", srv.URL, nil), c, time.Second)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return now }
	ctx := context.Background()

	assert.Equal(t, "Roads", d.Names(ctx, tenant)[roads])
	assert.Equal(t, 10*time.Minute, ttl, "the key lives as long as the last good map may serve")

	down.Store(true)
	now = now.Add(10*time.Minute - time.Second)
	assert.Equal(t, "Roads", d.Names(ctx, tenant)[roads], "the last good map serves while it is under 10 minutes old")
	now = now.Add(2 * time.Second)
	assert.Empty(t, d.Names(ctx, tenant), "after 10 minutes from the fetch the names are unknown")
}

// errorCache is a cache whose reads fail.
type errorCache struct{ *mocks.MockCache }

func (errorCache) GetChecked(context.Context, string) ([]byte, error) { return nil, assert.AnError }
func (errorCache) HashGetChecked(context.Context, string, []string) (map[string][]byte, error) {
	return nil, assert.AnError
}

func TestNamesFailedCacheReadIsCountedAsAnError(t *testing.T) {
	roads := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"items":[{"department_id":"` + roads.String() + `","name":"Roads","is_active":true}]}`))
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().CacheRequest(port.CacheDepartments, port.CacheError)
	d := NewDepartments(peer.New("org_membership", srv.URL, nil), errorCache{mapCache(t)}, time.Second).WithMetrics(m)

	assert.Equal(t, "Roads", d.Names(context.Background(), uuid.New())[roads], "a cache failure falls through to the source (§11.1 rule 3)")
}

// A refusal is no outage: the share check answers 500 INTERNAL_ERROR and the names read counts it and degrades.
func TestDepartmentsCountARefusalThatIsNotMapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errorCode":"NOT_ADMITTED"}`))
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().PeerUnmapped("org_membership", "NOT_ADMITTED").Times(2)
	d := NewDepartments(peer.New("org_membership", srv.URL, nil, peer.WithMetrics(m)), mapCache(t), time.Second)

	_, err := d.Active(context.Background(), uuid.New())
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.InternalError, e.Code)
	assert.Empty(t, d.Names(context.Background(), uuid.New()), "names degrade to identifiers on a read (§16.4)")
}

func TestDepartments(t *testing.T) {
	tenant, roads, old := uuid.New(), uuid.New(), uuid.New()
	var calls atomic.Int32
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "/api/v1/internal/tenants/"+tenant.String()+"/departments", r.URL.Path)
		assert.Equal(t, "iam-system", r.Header.Get("x-user-id"))
		if down.Load() {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"department_id":"` + roads.String() + `","name":"Roads","is_active":true},` +
			`{"department_id":"` + old.String() + `","name":"Old","is_active":false}]}`))
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	d := NewDepartments(peer.New("org_membership", srv.URL, nil), mapCache(t), time.Second)
	d.now = func() time.Time { return now }
	ctx := context.Background()

	active, err := d.Active(ctx, tenant)
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]string{roads: "Roads"}, active, "an inactive department is not active")

	assert.Equal(t, "Roads", d.Names(ctx, tenant)[roads])
	d.Names(ctx, tenant)
	assert.Equal(t, int32(2), calls.Load(), "names are cached for 60 seconds; the share check reads fresh")

	down.Store(true)
	_, err = d.Active(ctx, tenant)
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.DepartmentsUnavailable, e.Code, "a 501 counts as unavailable (§16.4 rule 1)")

	now = now.Add(5 * time.Minute)
	assert.Equal(t, "Roads", d.Names(ctx, tenant)[roads], "the last good map serves after a failed read")
	now = now.Add(10 * time.Minute)
	assert.Empty(t, d.Names(ctx, tenant), "after 10 minutes the names are unknown")
}
