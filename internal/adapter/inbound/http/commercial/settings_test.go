package commercial

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSettingsBodyRefusals(t *testing.T) {
	text := []string{"Content-Type", "text/plain"}
	serveRefusals(t, []refusal{
		{name: "an update with a body that is not JSON", method: http.MethodPatch, path: "/api/v1/tenant-settings", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "limits with a body that is not JSON", method: http.MethodPut, path: "/api/v1/approval-limits", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "positions with a body that is not JSON", method: http.MethodPut, path: "/api/v1/company-positions", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
	})
}

func TestEmptyListsAnswerAsLists(t *testing.T) {
	assert.Equal(t, []int{}, orEmpty[int](nil), "no list is an empty list, never null")
	assert.Equal(t, []int{1}, orEmpty([]int{1}))
}

func TestSettingsRouteRefusals(t *testing.T) {
	h := &settingsHandlers{}
	tests := []struct {
		name string
		w    *httptest.ResponseRecorder
		code string
	}{
		{"update without a version", call(h.update, http.MethodPatch, "", `{"two_person_rule":false}`, false), "VALIDATION_FAILED"},
		{"update with a text for a number", call(h.update, http.MethodPatch, "", `{"record_version":1,"handover_hold_days":"many"}`, false), "VALIDATION_FAILED"},
		{"update with a fraction for a day count", call(h.update, http.MethodPatch, "", `{"record_version":1,"handover_hold_days":1.5}`, false), "VALIDATION_FAILED"},
		{"update with an unknown setting", call(h.update, http.MethodPatch, "", `{"record_version":1,"colour":"red"}`, false), "VALIDATION_FAILED"},
		{"update with a body that is not JSON", call(h.update, http.MethodPatch, "", `[`, false), "VALIDATION_FAILED"},
		{"limits without a version", call(h.putLimits, http.MethodPut, "", `{"limits":[]}`, false), "VALIDATION_FAILED"},
		{"limits without the list", call(h.putLimits, http.MethodPut, "", `{"record_version":1}`, false), "VALIDATION_FAILED"},
		{"a limit without a kind", call(h.putLimits, http.MethodPut, "", `{"record_version":1,"limits":[{"min_value":"1","approver_role":"cfo"}]}`, false), "VALIDATION_FAILED"},
		{"a limit with a malformed department", call(h.putLimits, http.MethodPut, "", `{"record_version":1,"limits":[{"decision_kind":"bid","approver_department_id":"x"}]}`, false), "VALIDATION_FAILED"},
		{"limits with an unknown field", call(h.putLimits, http.MethodPut, "", `{"record_version":1,"limits":[],"extra":1}`, false), "VALIDATION_FAILED"},
		{"positions without a version", call(h.putPositions, http.MethodPut, "", `{"positions":[]}`, false), "VALIDATION_FAILED"},
		{"positions without the list", call(h.putPositions, http.MethodPut, "", `{"record_version":1}`, false), "VALIDATION_FAILED"},
		{"a position without a field key", call(h.putPositions, http.MethodPut, "", `{"record_version":1,"positions":[{"direction":"at_most","accepted_bound":1}]}`, false), "VALIDATION_FAILED"},
		{"a position without a direction", call(h.putPositions, http.MethodPut, "", `{"record_version":1,"positions":[{"field_key":"a","accepted_bound":1}]}`, false), "VALIDATION_FAILED"},
		{"a position without an accepted bound", call(h.putPositions, http.MethodPut, "", `{"record_version":1,"positions":[{"field_key":"a","direction":"at_most"}]}`, false), "VALIDATION_FAILED"},
		{"a position with a text for a bound", call(h.putPositions, http.MethodPut, "", `{"record_version":1,"positions":[{"field_key":"a","direction":"at_most","accepted_bound":"1"}]}`, false), "VALIDATION_FAILED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.code, code(tt.w), tt.w.Body.String())
		})
	}
}
