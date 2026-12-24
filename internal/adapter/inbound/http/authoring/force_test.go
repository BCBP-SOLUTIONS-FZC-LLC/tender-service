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

func TestForceRouteRefusals(t *testing.T) {
	d := "/tenders/{tender_id}/deliverables/{deliverable_id}"
	serveRefusals(t, slices.Concat(
		family(http.MethodPost, d+"/abandon", true, true),
		family(http.MethodPost, d+"/reopen", true, true),
		family(http.MethodPost, d+"/force-back", true, true),
		family(http.MethodPut, d+"/profile-version", true, true),
		[]refusal{
			invalid("an abandon with no reason", http.MethodPost, d+"/abandon", "", `{"record_version":1}`, "reason", jsonKey...),
			invalid("a reopen with no record version", http.MethodPost, d+"/reopen", "", `{"reason":"x"}`, "record_version", jsonKey...),
			invalid("a reopen with a field the request does not have", http.MethodPost, d+"/reopen", "",
				`{"reason":"x","record_version":1,"note":"y"}`, "note", jsonKey...),
			invalid("a reopen with a body that is no JSON", http.MethodPost, d+"/reopen", "", `{"reason":`, "VALIDATION_FAILED", jsonKey...),
			invalid("a force-back with no reason and no record version", http.MethodPost, d+"/force-back", "", `{}`,
				`"validationErrors":[{"field":"reason","message":"is required"},{"field":"record_version","message":"is required"}]`, jsonKey...),
			invalid("a force-back with a reason that is too long", http.MethodPost, d+"/force-back", "",
				`{"reason":"`+strings.Repeat("r", 501)+`","record_version":1}`, "reason", jsonKey...),
			invalid("a profile move with no version", http.MethodPut, d+"/profile-version", "", `{"reason":"x","record_version":1}`, "profile_version", jsonKey...),
			invalid("a profile move with no record version", http.MethodPut, d+"/profile-version", "", `{"reason":"x","profile_version":"v8"}`,
				`"validationErrors":[{"field":"record_version","message":"is required"}]`, jsonKey...),
			invalid("a profile move with a null record version", http.MethodPut, d+"/profile-version", "", `{"reason":"x","record_version":null,"profile_version":"v8"}`,
				`"validationErrors":[{"field":"record_version","message":"is required"}]`, jsonKey...),
			invalid("a profile move with nothing in the body", http.MethodPut, d+"/profile-version", "", `{}`,
				`"validationErrors":[{"field":"reason","message":"is required"},{"field":"record_version","message":"is required"},{"field":"profile_version","message":"is required"}]`, jsonKey...),
			invalid("a profile move with a reason that is too long", http.MethodPut, d+"/profile-version", "",
				`{"reason":"`+strings.Repeat("r", 501)+`","record_version":1,"profile_version":"v8"}`,
				`"validationErrors":[{"field":"reason","message":"is longer than 500 characters"}]`, jsonKey...),
		},
	))
}
