//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// harnessClock is the instant the router's fresh-authentication check reads and the x-auth-time every harness request
// carries, so a request is always fresh and no test depends on the host's clock (LLD §12.5).
var harnessClock = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// httpAPI is the real router of internal/adapter/inbound/http over one module's real services. A call goes through
// the identity chain, the platform middleware and the handler, as a request through the service does.
type httpAPI struct {
	t      *testing.T
	router *gin.Engine
}

func newHTTPAPI(t *testing.T, routes ...web.Routes) *httpAPI {
	t.Helper()
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, RequestDeadline: time.Minute, FreshAuthMaxAge: time.Hour,
		Now: func() time.Time { return harnessClock }, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: web.Join(routes...),
	})
	require.NoError(t, err)
	return &httpAPI{t: t, router: router}
}

// apiResponse is what a call answered.
type apiResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

// Code is the error code of an RFC 9457 problem, empty for a success.
func (r *apiResponse) Code() string {
	var p map[string]any
	_ = json.Unmarshal(r.Body, &p)
	s, _ := p["errorCode"].(string)
	return s
}

// JSON decodes the body as an object.
func (r *apiResponse) JSON(t *testing.T) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(r.Body, &out), "body: %s", r.Body)
	return out
}

// Items decodes the "items" list of a page.
func (r *apiResponse) Items(t *testing.T) []map[string]any {
	t.Helper()
	raw, _ := r.JSON(t)["items"].([]any)
	out := make([]map[string]any, len(raw))
	for i, it := range raw {
		out[i], _ = it.(map[string]any)
	}
	return out
}

// Next is the next_cursor of a page, empty on the last page.
func (r *apiResponse) Next(t *testing.T) string {
	t.Helper()
	s, _ := r.JSON(t)["next_cursor"].(string)
	return s
}

// lastPage fails the test unless the page answers next_cursor as JSON null (§5.1).
func (r *apiResponse) lastPage(t *testing.T) {
	t.Helper()
	body := r.JSON(t)
	require.Contains(t, body, "next_cursor")
	assert.Nil(t, body["next_cursor"], "the last page answers a null next_cursor, not an empty string")
}

// ok fails the test unless the call answered the status, and reports the body when it did not.
func (r *apiResponse) ok(t *testing.T, status int) *apiResponse {
	t.Helper()
	require.Equal(t, status, r.Status, "body: %s", r.Body)
	return r
}

// refused fails the test unless the call answered the status with the error code.
func (r *apiResponse) refused(t *testing.T, status int, code string) {
	t.Helper()
	require.Equal(t, status, r.Status, "body: %s", r.Body)
	assert.Equal(t, code, r.Code(), "body: %s", r.Body)
}

// userHeaders is the identity a gateway sets for a person.
func userHeaders(id identity.Identity) http.Header {
	h := http.Header{}
	h.Set("x-tenant-id", id.TenantID.String())
	h.Set("x-user-id", id.UserID.String())
	if len(id.Roles) > 0 {
		h.Set("x-tenant-roles", strings.Join(id.Roles, ","))
	}
	var deps []string
	for d, l := range id.Departments {
		deps = append(deps, d.String()+":"+l.String())
	}
	if len(deps) > 0 {
		slices.Sort(deps)
		h.Set("x-departments", strings.Join(deps, ","))
	}
	if len(id.FeatureFlags) > 0 {
		h.Set("x-feature-flags", strings.Join(id.FeatureFlags, ","))
	}
	h.Set("x-auth-time", harnessClock.Format(time.RFC3339))
	return h
}

// do sends a request as the person. A nil body sends none; a string or []byte is sent as written; anything else is
// sent as JSON. The pairs after the body are extra headers, such as "Idempotency-Key", "k1".
func (a *httpAPI) do(id identity.Identity, method, path string, body any, pairs ...string) *apiResponse {
	a.t.Helper()
	return a.send(userHeaders(id), method, path, body, pairs...)
}

// send sends a request with the headers as given, for a caller that is not a person.
func (a *httpAPI) send(h http.Header, method, path string, body any, pairs ...string) *apiResponse {
	a.t.Helper()
	var raw []byte
	switch b := body.(type) {
	case nil:
	case string:
		raw = []byte(b)
	case []byte:
		raw = b
	default:
		var err error
		raw, err = json.Marshal(b)
		require.NoError(a.t, err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	for k, v := range h {
		req.Header[k] = v
	}
	if (body != nil || (method != http.MethodGet && method != http.MethodHead)) && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		req.Header.Set(pairs[i], pairs[i+1])
	}
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, req)
	return &apiResponse{Status: w.Code, Header: w.Header(), Body: w.Body.Bytes()}
}

// keyed sends a command with a fresh Idempotency-Key, so no two tests share a key.
func (a *httpAPI) keyed(id identity.Identity, method, path string, body any) *apiResponse {
	a.t.Helper()
	return a.do(id, method, path, body, "Idempotency-Key", uuid.NewString())
}
