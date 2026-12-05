package token

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

type memCache struct{ m map[string][]byte }

func (c *memCache) Get(_ context.Context, k string) ([]byte, bool) { v, ok := c.m[k]; return v, ok }
func (c *memCache) Set(_ context.Context, k string, v []byte, _ time.Duration) {
	c.m[k] = v
}
func (c *memCache) Delete(_ context.Context, keys ...string) {
	for _, k := range keys {
		delete(c.m, k)
	}
}
func (c *memCache) GetMany(context.Context, []string) map[string][]byte               { return nil }
func (c *memCache) HashGet(context.Context, string, []string) map[string][]byte       { return nil }
func (c *memCache) HashSet(context.Context, string, map[string][]byte, time.Duration) {}
func (c *memCache) Lock(context.Context, string, time.Duration) bool                  { return true }

// Every refusal is counted once, by the client for a 401 and by the mapping for any other code that §16.6 does not map.
func TestPrincipalRefusalsAreCountedWhenUnmapped(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		code    string
		counted string
		want    errcode.Code
	}{
		{name: "an unknown code", status: http.StatusBadRequest, code: "BAD_QUERY", counted: "BAD_QUERY", want: errcode.InternalError},
		{name: "401 is the wrong identity", status: http.StatusUnauthorized, code: "MISSING_IDENTITY_HEADERS", counted: "MISSING_IDENTITY_HEADERS", want: errcode.InternalError},
		{name: "403 tenant path mismatch is mapped", status: http.StatusForbidden, code: "TENANT_PATH_MISMATCH", want: errcode.InternalError},
		{name: "404 is a revoked principal", status: http.StatusNotFound, code: "PRINCIPAL_NOT_FOUND", want: errcode.AutomationPrincipalRevoked},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"errorCode":"` + tt.code + `"}`))
			}))
			defer srv.Close()
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.counted != "" {
				m.EXPECT().PeerUnmapped("token_service", tt.counted)
			}
			c := New(peer.New("token_service", srv.URL, nil, peer.WithMetrics(m)), &memCache{m: map[string][]byte{}}, time.Second)

			_, err := c.Principal(context.Background(), uuid.New())
			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, tt.want, e.Code)
		})
	}
}

func TestPrincipalCachesAndFallsBack(t *testing.T) {
	tenant, principal := uuid.New(), uuid.New()
	status, state, calls := http.StatusOK, "active", 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Equal(t, "/api/v1/internal/tenants/"+tenant.String()+"/service-accounts/platform-automation", r.URL.Path)
		assert.Equal(t, fixedUser, r.Header.Get("x-user-id"), "the Token Service's fixed user id (§16.6)")
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"principal_id": principal, "status": state, "record_version": 1})
	}))
	defer srv.Close()
	cache := &memCache{m: map[string][]byte{}}
	c := New(peer.New("token_service", srv.URL, nil), cache, time.Second)
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }

	p, err := c.Principal(context.Background(), tenant)
	require.NoError(t, err)
	assert.Equal(t, principal, p.ID)
	_, err = c.Principal(context.Background(), tenant)
	require.NoError(t, err)
	assert.Equal(t, 1, calls, "a fresh answer serves for five minutes (§11.9)")

	now = now.Add(10 * time.Minute)
	status = http.StatusServiceUnavailable
	p, err = c.Principal(context.Background(), tenant)
	require.NoError(t, err, "a failed read serves the last good answer for an hour")
	assert.Equal(t, principal, p.ID)
	now = now.Add(time.Hour)
	_, err = c.Principal(context.Background(), tenant)
	e, _ := errcode.As(err)
	assert.Equal(t, errcode.AutomationPrincipalUnavailable, e.Code)

	status, state = http.StatusOK, "revoked"
	_, err = c.Principal(context.Background(), tenant)
	e, _ = errcode.As(err)
	assert.Equal(t, errcode.AutomationPrincipalRevoked, e.Code, "a revoked principal is refused and not cached")
	assert.Empty(t, cache.m)
	status = http.StatusNotFound
	_, err = c.Principal(context.Background(), tenant)
	e, _ = errcode.As(err)
	assert.Equal(t, errcode.AutomationPrincipalRevoked, e.Code)
}
