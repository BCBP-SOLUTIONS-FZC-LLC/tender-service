package lifecycle

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestStepRouteRefusals(t *testing.T) {
	base := "/api/v1/tenders/" + uuid.NewString() + "/workflows/" + uuid.NewString() + "/steps/"
	step := uuid.NewString()
	key := map[string]string{"Idempotency-Key": "k"}
	tests := []struct {
		name, path, body string
		extra            map[string]string
		code             string
	}{
		{name: "completion without a key", path: step + "/completion", body: `{"outcome":"done","record_version":1}`, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "completion without an outcome", path: step + "/completion", body: `{"record_version":1}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "completion with an outcome over 100", path: step + "/completion", body: `{"outcome":"` + strings.Repeat("a", 101) + `","record_version":1}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "completion without a version", path: step + "/completion", body: `{"outcome":"done"}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "completion of a malformed step", path: "x/completion", body: `{}`, extra: key, code: "STEP_NOT_FOUND"},
		{name: "override without a user", path: step + "/assignee-override", body: `{"record_version":1}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "override with a reason over 500", path: step + "/assignee-override", body: `{"new_user_id":"` + uuid.NewString() + `","reason":"` + strings.Repeat("a", 501) + `","record_version":1}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "override without a version", path: step + "/assignee-override", body: `{"new_user_id":"` + uuid.NewString() + `"}`, extra: key, code: "VALIDATION_FAILED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newTenderAPI(t).do(http.MethodPost, base+tt.path, tt.body, tt.extra)
			assert.Equal(t, tt.code, errorCode(w), w.Body.String())
		})
	}
}

func TestStepPathAndBodyRefusals(t *testing.T) {
	tender, stage, step := uuid.NewString(), uuid.NewString(), uuid.NewString()
	steps := "/api/v1/tenders/" + tender + "/workflows/" + stage + "/steps"
	key := []string{"Idempotency-Key", "k1"}
	var rows []refusal
	valid := map[string]string{"completion": `{"outcome":"done","record_version":1}`,
		"assignee-override": `{"new_user_id":"` + uuid.NewString() + `","record_version":1}`}
	for _, action := range []string{"completion", "assignee-override"} {
		rows = append(rows,
			refusal{name: "a " + action + " on a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/workflows/" + stage + "/steps/" + step + "/" + action,
				body: `{}`, status: 404, code: "TENDER_NOT_FOUND", headers: key},
			refusal{name: "a " + action + " on a malformed Stage", method: http.MethodPost, path: "/api/v1/tenders/" + tender + "/workflows/x/steps/" + step + "/" + action,
				body: `{}`, status: 404, code: "STAGE_NOT_FOUND", headers: key},
			refusal{name: "a " + action + " on a malformed step", method: http.MethodPost, path: steps + "/x/" + action, body: `{}`, status: 404,
				code: "STEP_NOT_FOUND", headers: key},
			refusal{name: "a " + action + " with a body that is not JSON", method: http.MethodPost, path: steps + "/" + step + "/" + action, body: "x", status: 415,
				code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
			refusal{name: "a " + action + " with an unknown field", method: http.MethodPost, path: steps + "/" + step + "/" + action, body: `{"extra":1}`, status: 400,
				code: "VALIDATION_FAILED", field: "extra", headers: key},
			refusal{name: "a " + action + " without a key", method: http.MethodPost, path: steps + "/" + step + "/" + action, body: valid[action],
				status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		)
	}
	rows = append(rows,
		refusal{name: "a step list on a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/workflows/" + stage + "/steps", status: 404, code: "TENDER_NOT_FOUND"},
		refusal{name: "a completion with an outcome that is too long", method: http.MethodPost, path: steps + "/" + step + "/completion",
			body: `{"outcome":"` + strings.Repeat("o", 101) + `","record_version":1}`, status: 400, code: "VALIDATION_FAILED", field: "outcome", headers: key},
	)
	serveRefusals(t, rows)
}
