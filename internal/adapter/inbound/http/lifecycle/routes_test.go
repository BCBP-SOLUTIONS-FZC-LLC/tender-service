package lifecycle

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

func TestRoutesAreDeployedSpecOperations(t *testing.T) {
	routes := Routes(Services{})
	for _, phase := range []int{1, config.DeployedPhase} {
		r, err := web.NewRouter(web.Config{
			Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
			AppEnv: "dev", DeployedPhase: phase, DB: web.PingFunc(func(context.Context) error { return nil }),
			Routes: routes,
		})
		require.NoError(t, err, "every route is an operation of api/openapi.yaml")
		registered := map[string]bool{}
		for _, rt := range r.Routes() {
			registered[rt.Method+" "+rt.Path] = true
		}
		for prefix, list := range map[string][]web.Route{web.UserPrefix: routes.User, web.InternalPrefix: routes.Internal} {
			for _, rt := range list {
				assert.Contains(t, []int{1, 2, 3}, rt.Phase, "%s %s", rt.Method, rt.Path)
				key := rt.Method + " " + prefix + rt.Path
				assert.Equal(t, rt.Phase <= phase, registered[key], "phase %d: %s", phase, key)
			}
		}
	}
}

func TestFreshAuthMatchesSpec(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromData(apispec.OpenAPI)
	require.NoError(t, err)
	for _, rt := range Routes(Services{}).User {
		method, path, _ := strings.Cut(web.SpecOperation(web.UserPrefix, rt), " ")
		op := doc.Paths.Find(path).GetOperation(method)
		require.NotNil(t, op, path)
		fresh, _ := op.Extensions["x-fresh-auth"].(bool)
		assert.Equal(t, fresh, rt.FreshAuth, "%s %s", method, path)
	}
}

// refusal is one request the module's routes answer with an error before any service is called.
type refusal struct {
	name, method, path, body string
	status                   int
	code                     string
	field                    string
	headers                  []string
}

var refusalClock = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// serveRefusals sends each request through the real router as a Tender Admin with a fresh sign-in, over routes whose
// services are absent.
func serveRefusals(t *testing.T, rows []refusal) {
	t.Helper()
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		FreshAuthMaxAge: time.Hour, Now: func() time.Time { return refusalClock },
		Routes: Routes(Services{}),
	})
	require.NoError(t, err)
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			req := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
			req.Header.Set("x-tenant-id", uuid.NewString())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", "tender_admin")
			req.Header.Set("x-auth-time", refusalClock.Format(time.RFC3339))
			req.Header.Set("Content-Type", "application/json")
			for i := 0; i+1 < len(r.headers); i += 2 {
				req.Header.Set(r.headers[i], r.headers[i+1])
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, r.status, w.Code, w.Body.String())
			var problem map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, r.code, problem["errorCode"])
			if r.field != "" {
				assert.Contains(t, w.Body.String(), r.field)
			}
		})
	}
}

// pathRefusals are the rows every route with a Tender in its path has: a malformed id, a body that is not JSON and a
// body with a field the request does not know. The template takes the Tender id where %s stands.
func pathRefusals(name, method, template string, needsKey bool, valid string) []refusal {
	key := []string{"Idempotency-Key", "k1"}
	if !needsKey {
		key = nil
	}
	return []refusal{
		{name: name + " on a malformed Tender", method: method, path: strings.Replace(template, "%s", "x", 1), body: valid,
			status: http.StatusNotFound, code: "TENDER_NOT_FOUND", headers: key},
		{name: name + " with a body that is not JSON", method: method, path: strings.Replace(template, "%s", uuid.NewString(), 1), body: "x",
			status: http.StatusUnsupportedMediaType, code: "UNSUPPORTED_MEDIA_TYPE", headers: append([]string{"Content-Type", "text/plain"}, key...)},
		{name: name + " with an unknown field", method: method, path: strings.Replace(template, "%s", uuid.NewString(), 1), body: `{"extra":1}`,
			status: http.StatusBadRequest, code: "VALIDATION_FAILED", field: "extra", headers: key},
	}
}
