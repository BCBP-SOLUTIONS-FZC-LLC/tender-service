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

func TestParticipationRequestValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &participationHandlers{}
	cases := []struct {
		name       string
		handler    gin.HandlerFunc
		target     string
		body       string
		capability string
		question   string
		want       int
	}{
		{"an answer names input_required", h.answer, "/", `{"record_version":1}`, "", uuid.NewString(), http.StatusBadRequest},
		{"an answer names the record version", h.answer, "/", `{"input_required":true}`, "", uuid.NewString(), http.StatusBadRequest},
		{"a malformed question id is not found", h.answer, "/", `{}`, "", "x", http.StatusNotFound},
		{"a question list state is a question state", h.questions, "/?state=maybe", ``, "", "", http.StatusBadRequest},
		{"a preference names automation", h.setPreference, "/", `{}`, "offer_db", "", http.StatusBadRequest},
		{"a capability is at most 128 characters", h.setPreference, "/", `{"automation":true}`, strings.Repeat("c", 129), "", http.StatusBadRequest},
		{"an addendum cursor is one the route issued", h.addenda, "/?cursor=bad", ``, "", "", http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest(http.MethodPost, c.target, strings.NewReader(c.body))
			ctx.Request.Header.Set("Idempotency-Key", "k")
			ctx.Request.Header.Set("Content-Type", "application/json")
			ctx.Params = gin.Params{
				{Key: "tender_id", Value: uuid.NewString()}, {Key: "question_id", Value: c.question}, {Key: "capability", Value: c.capability},
			}
			c.handler(ctx)
			assert.Equal(t, c.want, w.Code, w.Body.String())
		})
	}
}
