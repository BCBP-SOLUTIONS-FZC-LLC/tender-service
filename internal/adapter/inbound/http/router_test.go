package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

func ginConfig() gincommon.Config {
	return gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"}
}

func okPing() Pinger   { return PingFunc(func(context.Context) error { return nil }) }
func downPing() Pinger { return PingFunc(func(context.Context) error { return errors.New("down") }) }

func newTestRouter(t *testing.T, db Pinger, routes Routes, shutting func() bool) *gin.Engine {
	t.Helper()
	r, err := NewRouter(Config{
		Gin:             ginConfig(),
		AppEnv:          "dev",
		DeployedPhase:   config.DeployedPhase,
		RequestDeadline: 30 * time.Second,
		DB:              db,
		Info:            []Dependency{{Name: "cache", Ping: downPing()}, {Name: "workflow_engine", Ping: okPing()}},
		ShuttingDown:    shutting,
		Routes:          routes,
	})
	require.NoError(t, err)
	return r
}

func serve(r http.Handler, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

func TestHealthzChecksNoDependency(t *testing.T) {
	r := newTestRouter(t, downPing(), Routes{}, nil)
	w := serve(r, http.MethodGet, "/healthz")
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestReadyzGatesOnDatabaseOnly(t *testing.T) {
	r := newTestRouter(t, okPing(), Routes{}, nil)
	w := serve(r, http.MethodGet, "/readyz")
	require.Equal(t, http.StatusOK, w.Code, "a cache outage does not gate readiness")
	var body struct {
		Status string            `json:"status"`
		Info   map[string]string `json:"info"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "ready", body.Status)
	assert.Equal(t, map[string]string{"cache": "unavailable", "workflow_engine": "ok"}, body.Info)

	r = newTestRouter(t, downPing(), Routes{}, nil)
	assert.Equal(t, http.StatusServiceUnavailable, serve(r, http.MethodGet, "/readyz").Code)
}

func TestReadyzFailsWhileDraining(t *testing.T) {
	r := newTestRouter(t, okPing(), Routes{}, func() bool { return true })
	w := serve(r, http.MethodGet, "/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "shutting_down")
}

func TestReadyzTimesOutSlowDatabase(t *testing.T) {
	slow := PingFunc(func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	r := newTestRouter(t, slow, Routes{}, nil)
	start := time.Now()
	assert.Equal(t, http.StatusServiceUnavailable, serve(r, http.MethodGet, "/readyz").Code)
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestUnknownRouteIsAProblem(t *testing.T) {
	r := newTestRouter(t, okPing(), Routes{}, nil)
	w := serve(r, http.MethodGet, "/api/v1/nowhere")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, "application/problem+json", w.Header().Get("Content-Type"))
}

func TestWorkerRouterChecksLoopHeartbeats(t *testing.T) {
	fresh := beat{name: "stage_retry", last: time.Now()}
	stale := beat{name: "extraction", last: time.Now().Add(-time.Hour)}
	cfg := Config{Gin: ginConfig(), AppEnv: "dev", DB: okPing()}

	r := NewWorkerRouter(cfg, []Heartbeat{fresh}, 90*time.Second)
	assert.Equal(t, http.StatusOK, serve(r, http.MethodGet, "/healthz").Code)
	assert.Equal(t, http.StatusOK, serve(r, http.MethodGet, "/readyz").Code)
	assert.Equal(t, http.StatusOK, serve(r, http.MethodGet, "/metrics").Code)

	r = NewWorkerRouter(cfg, []Heartbeat{fresh, stale}, 90*time.Second)
	w := serve(r, http.MethodGet, "/healthz")
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "extraction")
	assert.NotContains(t, w.Body.String(), "stage_retry")
	assert.Equal(t, http.StatusNotFound, serve(r, http.MethodGet, "/api/v1/tenders").Code, "the worker serves no user route")
}

func TestMetricsHandler(t *testing.T) {
	_ = newTestRouter(t, okPing(), Routes{}, nil)
	assert.Equal(t, http.StatusOK, serve(MetricsHandler(), http.MethodGet, "/metrics").Code)
}

type beat struct {
	name string
	last time.Time
}

func (b beat) Name() string        { return b.name }
func (b beat) LastTick() time.Time { return b.last }

func TestRegisterSkipsLaterPhaseAndRefusesUnknownRoute(t *testing.T) {
	ok := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	routes := Routes{User: []Route{
		{Method: http.MethodGet, Path: "/tenders", Handlers: []gin.HandlerFunc{ok}},
		{Method: http.MethodGet, Path: "/packages", Handlers: []gin.HandlerFunc{ok}},
	}}
	idx, err := phaseIndex()
	require.NoError(t, err)
	_, isSpec := idx["GET /api/v1/packages"]
	if isSpec {
		t.Fatal("test assumes GET /api/v1/packages is not an operation")
	}
	_, err = NewRouter(Config{Gin: ginConfig(), AppEnv: "dev", DeployedPhase: 1, DB: okPing(), Routes: routes})
	require.ErrorContains(t, err, "GET /api/v1/packages is not an operation")

	var phase2 apispec.Operation
	for _, op := range mustPhases(t) {
		if op.Phase == 2 && strings.HasPrefix(op.Op, "GET /api/v1/") && !strings.HasPrefix(op.Op, "GET /api/v1/internal") {
			phase2 = op
			break
		}
	}
	require.NotEmpty(t, phase2.Op)
	path := ginPathOf(phase2.Op)
	routes = Routes{User: []Route{{Method: http.MethodGet, Path: strings.TrimPrefix(path, userPrefix), Handlers: []gin.HandlerFunc{ok}}}}
	r, err := NewRouter(Config{Gin: ginConfig(), AppEnv: "dev", DeployedPhase: 1, DB: okPing(), Routes: routes})
	require.NoError(t, err)
	assert.Empty(t, appRoutes(r), "a phase 2 route is absent from a phase 1 build")

	r, err = NewRouter(Config{Gin: ginConfig(), AppEnv: "dev", DeployedPhase: 2, DB: okPing(), Routes: routes})
	require.NoError(t, err)
	assert.Equal(t, []string{"GET " + path}, appRoutes(r))
}

// specOpWith returns the first phase 1 operation under prefix whose OpenAPI
// operation passes keep.
func specOpWith(t *testing.T, prefix string, keep func(*openapi3.Operation) bool) (method, ginPath string) {
	t.Helper()
	doc := specDoc(t)
	for _, op := range mustPhases(t) {
		m, p, _ := strings.Cut(op.Op, " ")
		if op.Phase != 1 || !strings.HasPrefix(p, prefix) {
			continue
		}
		if keep(doc.Paths.Find(p).GetOperation(m)) {
			return m, ginPathOf(op.Op)
		}
	}
	t.Fatalf("no phase 1 operation under %s matches", prefix)
	return "", ""
}

func freshAuth(op *openapi3.Operation) bool {
	v, _ := op.Extensions["x-fresh-auth"].(bool)
	return v
}

func TestRouteChainsApplyIdentityChecks(t *testing.T) {
	ok := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	fm, fresh := specOpWith(t, userPrefix+"/", freshAuth)
	im, internal := specOpWith(t, internalPrefix+"/tenants/{tenant_id}", func(*openapi3.Operation) bool { return true })
	const principal = "cluster.local/ns/delegation/sa/delegation"
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	r, err := NewRouter(Config{
		Gin: ginConfig(), AppEnv: "dev", DeployedPhase: 1, DB: okPing(),
		FreshAuthMaxAge: 15 * time.Minute, Now: func() time.Time { return now },
		Routes: Routes{
			User:     []Route{{Method: fm, Path: strings.TrimPrefix(fresh, userPrefix), FreshAuth: true, Handlers: []gin.HandlerFunc{ok}}},
			Internal: []Route{{Method: im, Path: strings.TrimPrefix(internal, internalPrefix), Callers: []string{principal}, Handlers: []gin.HandlerFunc{ok}}},
		},
	})
	require.NoError(t, err)

	tenant, user := uuid.NewString(), uuid.NewString()
	freshPath := strings.NewReplacer(":tender_id", uuid.NewString(), ":deliverable_id", uuid.NewString(), ":decision_id", uuid.NewString(), ":slot_id", uuid.NewString()).Replace(fresh)
	internalPath := strings.NewReplacer(":tenant_id", tenant, ":tender_id", uuid.NewString(), ":export_id", uuid.NewString(), ":version_id", uuid.NewString()).Replace(internal)
	tests := []struct {
		name, method, path string
		headers            map[string]string
		status             int
		code               string
	}{
		{name: "user route without identity", method: fm, path: freshPath, status: 401, code: "IDENTITY_MISSING"},
		{name: "fresh route without x-auth-time", method: fm, path: freshPath, headers: map[string]string{headerTenantID: tenant, headerUserID: user}, status: 401, code: "FRESH_AUTHENTICATION_REQUIRED"},
		{name: "fresh route with a recent x-auth-time", method: fm, path: freshPath, headers: map[string]string{headerTenantID: tenant, headerUserID: user, headerAuthTime: "2026-12-03T11:59:00Z"}, status: 204},
		{name: "internal route from another caller", method: im, path: internalPath, headers: map[string]string{headerTenantID: tenant, headerUserID: "iam-system", headerTenantRoles: "iam-system", headerClientCert: "URI=spiffe://x/y"}, status: 403, code: "CALLER_NOT_ADMITTED"},
		{name: "internal route from its caller", method: im, path: internalPath, headers: map[string]string{headerTenantID: tenant, headerUserID: "iam-system", headerTenantRoles: "iam-system", headerClientCert: "URI=spiffe://" + principal}, status: 204},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			assert.Equal(t, tt.status, w.Code, w.Body.String())
			if tt.code != "" {
				assert.Contains(t, w.Body.String(), `"errorCode":"`+tt.code+`"`)
			}
		})
	}
}

// TestFreshAuthRoutesMatchSpec keeps each built route's FreshAuth equal to its
// operation's x-fresh-auth (§12.8 rule 7).
func TestFreshAuthRoutesMatchSpec(t *testing.T) {
	doc := specDoc(t)
	for _, rt := range ServiceRoutes(nil).User {
		_, specPath, _ := strings.Cut(specOp(rt.Method, joinPath(userPrefix, rt.Path)), " ")
		op := doc.Paths.Find(specPath).GetOperation(rt.Method)
		assert.Equal(t, freshAuth(op), rt.FreshAuth, "%s %s", rt.Method, specPath)
	}
	marked := 0
	for _, item := range doc.Paths.Map() {
		for _, op := range item.Operations() {
			if freshAuth(op) {
				marked++
			}
		}
	}
	assert.Equal(t, 6, marked, "six routes need fresh authentication (§12.8 rule 1)")
}

func TestJoinPath(t *testing.T) {
	assert.Equal(t, "/api/v1", joinPath("/api/v1", ""))
	assert.Equal(t, "/x", joinPath("/", "/x"))
	assert.Equal(t, "/a/x", joinPath("/a/", "/x"))
	assert.Equal(t, "/a/x", joinPath("/a", "/x"))
	assert.Equal(t, "/x", groupPath(gin.New(), "/x"))
}

// --- Contract parity (LLD §17.5 rule 4) ---

func mustPhases(t *testing.T) []apispec.Operation {
	t.Helper()
	ops, err := apispec.Phases()
	require.NoError(t, err)
	return ops
}

func ginPathOf(op string) string {
	_, path, _ := strings.Cut(op, " ")
	return strings.NewReplacer("{", ":", "}", "").Replace(path)
}

func appRoutes(r *gin.Engine) []string {
	var out []string
	for _, rt := range r.Routes() {
		if strings.HasPrefix(rt.Path, "/api/") {
			out = append(out, rt.Method+" "+rt.Path)
		}
	}
	sort.Strings(out)
	return out
}

func specDoc(t *testing.T) *openapi3.T {
	t.Helper()
	doc, err := openapi3.NewLoader().LoadFromData(apispec.OpenAPI)
	require.NoError(t, err)
	return doc
}

func TestPhaseMapListsEveryOperationOnce(t *testing.T) {
	var spec []string
	for p, item := range specDoc(t).Paths.Map() {
		for m := range item.Operations() {
			spec = append(spec, m+" "+p)
		}
	}
	var listed []string
	for _, op := range mustPhases(t) {
		listed = append(listed, op.Op)
		assert.Contains(t, []int{1, 2, 3}, op.Phase, op.Op)
		assert.NotEmpty(t, op.Section, op.Op)
	}
	sort.Strings(spec)
	sort.Strings(listed)
	assert.Equal(t, spec, listed, "api/phases.yaml must list exactly the operations of api/openapi.yaml")
}

// TestRoutesMatchDeployedOperations registers the service's real route table
// and compares it with the operations of the deployed phases that are built.
func TestRoutesMatchDeployedOperations(t *testing.T) {
	r := newTestRouter(t, okPing(), ServiceRoutes(nil), nil)
	var want []string
	for _, op := range mustPhases(t) {
		if op.Phase <= config.DeployedPhase && op.Built {
			want = append(want, strings.SplitN(op.Op, " ", 2)[0]+" "+ginPathOf(op.Op))
		}
	}
	sort.Strings(want)
	got := appRoutes(r)
	if want == nil {
		want = []string{}
	}
	if got == nil {
		got = []string{}
	}
	assert.Equal(t, want, got, "registered routes must equal the built operations of the deployed phases")
}

func TestSpecErrorCodesAreAppendixACodes(t *testing.T) {
	platform := map[string]bool{"REQUEST_TIMEOUT": true}
	for p, item := range specDoc(t).Paths.Map() {
		for m, op := range item.Operations() {
			raw, ok := op.Extensions["x-error-codes"]
			require.True(t, ok, "%s %s has no x-error-codes", m, p)
			b, err := json.Marshal(raw)
			require.NoError(t, err)
			var byStatus map[string][]string
			require.NoError(t, json.Unmarshal(b, &byStatus))
			for status, codes := range byStatus {
				for _, code := range codes {
					if platform[code] {
						continue
					}
					c, ok := errcode.Lookup(code)
					if assert.True(t, ok, "%s %s names %s, which Appendix A lacks", m, p, code) {
						assert.Equal(t, status, itoa(c.Status()), "%s %s lists %s under the wrong status", m, p, code)
					}
				}
			}
		}
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
