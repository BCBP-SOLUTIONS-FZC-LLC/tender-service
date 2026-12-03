package workflow

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

func definition(t *testing.T, h http.HandlerFunc) *Definition {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewDefinition(peer.New("workflow_definition", srv.URL, nil), time.Second)
}

func TestWorkflowRead(t *testing.T) {
	wid, ver := uuid.New(), uuid.New()
	who := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{"tenant_admin"}}
	d := definition(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/workflows/"+wid.String(), r.URL.Path)
		assert.Equal(t, who.UserID.String(), r.Header.Get("x-user-id"), "the caller's identity (§7.1.26 step 2)")
		_, _ = w.Write([]byte(`{"id":"` + wid.String() + `","active_version_id":"` + ver.String() + `"}`))
	})
	got, err := d.Workflow(context.Background(), who, wid)
	require.NoError(t, err)
	assert.Equal(t, &ver, got.PublishedVersion)
}

func TestWorkflowReadFailures(t *testing.T) {
	tests := []struct {
		status int
		want   errcode.Code
	}{
		{status: http.StatusNotFound, want: errcode.WorkflowNotFound},
		{status: http.StatusServiceUnavailable, want: errcode.WorkflowEngineUnavailable},
	}
	for _, tt := range tests {
		d := definition(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tt.status) })
		_, err := d.Workflow(context.Background(), identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, uuid.New())
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, tt.want, e.Code)
	}
}
