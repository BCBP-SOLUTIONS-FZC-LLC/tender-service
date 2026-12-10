package lifecycle

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRestrictionRouteRefusals(t *testing.T) {
	rows := pathRefusals("a restriction", http.MethodPut, "/api/v1/tenders/%s/restriction", true, `{}`)
	put := "/api/v1/tenders/" + uuid.NewString() + "/restriction"
	user := uuid.NewString()
	grant := func(fields string) string { return `{"retained_grants":[{` + fields + `}]}` }
	keyed := []string{"Idempotency-Key", "k1"}
	rows = append(rows,
		refusal{name: "a restriction state on a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/restriction", status: 404, code: "TENDER_NOT_FOUND"},
		refusal{name: "a restriction without a key", method: http.MethodPut, path: "/api/v1/tenders/" + uuid.NewString() + "/restriction", body: `{}`,
			status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		refusal{name: "an empty body", method: http.MethodPut, path: put, headers: keyed, body: ``,
			status: 400, code: "VALIDATION_FAILED", field: "the body is not a valid request"},
		refusal{name: "a retained grant without a user_id", method: http.MethodPut, path: put, headers: keyed,
			body: grant(`"access_level":"edit"`), status: 400, code: "VALIDATION_FAILED", field: `"field":"retained_grants"`},
		refusal{name: "a retained grant with an unknown access level", method: http.MethodPut, path: put, headers: keyed,
			body: grant(`"user_id":"` + user + `","access_level":"owner"`), status: 400, code: "VALIDATION_FAILED", field: `"field":"retained_grants"`},
		refusal{name: "a user retained twice", method: http.MethodPut, path: put, headers: keyed,
			body:   `{"retained_grants":[{"user_id":"` + user + `","access_level":"edit"},{"user_id":"` + user + `","access_level":"view"}]}`,
			status: 400, code: "VALIDATION_FAILED", field: "more than once"},
		refusal{name: "a retained grant with a reason over 500 characters", method: http.MethodPut, path: put, headers: keyed,
			body:   grant(`"user_id":"` + user + `","access_level":"edit","reason":"` + strings.Repeat("a", 501) + `"`),
			status: 400, code: "VALIDATION_FAILED", field: `"field":"reason"`},
		refusal{name: "a retained grant with a user_id that is not a UUID", method: http.MethodPut, path: put, headers: keyed,
			body: grant(`"user_id":"x","access_level":"edit"`), status: 400, code: "VALIDATION_FAILED", field: "the body is not a valid request"},
		refusal{name: "a retained grant with an expires_at that is not RFC 3339", method: http.MethodPut, path: put, headers: keyed,
			body:   grant(`"user_id":"` + user + `","access_level":"edit","expires_at":"tomorrow"`),
			status: 400, code: "VALIDATION_FAILED", field: "the body is not a valid request"},
	)
	serveRefusals(t, rows)
}
