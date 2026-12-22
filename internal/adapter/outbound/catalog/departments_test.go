package catalog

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

func TestResolve(t *testing.T) {
	bd, proc, con := uuid.New(), uuid.New(), uuid.New()
	var calls atomic.Int32
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "/api/v1/internal/departments", r.URL.Path)
		assert.Equal(t, "iam-system", r.Header.Get("x-user-id"))
		assert.Equal(t, "iam-system", r.Header.Get("x-tenant-roles"))
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"departments":[{"id":"` + bd.String() + `","code":"TENDER_BD","name":"Tender and BD","is_system":true,"is_active":true,"record_version":1},` +
			`{"id":"` + proc.String() + `","code":"PROCUREMENT","is_system":true,"is_active":true,"record_version":1},` +
			`{"id":"` + con.String() + `","code":"CONTRACTS","is_system":true,"is_active":true,"record_version":1},` +
			`{"id":"` + uuid.NewString() + `","code":"FINANCE","is_system":true,"is_active":true,"record_version":1}],"as_of":"2026-12-03T12:00:00Z"}`))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	d := NewDepartments(peer.New("catalog", srv.URL, nil), mapCache(t), time.Second)
	d.now = func() time.Time { return now }
	tenant := uuid.New()
	ctx := context.Background()

	ids, err := d.Resolve(ctx, tenant)
	require.NoError(t, err)
	assert.Equal(t, bd, ids.TenderBD)
	assert.Equal(t, proc, ids.Procurement)
	assert.Equal(t, con, ids.Contracts)

	now = now.Add(599 * time.Second)
	_, err = d.Resolve(ctx, tenant)
	require.NoError(t, err)
	assert.Equal(t, int32(1), calls.Load(), "fresh for 600 s")

	down.Store(true)
	now = now.Add(2 * time.Second)
	ids, err = d.Resolve(ctx, tenant)
	require.NoError(t, err, "stale-if-error after a failed read")
	assert.Equal(t, bd, ids.TenderBD)

	now = now.Add(24 * time.Hour)
	_, err = d.Resolve(ctx, tenant)
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.DepartmentsUnavailable, e.Code, "past the stale window (§11.11)")
}

// A resolve is counted once: a miss when the Catalog is asked, a hit while the ids are fresh, a stale when the last good
// ids serve after a failed read, an error when the cache read fails.
func TestResolveCacheRequestsAreCounted(t *testing.T) {
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"departments":[{"id":"` + uuid.NewString() + `","code":"TENDER_BD"}]}`))
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	gomock.InOrder(
		m.EXPECT().CacheRequest(port.CacheSystemDepartments, port.CacheMiss),
		m.EXPECT().CacheRequest(port.CacheSystemDepartments, port.CacheHit),
		m.EXPECT().CacheRequest(port.CacheSystemDepartments, port.CacheStale),
		m.EXPECT().CacheRequest(port.CacheSystemDepartments, port.CacheMiss),
	)
	d := NewDepartments(peer.New("catalog", srv.URL, nil), mapCache(t), time.Second).WithMetrics(m)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return now }
	tenant := uuid.New()

	_, err := d.Resolve(context.Background(), tenant)
	require.NoError(t, err)
	_, err = d.Resolve(context.Background(), tenant)
	require.NoError(t, err)
	now = now.Add(11 * time.Minute)
	down.Store(true)
	_, err = d.Resolve(context.Background(), tenant)
	require.NoError(t, err)
	now = now.Add(25 * time.Hour)
	_, err = d.Resolve(context.Background(), tenant)
	require.Error(t, err)
}

// errorCache is a cache whose reads fail.
type errorCache struct{ *mocks.MockCache }

func (errorCache) GetChecked(context.Context, string) ([]byte, error) { return nil, assert.AnError }
func (errorCache) HashGetChecked(context.Context, string, []string) (map[string][]byte, error) {
	return nil, assert.AnError
}

func TestResolveFailedCacheReadIsCountedAsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"departments":[{"id":"` + uuid.NewString() + `","code":"TENDER_BD"}]}`))
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().CacheRequest(port.CacheSystemDepartments, port.CacheError)
	d := NewDepartments(peer.New("catalog", srv.URL, nil), errorCache{mapCache(t)}, time.Second).WithMetrics(m)

	_, err := d.Resolve(context.Background(), uuid.New())
	require.NoError(t, err, "a cache failure falls through to the source (§11.1 rule 3)")
}

func TestResolveCountsARefusalThatIsNotMapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().PeerUnmapped("catalog", "403")
	d := NewDepartments(peer.New("catalog", srv.URL, nil, peer.WithMetrics(m)), mapCache(t), time.Second)

	_, err := d.Resolve(context.Background(), uuid.New())
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.InternalError, e.Code, "a refusal is no outage")
}

func TestResolveWithNothingCached(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer srv.Close()
	d := NewDepartments(peer.New("catalog", srv.URL, nil), mapCache(t), time.Second)
	_, err := d.Resolve(context.Background(), uuid.New())
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.DepartmentsUnavailable, e.Code)
}

func TestResolveReadsACorruptEntryAsAMissAndKeepsTheAnswerThroughBothWindows(t *testing.T) {
	bd := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"departments":[{"id":"` + bd.String() + `","code":"TENDER_BD"}]}`))
	}))
	defer srv.Close()
	tenant := uuid.New()
	cache := mocks.NewMockCache(gomock.NewController(t))
	cache.EXPECT().Get(gomock.Any(), "tnd:sysdept:"+tenant.String()).Return([]byte("not json"), true)
	cache.EXPECT().Set(gomock.Any(), "tnd:sysdept:"+tenant.String(), gomock.Any(), Fresh+Stale)

	ids, err := NewDepartments(peer.New("catalog", srv.URL, nil), cache, time.Second).Resolve(context.Background(), tenant)

	require.NoError(t, err)
	assert.Equal(t, bd, ids.TenderBD)
}
