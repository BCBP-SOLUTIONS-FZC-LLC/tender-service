package lifecycle

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func TestStageRouteRefusals(t *testing.T) {
	tender, stage := uuid.NewString(), uuid.NewString()
	base := "/api/v1/tenders/" + tender + "/workflows"
	key := []string{"Idempotency-Key", "k1"}
	var rows []refusal
	rows = append(rows, pathRefusals("a Stage assignment", http.MethodPost, "/api/v1/tenders/%s/workflows", true, `{}`)...)
	rows = append(rows,
		refusal{name: "a Stage list on a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/workflows", status: 404, code: "TENDER_NOT_FOUND"},
		refusal{name: "a Stage read on a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/workflows/" + stage, status: 404, code: "TENDER_NOT_FOUND"},
		refusal{name: "a Stage read on a malformed Stage", method: http.MethodGet, path: base + "/x", status: 404, code: "STAGE_NOT_FOUND"},
		refusal{name: "a cancellation on a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/workflows/" + stage + "/cancel", body: `{}`,
			status: 404, code: "TENDER_NOT_FOUND", headers: key},
		refusal{name: "a cancellation on a malformed Stage", method: http.MethodPost, path: base + "/x/cancel", body: `{}`, status: 404, code: "STAGE_NOT_FOUND", headers: key},
		refusal{name: "a cancellation with a body that is not JSON", method: http.MethodPost, path: base + "/" + stage + "/cancel", body: "x", status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
		refusal{name: "a cancellation without a key", method: http.MethodPost, path: base + "/" + stage + "/cancel", body: `{}`, status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		refusal{name: "a cancellation with an unknown field", method: http.MethodPost, path: base + "/" + stage + "/cancel", body: `{"extra":1}`, status: 400,
			code: "VALIDATION_FAILED", field: "extra", headers: key},
	)
	serveRefusals(t, rows)
}
