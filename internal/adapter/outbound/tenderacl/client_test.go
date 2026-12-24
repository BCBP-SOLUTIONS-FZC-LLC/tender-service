package tenderacl

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func server(t *testing.T, h http.HandlerFunc, opts ...peer.Option) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return New(peer.New("tender_acl", srv.URL, nil, opts...), time.Second, time.Second, time.Second)
}

func codeOf(t *testing.T, err error) errcode.Code {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	return e.Code
}

func TestCheck(t *testing.T) {
	tenant, tender, user := uuid.New(), uuid.New(), uuid.New()
	var gotPath, gotUser string
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotUser = r.URL.RequestURI(), r.Header.Get("x-user-id")
		_, _ = w.Write([]byte(`{"has_access":true,"access_level":"edit","expires_at":null}`))
	})
	g, err := c.Check(context.Background(), tenant, tender, user, true)
	require.NoError(t, err)
	assert.Equal(t, access.Grant{Level: access.LevelEdit}, g)
	assert.Equal(t, "/internal/tenants/"+tenant.String()+"/tenders/"+tender.String()+"/acl/"+user.String()+"?strong=true", gotPath)
	assert.Equal(t, "iam-system", gotUser, "the grant check carries the system-caller headers (§7.1.0)")

	_, err = c.Check(context.Background(), tenant, tender, user, false)
	require.NoError(t, err)
	assert.False(t, strings.Contains(gotPath, "strong"))
}

func TestCheckWithoutAccess(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"has_access":false,"access_level":"approve"}`))
	})
	g, err := c.Check(context.Background(), uuid.New(), uuid.New(), uuid.New(), false)
	require.NoError(t, err)
	assert.Equal(t, access.LevelNone, g.Level, "absence is no grant whatever level is sent")
}

func TestBatchCheck(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Items []map[string]string `json:"items"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.Len(t, req.Items, 2)
		_, _ = w.Write([]byte(`{"results":[{"has_access":true,"access_level":"view"},{"has_access":false}]}`))
	})
	got, err := c.BatchCheck(context.Background(), uuid.New(), []port.GrantPair{{TenderID: uuid.New(), UserID: uuid.New()}, {TenderID: uuid.New(), UserID: uuid.New()}})
	require.NoError(t, err)
	assert.Equal(t, []access.Grant{{Level: access.LevelView}, {}}, got)

	none, err := c.BatchCheck(context.Background(), uuid.New(), nil)
	require.NoError(t, err)
	assert.Nil(t, none)

	_, err = c.BatchCheck(context.Background(), uuid.New(), make([]port.GrantPair, 51))
	assert.ErrorContains(t, err, "exceeds 50")
}

func TestBatchCheckCountMismatch(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"results":[]}`)) })
	_, err := c.BatchCheck(context.Background(), uuid.New(), []port.GrantPair{{}})
	assert.Equal(t, errcode.InternalError, codeOf(t, err))
}

// A refusal no mapping of §16.3 covers answers 500 INTERNAL_ERROR and is counted. The 400 on the batch check is mapped.
func TestUnmappedAnswersAreCounted(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		code    string
		counted string
	}{
		{name: "an unknown code", status: http.StatusForbidden, code: "GRANT_FROZEN", counted: "GRANT_FROZEN"},
		{name: "no code", status: http.StatusNotFound, counted: "404"},
		{name: "400 on the batch check", status: http.StatusBadRequest, code: "BAD"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.counted != "" {
				m.EXPECT().PeerUnmapped("tender_acl", tt.counted).Times(2)
			}
			c := server(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"errorCode":"` + tt.code + `"}`))
			}, peer.WithMetrics(m))

			_, err := c.Check(context.Background(), uuid.New(), uuid.New(), uuid.New(), false)
			assert.Equal(t, errcode.InternalError, codeOf(t, err))
			_, err = c.BatchCheck(context.Background(), uuid.New(), []port.GrantPair{{}})
			assert.Equal(t, errcode.InternalError, codeOf(t, err))
		})
	}
}

func TestAnswerMapping(t *testing.T) {
	tests := []struct {
		name   string
		status int
		want   errcode.Code
	}{
		{name: "unavailable (§16.3)", status: http.StatusServiceUnavailable, want: errcode.TenderACLUnavailable},
		{name: "400 on the batch check", status: http.StatusBadRequest, want: errcode.InternalError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := server(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tt.status) })
			_, err := c.Check(context.Background(), uuid.New(), uuid.New(), uuid.New(), false)
			assert.Equal(t, tt.want, codeOf(t, err))
			_, err = c.BatchCheck(context.Background(), uuid.New(), []port.GrantPair{{}})
			assert.Equal(t, tt.want, codeOf(t, err))
		})
	}
}

func TestACheckWithoutAStatusAnswerIsUnavailable(t *testing.T) {
	undecodable := server(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("not json")) })
	refused := New(peer.New("tender_acl", "http://127.0.0.1:1", nil), time.Second, time.Second, time.Second)
	// The server answers only when the caller has given up.
	silent := func() *Client {
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		t.Cleanup(srv.Close)
		return New(peer.New("tender_acl", srv.URL, nil), 50*time.Millisecond, time.Second, time.Second)
	}()
	for name, c := range map[string]*Client{"an answer that does not decode": undecodable, "no connection": refused, "no answer in time": silent} {
		t.Run(name, func(t *testing.T) {
			_, err := c.Check(context.Background(), uuid.New(), uuid.New(), uuid.New(), false)
			assert.Equal(t, errcode.TenderACLUnavailable, codeOf(t, err))
		})
	}
}
