package sealing

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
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
