package commercial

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

// serveRefusals sends each request through the real router of a phase 2 build as a Tender Admin, over routes whose
// services are absent.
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

func TestPathIDsAnswerTheNotFoundCodeOfTheMalformedID(t *testing.T) {
	item := "/api/v1/tenders/" + uuid.NewString() + "/compliance-items/x"
	serveRefusals(t, []refusal{
		{name: "a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/compliance-items", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a malformed item", method: http.MethodGet, path: item, status: 404, code: "COMPLIANCE_ITEM_NOT_FOUND"},
	})
}

func TestNoRouteNeedsFreshAuthentication(t *testing.T) {
	for _, rt := range Routes(Services{}).User {
		assert.False(t, rt.FreshAuth, "%s %s (§12.8 rule 1 names decisions and approvals only)", rt.Method, rt.Path)
	}
}
