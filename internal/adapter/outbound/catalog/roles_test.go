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

func TestRolesReadsTheTenantsRolesAndCachesThem(t *testing.T) {
	director, md, own := uuid.New(), uuid.New(), uuid.New()
	tenant := uuid.New()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "/api/v1/internal/tenants/"+tenant.String()+"/roles", r.URL.Path)
		assert.Equal(t, "iam-system", r.Header.Get("x-user-id"))
		assert.Equal(t, tenant.String(), r.Header.Get("x-tenant-id"))
		_, _ = w.Write([]byte(`{"items":[{"role_id":"` + director.String() + `","code":"director","name":"Director"},` +
			`{"role_id":"` + md.String() + `","code":"managing_director","name":"Managing Director"},` +
			`{"role_id":"` + own.String() + `","code":"head_of_bids","name":"Head of bids"}]}`))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	r := NewRoles(peer.New("catalog", srv.URL, nil), mapCache(t), time.Second, nil)
	r.now = func() time.Time { return now }
	want := map[string]uuid.UUID{"director": director, "managing_director": md, "head_of_bids": own}

	got, served, err := r.Roles(context.Background(), tenant)
	require.NoError(t, err)
	assert.True(t, served)
	assert.Equal(t, want, got)

	now = now.Add(RolesFresh - time.Second)
	got, _, err = r.Roles(context.Background(), tenant)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.EqualValues(t, 1, calls.Load(), "a read inside 600 s is served from the cache (§16.7)")

	now = now.Add(2 * time.Second)
	_, _, err = r.Roles(context.Background(), tenant)
	require.NoError(t, err)
	assert.EqualValues(t, 2, calls.Load(), "an expired entry is read again")
}

func TestRolesAnswersEachFailureByItsKind(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		wantServed bool
		wantCode   *errcode.Code
	}{
		{name: "the Catalog does not have the route yet", status: http.StatusNotFound},
		{name: "the Catalog has not built the read", status: http.StatusNotImplemented},
		{name: "an outage", status: http.StatusServiceUnavailable, wantCode: &errcode.DepartmentsUnavailable},
		{name: "a refusal", status: http.StatusForbidden, wantCode: &errcode.InternalError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			r := NewRoles(peer.New("catalog", srv.URL, nil), mapCache(t), time.Second, nil)
			roles, served, err := r.Roles(context.Background(), uuid.New())
			assert.Nil(t, roles)
			assert.Equal(t, tc.wantServed, served)
			if tc.wantCode == nil {
				assert.NoError(t, err, "an unserved read is no error (§16.7 rule 8)")
				return
			}
			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.wantCode.Name(), e.Code.Name())
		})
	}
}

func TestRolesWarnsOnceWhileTheReadIsNotServed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	defer srv.Close()
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Warn(gomock.Any(), gomock.Any()).Times(1)
	r := NewRoles(peer.New("catalog", srv.URL, nil), mapCache(t), time.Second, log)
	for range 3 {
		_, served, err := r.Roles(context.Background(), uuid.New())
		require.NoError(t, err)
		assert.False(t, served)
	}
}

func TestRolesOfAnUnreadableCacheEntryAreReadAgain(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()
	cache := mapCache(t)
	tenant := uuid.New()
	cache.Set(context.Background(), rolesKey(tenant), []byte("not json"), RolesFresh)
	r := NewRoles(peer.New("catalog", srv.URL, nil), cache, time.Second, nil)
	got, served, err := r.Roles(context.Background(), tenant)
	require.NoError(t, err)
	assert.True(t, served)
	assert.Empty(t, got)
	assert.EqualValues(t, 1, calls.Load())
}
