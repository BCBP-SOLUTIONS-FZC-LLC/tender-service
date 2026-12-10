package documents

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestDecisionRouteRefusals(t *testing.T) {
	version := "/api/v1/tenders/" + uuid.NewString() + "/documents/" + uuid.NewString() + "/versions/" + uuid.NewString() + "/materiality"
	serveRefusals(t, []refusal{
		{name: "a decision on a malformed Tender", method: http.MethodPost, status: 404, code: "TENDER_NOT_FOUND", body: `{}`,
			path: "/api/v1/tenders/x/documents/" + uuid.NewString() + "/versions/" + uuid.NewString() + "/materiality"},
		{name: "a decision with a body that is not JSON", method: http.MethodPost, path: version, body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
		{name: "a decision with an unknown field", method: http.MethodPost, path: version, body: `{"material":true,"extra":1}`, status: 400,
			code: "VALIDATION_FAILED", field: "extra", headers: []string{"Idempotency-Key", "k1"}},
	})
}

func TestDecisionRequestValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &addendumHandlers{}
	for _, c := range []struct {
		name, body, key string
	}{
		{"a decision names material", `{}`, "k"},
		{"a decision carries an Idempotency-Key", `{"material":false}`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body))
			ctx.Request.Header.Set("Content-Type", "application/json")
			if c.key != "" {
				ctx.Request.Header.Set("Idempotency-Key", c.key)
			}
			ctx.Params = gin.Params{{Key: "tender_id", Value: uuid.NewString()}, {Key: "document_id", Value: uuid.NewString()},
				{Key: "version_id", Value: uuid.NewString()}}
			h.decide(ctx)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		})
	}
}
