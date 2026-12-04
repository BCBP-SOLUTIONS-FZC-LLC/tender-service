package lifecycle

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func TestGrantRouteRefusals(t *testing.T) {
	rows := pathRefusals("a grant", http.MethodPost, "/api/v1/tenders/%s/access-grants", true, `{}`)
	rows = append(rows,
		refusal{name: "a grant list on a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/access-grants", status: 404, code: "TENDER_NOT_FOUND"},
		refusal{name: "a grant without a key", method: http.MethodPost, path: "/api/v1/tenders/" + uuid.NewString() + "/access-grants", body: `{}`,
			status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		refusal{name: "a revocation on a malformed Tender", method: http.MethodDelete, path: "/api/v1/tenders/x/access-grants/" + uuid.NewString(),
			status: 404, code: "TENDER_NOT_FOUND"},
	)
	serveRefusals(t, rows)
}
