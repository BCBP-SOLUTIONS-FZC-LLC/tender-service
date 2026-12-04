package lifecycle

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
)

func TestDepartmentRouteRefusals(t *testing.T) {
	serveRefusals(t, []refusal{
		{name: "a department list on a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/departments", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a share on a malformed Tender", method: http.MethodPut, path: "/api/v1/tenders/x/shared-departments/" + uuid.NewString(), status: 404, code: "TENDER_NOT_FOUND"},
		{name: "an unshare on a malformed Tender", method: http.MethodDelete, path: "/api/v1/tenders/x/shared-departments/" + uuid.NewString(), status: 404, code: "TENDER_NOT_FOUND"},
	})
}
