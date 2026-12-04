package sealing

import (
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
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
		StalePricing: []struct{}{}, ExpiredCitations: []struct{}{}})
	assert.Equal(t, true, got["is_compiled_offer"])
	assert.Len(t, got["outstanding_returnables"], 1)
	assert.Equal(t, []struct{}{}, got["stale_pricing"], "phase 2 checks answer empty lists")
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

func TestArtifactApprovalRefusedBeforeTheService(t *testing.T) {
	path := "/api/v1/tenders/" + uuid.NewString() + "/deliverables/" + uuid.NewString() + "/approval"
	serveRefusals(t, []refusal{
		{name: "an approval with a body that is not JSON", method: http.MethodPost, path: path, body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
	})
}
