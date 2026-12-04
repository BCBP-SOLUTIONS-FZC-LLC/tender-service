package authoring

import (
	"net/http"
	"net/http/httptest"
	"slices"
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

func TestParticipationRouteRefusals(t *testing.T) {
	q := "/tenders/{tender_id}/participation-questions"
	serveRefusals(t, slices.Concat(
		family(http.MethodGet, q, false, false),
		family(http.MethodPost, q+"/{question_id}/answer", true, true),
		[]refusal{
			invalid("a question list in no state", http.MethodGet, q, "?state=maybe", "", "state"),
			invalid("a question list with a Stage that is no id", http.MethodGet, q, "?stage_id=x", "", "stage_id"),
			badCursor(q),
			invalid("an answer with no record version", http.MethodPost, q+"/{question_id}/answer", "", `{"input_required":true}`, "record_version", jsonKey...),
			invalid("a preference list with a limit out of range", http.MethodGet, "/drafting-preferences", "?limit=0", "", "limit"),
			badCursor("/drafting-preferences"),
			{name: "a preference on a capability that is too long", method: http.MethodPut, path: "/api/v1/drafting-preferences/" + strings.Repeat("c", 129),
				body: `{"automation":true}`, status: http.StatusBadRequest, code: "VALIDATION_FAILED", field: "capability"},
			{name: "a preference with a body that is not JSON", method: http.MethodPut, path: "/api/v1/drafting-preferences/offer_db", body: `x`,
				status: http.StatusUnsupportedMediaType, code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
			{name: "a preference with an unknown field", method: http.MethodPut, path: "/api/v1/drafting-preferences/offer_db", body: `{"unexpected":1}`,
				status: http.StatusBadRequest, code: "VALIDATION_FAILED", field: "unexpected"},
			{name: "a removal of a capability that is too long", method: http.MethodDelete, path: "/api/v1/drafting-preferences/" + strings.Repeat("c", 129),
				status: http.StatusBadRequest, code: "VALIDATION_FAILED", field: "capability"},
			invalid("an addendum queue with a Tender that is no id", http.MethodGet, "/addendum-reviews", "?tender_id=x", "", "tender_id"),
			invalid("an addendum queue with a limit out of range", http.MethodGet, "/addendum-reviews", "?limit=0", "", "limit"),
		},
	))
}

func TestCapabilityIsRequired(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"automation":true}`))
	_, ok := capabilityOf(ctx)
	assert.False(t, ok, "a route reached with no capability is refused")
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "capability")
}
