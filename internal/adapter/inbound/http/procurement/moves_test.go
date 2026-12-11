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
	})
}
