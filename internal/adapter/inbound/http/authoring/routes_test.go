package authoring

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

// builtPhase is the latest release phase the module's routes belong to.
const builtPhase = 2

func TestRoutesAreDeployedSpecOperations(t *testing.T) {
	routes := Routes(Services{})
	for _, phase := range []int{config.DeployedPhase, builtPhase} {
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
		for _, rt := range routes.User {
			assert.Equal(t, rt.Phase <= phase, registered[rt.Method+" "+web.UserPrefix+rt.Path], "phase %d: %s", phase, rt.Path)
		}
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

// notFound is the code a malformed id of each path parameter answers (LLD §5.2.3).
var notFound = map[string]string{
	"tender_id": "TENDER_NOT_FOUND", "deliverable_id": "DELIVERABLE_NOT_FOUND", "section_id": "SECTION_NOT_FOUND",
	"version_id": "CONTENT_VERSION_NOT_FOUND", "gap_id": "GAP_NOT_FOUND", "clarification_id": "CLARIFICATION_NOT_FOUND",
	"run_id": "AUTOMATION_RUN_NOT_FOUND", "comment_id": "COMMENT_NOT_FOUND", "question_id": "PARTICIPATION_QUESTION_NOT_FOUND",
}

var (
	jsonKey = []string{"Idempotency-Key", "k1"}
	text    = []string{"Content-Type", "text/plain"}
)

// at fills the path parameters of a route template with fresh ids, except the named one, which is malformed.
func at(template, malformed string) string {
	path := "/api/v1" + template
	for name := range notFound {
		value := uuid.NewString()
		if name == malformed {
			value = "x"
		}
		path = strings.ReplaceAll(path, "{"+name+"}", value)
	}
	return path
}

// family lists the refusals every route of a template shares: each path id malformed, a body that is not JSON, a body
// naming an unknown field and, for a command, a missing Idempotency-Key.
func family(method, template string, body, keyed bool) []refusal {
	var rows []refusal
	for name, code := range notFound {
		if !strings.Contains(template, "{"+name+"}") {
			continue
		}
		rows = append(rows, refusal{name: method + " " + template + " with a malformed " + name, method: method, path: at(template, name),
			body: `{}`, status: http.StatusNotFound, code: code, headers: jsonKey})
	}
	if !body {
		return rows
	}
	rows = append(rows, refusal{name: method + " " + template + " with a body that is not JSON", method: method, path: at(template, ""), body: `x`,
		status: http.StatusUnsupportedMediaType, code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		refusal{name: method + " " + template + " with an unknown field", method: method, path: at(template, ""), body: `{"unexpected":1}`,
			status: http.StatusBadRequest, code: "VALIDATION_FAILED", field: "unexpected", headers: jsonKey})
	if keyed {
		rows = append(rows, refusal{name: method + " " + template + " without a key", method: method, path: at(template, ""), body: `{}`,
			status: http.StatusBadRequest, code: "IDEMPOTENCY_KEY_REQUIRED"})
	}
	return rows
}

// serveRefusals sends each request through the real router as a Tender Admin, over routes whose services are absent.
func serveRefusals(t *testing.T, rows []refusal) {
	t.Helper()
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: builtPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{}),
	})
	require.NoError(t, err)
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			req := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
			req.Header.Set("x-tenant-id", uuid.NewString())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", "tender_admin")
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

// invalid is a refusal of a GET or an explicit body that answers 400 VALIDATION_FAILED naming the field.
func invalid(name, method, template, query, body, field string, headers ...string) refusal {
	return refusal{name: name, method: method, path: at(template, "") + query, body: body, status: http.StatusBadRequest, code: "VALIDATION_FAILED",
		field: field, headers: headers}
}

// badCursor is a refusal of a list whose cursor is not one the route issued.
func badCursor(template string) refusal {
	return refusal{name: "GET " + template + " with a cursor the route never issued", method: http.MethodGet, path: at(template, "") + "?cursor=@@",
		status: http.StatusBadRequest, code: "INVALID_CURSOR"}
}
