package documents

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
	doc, err := openapi3.NewLoader().LoadFromData(apispec.OpenAPI)
	require.NoError(t, err)
	for _, rt := range routes.User {
		assert.True(t, registered[rt.Method+" "+web.UserPrefix+rt.Path], rt.Path)
		method, path, _ := strings.Cut(web.SpecOperation(web.UserPrefix, rt), " ")
		fresh, _ := doc.Paths.Find(path).GetOperation(method).Extensions["x-fresh-auth"].(bool)
		assert.Equal(t, fresh, rt.FreshAuth, path)
	}
}

func TestBatchAndFileValidation(t *testing.T) {
	ok := "a.pdf"
	size := int64(10)
	mt := "application/pdf"
	hash := strings.Repeat("a", 64)
	_, bad := uploadJSON{Name: &ok, SizeBytes: &size, MediaType: &mt, SHA256: &hash}.upload("", false)
	assert.Empty(t, bad)
	upper := strings.Repeat("A", 64)
	zero := int64(0)
	_, bad = uploadJSON{Name: &ok, SizeBytes: &zero, MediaType: &ok, SHA256: &upper}.upload("files[0].", true)
	fields := map[string]bool{}
	for _, fe := range bad {
		fields[fe.Field] = true
	}
	assert.Equal(t, map[string]bool{"files[0].client_file_id": true, "files[0].size_bytes": true, "files[0].media_type": true, "files[0].sha256": true}, fields)
}
