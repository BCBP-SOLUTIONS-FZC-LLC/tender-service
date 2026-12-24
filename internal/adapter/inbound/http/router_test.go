package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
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

func TestHealthzHead_ApiRouter_ReturnsOKWithNoBody(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		db   Pinger
		want int
	}{
		{name: "database down does not matter", db: downPing(), want: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(newTestRouter(t, tc.db, Routes{}, nil))
			defer srv.Close()
			resp, err := srv.Client().Head(srv.URL + "/healthz")
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, tc.want, resp.StatusCode)
			assert.Empty(t, body, "a HEAD response carries no body")
		})
	}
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
	var budget time.Duration
	slow := PingFunc(func(ctx context.Context) error {
		if d, ok := ctx.Deadline(); ok {
			budget = time.Until(d)
		}
		<-ctx.Done()
		return ctx.Err()
	})
	r := newTestRouter(t, slow, Routes{}, nil)
	assert.Equal(t, http.StatusServiceUnavailable, serve(r, http.MethodGet, "/readyz").Code)
	assert.Positive(t, budget, "the database ping runs under a deadline")
	assert.LessOrEqual(t, budget, readyTimeout, "the deadline is the readiness timeout, not the request deadline")
}

func TestReadyzHead_DatabaseState_ReturnsStatusWithNoBody(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		db   Pinger
		want int
	}{
		{name: "database ok", db: okPing(), want: http.StatusOK},
		{name: "database down", db: downPing(), want: http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(newTestRouter(t, tc.db, Routes{}, nil))
			defer srv.Close()
			resp, err := srv.Client().Head(srv.URL + "/readyz")
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, tc.want, resp.StatusCode)
			assert.Empty(t, body, "a HEAD response carries no body")
		})
	}
}

func TestRestoreHoldRefusesEveryRouteButTheProbes(t *testing.T) {
	reached := 0
	ok := func(c *gin.Context) { reached++; c.Status(http.StatusNoContent) }
	routes := Routes{
		User:     []Route{{Method: http.MethodGet, Path: "/tenders", Phase: 1, Handlers: []gin.HandlerFunc{ok}}},
		Internal: []Route{{Method: http.MethodGet, Path: "/tenants/:tenant_id/tenders/:tender_id/exists", Phase: 1, Callers: []string{"a/b"}, Handlers: []gin.HandlerFunc{ok}}},
	}
	build := func(hold bool) *gin.Engine {
		r, err := NewRouter(Config{Gin: ginConfig(), AppEnv: "dev", DeployedPhase: 1, DB: okPing(), Routes: routes, RestoreHold: hold})
		require.NoError(t, err)
		return r
	}
	userPath := UserPrefix + "/tenders"
	internalPath := InternalPrefix + "/tenants/" + uuid.NewString() + "/tenders/" + uuid.NewString() + "/exists"

	held := build(true)
	for _, path := range []string{userPath, internalPath} {
		w := serve(held, http.MethodGet, path)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code, path)
		assert.NotEmpty(t, w.Header().Get("Retry-After"), "the caller is told to try again")
		var body map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, "SERVICE_RESTORING", body["errorCode"], path)
	}
	assert.Zero(t, reached, "no handler runs under the hold")
	assert.Equal(t, http.StatusOK, serve(held, http.MethodGet, "/healthz").Code)
	assert.Equal(t, http.StatusOK, serve(held, http.MethodGet, "/readyz").Code, "readiness stays true under the hold (§17.2 rule 7)")

	free := build(false)
	assert.NotEqual(t, http.StatusServiceUnavailable, serve(free, http.MethodGet, userPath).Code, "without the hold the route is served by its chain")
}

func TestACrossTenantInternalRouteIsServedWithoutATenant(t *testing.T) {
	const principal = "cluster.local/ns/company-records/sa/company-records"
	served := 0
	ok := func(c *gin.Context) { served++; c.Status(http.StatusNoContent) }
	routes := Routes{Internal: []Route{
		{Method: http.MethodGet, Path: "/key-destructions", Phase: 2, CrossTenant: true, Callers: []string{principal}, Handlers: []gin.HandlerFunc{ok}},
	}}
	r, err := NewRouter(Config{Gin: ginConfig(), AppEnv: "dev", DeployedPhase: 2, DB: okPing(), Routes: routes})
	require.NoError(t, err)
	call := func(headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, InternalPrefix+"/key-destructions", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	system := map[string]string{
		"x-user-id": "iam-system", "x-tenant-roles": "iam-system", "x-forwarded-client-cert": "URI=spiffe://" + principal,
	}
	assert.Equal(t, http.StatusNoContent, call(system).Code, "the route has no tenant, so x-tenant-id is not required (§5.2.1.12.8)")
	assert.Equal(t, 1, served)
	w := call(map[string]string{"x-tenant-roles": "iam-system", "x-forwarded-client-cert": "URI=spiffe://" + principal})
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Contains(t, w.Body.String(), "IDENTITY_MISSING", "the system caller is still required")
}

func TestUnknownRouteIsAProblem(t *testing.T) {
	r := newTestRouter(t, okPing(), Routes{}, nil)
	w := serve(r, http.MethodGet, "/api/v1/nowhere")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, "application/problem+json", w.Header().Get("Content-Type"))

	assert.Equal(t, http.StatusMethodNotAllowed, serve(r, http.MethodPost, "/healthz").Code, "a known path with another method")
	assert.Equal(t, http.StatusNotFound, serve(r, http.MethodGet, "/healthz/").Code, "a trailing slash is not redirected")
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

func TestWorkerRouterAnswersHeadOnTheProbePathsWithNotFound(t *testing.T) {
	r := NewWorkerRouter(Config{Gin: ginConfig(), AppEnv: "dev", DB: okPing()}, nil, time.Minute)
	for _, path := range []string{"/healthz", "/readyz"} {
		assert.Equal(t, http.StatusNotFound, serve(r, http.MethodHead, path).Code, "the worker's probes are GET only, %s", path)
		assert.Equal(t, http.StatusOK, serve(r, http.MethodGet, path).Code)
	}
}

func TestMetricsHandler(t *testing.T) {
	_ = newTestRouter(t, okPing(), Routes{}, nil)
	assert.Equal(t, http.StatusOK, serve(MetricsHandler(), http.MethodGet, "/metrics").Code)
}

func TestNewRouter_MetricsPath_Returns404(t *testing.T) {
	cases := []struct {
		name   string
		router http.Handler
		path   string
		want   int
	}{
		{name: "api router has no metrics route", router: newTestRouter(t, okPing(), Routes{}, nil), path: "/metrics", want: http.StatusNotFound},
		{name: "metrics listener serves only metrics", router: MetricsHandler(), path: "/healthz", want: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, serve(tc.router, http.MethodGet, tc.path).Code)
		})
	}
}

type beat struct {
	name string
	last time.Time
}

func (b beat) Name() string        { return b.name }
func (b beat) LastTick() time.Time { return b.last }

func TestRegisterSkipsLaterPhaseAndRefusesUnknownRoute(t *testing.T) {
	ok := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	build := func(deployed int, routes ...Route) (*gin.Engine, error) {
		return NewRouter(Config{Gin: ginConfig(), AppEnv: "dev", DeployedPhase: deployed, DB: okPing(), Routes: Routes{User: routes}})
	}
	tenders := Route{Method: http.MethodGet, Path: "/tenders", Phase: 1, Handlers: []gin.HandlerFunc{ok}}

	_, err := build(1, tenders, Route{Method: http.MethodGet, Path: "/packages", Phase: 1, Handlers: []gin.HandlerFunc{ok}})
	require.ErrorContains(t, err, "GET /api/v1/packages is not an operation")

	noPhase := tenders
	noPhase.Phase = 0
	_, err = build(1, noPhase)
	require.ErrorContains(t, err, "names no release phase")

	later := tenders
	later.Phase = 2
	r, err := build(1, later)
	require.NoError(t, err)
	assert.Empty(t, appRoutes(r), "a phase 2 route is absent from a phase 1 build")

	r, err = build(2, later)
	require.NoError(t, err)
	assert.Equal(t, []string{"GET /api/v1/tenders"}, appRoutes(r))
}

// A local or dev process prints its routes, which the Schemathesis run reads; the others run in release mode.
func TestOnlyALocalOrDevProcessRunsGinInDebugMode(t *testing.T) {
	for env, debug := range map[string]bool{"local": true, "dev": true, "staging": false, "prod": false, "": false} {
		assert.Equal(t, debug, ginDebug(env), env)
	}
}

func TestRoutersRefuseAnInternalRouteOutsideTheSpecAndRunInProductionMode(t *testing.T) {
	ok := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	stray := Route{Method: http.MethodGet, Path: "/tenants/:tenant_id/packages", Phase: 1, Callers: []string{"a/b"}, Handlers: []gin.HandlerFunc{ok}}
	_, err := NewRouter(Config{Gin: ginConfig(), AppEnv: "prod", DeployedPhase: 1, DB: okPing(), Routes: Routes{Internal: []Route{stray}}})
	require.ErrorContains(t, err, "GET /api/v1/internal/tenants/{tenant_id}/packages is not an operation")

	r, err := NewRouter(Config{Gin: ginConfig(), AppEnv: "prod", DeployedPhase: 1, DB: okPing()})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, serve(r, http.MethodGet, "/healthz").Code)
	worker := NewWorkerRouter(Config{Gin: ginConfig(), AppEnv: "prod", DB: okPing()}, nil, time.Minute)
	assert.Equal(t, http.StatusOK, serve(worker, http.MethodGet, "/healthz").Code)
}

func specOpWith(t *testing.T, prefix string, keep func(*openapi3.Operation) bool) (method, ginPath string) {
	t.Helper()
	doc := specDoc(t)
	paths := doc.Paths.InMatchingOrder()
	sort.Strings(paths)
	for _, p := range paths {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			if op := doc.Paths.Find(p).GetOperation(m); op != nil && keep(op) {
				return m, ginPathOf(m + " " + p)
			}
		}
	}
	t.Fatalf("no operation under %s matches", prefix)
	return "", ""
}

func freshAuth(op *openapi3.Operation) bool {
	v, _ := op.Extensions["x-fresh-auth"].(bool)
	return v
}

// eventCounter records the security events the router counts.
type eventCounter struct {
	port.NopMetrics
	events []string
}

func (s *eventCounter) SecurityEvent(event string) { s.events = append(s.events, event) }

func TestRouteChainsApplyIdentityChecks(t *testing.T) {
	ok := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	fm, fresh := specOpWith(t, UserPrefix+"/", freshAuth)
	im, internal := specOpWith(t, InternalPrefix+"/tenants/{tenant_id}", func(*openapi3.Operation) bool { return true })
	const principal = "cluster.local/ns/delegation/sa/delegation"
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	counted := &eventCounter{}
	r, err := NewRouter(Config{
		Gin: ginConfig(), AppEnv: "dev", DeployedPhase: 1, DB: okPing(), Metrics: counted,
		FreshAuthMaxAge: 15 * time.Minute, Now: func() time.Time { return now },
		Routes: Routes{
			User:     []Route{{Method: fm, Path: strings.TrimPrefix(fresh, UserPrefix), Phase: 1, FreshAuth: true, Handlers: []gin.HandlerFunc{ok}}},
			Internal: []Route{{Method: im, Path: strings.TrimPrefix(internal, InternalPrefix), Phase: 1, Callers: []string{principal}, Handlers: []gin.HandlerFunc{ok}}},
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
		// event is the security event the refusal counts, if any (§12.16 rule 9).
		event string
	}{
		{name: "user route without identity", method: fm, path: freshPath, status: 401, code: "IDENTITY_MISSING"},
		{name: "fresh route without x-auth-time", method: fm, path: freshPath, headers: map[string]string{headerTenantID: tenant, headerUserID: user}, status: 401, code: "FRESH_AUTHENTICATION_REQUIRED", event: "fresh_auth_refused"},
		{name: "fresh route with a recent x-auth-time", method: fm, path: freshPath, headers: map[string]string{headerTenantID: tenant, headerUserID: user, headerAuthTime: "2026-12-03T11:59:00Z"}, status: 204},
		{name: "internal route from another caller", method: im, path: internalPath, headers: map[string]string{headerTenantID: tenant, headerUserID: "iam-system", headerTenantRoles: "iam-system", headerClientCert: "URI=spiffe://x/y"}, status: 403, code: "CALLER_NOT_ADMITTED", event: "caller_not_admitted"},
		{name: "internal route for another tenant than the header's", method: im, path: internalPath, headers: map[string]string{headerTenantID: uuid.NewString(), headerUserID: "iam-system", headerTenantRoles: "iam-system", headerClientCert: "URI=spiffe://" + principal}, status: 403, code: "TENANT_PATH_MISMATCH", event: "tenancy_violation"},
		{name: "internal route from its caller", method: im, path: internalPath, headers: map[string]string{headerTenantID: tenant, headerUserID: "iam-system", headerTenantRoles: "iam-system", headerClientCert: "URI=spiffe://" + principal}, status: 204},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			counted.events = nil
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
			if tt.event == "" {
				assert.Empty(t, counted.events)
			} else {
				assert.Equal(t, []string{tt.event}, counted.events)
			}
		})
	}
}

// TestPublicRoutesNeedNoIdentityWhileUserRoutesStillRefuseWithout checks the Public chain beside the User chain: the holder of a
// link sends no identity headers and reaches the handler, and a User route in the same router still refuses without them
// (§5.2.1.14.3).
func TestPublicRoutesNeedNoIdentityWhileUserRoutesStillRefuseWithout(t *testing.T) {
	reached := 0
	ok := func(c *gin.Context) { reached++; c.Status(http.StatusNoContent) }
	pm, public := specOpWith(t, PublicPrefix+"/", func(*openapi3.Operation) bool { return true })
	um, user := specOpWith(t, UserPrefix+"/", func(op *openapi3.Operation) bool { return !freshAuth(op) })
	r, err := NewRouter(Config{
		Gin: ginConfig(), AppEnv: "dev", DeployedPhase: 99, DB: okPing(),
		Routes: Routes{
			Public: []Route{{Method: pm, Path: strings.TrimPrefix(public, PublicPrefix), Phase: 1, Handlers: []gin.HandlerFunc{ok}}},
			User:   []Route{{Method: um, Path: strings.TrimPrefix(user, UserPrefix), Phase: 1, Handlers: []gin.HandlerFunc{ok}}},
		},
	})
	require.NoError(t, err)
	fill := strings.NewReplacer(":export_id", uuid.NewString(), ":part_name", "part-0001.zip", ":tender_id", uuid.NewString(), ":deliverable_id", uuid.NewString(),
		":decision_id", uuid.NewString(), ":slot_id", uuid.NewString(), ":section_id", uuid.NewString(), ":document_id", uuid.NewString(), ":version_id", uuid.NewString())

	got := serve(r, pm, fill.Replace(public))
	assert.Equal(t, http.StatusNoContent, got.Code, got.Body.String())
	assert.Equal(t, 1, reached, "the public handler ran with no identity header")

	refused := serve(r, um, fill.Replace(user))
	assert.Equal(t, http.StatusUnauthorized, refused.Code, refused.Body.String())
	assert.Contains(t, refused.Body.String(), `"errorCode":"IDENTITY_MISSING"`)
	assert.Equal(t, 1, reached, "the identity route's handler did not run")
}

func TestSixRoutesNeedFreshAuthentication(t *testing.T) {
	marked := 0
	for _, item := range specDoc(t).Paths.Map() {
		for _, op := range item.Operations() {
			if freshAuth(op) {
				marked++
			}
		}
	}
	assert.Equal(t, 6, marked, "§12.8 rule 1")
}

func TestASealingRouteRunsUnderTheSealingDeadline(t *testing.T) {
	const request, sealing = 24 * time.Hour, time.Hour
	var left time.Duration
	record := func(c *gin.Context) {
		if deadline, ok := c.Request.Context().Deadline(); ok {
			left = time.Until(deadline)
		}
		c.Status(http.StatusNoContent)
	}
	r, err := NewRouter(Config{
		Gin: ginConfig(), AppEnv: "dev", DeployedPhase: config.DeployedPhase, DB: okPing(),
		RequestDeadline: request, SealingDeadline: sealing,
		Routes: Routes{User: []Route{
			{Method: http.MethodGet, Path: "/tenders", Phase: 1, Handlers: []gin.HandlerFunc{record}},
			{Method: http.MethodPost, Path: "/tenders/:tender_id/decisions", Phase: 1, Sealing: true, Handlers: []gin.HandlerFunc{record}},
		}},
	})
	require.NoError(t, err)
	call := func(method, path string) time.Duration {
		left = 0
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("x-tenant-id", uuid.NewString())
		req.Header.Set("x-user-id", uuid.NewString())
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
		return left
	}

	got := call(http.MethodPost, "/api/v1/tenders/"+uuid.NewString()+"/decisions")
	assert.Positive(t, got)
	assert.LessOrEqual(t, got, sealing, "§10.3 rule 5")
	assert.Greater(t, call(http.MethodGet, "/api/v1/tenders"), sealing, "an ordinary route keeps the request deadline")
}

func TestJoinPath(t *testing.T) {
	assert.Equal(t, "/api/v1", joinPath("/api/v1", ""))
	assert.Equal(t, "/x", joinPath("/", "/x"))
	assert.Equal(t, "/a/x", joinPath("/a/", "/x"))
	assert.Equal(t, "/a/x", joinPath("/a", "/x"))
	assert.Equal(t, "/x", groupPath(gin.New(), "/x"))
}

// --- Contract parity (LLD §17.5 rule 4) ---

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
