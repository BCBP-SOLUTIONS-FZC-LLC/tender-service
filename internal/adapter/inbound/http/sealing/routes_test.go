package sealing

import (
	"context"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

func TestRoutesAreDeployedSpecOperations(t *testing.T) {
	routes := Routes(Services{})
	r, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "dev", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: routes,
	})
	require.NoError(t, err, "every route is an operation of api/openapi.yaml")
	registered := map[string]bool{}
	for _, rt := range r.Routes() {
		registered[rt.Method+" "+rt.Path] = true
	}
	for _, rt := range routes.User {
		assert.Equal(t, rt.Phase <= config.DeployedPhase, registered[rt.Method+" "+web.UserPrefix+rt.Path], rt.Path)
	}
}

func TestFreshAuthenticationRoutes(t *testing.T) {
	for _, rt := range Routes(Services{}).User {
		want := rt.Method == "POST" && (rt.Path == "/tenders/:tender_id/decisions" || rt.Path == "/tenders/:tender_id/decisions/:decision_id/approvals" ||
			rt.Path == "/tenders/:tender_id/deliverables/:deliverable_id/approval")
		assert.Equal(t, want, rt.FreshAuth, "%s %s (§12.8 rule 1)", rt.Method, rt.Path)
	}
}
