package lifecycle

import (
	"context"
	"strings"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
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
	for prefix, list := range map[string][]web.Route{web.UserPrefix: routes.User, web.InternalPrefix: routes.Internal} {
		for _, rt := range list {
			assert.Contains(t, []int{1, 2, 3}, rt.Phase, "%s %s", rt.Method, rt.Path)
			key := rt.Method + " " + prefix + rt.Path
			assert.Equal(t, rt.Phase <= config.DeployedPhase, registered[key], key)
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
