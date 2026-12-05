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
		assert.Equal(t, "iam-system", r.Header.Get("x-user-id"))
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"items":[{"id":"` + bd.String() + `","code":"TENDER_BD"},{"id":"` + proc.String() + `","code":"PROCUREMENT"},{"id":"` + con.String() + `","code":"CONTRACTS"},{"id":"` + uuid.NewString() + `","code":"FINANCE"}]}`))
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
