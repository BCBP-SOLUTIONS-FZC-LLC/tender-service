package commercial

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func call(fn gin.HandlerFunc, method, query, body string, key bool, params ...gin.Param) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, "/x"+query, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if key {
		c.Request.Header.Set("Idempotency-Key", "k")
	}
	c.Params = params
	fn(c)
	return w
}

func code(w *httptest.ResponseRecorder) string {
	var p map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	s, _ := p["errorCode"].(string)
	return s
}

func TestComplianceBodyRefusals(t *testing.T) {
	item := "/api/v1/tenders/" + uuid.NewString() + "/compliance-items/" + uuid.NewString()
	list := "/api/v1/tenders/" + uuid.NewString() + "/compliance-items"
	text := []string{"Content-Type", "text/plain"}
	serveRefusals(t, []refusal{
		{name: "create with a body that is not JSON", method: http.MethodPost, path: list, body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: append([]string{"Idempotency-Key", "k1"}, text...)},
		{name: "update with a body that is not JSON", method: http.MethodPatch, path: item, body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "update with an unknown field", method: http.MethodPatch, path: item, body: `{"record_version":1,"colour":"red"}`, status: 400,
			code: "VALIDATION_FAILED", field: "colour"},
		{name: "withdraw with a body that is not JSON", method: http.MethodPost, path: item + "/withdraw", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "withdraw of a malformed item", method: http.MethodPost, path: "/api/v1/tenders/" + uuid.NewString() + "/compliance-items/x/withdraw",
			body: `{"record_version":1}`, status: 404, code: "COMPLIANCE_ITEM_NOT_FOUND"},
		{name: "restore of a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/compliance-items/" + uuid.NewString() + "/restore",
			body: `{"record_version":1}`, status: 404, code: "TENDER_NOT_FOUND"},
	})
}

func TestComplianceRouteRefusals(t *testing.T) {
	h := &complianceHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	item := gin.Param{Key: "item_id", Value: uuid.NewString()}
	long := strings.Repeat("a", 5001)
	valid := `{"from_contract_review":false,"statement":"complies","requirement":"r"`
	tests := []struct {
		name string
		w    *httptest.ResponseRecorder
		code string
	}{
		{"create without a key", call(h.create, http.MethodPost, "", valid+`}`, false, tender), "IDEMPOTENCY_KEY_REQUIRED"},
		{"create on a malformed Tender", call(h.create, http.MethodPost, "", valid+`}`, true, gin.Param{Key: "tender_id", Value: "x"}), "TENDER_NOT_FOUND"},
		{"create without a kind", call(h.create, http.MethodPost, "", `{"statement":"complies","requirement":"r"}`, true, tender), "VALIDATION_FAILED"},
		{"create with an unknown statement", call(h.create, http.MethodPost, "", `{"from_contract_review":false,"statement":"maybe","requirement":"r"}`, true, tender), "VALIDATION_FAILED"},
		{"create without a requirement", call(h.create, http.MethodPost, "", `{"from_contract_review":false,"statement":"complies"}`, true, tender), "VALIDATION_FAILED"},
		{"create with a requirement over 5000", call(h.create, http.MethodPost, "", `{"from_contract_review":false,"statement":"complies","requirement":"`+long+`"}`, true, tender), "VALIDATION_FAILED"},
		{"create with an unknown position result", call(h.create, http.MethodPost, "", valid+`,"position_result":"over"}`, true, tender), "VALIDATION_FAILED"},
		{"create with an unknown handling", call(h.create, http.MethodPost, "", valid+`,"handling":"ignore"}`, true, tender), "VALIDATION_FAILED"},
		{"create with a field key over 200", call(h.create, http.MethodPost, "", valid+`,"field_key":"`+strings.Repeat("k", 201)+`"}`, true, tender), "VALIDATION_FAILED"},
		{"create with an unknown field", call(h.create, http.MethodPost, "", valid+`,"extra":1}`, true, tender), "VALIDATION_FAILED"},
		{"create with a malformed Section", call(h.create, http.MethodPost, "", valid+`,"section_id":"x"}`, true, tender), "VALIDATION_FAILED"},
		{"update without a version", call(h.update, http.MethodPatch, "", `{"statement":"deviates"}`, false, tender, item), "VALIDATION_FAILED"},
		{"update with an unknown statement", call(h.update, http.MethodPatch, "", `{"record_version":1,"statement":"maybe"}`, false, tender, item), "VALIDATION_FAILED"},
		{"update with an empty requirement", call(h.update, http.MethodPatch, "", `{"record_version":1,"requirement":""}`, false, tender, item), "VALIDATION_FAILED"},
		{"update with a handling no one knows", call(h.update, http.MethodPatch, "", `{"record_version":1,"handling":"ignore"}`, false, tender, item), "VALIDATION_FAILED"},
		{"update a malformed item", call(h.update, http.MethodPatch, "", `{"record_version":1}`, false, tender, gin.Param{Key: "item_id", Value: "x"}), "COMPLIANCE_ITEM_NOT_FOUND"},
		{"withdraw without a version", call(h.withdraw, http.MethodPost, "", `{}`, false, tender, item), "VALIDATION_FAILED"},
		{"restore without a version", call(h.restore, http.MethodPost, "", `{}`, false, tender, item), "VALIDATION_FAILED"},
		{"restore with a body that is not JSON", call(h.restore, http.MethodPost, "", `[`, false, tender, item), "VALIDATION_FAILED"},
		{"get a malformed item", call(h.get, http.MethodGet, "", "", false, tender, gin.Param{Key: "item_id", Value: "x"}), "COMPLIANCE_ITEM_NOT_FOUND"},
		{"list with an unknown statement", call(h.list, http.MethodGet, "?statement=maybe", "", false, tender), "VALIDATION_FAILED"},
		{"list with a flag that is no boolean", call(h.list, http.MethodGet, "?include_withdrawn=sometimes", "", false, tender), "VALIDATION_FAILED"},
		{"list with a bad limit", call(h.list, http.MethodGet, "?limit=0", "", false, tender), "VALIDATION_FAILED"},
		{"list with a bad cursor", call(h.list, http.MethodGet, "?cursor=@@", "", false, tender), "INVALID_CURSOR"},
		{"list on a malformed Tender", call(h.list, http.MethodGet, "", "", false, gin.Param{Key: "tender_id", Value: "x"}), "TENDER_NOT_FOUND"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.code, code(tt.w), tt.w.Body.String())
		})
	}
}
