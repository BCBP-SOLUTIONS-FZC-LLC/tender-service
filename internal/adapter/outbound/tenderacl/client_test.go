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

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func server(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return New(peer.New("tender_acl", srv.URL, nil), time.Second, time.Second, time.Second)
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

func TestAnswerMapping(t *testing.T) {
	tests := []struct {
		name   string
		status int
		want   errcode.Code
	}{
		{name: "unavailable (§16.3)", status: http.StatusServiceUnavailable, want: errcode.TenderAclUnavailable},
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
