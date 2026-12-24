package sealing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
)

func TestRoutesAreDeployedSpecOperations(t *testing.T) {
	routes := Routes(Services{})
	for _, phase := range []int{1, 2} {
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

func TestFreshAuthenticationRoutes(t *testing.T) {
	for _, rt := range Routes(Services{}).User {
		want := rt.Method == "POST" && (rt.Path == "/tenders/:tender_id/decisions" || rt.Path == "/tenders/:tender_id/decisions/:decision_id/approvals" ||
			rt.Path == "/tenders/:tender_id/deliverables/:deliverable_id/approval")
		assert.Equal(t, want, rt.FreshAuth, "%s %s (§12.8 rule 1)", rt.Method, rt.Path)
	}
}

// The decision, artifact and submission services hold their keys for the sealing deadline, so every command they serve
// ends within it.
func TestEveryCommandOfADecisionArtifactOrSubmissionRunsUnderTheSealingDeadline(t *testing.T) {
	const request, sealing = 24 * time.Hour, time.Hour
	routes := Routes(Services{})
	var left time.Duration
	for i := range routes.User {
		routes.User[i].Handlers = []gin.HandlerFunc{func(c *gin.Context) {
			if deadline, ok := c.Request.Context().Deadline(); ok {
				left = time.Until(deadline)
			}
			c.Status(http.StatusNoContent)
		}}
	}
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		RequestDeadline: request, SealingDeadline: sealing,
		Routes: routes, FreshAuthMaxAge: time.Hour, Now: func() time.Time { return freshAt },
	})
	require.NoError(t, err)
	commands := 0
	for _, rt := range routes.User {
		parts := strings.Split(web.UserPrefix+rt.Path, "/")
		for i, p := range parts {
			if strings.HasPrefix(p, ":") {
				parts[i] = uuid.NewString()
			}
		}
		req := httptest.NewRequest(rt.Method, strings.Join(parts, "/"), nil)
		req.Header.Set("x-tenant-id", uuid.NewString())
		req.Header.Set("x-user-id", uuid.NewString())
		req.Header.Set("x-auth-time", freshAt.Format(time.RFC3339))
		left = 0
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusNoContent, w.Code, "%s %s: %s", rt.Method, rt.Path, w.Body.String())

		if rt.Method == http.MethodPost && !strings.Contains(rt.Path, "/counterparty-responses") && !strings.Contains(rt.Path, "/risk-profile") {
			commands++
			assert.LessOrEqual(t, left, sealing, "%s %s runs under the sealing deadline", rt.Method, rt.Path)
		} else {
			assert.Greater(t, left, sealing, "%s %s keeps the request deadline", rt.Method, rt.Path)
		}
	}
	assert.Equal(t, 8, commands, "decision, cancel, approval, render, Deliverable approval, Submission, correction and Package issue")
}

// refusal is one request the module's routes answer with an error before any service is called.
type refusal struct {
	name, method, path, body string
	status                   int
	code                     string
	field                    string
	headers                  []string
}

// freshAt is the instant of the router's clock and of the x-auth-time of every refusal request.
var freshAt = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// serveRefusals sends each request through the real router as a Tender Admin, over routes whose services are absent.
func serveRefusals(t *testing.T, rows []refusal) {
	t.Helper()
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{}), FreshAuthMaxAge: time.Hour, Now: func() time.Time { return freshAt },
	})
	require.NoError(t, err)
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			req := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
			req.Header.Set("x-tenant-id", uuid.NewString())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", "tender_admin")
			req.Header.Set("x-auth-time", freshAt.Format(time.RFC3339))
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
