package procurement

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func TestPackageMoveRequestsRefusedBeforeTheService(t *testing.T) {
	item := "/api/v1/tenders/" + uuid.NewString() + "/packages/" + uuid.NewString()
	key := []string{"Idempotency-Key", "k1"}
	serveRefusals(t, []refusal{
		{name: "an abandon without a key", method: http.MethodPost, path: item + "/abandon", body: `{"record_version":1}`, status: 400,
			code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "an abandon without a version", method: http.MethodPost, path: item + "/abandon", body: `{}`, status: 400,
			code: "VALIDATION_FAILED", field: "record_version", headers: key},
		{name: "an abandon with an unknown field", method: http.MethodPost, path: item + "/abandon", body: `{"record_version":1,"reason":"x"}`,
			status: 400, code: "VALIDATION_FAILED", field: "reason", headers: key},
		{name: "an abandon of a malformed Package id", method: http.MethodPost, path: "/api/v1/tenders/" + uuid.NewString() + "/packages/x/abandon",
			body: `{"record_version":1}`, status: 404, code: "PACKAGE_NOT_FOUND", headers: key},
		{name: "an abandon that is not JSON", method: http.MethodPost, path: item + "/abandon", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
		{name: "a re-tender that is not JSON", method: http.MethodPost, path: item + "/retender", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
		{name: "a re-tender of a malformed Package id", method: http.MethodPost, path: "/api/v1/tenders/" + uuid.NewString() + "/packages/x/retender",
			body: `{"record_version":1}`, status: 404, code: "PACKAGE_NOT_FOUND", headers: key},
		{name: "a re-tender with an unknown field", method: http.MethodPost, path: item + "/retender", body: `{"record_version":1,"x":1}`, status: 400,
			code: "VALIDATION_FAILED", field: "x", headers: key},
		{name: "a re-tender without a key", method: http.MethodPost, path: item + "/retender", body: `{"record_version":1}`, status: 400,
			code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "a re-tender without a version", method: http.MethodPost, path: item + "/retender", body: `{}`, status: 400,
			code: "VALIDATION_FAILED", field: "record_version", headers: key},
		{name: "a re-tender fall-away reason a person does not give", method: http.MethodPost, path: item + "/retender",
			body: `{"record_version":1,"fall_away_reason":"package_abandoned"}`, status: 400, code: "VALIDATION_FAILED", field: "fall_away_reason",
			headers: key},
		{name: "a re-tender with a malformed due date", method: http.MethodPost, path: item + "/retender",
			body: `{"record_version":1,"offer_due_at":"soon"}`, status: 400, code: "VALIDATION_FAILED", field: "offer_due_at", headers: key},
	})
}
