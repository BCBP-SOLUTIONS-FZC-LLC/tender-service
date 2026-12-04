package generation

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

func TestStartExtraction(t *testing.T) {
	var got map[string]any
	var header http.Header
	status := http.StatusAccepted
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/extractions/async", r.URL.Path)
		header = r.Header
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		w.WriteHeader(status)
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second)
	tender, dept, doc := uuid.New(), uuid.New(), uuid.New()
	call := portdoc.ExtractionCall{TenantID: uuid.New(), TenderID: tender, SchemaRef: "tender_kti", ProfileVersion: "7",
		TriggerVersion: &doc, DocumentIDs: []uuid.UUID{doc}, Departments: []uuid.UUID{dept}, IdempotencyKey: "k1",
		Plan: "pro", FeatureFlags: []string{"kti", "assist"}}
	require.NoError(t, c.StartExtraction(context.Background(), call))
	assert.Equal(t, "k1", header.Get("Idempotency-Key"))
	assert.Equal(t, "pro", header.Get("x-plan"))
	assert.Equal(t, "kti,assist", header.Get("x-feature-flags"))
	assert.Equal(t, "iam-system", header.Get("x-user-id"))
	assert.Equal(t, "tender", got["domain"])
	assert.Equal(t, tender.String(), got["tender_id"])
	assert.Equal(t, []any{map[string]any{"kind": "department", "id": dept.String()}}, got["recipients"])

	status = http.StatusBadGateway
	err := c.StartExtraction(context.Background(), call)
	_, coded := errcode.As(err)
	assert.False(t, coded, "an outage is repeated")
	status = http.StatusTooManyRequests
	_, coded = errcode.As(c.StartExtraction(context.Background(), call))
	assert.False(t, coded, "so is a quota answer")
	status = http.StatusConflict
	_, coded = errcode.As(c.StartExtraction(context.Background(), call))
	assert.True(t, coded, "a refusal is not")
}
