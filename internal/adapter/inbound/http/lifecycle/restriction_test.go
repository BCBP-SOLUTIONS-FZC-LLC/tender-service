package lifecycle

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func TestRestrictionRouteRefusals(t *testing.T) {
	rows := pathRefusals("a restriction", http.MethodPut, "/api/v1/tenders/%s/restriction", true, `{}`)
	rows = append(rows,
		refusal{name: "a restriction state on a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/restriction", status: 404, code: "TENDER_NOT_FOUND"},
		refusal{name: "a restriction without a key", method: http.MethodPut, path: "/api/v1/tenders/" + uuid.NewString() + "/restriction", body: `{}`,
			status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
	)
	serveRefusals(t, rows)
}
