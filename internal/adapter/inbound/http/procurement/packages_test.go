package procurement

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestPackageRequestsRefusedBeforeTheService(t *testing.T) {
	base := "/api/v1/tenders/" + uuid.NewString() + "/packages"
	item := base + "/" + uuid.NewString()
	key := []string{"Idempotency-Key", "k1"}
	dept := `"owning_department_id":"` + uuid.NewString() + `"`
	serveRefusals(t, []refusal{
		{name: "a list cursor that is not an offset", method: http.MethodGet, path: base + "?cursor=eA", status: 400, code: "INVALID_CURSOR"},
		{name: "a list state that is not a Package state", method: http.MethodGet, path: base + "?state=open", status: 400,
			code: "VALIDATION_FAILED", field: "state"},
		{name: "a list limit above 100", method: http.MethodGet, path: base + "?limit=101", status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "a creation without a key", method: http.MethodPost, path: base, body: `{"name":"Steel",` + dept + `}`, status: 400,
			code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "a creation without a name", method: http.MethodPost, path: base, body: `{` + dept + `}`, status: 400,
			code: "VALIDATION_FAILED", field: "name", headers: key},
		{name: "a creation name of 201 characters", method: http.MethodPost, path: base,
			body: `{"name":"` + strings.Repeat("a", 201) + `",` + dept + `}`, status: 400, code: "VALIDATION_FAILED", field: "name", headers: key},
		{name: "a creation without a department", method: http.MethodPost, path: base, body: `{"name":"Steel"}`, status: 400,
			code: "VALIDATION_FAILED", field: "owning_department_id", headers: key},
		{name: "a creation with an unknown field", method: http.MethodPost, path: base, body: `{"name":"Steel",` + dept + `,"ordinal":3}`,
			status: 400, code: "VALIDATION_FAILED", field: "ordinal", headers: key},
		{name: "an update without a version", method: http.MethodPatch, path: item, body: `{"name":"Steel"}`, status: 400,
			code: "VALIDATION_FAILED", field: "record_version"},
		{name: "an update to an empty name", method: http.MethodPatch, path: item, body: `{"record_version":1,"name":""}`, status: 400,
			code: "VALIDATION_FAILED", field: "name"},
		{name: "an update with a malformed due date", method: http.MethodPatch, path: item, body: `{"record_version":1,"offer_due_at":"soon"}`,
			status: 400, code: "VALIDATION_FAILED", field: "offer_due_at"},
	})
}
