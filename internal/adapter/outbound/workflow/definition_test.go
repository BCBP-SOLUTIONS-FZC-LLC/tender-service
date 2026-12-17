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
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func definition(t *testing.T, h http.HandlerFunc, opts ...peer.Option) *Definition {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewDefinition(peer.New("workflow_definition", srv.URL, nil, opts...), time.Second)
}

// §16.2.1 maps a 403 FORBIDDEN or NOT_AUTHORIZED_FOR_RESOURCE to 500 INTERNAL_ERROR as a configuration fault. Any other
// refusal Definition answers is unmapped: 500 INTERNAL_ERROR, counted.
func TestDefinitionCountsARefusalThatIsNotMapped(t *testing.T) {
	tests := []struct {
		status  int
		code    string
		counted bool
	}{
		{status: http.StatusBadRequest, code: "BAD_QUERY", counted: true},
		{status: http.StatusForbidden, code: "FORBIDDEN"},
		{status: http.StatusForbidden, code: "NOT_AUTHORIZED_FOR_RESOURCE"},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.counted {
				m.EXPECT().PeerUnmapped("workflow_definition", tt.code).Times(2)
			}
			d := definition(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"errorCode":"` + tt.code + `"}`))
			}, peer.WithMetrics(m))
			who := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}

			_, err := d.Workflow(context.Background(), who, uuid.New())
			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, errcode.InternalError, e.Code)
			_, err = d.Nodes(context.Background(), who, uuid.New(), uuid.New())
			e, ok = errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, errcode.InternalError, e.Code)
		})
	}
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

func TestDefinitionReadsOfASystemCallerUseTheInternalRoutes(t *testing.T) {
	wid, ver := uuid.New(), uuid.New()
	sys := identity.Identity{TenantID: uuid.New(), System: true, RequestID: "deadline"}
	var paths []string
	d := definition(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		assert.Equal(t, sys.TenantID.String(), r.URL.Query().Get("tenant_id"))
		assert.Empty(t, r.Header.Get("x-tenant-id"), "an internal route takes the tenant in tenant_id")
		assert.Equal(t, identity.SystemUser, r.Header.Get("x-user-id"))
		if r.URL.Path == "/api/v1/internal/workflows/"+wid.String() {
			_, _ = w.Write([]byte(`{"id":"` + wid.String() + `","active_version_id":"` + ver.String() + `"}`))
			return
		}
		_, _ = w.Write([]byte(`{"nodes":[{"node_key":"Proc/Prep","role_level":"preparator","department":{"id":"Proc"}}]}`))
	})

	got, err := d.Workflow(context.Background(), sys, wid)
	require.NoError(t, err)
	assert.Equal(t, &ver, got.PublishedVersion)
	nodes, err := d.Nodes(context.Background(), sys, wid, ver)
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, []string{
		"/api/v1/internal/workflows/" + wid.String(),
		"/api/v1/internal/workflows/" + wid.String() + "/versions/" + ver.String() + "/nodes",
	}, paths)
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

func TestNodesRead(t *testing.T) {
	wid, ver, dept := uuid.New(), uuid.New(), uuid.New()
	who := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	d := definition(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/workflows/"+wid.String()+"/versions/"+ver.String()+"/nodes", r.URL.Path)
		assert.Equal(t, who.UserID.String(), r.Header.Get("x-user-id"), "the acting person's headers (§16.2.2)")
		_, _ = w.Write([]byte(`{"nodes":[
			{"node_key":"Eng/Prep","stage_type":"prep","role_level":"preparator","department":{"id":"Eng","iam_department_id":"` + dept.String() + `"},"successors":["Eng/Check","Ops/Gate"]},
			{"node_key":"Eng/Check","stage_type":"check","role_level":"reviewer","department":{"id":"Eng","iam_department_id":"` + dept.String() + `"}},
			{"node_key":"Eng/Sign","stage_type":"sign","role_level":"approver","department":{"id":"Eng"}},
			{"node_key":"Eng/Ask","stage_type":"prep","role_level":"preparator","department":{"id":"Eng"},"extras":{"tier":"participation"}},
			{"node_key":"Eng/Other","stage_type":"other","role_level":"auditor","department":{"id":"Eng"}}
		],"waits":[]}`))
	})
	got, err := d.Nodes(context.Background(), who, wid, ver)
	require.NoError(t, err)
	require.Len(t, got, 5)
	assert.Equal(t, "prepare", got[0].Tier)
	assert.Equal(t, &dept, got[0].DepartmentID)
	assert.Equal(t, []string{"Eng/Check", "Ops/Gate"}, got[0].Successors, "the steps that follow on the forward flow (§16.2.2)")
	assert.Empty(t, got[1].Successors)
	assert.Equal(t, "review", got[1].Tier, "a node without a tier extra takes the tier of its role level")
	assert.Equal(t, "approve", got[2].Tier)
	assert.Nil(t, got[2].DepartmentID, "a plan that names no IAM department")
	assert.Equal(t, "participation", got[3].Tier, "the tier extra wins (§16.2.1 rule 8)")
	assert.Empty(t, got[4].Tier)
}

func TestNodesReadFailures(t *testing.T) {
	tests := []struct {
		status int
		want   errcode.Code
	}{
		{status: http.StatusNotFound, want: errcode.WorkflowNotFound},
		{status: http.StatusConflict, want: errcode.WorkflowNotPublished},
		{status: http.StatusServiceUnavailable, want: errcode.WorkflowEngineUnavailable},
	}
	for _, tt := range tests {
		d := definition(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tt.status) })
		_, err := d.Nodes(context.Background(), identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, uuid.New(), uuid.New())
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, tt.want, e.Code)
	}
}
