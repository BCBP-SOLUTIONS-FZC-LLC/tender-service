package commercial

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func TestInvitationRequestsRefusedBeforeTheService(t *testing.T) {
	base := "/api/v1/tenders/" + uuid.NewString() + "/packages/" + uuid.NewString() + "/invitations"
	item := base + "/" + uuid.NewString()
	history := "/api/v1/invitations?vendor_id=" + uuid.NewString()
	key := []string{"Idempotency-Key", "k1"}
	serveRefusals(t, []refusal{
		{name: "a history without a vendor", method: http.MethodGet, path: "/api/v1/invitations", status: 400, code: "VALIDATION_FAILED",
			field: "vendor_id"},
		{name: "a history vendor that is not a UUID", method: http.MethodGet, path: "/api/v1/invitations?vendor_id=x", status: 400,
			code: "VALIDATION_FAILED", field: "vendor_id"},
		{name: "a history limit above 50", method: http.MethodGet, path: history + "&limit=51", status: 400, code: "VALIDATION_FAILED",
			field: "limit"},
		{name: "a history cursor that is not an id", method: http.MethodGet, path: history + "&cursor=eA", status: 400, code: "INVALID_CURSOR"},
		{name: "a list round below 1", method: http.MethodGet, path: base + "?round=0", status: 400, code: "VALIDATION_FAILED", field: "round"},
		{name: "a list round that is not a number", method: http.MethodGet, path: base + "?round=x", status: 400, code: "VALIDATION_FAILED",
			field: "round"},
		{name: "a list status that is not an invitation status", method: http.MethodGet, path: base + "?status=selected", status: 400,
			code: "VALIDATION_FAILED", field: "status"},
		{name: "a list limit above 100", method: http.MethodGet, path: base + "?limit=101", status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "a list cursor that is not an id", method: http.MethodGet, path: base + "?cursor=eA", status: 400, code: "INVALID_CURSOR"},
		{name: "a malformed Package on the list", method: http.MethodGet, path: "/api/v1/tenders/" + uuid.NewString() + "/packages/x/invitations",
			status: 404, code: "PACKAGE_NOT_FOUND"},
		{name: "a creation without a key", method: http.MethodPost, path: base, body: `{"vendor_id":"` + uuid.NewString() + `"}`, status: 400,
			code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "a creation without a vendor", method: http.MethodPost, path: base, body: `{}`, status: 400, code: "VALIDATION_FAILED",
			field: "vendor_id", headers: key},
		{name: "an offer without a version", method: http.MethodPatch, path: item, body: `{"offer_amount":"10.00","offer_currency":"AED"}`,
			status: 400, code: "VALIDATION_FAILED", field: "record_version"},
		{name: "an offer without an amount", method: http.MethodPatch, path: item, body: `{"record_version":1,"offer_currency":"AED"}`,
			status: 400, code: "VALIDATION_FAILED", field: "offer_amount"},
		{name: "an offer without a currency", method: http.MethodPatch, path: item, body: `{"record_version":1,"offer_amount":"10.00"}`,
			status: 400, code: "VALIDATION_FAILED", field: "offer_currency"},
		{name: "a malformed invitation", method: http.MethodDelete, path: base + "/x", status: 404, code: "INVITATION_NOT_FOUND"},
		{name: "a malformed Package on an invitation", method: http.MethodDelete,
			path: "/api/v1/tenders/" + uuid.NewString() + "/packages/x/invitations/" + uuid.NewString(), status: 404, code: "INVITATION_NOT_FOUND"},
		{name: "a move without a version", method: http.MethodPost, path: item + "/status", body: `{"status":"acknowledged"}`, status: 400,
			code: "VALIDATION_FAILED", field: "record_version"},
		{name: "a move to a status the route does not make", method: http.MethodPost, path: item + "/status",
			body: `{"record_version":1,"status":"no_response"}`, status: 400, code: "VALIDATION_FAILED", field: "status"},
		{name: "a withdrawal without a reason", method: http.MethodPost, path: item + "/status", body: `{"record_version":1,"status":"withdrawn"}`,
			status: 400, code: "VALIDATION_FAILED", field: "withdrawn_reason"},
		{name: "a withdrawal for an abandoned Package", method: http.MethodPost, path: item + "/status",
			body: `{"record_version":1,"status":"withdrawn","withdrawn_reason":"package_abandoned"}`, status: 400, code: "VALIDATION_FAILED",
			field: "withdrawn_reason"},
		{name: "a reason on another move", method: http.MethodPost, path: item + "/status",
			body: `{"record_version":1,"status":"acknowledged","withdrawn_reason":"vendor_withdrew"}`, status: 400, code: "VALIDATION_FAILED",
			field: "withdrawn_reason"},
		{name: "an offer received without its document", method: http.MethodPost, path: item + "/status",
			body: `{"record_version":1,"status":"offer_received"}`, status: 400, code: "VALIDATION_FAILED", field: "document_version_id"},
	})
}
