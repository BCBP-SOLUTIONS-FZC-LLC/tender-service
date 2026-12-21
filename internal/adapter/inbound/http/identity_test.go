package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func identityEngine(mw ...gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	handler := func(c *gin.Context) {
		id, _ := identity.From(c.Request.Context())
		guc, _ := pgcommon.GUCSetFromContext(c.Request.Context())
		c.JSON(http.StatusOK, gin.H{"tenant": id.TenantID, "user": id.UserID, "system": id.System, "guc": guc.TenantID})
	}
	r.Handle(http.MethodGet, "/t/:tenant_id", append(mw, handler)...)
	r.Handle(http.MethodPost, "/t/:tenant_id", append(mw, handler)...)
	return r
}

func call(r *gin.Engine, method, path string, headers map[string]string) (int, map[string]any) {
	req := httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

func TestUserIdentity(t *testing.T) {
	tenant, user := uuid.New().String(), uuid.New().String()
	r := identityEngine(UserIdentity())
	tests := []struct {
		name    string
		method  string
		headers map[string]string
		status  int
		code    string
	}{
		{name: "both headers", method: http.MethodGet, headers: map[string]string{headerTenantID: tenant, headerUserID: user}, status: 200},
		{name: "missing tenant", method: http.MethodGet, headers: map[string]string{headerUserID: user}, status: 401, code: "IDENTITY_MISSING"},
		{name: "user not a UUID", method: http.MethodGet, headers: map[string]string{headerTenantID: tenant, headerUserID: "iam-system"}, status: 401, code: "IDENTITY_MISSING"},
		{name: "a UUID without hyphens is refused", method: http.MethodGet, headers: map[string]string{headerTenantID: strings.ReplaceAll(tenant, "-", ""), headerUserID: user}, status: 401, code: "IDENTITY_MISSING"},
		{name: "65 roles are over the bound", method: http.MethodGet, headers: map[string]string{headerTenantID: tenant, headerUserID: user, headerTenantRoles: strings.Repeat("r,", 64) + "r"}, status: 401, code: "IDENTITY_MISSING"},
		{name: "64 roles are within the bound", method: http.MethodGet, headers: map[string]string{headerTenantID: tenant, headerUserID: user, headerTenantRoles: strings.Repeat("r,", 63) + "r"}, status: 200},
		{name: "201 departments are over the bound", method: http.MethodGet, headers: map[string]string{headerTenantID: tenant, headerUserID: user, headerDepartments: strings.Repeat("x:reviewer,", 200) + "x:reviewer"}, status: 401, code: "IDENTITY_MISSING"},
		{name: "read-only tenant reads", method: http.MethodGet, headers: map[string]string{headerTenantID: tenant, headerUserID: user, headerFeatureFlags: "beta,read_only"}, status: 200},
		{name: "read-only tenant cannot write", method: http.MethodPost, headers: map[string]string{headerTenantID: tenant, headerUserID: user, headerFeatureFlags: "read_only"}, status: 403, code: "TENANT_READ_ONLY"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, body := call(r, tt.method, "/t/x", tt.headers)
			assert.Equal(t, tt.status, status)
			if tt.code != "" {
				assert.Equal(t, tt.code, body["errorCode"])
				return
			}
			assert.Equal(t, tenant, body["tenant"])
			assert.Equal(t, user, body["user"])
			assert.Equal(t, tenant, body["guc"], "the pool sets app.tenant_id from the request (§3.2)")
		})
	}
}

func TestSystemIdentity(t *testing.T) {
	tenant := uuid.New().String()
	const principal = "cluster.local/ns/delegation/sa/delegation"
	cert := `By=spiffe://cluster.local/ns/tender-app/sa/tender-service;Hash=ab;URI=spiffe://` + principal
	r := identityEngine(SystemIdentity(identity.SystemUser, principal), PathTenant("tenant_id", nil))
	system := func(extra map[string]string) map[string]string {
		h := map[string]string{headerTenantID: tenant, headerUserID: "iam-system", headerTenantRoles: "iam-system", headerClientCert: cert}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}
	tests := []struct {
		name    string
		path    string
		headers map[string]string
		status  int
		code    string
	}{
		{name: "admitted caller", path: "/t/" + tenant, headers: system(nil), status: 200},
		{name: "a person's id is not a system caller", path: "/t/" + tenant, headers: system(map[string]string{headerUserID: uuid.NewString()}), status: 401, code: "IDENTITY_MISSING"},
		{name: "another mesh principal (§12.9 rule 2)", path: "/t/" + tenant, headers: system(map[string]string{headerClientCert: "URI=spiffe://cluster.local/ns/x/sa/y"}), status: 403, code: "CALLER_NOT_ADMITTED"},
		{name: "no forwarded certificate", path: "/t/" + tenant, headers: system(map[string]string{headerClientCert: ""}), status: 403, code: "CALLER_NOT_ADMITTED"},
		{name: "the immediate caller is the last element", path: "/t/" + tenant, headers: system(map[string]string{headerClientCert: "URI=spiffe://" + principal + ",URI=spiffe://cluster.local/ns/x/sa/y"}), status: 403, code: "CALLER_NOT_ADMITTED"},
		{name: "without iam-system role (§12.9 rule 3)", path: "/t/" + tenant, headers: system(map[string]string{headerTenantRoles: "tender_admin"}), status: 403, code: "ROLE_INSUFFICIENT"},
		{name: "path tenant differs (§12.9 rule 4)", path: "/t/" + uuid.NewString(), headers: system(nil), status: 403, code: "TENANT_PATH_MISMATCH"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, body := call(r, http.MethodGet, tt.path, tt.headers)
			assert.Equal(t, tt.status, status)
			if tt.code != "" {
				assert.Equal(t, tt.code, body["errorCode"])
				return
			}
			assert.Equal(t, true, body["system"])
		})
	}
}

func TestCrossTenantSystemIdentityNeitherNeedsNorReadsATenant(t *testing.T) {
	const principal = "cluster.local/ns/company-records/sa/company-records"
	cert := `By=spiffe://cluster.local/ns/tender-app/sa/tender-service;URI=spiffe://` + principal
	r := identityEngine(CrossTenantSystemIdentity(identity.SystemUser, principal))
	system := func(extra map[string]string) map[string]string {
		h := map[string]string{headerUserID: "iam-system", headerTenantRoles: "iam-system", headerClientCert: cert}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}
	tests := []struct {
		name    string
		headers map[string]string
		status  int
		code    string
	}{
		{name: "no x-tenant-id is required (§5.2.1.12.8)", headers: system(nil), status: 200},
		{name: "an x-tenant-id is not read", headers: system(map[string]string{headerTenantID: uuid.NewString()}), status: 200},
		{name: "a malformed x-tenant-id is not read", headers: system(map[string]string{headerTenantID: "x"}), status: 200},
		{name: "no x-user-id", headers: system(map[string]string{headerUserID: ""}), status: 401, code: "IDENTITY_MISSING"},
		{name: "a person's id is not a system caller", headers: system(map[string]string{headerUserID: uuid.NewString()}), status: 401, code: "IDENTITY_MISSING"},
		{name: "roles over the bound", headers: system(map[string]string{headerTenantRoles: strings.Repeat("r,", 64) + "iam-system"}), status: 401, code: "IDENTITY_MISSING"},
		{name: "another mesh principal", headers: system(map[string]string{headerClientCert: "URI=spiffe://cluster.local/ns/x/sa/y"}), status: 403, code: "CALLER_NOT_ADMITTED"},
		{name: "without the iam-system role", headers: system(map[string]string{headerTenantRoles: "tender_admin"}), status: 403, code: "ROLE_INSUFFICIENT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, body := call(r, http.MethodGet, "/t/any", tt.headers)
			assert.Equal(t, tt.status, status)
			if tt.code != "" {
				assert.Equal(t, tt.code, body["errorCode"])
				return
			}
			assert.Equal(t, true, body["system"])
			assert.Equal(t, uuid.Nil.String(), body["tenant"], "the request belongs to no tenant")
			assert.Equal(t, "", body["guc"], "no tenant setting reaches the database")
		})
	}
}

func TestSystemIdentityAdmitsOnlyTheSystemUserOfItsRoute(t *testing.T) {
	tenant := uuid.New().String()
	const principal = "cluster.local/ns/notification/sa/notification-router"
	cert := `By=spiffe://cluster.local/ns/tender-app/sa/tender-service;URI=spiffe://` + principal
	as := func(user, roles string) map[string]string {
		return map[string]string{headerTenantID: tenant, headerUserID: user, headerTenantRoles: roles, headerClientCert: cert}
	}
	notification := identityEngine(SystemIdentity(identity.NotificationSystem, principal), PathTenant("tenant_id", nil))
	iam := identityEngine(SystemIdentity(identity.SystemUser, principal), PathTenant("tenant_id", nil))
	tests := []struct {
		name    string
		engine  *gin.Engine
		headers map[string]string
		status  int
		code    string
	}{
		{name: "notification-system on the Notification route", engine: notification, headers: as("notification-system", "notification-system"), status: 200},
		{name: "iam-system on the Notification route", engine: notification, headers: as("iam-system", "iam-system"), status: 401, code: "IDENTITY_MISSING"},
		{name: "notification-system user without its role", engine: notification, headers: as("notification-system", "iam-system"), status: 403, code: "ROLE_INSUFFICIENT"},
		{name: "notification-system on an iam-system route", engine: iam, headers: as("notification-system", "notification-system"), status: 401, code: "IDENTITY_MISSING"},
		{name: "iam-system user with only the notification role", engine: iam, headers: as("iam-system", "notification-system"), status: 403, code: "ROLE_INSUFFICIENT"},
		{name: "the Notification principal is checked too", engine: notification, headers: map[string]string{
			headerTenantID: tenant, headerUserID: "notification-system", headerTenantRoles: "notification-system",
			headerClientCert: "URI=spiffe://cluster.local/ns/x/sa/y"}, status: 403, code: "CALLER_NOT_ADMITTED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, body := call(tt.engine, http.MethodGet, "/t/"+tenant, tt.headers)
			assert.Equal(t, tt.status, status)
			if tt.code != "" {
				assert.Equal(t, tt.code, body["errorCode"])
				return
			}
			assert.Equal(t, true, body["system"])
		})
	}
}

func TestRepeatedIdentityHeaderIsRefused(t *testing.T) {
	r := identityEngine(UserIdentity())
	req := httptest.NewRequest(http.MethodGet, "/t/x", nil)
	req.Header.Add(headerTenantID, uuid.NewString())
	req.Header.Add(headerTenantID, uuid.NewString())
	req.Header.Set(headerUserID, uuid.NewString())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	assert.Equal(t, 401, w.Code, "one value only (§12.10)")
}

func TestFreshAuthentication(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	r := identityEngine(UserIdentity(), FreshAuthentication(15*time.Minute, func() time.Time { return now }))
	base := map[string]string{headerTenantID: uuid.NewString(), headerUserID: uuid.NewString()}
	status, body := call(r, http.MethodPost, "/t/x", base)
	assert.Equal(t, 401, status)
	assert.Equal(t, "FRESH_AUTHENTICATION_REQUIRED", body["errorCode"])

	base[headerAuthTime] = "2026-12-03T11:55:00Z"
	status, _ = call(r, http.MethodPost, "/t/x", base)
	assert.Equal(t, 200, status)

	base[headerAuthTime] = "2026-12-03T10:00:00Z"
	status, _ = call(r, http.MethodPost, "/t/x", base)
	assert.Equal(t, 401, status)
}

func TestCallerAdmitted(t *testing.T) {
	require.True(t, callerAdmitted(`URI="spiffe://a/b"`, []string{"a/b"}))
	require.False(t, callerAdmitted(`Hash=x`, []string{"a/b"}))
	require.False(t, callerAdmitted(`URI=`, []string{""}))
	forged := `By=spiffe://cluster.local/ns/tender/sa/tender;Subject="CN=a,O=b;URI=spiffe://a/b";URI=spiffe://c/d`
	require.False(t, callerAdmitted(forged, []string{"a/b"}), "a URI inside a quoted subject is not the caller")
	require.True(t, callerAdmitted(forged, []string{"c/d"}))
}

func TestSplitOutsideQuotesHonoursEscapes(t *testing.T) {
	assert.Equal(t, []string{`a\;b`, `c`}, splitOutsideQuotes(`a\;b;c`, ';'), "an escaped separator does not split")
	assert.Equal(t, []string{`"x\"y;z"`, `c`}, splitOutsideQuotes(`"x\"y;z";c`, ';'), "an escaped quote does not close the quoted value")
	assert.Equal(t, []string{`a`, `b`, ``}, splitOutsideQuotes(`a;b;`, ';'))
}

func TestPathTenantNeedsAnIdentity(t *testing.T) {
	log := mocks.NewMockLogger(gomock.NewController(t))
	log.EXPECT().Warn("tenant path mismatch", gomock.Any()).Do(func(_ string, f map[string]any) {
		assert.Equal(t, "tenancy_violation", f["security_event"])
	})
	status, body := call(identityEngine(PathTenant("tenant_id", log)), http.MethodGet, "/t/"+uuid.NewString(), nil)
	assert.Equal(t, 403, status)
	assert.Equal(t, "TENANT_PATH_MISMATCH", body["errorCode"])
	assert.NotContains(t, body, "security_event", "the internal label stays in the log")
}
