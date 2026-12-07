package sealing

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

func TestRiskRouteRefusals(t *testing.T) {
	h := &riskHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	tests := []struct {
		name string
		w    *httptest.ResponseRecorder
		code string
	}{
		{"get a malformed Tender", call(h.get, http.MethodGet, "", "", false, gin.Param{Key: "tender_id", Value: "x"}), "TENDER_NOT_FOUND"},
		{"get a bad version", call(h.get, http.MethodGet, "?version=x", "", false, tender), "VALIDATION_FAILED"},
		{"get version zero", call(h.get, http.MethodGet, "?version=0", "", false, tender), "VALIDATION_FAILED"},
		{"get a version above the column bound", call(h.get, http.MethodGet, "?version=2147483648", "", false, tender), "VALIDATION_FAILED"},
		{"get a version that wraps to version one", call(h.get, http.MethodGet, "?version=4294967297", "", false, tender), "VALIDATION_FAILED"},
		{"versions with a bad cursor", call(h.versions, http.MethodGet, "?cursor=@@", "", false, tender), "INVALID_CURSOR"},
		{"versions with a bad limit", call(h.versions, http.MethodGet, "?limit=0", "", false, tender), "VALIDATION_FAILED"},
		{"versions with a bad limit and a bad cursor", call(h.versions, http.MethodGet, "?limit=0&cursor=bad", "", false, tender), "INVALID_CURSOR"},
		{"recompute without a key", call(h.recompute, http.MethodPost, "", `{}`, false, tender), "IDEMPOTENCY_KEY_REQUIRED"},
		{"recompute with a body that names a field", call(h.recompute, http.MethodPost, "", `{"force":true}`, true, tender), "VALIDATION_FAILED"},
		{"recompute on a malformed Tender", call(h.recompute, http.MethodPost, "", `{}`, true, gin.Param{Key: "tender_id", Value: "x"}), "TENDER_NOT_FOUND"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.code, code(tt.w), tt.w.Body.String())
		})
	}
}

func TestRiskVersionBoundNamesTheParameter(t *testing.T) {
	w := call((&riskHandlers{}).get, http.MethodGet, "?version=4294967297", "", false, gin.Param{Key: "tender_id", Value: uuid.NewString()})
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), `"version"`)
}

func TestRiskResponseBody(t *testing.T) {
	tests := []struct {
		name        string
		profile     sealing.RiskProfile
		wantScore   string
		wantFactors string
		wantInputs  string
	}{
		{"a stored decimal score is a number and the inputs record is an object",
			sealing.RiskProfile{Score: "37.50", Factors: []sealing.RiskFactor{{Key: "payment", Score: 50, Weight: 3, FieldKeys: []string{"payment_days"}, DeviationIDs: []uuid.UUID{}}},
				Inputs: sealing.RiskInputsRecord{Signature: "abc", Positions: []sealing.ContractPosition{}, Deviations: []sealing.Deviation{}, OutcomeIDs: []uuid.UUID{}}},
			"37.5", `[{"key":"payment","score":50,"weight":3,"field_keys":["payment_days"],"deviation_ids":[]}]`,
			`{"signature":"abc","positions":[],"deviations":[],"outcome_ids":[]}`},
		{"a whole score has no decimals and empty factors are a list, not null",
			sealing.RiskProfile{Score: "100.00", Inputs: sealing.RiskInputsRecord{Signature: "def", Positions: []sealing.ContractPosition{}, Deviations: []sealing.Deviation{}, OutcomeIDs: []uuid.UUID{}}},
			"100", `[]`, `{"signature":"def","positions":[],"deviations":[],"outcome_ids":[]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := json.Marshal(riskJSON(tt.profile))
			require.NoError(t, err)
			var body map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &body))
			assert.Equal(t, tt.wantScore, string(body["score"]), "the score is a JSON number (§5.2.4.5)")
			assert.JSONEq(t, tt.wantFactors, string(body["factors"]))
			assert.JSONEq(t, tt.wantInputs, string(body["inputs"]))
		})
	}
}

func TestRiskVersionsOfAMalformedTenderAreRefused(t *testing.T) {
	serveRefusals(t, []refusal{
		{name: "the versions of a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/risk-profile/versions", status: 404, code: "TENDER_NOT_FOUND"},
	})
}
