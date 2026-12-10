package documents

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRoleRouteRefusals(t *testing.T) {
	tender, doc, ver := uuid.NewString(), uuid.NewString(), uuid.NewString()
	version := "/api/v1/tenders/" + tender + "/documents/" + doc + "/versions/" + ver
	text := []string{"Content-Type", "text/plain"}
	serveRefusals(t, []refusal{
		{name: "a correction on a malformed Tender", method: http.MethodPut, path: "/api/v1/tenders/x/documents/" + doc + "/versions/" + ver + "/role",
			body: `{}`, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a correction with a body that is not JSON", method: http.MethodPut, path: version + "/role", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "a correction with an unknown field", method: http.MethodPut, path: version + "/role", body: `{"extra":1}`, status: 400,
			code: "VALIDATION_FAILED", field: "extra"},
		{name: "a correction with no role", method: http.MethodPut, path: version + "/role", body: `{"expected_role_version":1}`, status: 400,
			code: "VALIDATION_FAILED", field: "document_role"},
		{name: "a correction with a role of 101 characters", method: http.MethodPut, path: version + "/role",
			body: `{"document_role":"` + strings.Repeat("a", 101) + `","expected_role_version":1}`, status: 400, code: "VALIDATION_FAILED", field: "document_role"},
		{name: "a correction with no role number", method: http.MethodPut, path: version + "/role", body: `{"document_role":"drawings"}`, status: 400,
			code: "VALIDATION_FAILED", field: "expected_role_version"},
		{name: "a retry on a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/documents/" + doc + "/versions/" + ver + "/retry",
			body: `{}`, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a retry with a body that is not JSON", method: http.MethodPost, path: version + "/retry", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "a retry without a key", method: http.MethodPost, path: version + "/retry", body: `{}`, status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
	})
}
