package authoring

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestForceRequestValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &forceHandlers{}
	cases := []struct {
		name    string
		handler gin.HandlerFunc
		body    string
	}{
		{"abandon needs a reason", h.abandon, `{"record_version":1}`},
		{"force-back needs a record version", h.forceBack, `{"reason":"x"}`},
		{"reopen needs a reason", h.reopen, `{"reason":"","record_version":1}`},
		{"a profile move needs the version", h.profile, `{"reason":"x","record_version":1}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body))
			ctx.Request.Header.Set("Idempotency-Key", "k")
			ctx.Request.Header.Set("Content-Type", "application/json")
			ctx.Params = gin.Params{{Key: "tender_id", Value: uuid.NewString()}, {Key: "deliverable_id", Value: uuid.NewString()}}
			c.handler(ctx)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		})
	}
}
