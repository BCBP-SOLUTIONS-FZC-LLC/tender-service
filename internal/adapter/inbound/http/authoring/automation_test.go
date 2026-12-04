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

func TestAutomationRequestValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &automationHandlers{}
	cases := []struct {
		name    string
		handler gin.HandlerFunc
		body    string
		want    int
	}{
		{"a start names the outline choice", h.start, `{}`, http.StatusBadRequest},
		{"a recipient is a user or a department", h.start, `{"auto_release_outline":true,"recipients":[{"kind":"team","id":"` + uuid.NewString() + `"}]}`,
			http.StatusBadRequest},
		{"a release names a positive outline version", h.release, `{"outline_version":0}`, http.StatusBadRequest},
		{"a cancel names the record version", h.cancel, `{}`, http.StatusBadRequest},
		{"a prompt is at most 4,000 characters", h.draft, `{"user_prompt":"` + strings.Repeat("p", 4001) + `"}`, http.StatusBadRequest},
		{"a regeneration names its base", h.draft, `{"regenerate":{"base_generation_id":"g"}}`, http.StatusBadRequest},
		{"a malformed run id is not found", h.run, ``, http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body))
			ctx.Request.Header.Set("Idempotency-Key", "k")
			ctx.Request.Header.Set("Content-Type", "application/json")
			run := uuid.NewString()
			if c.want == http.StatusNotFound {
				run = "x"
			}
			ctx.Params = gin.Params{
				{Key: "tender_id", Value: uuid.NewString()}, {Key: "deliverable_id", Value: uuid.NewString()},
				{Key: "section_id", Value: uuid.NewString()}, {Key: "run_id", Value: run},
			}
			c.handler(ctx)
			assert.Equal(t, c.want, w.Code, w.Body.String())
		})
	}
}

func TestAutomationRouteRefusals(t *testing.T) {
	d := "/tenders/{tender_id}/deliverables/{deliverable_id}"
	run := "/tenders/{tender_id}/automation-runs/{run_id}"
	serveRefusals(t, slices.Concat(
		family(http.MethodPost, "/tenders/{tender_id}/sections/{section_id}/generations", true, true),
		family(http.MethodGet, "/tenders/{tender_id}/generations/g1", false, false),
		family(http.MethodPost, d+"/automation-runs", true, true),
		family(http.MethodGet, d+"/automation-runs", false, false),
		family(http.MethodPost, d+"/outline-release", true, true),
		family(http.MethodGet, run, false, false),
		family(http.MethodPost, run+"/cancel", true, true),
		[]refusal{
			invalid("a runs list with a limit out of range", http.MethodGet, d+"/automation-runs", "?limit=0", "", "limit"),
			badCursor(d + "/automation-runs"),
			{name: "progress of a generation whose id is too long", method: http.MethodGet,
				path: "/api/v1/tenders/" + uuid.NewString() + "/generations/" + strings.Repeat("g", 65), status: http.StatusNotFound, code: "GENERATION_NOT_FOUND"},
		},
	))
}
