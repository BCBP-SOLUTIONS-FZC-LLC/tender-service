package lifecycle

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func TestFailureRouteRefusals(t *testing.T) {
	failure := uuid.NewString()
	key := []string{"Idempotency-Key", "k1"}
	var rows []refusal
	for _, action := range []string{"replay", "dismiss"} {
		rows = append(rows,
			refusal{name: "a " + action + " of a malformed failure", method: http.MethodPost, path: "/api/v1/terminal-failures/x/" + action, body: `{}`,
				status: 404, code: "TERMINAL_FAILURE_NOT_FOUND", headers: key},
			refusal{name: "a " + action + " with a body that is not JSON", method: http.MethodPost, path: "/api/v1/terminal-failures/" + failure + "/" + action, body: "x",
				status: 415, code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
			refusal{name: "a " + action + " without a key", method: http.MethodPost, path: "/api/v1/terminal-failures/" + failure + "/" + action, body: `{}`,
				status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
			refusal{name: "a " + action + " with an unknown field", method: http.MethodPost, path: "/api/v1/terminal-failures/" + failure + "/" + action, body: `{"extra":1}`,
				status: 400, code: "VALIDATION_FAILED", field: "extra", headers: key},
		)
	}
	serveRefusals(t, rows)
}

func TestFailureListAnswersAStoreFailureAsAServerError(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := lifecyclemocks.NewMockFailureStore(ctrl)
	store.EXPECT().Failures(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("database down"))
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Failures: svclc.NewFailures(svclc.NewAccess(nil, nil, lifecyclemocks.NewMockStore(ctrl)), store, nil, nil, nil)}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/terminal-failures", nil)
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tender_admin")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
}
