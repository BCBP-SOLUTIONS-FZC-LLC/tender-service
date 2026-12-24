package sealing

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponseRouteRefusals(t *testing.T) {
	h := &responseHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	response := gin.Param{Key: "response_id", Value: uuid.NewString()}
	valid := `"kind":"eoi_reply","received_at":"2026-12-01T09:30:00Z"`
	many := strings.Repeat(`{"name":"a"},`, 50) + `{"name":"a"}`
	tests := []struct {
		name string
		w    *httptest.ResponseRecorder
		code string
	}{
		{"record without a key", call(h.record, http.MethodPost, "", `{`+valid+`}`, false, tender), "IDEMPOTENCY_KEY_REQUIRED"},
		{"record without a kind", call(h.record, http.MethodPost, "", `{"received_at":"2026-12-01T09:30:00Z"}`, true, tender), "VALIDATION_FAILED"},
		{"record with an unknown kind", call(h.record, http.MethodPost, "", `{"kind":"maybe","received_at":"2026-12-01T09:30:00Z"}`, true, tender), "VALIDATION_FAILED"},
		{"record without a time", call(h.record, http.MethodPost, "", `{"kind":"eoi_reply"}`, true, tender), "VALIDATION_FAILED"},
		{"record with an unknown field", call(h.record, http.MethodPost, "", `{`+valid+`,"extra":1}`, true, tender), "VALIDATION_FAILED"},
		{"record with a bad date", call(h.record, http.MethodPost, "", `{`+valid+`,"awarded_on":"12/03"}`, true, tender), "VALIDATION_FAILED"},
		{"record with a bad amount", call(h.record, http.MethodPost, "", `{`+valid+`,"contract_value":"1.234"}`, true, tender), "VALIDATION_FAILED"},
		{"record with a bad currency", call(h.record, http.MethodPost, "", `{`+valid+`,"currency":"aed"}`, true, tender), "VALIDATION_FAILED"},
		{"record with too many competitors", call(h.record, http.MethodPost, "", `{`+valid+`,"competitors":[`+many+`]}`, true, tender), "VALIDATION_FAILED"},
		{"record with a bad rank", call(h.record, http.MethodPost, "", `{`+valid+`,"competitors":[{"name":"a","rank":0}]}`, true, tender), "VALIDATION_FAILED"},
		{"record with a long reason", call(h.record, http.MethodPost, "", `{`+valid+`,"notes":"`+strings.Repeat("a", 5001)+`"}`, true, tender), "VALIDATION_FAILED"},
		{"record on a malformed Tender", call(h.record, http.MethodPost, "", `{}`, true, gin.Param{Key: "tender_id", Value: "x"}), "TENDER_NOT_FOUND"},
		{"correct without a time", call(h.correct, http.MethodPost, "", `{}`, true, tender, response), "VALIDATION_FAILED"},
		{"correct a malformed response", call(h.correct, http.MethodPost, "", `{}`, true, tender, gin.Param{Key: "response_id", Value: "x"}), "RESPONSE_NOT_FOUND"},
		{"get a malformed response", call(h.get, http.MethodGet, "", "", false, tender, gin.Param{Key: "response_id", Value: "x"}), "RESPONSE_NOT_FOUND"},
		{"list with an unknown kind", call(h.list, http.MethodGet, "?kind=maybe", "", false, tender), "VALIDATION_FAILED"},
		{"list with a bad flag", call(h.list, http.MethodGet, "?include_superseded=maybe", "", false, tender), "VALIDATION_FAILED"},
		{"list with a bad cursor", call(h.list, http.MethodGet, "?cursor=@@", "", false, tender), "INVALID_CURSOR"},
		{"list with a bad limit", call(h.list, http.MethodGet, "?limit=500", "", false, tender), "VALIDATION_FAILED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.code, code(tt.w), tt.w.Body.String())
		})
	}
}

func TestResponseRequestsRefusedBeforeTheService(t *testing.T) {
	serveRefusals(t, []refusal{
		{name: "a list for a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/counterparty-responses", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a correction of a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/counterparty-responses/" + uuid.NewString() + "/correction",
			body: `{}`, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a correction with a body that is not JSON", method: http.MethodPost,
			path:   "/api/v1/tenders/" + uuid.NewString() + "/counterparty-responses/" + uuid.NewString() + "/correction",
			status: 415, code: "UNSUPPORTED_MEDIA_TYPE", body: `x`, headers: []string{"Content-Type", "text/plain"}},
	})
}

func TestResponseBody_UnknownAwardKind_AnswersValidationFailedNamingTheField(t *testing.T) {
	tender := uuid.NewString()
	body := `{"kind":"award","received_at":"2026-12-01T09:30:00Z","favourable":true,"awarded_on":"2026-12-01","award_kind":"prize"}`
	key := []string{"Idempotency-Key", "award-kind-key"}
	serveRefusals(t, []refusal{
		{name: "recording", method: http.MethodPost, path: "/api/v1/tenders/" + tender + "/counterparty-responses", body: body,
			status: 400, code: "VALIDATION_FAILED", field: "award_kind", headers: key},
		{name: "correction", method: http.MethodPost,
			path: "/api/v1/tenders/" + tender + "/counterparty-responses/" + uuid.NewString() + "/correction", body: body,
			status: 400, code: "VALIDATION_FAILED", field: "award_kind", headers: key},
	})
}

func TestResponseBody_RefusedCompetitor_NamesItsEntry(t *testing.T) {
	h := &responseHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	response := gin.Param{Key: "response_id", Value: uuid.NewString()}
	body := `{"kind":"eoi_reply","received_at":"2026-12-01T09:30:00Z","competitors":[{"name":"a"},` +
		`{"name":"` + strings.Repeat("a", 201) + `","price":"x","currency":"aed","rank":0}]}`
	routes := map[string]*httptest.ResponseRecorder{
		"recording":  call(h.record, http.MethodPost, "", body, true, tender),
		"correction": call(h.correct, http.MethodPost, "", strings.Replace(body, `"kind":"eoi_reply",`, "", 1), true, tender, response),
	}
	for name, w := range routes {
		errorCode, fields := fieldsOf(t, w)

		assert.Equal(t, "VALIDATION_FAILED", errorCode, name)
		assert.Equal(t, []string{"competitors[1].name", "competitors[1].price", "competitors[1].currency", "competitors[1].rank"}, fields, name)
	}
}

func TestResponseList_InvalidParams_AnswersEveryRefusal(t *testing.T) {
	h := &responseHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	cases := []struct {
		name   string
		query  string
		status int
		code   string
		fields []string
	}{
		{"a limit, a kind and a flag all refused", "?limit=0&kind=x&include_superseded=x", http.StatusBadRequest, "VALIDATION_FAILED",
			[]string{"limit", "kind", "include_superseded"}},
		{"a bad cursor beside a bad limit", "?cursor=bad&limit=0", http.StatusBadRequest, "INVALID_CURSOR", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := call(h.list, http.MethodGet, tc.query, "", false, tender)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			var problem struct {
				ErrorCode        string `json:"errorCode"`
				ValidationErrors []struct {
					Field string `json:"field"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, tc.code, problem.ErrorCode)
			var got []string
			for _, e := range problem.ValidationErrors {
				got = append(got, e.Field)
			}
			assert.Equal(t, tc.fields, got, "all failures are collected before the service is called")
		})
	}
}
