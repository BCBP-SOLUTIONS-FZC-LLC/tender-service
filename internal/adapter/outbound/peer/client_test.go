package peer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

func TestCallHeaders(t *testing.T) {
	tenant, user, dep := uuid.New(), uuid.New(), uuid.New()
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := New("acl", srv.URL, nil)
	ctx := identity.With(context.Background(), identity.Identity{
		TenantID: tenant, UserID: user, Roles: []string{"tender_admin"},
		Departments: map[uuid.UUID]identity.Level{dep: identity.LevelReviewer},
		RequestID:   "req-1", CorrelationID: "cor-1",
	})
	tests := []struct {
		name   string
		caller Caller
		want   map[string]string
	}{
		{name: "system caller (§16.1.1 rule 3)", caller: System, want: map[string]string{"x-user-id": "iam-system", "x-tenant-roles": "iam-system", "x-tenant-id": tenant.String(), "x-departments": ""}},
		{name: "acting person", caller: Person, want: map[string]string{"x-user-id": user.String(), "x-tenant-roles": "tender_admin", "x-tenant-id": tenant.String(), "x-departments": ""}},
		{name: "workload identity only", caller: Workload, want: map[string]string{"x-user-id": "", "x-tenant-id": "", "x-tenant-roles": ""}},
		{name: "acting person with departments", caller: PersonWithDepartments, want: map[string]string{"x-user-id": user.String(), "x-departments": dep.String() + ":reviewer"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, c.Do(ctx, Call{Method: http.MethodGet, Path: "/x", Tenant: tenant, Caller: tt.caller, Timeout: time.Second}))
			for k, v := range tt.want {
				assert.Equal(t, v, got.Get(k), k)
			}
			assert.Equal(t, "req-1", got.Get("x-request-id"))
			assert.Equal(t, "cor-1", got.Get("x-correlation-id"))
			assert.Equal(t, "application/json", got.Get("Accept"))
		})
	}
}

func TestBodyAndAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]int
		_ = json.NewDecoder(r.Body).Decode(&in)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		_ = json.NewEncoder(w).Encode(map[string]int{"double": in["n"] * 2})
	}))
	defer srv.Close()
	var out struct{ Double int }
	err := New("p", srv.URL+"/", nil).Do(context.Background(), Call{Method: http.MethodPost, Path: "/d", Body: map[string]int{"n": 21}, Response: &out, Timeout: time.Second})
	require.NoError(t, err)
	assert.Equal(t, 42, out.Double)
}

func TestFailures(t *testing.T) {
	var calls atomic.Int32
	status := http.StatusServiceUnavailable
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/slow" {
			time.Sleep(200 * time.Millisecond)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"errorCode":"DUPLICATE_GRANT"}`))
	}))
	defer srv.Close()
	c := New("acl", srv.URL, nil)
	ctx := context.Background()

	err := c.Do(ctx, Call{Method: http.MethodGet, Path: "/x", Timeout: time.Second, Retries: 1})
	assert.ErrorIs(t, err, ErrUnavailable)
	assert.Equal(t, int32(2), calls.Load(), "a 5xx is retried once")

	calls.Store(0)
	status = http.StatusConflict
	err = c.Do(ctx, Call{Method: http.MethodPost, Path: "/x", Timeout: time.Second, Retries: 1})
	var se *StatusError
	require.True(t, errors.As(err, &se))
	assert.Equal(t, "DUPLICATE_GRANT", se.Code)
	assert.Equal(t, 409, se.Status)
	assert.Equal(t, int32(1), calls.Load(), "a 4xx is never retried")
	assert.Contains(t, se.Error(), "acl answered 409")

	err = c.Do(ctx, Call{Method: http.MethodGet, Path: "/slow", Timeout: 50 * time.Millisecond})
	assert.ErrorIs(t, err, ErrUnavailable, "a timeout counts as unavailability (§16.1.2 rule 4)")

	err = New("bad", "http://127.0.0.1:1", nil).Do(ctx, Call{Method: http.MethodGet, Path: "/x", Timeout: time.Second})
	assert.ErrorIs(t, err, ErrUnavailable)

	err = c.Do(ctx, Call{Method: http.MethodPost, Path: "/x", Body: func() {}, Timeout: time.Second})
	assert.ErrorContains(t, err, "encode request")
}

func TestDecodeFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{")) }))
	defer srv.Close()
	var out map[string]any
	err := New("p", srv.URL, nil).Do(context.Background(), Call{Method: http.MethodGet, Path: "/", Response: &out, Timeout: time.Second})
	assert.ErrorContains(t, err, "decode answer")
}

func TestNotModified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()
	var out map[string]any
	err := New("profile", srv.URL, nil).Do(context.Background(), Call{Method: http.MethodGet, Path: "/x", Timeout: time.Second, Response: &out})
	assert.ErrorIs(t, err, ErrNotModified, "a 304 has no body to decode (§16.12)")
}

func TestProblemCode(t *testing.T) {
	tests := []struct{ body, want string }{
		{`{"type":"x","errorCode":"DUPLICATE_GRANT","code":"OLD"}`, "DUPLICATE_GRANT"},
		{`{"code":"QUOTA_EXHAUSTED"}`, "QUOTA_EXHAUSTED"},
		{`not json`, ""},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, problemCode(strings.NewReader(tt.body)), tt.body)
	}
}

func TestRawBodyAndAnswer(t *testing.T) {
	var gotType, gotAccept string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotType, gotAccept = r.Header.Get("Content-Type"), r.Header.Get("Accept")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/timestamp-reply")
		_, _ = w.Write([]byte{0x30, 0x03, 0x02, 0x01, 0x00})
	}))
	defer srv.Close()
	var answer []byte
	err := New("tsa", srv.URL, nil).Do(context.Background(), Call{
		Method: http.MethodPost, Caller: Workload, Timeout: time.Second,
		Body: Raw{Type: "application/timestamp-query", Data: []byte{0x30, 0x00}}, Response: &answer,
	})
	require.NoError(t, err)
	assert.Equal(t, "application/timestamp-query", gotType)
	assert.Equal(t, "*/*", gotAccept, "a raw answer accepts any media type")
	assert.Equal(t, []byte{0x30, 0x00}, gotBody, "a raw body is sent as is")
	assert.Equal(t, []byte{0x30, 0x03, 0x02, 0x01, 0x00}, answer, "a raw answer is read as is")
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var followed bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed = true
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer srv.Close()
	var answer []byte
	err := New("img", srv.URL, nil).Do(context.Background(), Call{Method: http.MethodGet, Path: "/x", Caller: Workload, Timeout: time.Second, Response: &answer})
	var se *StatusError
	require.ErrorAs(t, err, &se)
	assert.Equal(t, http.StatusFound, se.Status)
	assert.False(t, followed, "a peer's redirect is an answer, never followed")
}
