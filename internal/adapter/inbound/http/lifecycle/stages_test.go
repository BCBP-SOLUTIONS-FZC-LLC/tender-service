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
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

func TestSplitOverrides(t *testing.T) {
	id := uuid.New()
	good, bad := splitOverrides(map[string]string{"B/node": "x", "A/node": id.String(), "C/node": "", "D/node": id.String()})
	assert.Equal(t, map[string]uuid.UUID{"A/node": id, "D/node": id}, good)
	assert.Equal(t, []string{"B/node", "C/node"}, bad, "sorted, so the answer names the same node on every call")
	good, bad = splitOverrides(nil)
	assert.Empty(t, good)
	assert.Empty(t, bad)
}

func TestStageRouteRefusals(t *testing.T) {
	tender, stage := uuid.NewString(), uuid.NewString()
	base := "/api/v1/tenders/" + tender + "/workflows"
	key := []string{"Idempotency-Key", "k1"}
	var rows []refusal
	rows = append(rows, pathRefusals("a Stage assignment", http.MethodPost, "/api/v1/tenders/%s/workflows", true, `{}`)...)
	rows = append(rows,
		refusal{name: "a Stage assignment with a workflow_id that is not a UUID", method: http.MethodPost, path: base, body: `{"workflow_id":"not-a-uuid"}`,
			status: 400, code: "VALIDATION_FAILED", field: `"field":"workflow_id"`, headers: key},
		refusal{name: "a Stage list on a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/workflows", status: 404, code: "TENDER_NOT_FOUND"},
		refusal{name: "a Stage read on a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/workflows/" + stage, status: 404, code: "TENDER_NOT_FOUND"},
		refusal{name: "a Stage read on a malformed Stage", method: http.MethodGet, path: base + "/x", status: 404, code: "STAGE_NOT_FOUND"},
		refusal{name: "a cancellation on a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/workflows/" + stage + "/cancel", body: `{}`,
			status: 404, code: "TENDER_NOT_FOUND", headers: key},
		refusal{name: "a cancellation on a malformed Stage", method: http.MethodPost, path: base + "/x/cancel", body: `{}`, status: 404, code: "STAGE_NOT_FOUND", headers: key},
		refusal{name: "a cancellation with a body that is not JSON", method: http.MethodPost, path: base + "/" + stage + "/cancel", body: "x", status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
		refusal{name: "a cancellation without a key", method: http.MethodPost, path: base + "/" + stage + "/cancel", body: `{}`, status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		refusal{name: "a cancellation with an unknown field", method: http.MethodPost, path: base + "/" + stage + "/cancel", body: `{"extra":1}`, status: 400,
			code: "VALIDATION_FAILED", field: "extra", headers: key},
		refusal{name: "a cancellation with no reason", method: http.MethodPost, path: base + "/" + stage + "/cancel", body: `{}`, status: 400,
			code: "VALIDATION_FAILED", field: "reason", headers: key},
		refusal{name: "a cancellation with a null reason", method: http.MethodPost, path: base + "/" + stage + "/cancel", body: `{"reason":null}`, status: 400,
			code: "VALIDATION_FAILED", field: "reason", headers: key},
		refusal{name: "a cancellation with an empty reason", method: http.MethodPost, path: base + "/" + stage + "/cancel", body: `{"reason":""}`, status: 400,
			code: "VALIDATION_FAILED", field: "reason", headers: key},
		refusal{name: "a cancellation with a reason of spaces only", method: http.MethodPost, path: base + "/" + stage + "/cancel", body: `{"reason":" \t\n "}`, status: 400,
			code: "VALIDATION_FAILED", field: "reason", headers: key},
		refusal{name: "a cancellation with a key over 255 bytes", method: http.MethodPost, path: base + "/" + stage + "/cancel", body: `{"reason":"x"}`, status: 400,
			code: "VALIDATION_FAILED", field: "Idempotency-Key", headers: []string{"Idempotency-Key", strings.Repeat("k", 256)}},
		refusal{name: "a cancellation with a control character in the key", method: http.MethodPost, path: base + "/" + stage + "/cancel", body: `{"reason":"x"}`,
			status: 400, code: "VALIDATION_FAILED", field: "Idempotency-Key", headers: []string{"Idempotency-Key", "k\x01k"}},
		refusal{name: "a cancellation with a body over the size limit", method: http.MethodPost, path: base + "/" + stage + "/cancel",
			body: `{"reason":"` + strings.Repeat("a", 1<<20) + `"}`, status: 413, code: "PAYLOAD_TOO_LARGE", headers: key},
	)
	serveRefusals(t, rows)
}

func TestStageListQuery_Invalid_ReturnsValidationFailedNamingEachField(t *testing.T) {
	t.Parallel()
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		FreshAuthMaxAge: time.Hour, Now: func() time.Time { return refusalClock },
		Routes: Routes(Services{}),
	})
	require.NoError(t, err)
	cases := []struct {
		name   string
		query  string
		fields []string
	}{
		{name: "limit of zero", query: "limit=0", fields: []string{"limit"}},
		{name: "limit over 100", query: "limit=101", fields: []string{"limit"}},
		{name: "limit that is not a number", query: "limit=abc", fields: []string{"limit"}},
		{name: "limit and live both invalid", query: "limit=0&live=x", fields: []string{"limit", "live"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders/"+uuid.NewString()+"/workflows?"+tc.query, nil)
			req.Header.Set("x-tenant-id", uuid.NewString())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", "tender_admin")
			req.Header.Set("x-auth-time", refusalClock.Format(time.RFC3339))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				ErrorCode        string `json:"errorCode"`
				ValidationErrors []struct {
					Field string `json:"field"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "VALIDATION_FAILED", problem.ErrorCode)
			var got []string
			for _, e := range problem.ValidationErrors {
				got = append(got, e.Field)
			}
			assert.Equal(t, tc.fields, got)
		})
	}
}
