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
