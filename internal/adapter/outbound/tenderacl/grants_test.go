package tenderacl

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func TestGrantCalls(t *testing.T) {
	admin := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{"tender_admin"}}
	tender, user := uuid.New(), uuid.New()
	base := "/api/v1/tenants/" + admin.TenantID.String() + "/tenders/" + tender.String() + "/acl"
	var seen []string
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("x-user-id"))
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"entries":[{"user_id":"` + user.String() + `","access_level":"edit","record_version":3}],"has_more":true}`))
		case http.MethodPost:
			assert.Equal(t, "approve", body["access_level"])
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"user_id":"` + user.String() + `","access_level":"approve","record_version":1}`))
		case http.MethodDelete:
			assert.Equal(t, float64(3), body["record_version"])
			w.WriteHeader(http.StatusNoContent)
		}
	})
	ctx := context.Background()

	list, more, err := c.Grants(ctx, admin, tender, 500, 500)
	require.NoError(t, err)
	assert.True(t, more)
	assert.Equal(t, access.LevelEdit, list[0].Level)
	g, err := c.Grant(ctx, admin, tender, lifecycle.AccessGrant{UserID: user, Level: access.LevelApprove})
	require.NoError(t, err)
	assert.Equal(t, access.LevelApprove, g.Level)
	require.NoError(t, c.Revoke(ctx, admin, tender, user, 3))

	assert.Equal(t, []string{
		"GET " + base + "?limit=500&offset=500 " + admin.UserID.String(),
		"POST " + base + " " + admin.UserID.String(),
		"DELETE " + base + "/" + user.String() + " " + admin.UserID.String(),
	}, seen, "the list, the grant and the revoke as the acting person, whom the Tender ACL Service admits by role (§16.3)")
}

func TestSystemGrants(t *testing.T) {
	tenant, tender, user := uuid.New(), uuid.New(), uuid.New()
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/internal/tenants/"+tenant.String()+"/tenders/"+tender.String()+"/acl", r.URL.Path)
		assert.Equal(t, "500", r.URL.Query().Get("limit"))
		assert.Equal(t, "0", r.URL.Query().Get("offset"))
		assert.Equal(t, "iam-system", r.Header.Get("x-user-id"), "no person acts on a document event")
		assert.Equal(t, tenant.String(), r.Header.Get("x-tenant-id"))
		_, _ = w.Write([]byte(`{"entries":[{"user_id":"` + user.String() + `","access_level":"view","record_version":2}],"has_more":false}`))
	})
	list, more, err := c.SystemGrants(context.Background(), tenant, tender, 500, 0)
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, list, 1)
	assert.Equal(t, user, list[0].UserID)
	assert.Equal(t, access.LevelView, list[0].Level)

	down := server(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	_, _, err = down.SystemGrants(context.Background(), tenant, tender, 500, 0)
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.TenderACLUnavailable, e.Code)
}

// Only a code that §16.3 does not map is counted; the mapped answers, whichever way they map, are not.
func TestGrantUnmappedAnswersAreCounted(t *testing.T) {
	tests := []struct {
		code    string
		status  int
		counted bool
	}{
		{code: "GRANT_FROZEN", status: 409, counted: true},
		{code: "DUPLICATE_GRANT", status: 409},
		{code: "INSUFFICIENT_ROLE", status: 403},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.counted {
				m.EXPECT().PeerUnmapped("tender_acl", tt.code).Times(3)
			}
			c := server(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"errorCode":"` + tt.code + `"}`))
			}, peer.WithMetrics(m))
			caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}

			_, _, listErr := c.Grants(context.Background(), caller, uuid.New(), 10, 0)
			_, grantErr := c.Grant(context.Background(), caller, uuid.New(), lifecycle.AccessGrant{})
			revokeErr := c.Revoke(context.Background(), caller, uuid.New(), uuid.New(), 1)
			if tt.counted {
				for _, err := range []error{listErr, grantErr, revokeErr} {
					assert.Equal(t, errcode.InternalError, codeOf(t, err))
				}
			}
		})
	}
}

func TestGrantAnswers(t *testing.T) {
	tests := []struct {
		status int
		code   string
		want   error
		wantEC errcode.Code
	}{
		{status: 409, code: "DUPLICATE_GRANT", want: lifecycle.ErrGrantExists},
		{status: 409, code: "OPTIMISTIC_LOCK_CONFLICT", want: lifecycle.ErrGrantChanged},
		{status: 422, code: "GRANTEE_NOT_ACTIVE_MEMBER", wantEC: errcode.GranteeNotActiveMember},
		{status: 422, code: "INVALID_EXPIRY", wantEC: errcode.GrantInvalid},
		{status: 403, code: "INSUFFICIENT_ROLE", wantEC: errcode.RoleInsufficient},
		{status: 503, code: "CORE_UNAVAILABLE", wantEC: errcode.TenderACLUnavailable},
		{status: 400, code: "BAD", wantEC: errcode.InternalError},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			c := server(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(`{"errorCode":"` + tt.code + `"}`))
			})
			_, err := c.Grant(context.Background(), identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, uuid.New(), lifecycle.AccessGrant{})
			if tt.want != nil {
				assert.ErrorIs(t, err, tt.want)
				return
			}
			assert.Equal(t, tt.wantEC, codeOf(t, err))
		})
	}
}
