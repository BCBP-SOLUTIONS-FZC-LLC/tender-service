//go:build e2e

package e2e_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDocumentsUploadIngestAndExtractThroughTheRunningServer uploads a document to the presigned staging URL and records
// it, lets the worker's encryption loop seal it into the document bucket, takes the ingestion pipeline's events from
// the worker's queue (received, classified, indexed), serves the decrypted content, and turns the generation service's
// ExtractionCompleted event into the Tender's first Key Tender Information version.
func TestDocumentsUploadIngestAndExtractThroughTheRunningServer(t *testing.T) {
	t.Parallel()
	tn := e2eNewTenant(t, e2eProfile)
	tender := tn.accepted("Water treatment plant")
	content := []byte("%PDF-1.4 invitation to tender: closing 15 January 2027, bid bond 2%")
	v := tn.uploaded(tender, "itt.pdf", content, "")
	versionID, documentID := v["version_id"].(string), v["document_id"].(string)
	e2eEventually(t, 30*time.Second, "the worker's encryption loop encrypts the version", func() bool {
		return e2eSuite.db.count(t, `SELECT count(*) FROM document_version WHERE tenant_id = $1 AND id = $2 AND encrypted_at IS NOT NULL`,
			tn.id, versionID) == 1
	})

	collection := uuid.New()
	tn.event("QUEUE_URL_LLM_DOCUMENT", "DocumentReceived", uuid.MustParse(versionID),
		map[string]any{"document_version_id": versionID, "collection_id": collection})
	tn.event("QUEUE_URL_LLM_DOCUMENT", "DocumentClassificationProposed", uuid.MustParse(versionID),
		map[string]any{"document_version_id": versionID, "document_role": "specification", "role_confidence": 0.93})
	e2eEventually(t, 30*time.Second, "the worker records the proposed role", func() bool {
		return e2eSuite.db.text(t, `SELECT document_role FROM document_version WHERE tenant_id = $1 AND id = $2`, tn.id, versionID) == "specification"
	})
	tn.event("QUEUE_URL_LLM_DOCUMENT", "DocumentIndexed", uuid.MustParse(versionID),
		map[string]any{"document_version_id": versionID, "role_version": 1})
	e2eEventually(t, 30*time.Second, "the worker records the indexed version", func() bool {
		return e2eSuite.db.text(t, `SELECT ingest_state::text FROM document_version WHERE tenant_id = $1 AND id = $2`, tn.id, versionID) == "indexed"
	})

	list := tn.call(tn.admin, http.MethodGet, "/api/v1/tenders/"+tender+"/documents", nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, list, 1)
	assert.Equal(t, documentID, list[0]["document_id"])
	got := tn.call(tn.admin, http.MethodGet, "/api/v1/tenders/"+tender+"/documents/"+documentID+"/versions/"+versionID+"/content", nil).
		ok(t, http.StatusOK)
	assert.Equal(t, content, got.Body, "the content route decrypts what the loop encrypted")

	tn.keyed(tn.admin, http.MethodPost, "/api/v1/tenders/"+tender+"/extractions", nil).ok(t, http.StatusAccepted)
	e2eEventually(t, 30*time.Second, "the worker's extraction loop starts an extraction at the generation service", func() bool {
		return len(tn.fake.extractionRequests()) > 0
	})
	request := tn.fake.extractionRequests()[0]
	assert.Equal(t, tender, request["tender_id"])
	assert.Equal(t, "tender_kti", request["schema_ref"])
	tn.fake.extraction("artefact-1", "v1", map[string]any{"evidence_tier": "SUPPORTED", "fields": map[string]any{
		"closing_date": map[string]any{"outcome": "found", "extracts": []any{map[string]any{"extract_id": "c1", "text": "15 January 2027"}},
			"interpretation": map[string]any{"value": "2027-01-15T12:00:00Z"}},
		"bid_bond": map[string]any{"outcome": "found", "extracts": []any{map[string]any{"extract_id": "b1", "text": "2%"}},
			"interpretation": map[string]any{"value": "2%"}},
	}})
	tn.event("QUEUE_URL_LLM_GENERATION", "ExtractionCompleted", uuid.MustParse(tender), map[string]any{
		"tender_id": tender, "artefact_id": "artefact-1", "artefact_version_id": "v1", "schema_version": "e2e-1",
		"trigger_document_version_id": versionID, "recipients": []any{}, "generation_id": "g1", "evidence_tier": "SUPPORTED",
	})
	var kti map[string]any
	e2eEventually(t, 30*time.Second, "the worker stores the Key Tender Information version", func() bool {
		r := tn.call(tn.admin, http.MethodGet, "/api/v1/tenders/"+tender+"/key-information", nil)
		if r.Status != http.StatusOK {
			return false
		}
		kti = r.JSON(t)
		return true
	})
	assert.EqualValues(t, 1, kti["version_no"])
	deadline := e2eSuite.db.text(t, `SELECT to_char(submission_deadline AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM tender
		WHERE tenant_id = $1 AND id = $2`, tn.id, tender)
	assert.Equal(t, "2027-01-15T12:00:00Z", deadline, "the extracted closing date is the Tender's submission deadline")

	tn.published("TenderDocumentVersionReceived", "TenderDocumentClassified", "TenderDocumentIndexed", "TenderKeyInformationExtracted")
	assert.Empty(t, tn.fake.unhandledCalls())
}
