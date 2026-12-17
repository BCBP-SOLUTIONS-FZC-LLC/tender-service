package sealing

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

func TestArtifactRouteRefusals(t *testing.T) {
	h := &artifactHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	deliverable := gin.Param{Key: "deliverable_id", Value: uuid.NewString()}
	tests := []struct {
		name string
		code string
		fn   gin.HandlerFunc
		args []gin.Param
		qs   string
		key  bool
	}{
		{"list with an unknown state", "VALIDATION_FAILED", h.list, []gin.Param{tender, deliverable}, "?state=open", false},
		{"list with a bad cursor", "INVALID_CURSOR", h.list, []gin.Param{tender, deliverable}, "?cursor=@@", false},
		{"list with a bad limit", "VALIDATION_FAILED", h.list, []gin.Param{tender, deliverable}, "?limit=0", false},
		{"list on a malformed Tender", "TENDER_NOT_FOUND", h.list, []gin.Param{{Key: "tender_id", Value: "x"}, deliverable}, "", false},
		{"list on a malformed Deliverable", "DELIVERABLE_NOT_FOUND", h.list, []gin.Param{tender, {Key: "deliverable_id", Value: "x"}}, "", false},
		{"render without a key", "IDEMPOTENCY_KEY_REQUIRED", h.render, []gin.Param{tender, deliverable}, "", false},
		{"render on a malformed Tender", "TENDER_NOT_FOUND", h.render, []gin.Param{{Key: "tender_id", Value: "x"}, deliverable}, "", true},
		{"checks on a malformed Deliverable", "DELIVERABLE_NOT_FOUND", h.checks, []gin.Param{tender, {Key: "deliverable_id", Value: "x"}}, "", false},
		{"approve without a key", "IDEMPOTENCY_KEY_REQUIRED", h.approve, []gin.Param{tender, deliverable}, "", false},
		{"approve on a malformed Deliverable", "DELIVERABLE_NOT_FOUND", h.approve, []gin.Param{tender, {Key: "deliverable_id", Value: "x"}}, "", true},
		{"get a malformed artifact", "ARTIFACT_NOT_FOUND", h.get, []gin.Param{tender, {Key: "artifact_id", Value: "x"}}, "", false},
		{"download a malformed artifact", "ARTIFACT_NOT_FOUND", h.content, []gin.Param{tender, {Key: "artifact_id", Value: "x"}}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := call(tt.fn, http.MethodGet, tt.qs, "", tt.key, tt.args...)
			assert.Equal(t, tt.code, code(w), w.Body.String())
		})
	}
}

func TestArtifactList_InvalidParams_AnswersEveryRefusal(t *testing.T) {
	h := &artifactHandlers{}
	args := []gin.Param{{Key: "tender_id", Value: uuid.NewString()}, {Key: "deliverable_id", Value: uuid.NewString()}}
	cases := []struct {
		name   string
		query  string
		code   string
		fields []string
	}{
		{"a bad limit and a bad state both refused", "?limit=0&state=bad", "VALIDATION_FAILED", []string{"limit", "state"}},
		{"a bad cursor beside a bad limit", "?cursor=bad&limit=0", "INVALID_CURSOR", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := call(h.list, http.MethodGet, tc.query, "", false, args...)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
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

func TestArtifactJSONNamesTheContentRouteOfALiveArtifact(t *testing.T) {
	tender, id := uuid.New(), uuid.New()
	live := artifactJSON(tender, sealing.Artifact{ID: id, State: sealing.ArtifactRendered})
	assert.Equal(t, "/api/v1/tenders/"+tender.String()+"/artifacts/"+id.String()+"/content", live["download_url"])
	assert.Equal(t, []uuid.UUID{}, live["source_versions"])
	assert.Nil(t, live["download_expires_at"])
	voided := artifactJSON(tender, sealing.Artifact{ID: id, State: sealing.ArtifactVoided})
	assert.Nil(t, voided["download_url"], "a voided artifact carries no content route (§7.4.11 step 3)")
}

func TestChecksJSONListsEveryCheck(t *testing.T) {
	got := checksJSON(svcseal.Checks{IsCompiledOffer: true, OutstandingReturnables: []svcseal.Returnable{{Key: "bid_bond", Name: "bid_bond", Mark: "outstanding"}},
		StalePricing: []portcomm.StalePrice{}, ExpiredCitations: []struct{}{}})
	assert.Equal(t, true, got["is_compiled_offer"])
	assert.Len(t, got["outstanding_returnables"], 1)
	assert.Equal(t, []gin.H{}, got["stale_pricing"], "no differing price answers an empty list")
	assert.Equal(t, []struct{}{}, got["expired_citations"])
}

func TestChecksJSONRendersAStalePrice(t *testing.T) {
	pkg := uuid.New()
	sent, selected, aed := "500.00", "450.00", "AED"
	got := checksJSON(svcseal.Checks{StalePricing: []portcomm.StalePrice{{PackageID: pkg, PriceSent: &sent, CurrencySent: &aed, PriceSelected: &selected, CurrencySelected: &aed}},
		PriceRestingOnSuperseded: true})
	assert.Equal(t, []gin.H{{"package_id": pkg, "price_sent": "500.00", "currency_sent": "AED", "price_selected": "450.00", "currency_selected": "AED"}}, got["stale_pricing"])
	assert.Equal(t, true, got["price_decision_resting_on_superseded_prices"])
}

func TestChecksJSONLeavesOutThePriceAPackageLacks(t *testing.T) {
	pkg := uuid.New()
	selected := "450.00"
	got := checksJSON(svcseal.Checks{StalePricing: []portcomm.StalePrice{{PackageID: pkg, PriceSelected: &selected}}})
	assert.Equal(t, []gin.H{{"package_id": pkg, "price_selected": "450.00"}}, got["stale_pricing"])
}

func TestApproveRequestRefusals(t *testing.T) {
	h := &artifactHandlers{}
	args := []gin.Param{{Key: "tender_id", Value: uuid.NewString()}, {Key: "deliverable_id", Value: uuid.NewString()}}
	hash := strings.Repeat("a", 64)
	tests := map[string]string{
		"no body fields":          `{}`,
		"no artifact":             `{"rendered_hash":"` + hash + `"}`,
		"a short hash":            `{"artifact_id":"` + uuid.NewString() + `","rendered_hash":"abc"}`,
		"an upper-case hash":      `{"artifact_id":"` + uuid.NewString() + `","rendered_hash":"` + strings.ToUpper(hash) + `"}`,
		"an outcome over 32":      `{"artifact_id":"` + uuid.NewString() + `","rendered_hash":"` + hash + `","outcome":"` + strings.Repeat("o", 33) + `"}`,
		"a malformed artifact id": `{"artifact_id":"x","rendered_hash":"` + hash + `"}`,
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			w := call(h.approve, http.MethodPost, "", body, true, args...)
			assert.Equal(t, "VALIDATION_FAILED", code(w), w.Body.String())
		})
	}
}

func TestApproveRequest_OutcomeOtherThanApproved_NamesTheOutcomeField(t *testing.T) {
	h := &artifactHandlers{}
	args := []gin.Param{{Key: "tender_id", Value: uuid.NewString()}, {Key: "deliverable_id", Value: uuid.NewString()}}
	for _, outcome := range []string{"rejected", "Approved", "return"} {
		body := `{"artifact_id":"` + uuid.NewString() + `","rendered_hash":"` + strings.Repeat("a", 64) + `","outcome":"` + outcome + `"}`
		w := call(h.approve, http.MethodPost, "", body, true, args...)
		require.Equal(t, http.StatusBadRequest, w.Code, outcome+": "+w.Body.String())
		assert.Equal(t, "VALIDATION_FAILED", code(w))
		assert.Contains(t, w.Body.String(), `"field":"outcome"`, "the outcome is named")
	}
}

func TestArtifactApprovalRefusedBeforeTheService(t *testing.T) {
	path := "/api/v1/tenders/" + uuid.NewString() + "/deliverables/" + uuid.NewString() + "/approval"
	serveRefusals(t, []refusal{
		{name: "an approval with a body that is not JSON", method: http.MethodPost, path: path, body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
	})
}

func TestArtifactJSON_SealedArtifact_CarriesEverySealField(t *testing.T) {
	tender, approver, department := uuid.New(), uuid.New(), uuid.New()
	authTime := time.Date(2026, 3, 1, 9, 30, 0, 0, time.UTC)
	sealedAt := time.Date(2026, 3, 1, 9, 31, 0, 0, time.UTC)
	sealedHash, embedded, signature, keyVersion := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64), 3
	a := sealing.Artifact{
		ID: uuid.New(), DeliverableID: uuid.New(), State: sealing.ArtifactSealed, RenderingTemplate: sealing.TemplatePlain,
		SealedHash: &sealedHash, EmbeddedFileHash: &embedded, ApproverID: &approver, ApproverDepartmentID: &department,
		SignatureImageHash: &signature, AuthTime: &authTime, SealingKeyVersion: &keyVersion, SealedAt: &sealedAt,
		TwoPersonRuleOffReason: new("one estimator on site"),
	}
	raw, err := json.Marshal(artifactJSON(tender, a))
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))

	assert.Equal(t, "sealed", got["state"])
	assert.Equal(t, sealedHash, got["sealed_hash"])
	assert.Equal(t, embedded, got["embedded_file_hash"])
	assert.Equal(t, approver.String(), got["approver_user_id"])
	assert.Equal(t, department.String(), got["approver_department_id"])
	assert.Equal(t, signature, got["signature_image_hash"])
	assert.Equal(t, "2026-03-01T09:30:00Z", got["auth_time"])
	assert.EqualValues(t, keyVersion, got["sealing_key_version"])
	assert.Equal(t, "2026-03-01T09:31:00Z", got["sealed_at"])
	assert.Equal(t, "one estimator on site", got["two_person_rule_off_reason"])
	assert.NotContains(t, artifactJSON(tender, sealing.Artifact{State: sealing.ArtifactSealed}), "two_person_rule_off_reason")
}

func TestApprovalJSON_TwoPersonRuleOff_ShowsTheReason(t *testing.T) {
	a := sealing.Artifact{ID: uuid.New(), State: sealing.ArtifactSealed}
	assert.NotContains(t, approvalJSON(svcseal.Approved{Artifact: a}), "two_person_rule_off_reason")
	a.TwoPersonRuleOffReason = new("one estimator on site")
	assert.Equal(t, "one estimator on site", approvalJSON(svcseal.Approved{Artifact: a})["two_person_rule_off_reason"])
}

func TestArtifactJSON_ArtifactByState_SetsTheDownloadUrlOnlyWhenLive(t *testing.T) {
	cases := []struct {
		name string
		live bool
		st   sealing.ArtifactState
	}{
		{"an unattached artifact", true, sealing.ArtifactUnattached},
		{"a sealed artifact", true, sealing.ArtifactSealed},
		{"a voided artifact", false, sealing.ArtifactVoided},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tender, id := uuid.New(), uuid.New()
			got := artifactJSON(tender, sealing.Artifact{ID: id, State: tc.st})
			assert.Equal(t, string(tc.st), string(got["state"].(sealing.ArtifactState)))
			if !tc.live {
				assert.Nil(t, got["download_url"])
				return
			}
			assert.Equal(t, "/api/v1/tenders/"+tender.String()+"/artifacts/"+id.String()+"/content", got["download_url"])
		})
	}
}
