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

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func roleJSON(id uuid.UUID, name string, active, assignable bool) string {
	a, s := "false", "false"
	if active {
		a = "true"
	}
	if assignable {
		s = "true"
	}
	return `{"id":"` + id.String() + `","name":"` + name + `","display_name":"x","tenant_id":null,"requires_mfa":false,"is_active":` + a + `,"is_assignable":` + s + `}`
}

func TestRolesReadsTheTenantsRolesAndCachesThem(t *testing.T) {
	director, retired, fixed := uuid.New(), uuid.New(), uuid.New()
	tenant := uuid.New()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "/api/v1/internal/roles", r.URL.Path)
		assert.Equal(t, "tenant_id="+tenant.String(), r.URL.RawQuery)
		assert.Equal(t, "iam-system", r.Header.Get("x-user-id"))
		assert.Equal(t, tenant.String(), r.Header.Get("x-tenant-id"))
		_, _ = w.Write([]byte(`{"roles":[` + roleJSON(director, "director", true, true) + `,` +
			roleJSON(retired, "vp", false, true) + `,` + roleJSON(fixed, "tenant_owner", true, false) + `]}`))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	r := NewRoles(peer.New("catalog", srv.URL, nil), mapCache(t), time.Second)
	r.now = func() time.Time { return now }
	want := map[string]port.TenantRole{
		"director":     {ID: director, Active: true, Assignable: true},
		"vp":           {ID: retired, Assignable: true},
		"tenant_owner": {ID: fixed, Active: true},
	}

	got, err := r.Roles(context.Background(), tenant)
	require.NoError(t, err)
	assert.Equal(t, want, got)

	now = now.Add(RolesFresh - time.Second)
	got, err = r.Roles(context.Background(), tenant)
	require.NoError(t, err)
	assert.Equal(t, want, got, "the cached entry keeps whether a role is active and assignable")
	assert.EqualValues(t, 1, calls.Load(), "a read inside 600 s is served from the cache (§16.7)")

	now = now.Add(2 * time.Second)
	_, err = r.Roles(context.Background(), tenant)
	require.NoError(t, err)
	assert.EqualValues(t, 2, calls.Load(), "an expired entry is read again")
}

func TestRolesKeepsTheUsableRoleOfARepeatedName(t *testing.T) {
	usable, retired := uuid.New(), uuid.New()
	for name, body := range map[string]string{
		"retired first": roleJSON(retired, "vp", false, true) + `,` + roleJSON(usable, "vp", true, true),
		"retired last":  roleJSON(usable, "vp", true, true) + `,` + roleJSON(retired, "vp", false, true),
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"roles":[` + body + `]}`))
			}))
			defer srv.Close()
			got, err := NewRoles(peer.New("catalog", srv.URL, nil), mapCache(t), time.Second).Roles(context.Background(), uuid.New())
			require.NoError(t, err)
			assert.Equal(t, usable, got["vp"].ID)
		})
	}
}

func TestRolesAnswersEachFailureByItsKind(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		wantCode errcode.Code
	}{
		{name: "a 404 is an unmapped refusal", status: http.StatusNotFound, wantCode: errcode.InternalError},
		{name: "a refusal", status: http.StatusForbidden, wantCode: errcode.InternalError},
		{name: "a 501", status: http.StatusNotImplemented, wantCode: errcode.DepartmentsUnavailable},
		{name: "an outage", status: http.StatusServiceUnavailable, wantCode: errcode.DepartmentsUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status) }))
			defer srv.Close()
			roles, err := NewRoles(peer.New("catalog", srv.URL, nil), mapCache(t), time.Second).Roles(context.Background(), uuid.New())
			assert.Nil(t, roles)
			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tc.wantCode.Name(), e.Code.Name())
		})
	}
}

func TestRolesAnEntryThatCannotBeUsedIsReadAgain(t *testing.T) {
	tenant := uuid.New()
	for name, entry := range map[string][2]string{
		"an unreadable entry": {rolesKey(tenant), "not json"},
		// An entry of the earlier shape held no state, so reading it as this one would call every role retired.
		"an entry of the earlier shape": {"tnd:roles:" + tenant.String(), `{"roles":{"vp":"` + uuid.NewString() + `"},"fetched_at":"2999-01-01T00:00:00Z"}`},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				_, _ = w.Write([]byte(`{"roles":[]}`))
			}))
			defer srv.Close()
			cache := mapCache(t)
			cache.Set(context.Background(), entry[0], []byte(entry[1]), RolesFresh)
			got, err := NewRoles(peer.New("catalog", srv.URL, nil), cache, time.Second).Roles(context.Background(), tenant)
			require.NoError(t, err)
			assert.Empty(t, got)
			assert.EqualValues(t, 1, calls.Load())
		})
	}
}
