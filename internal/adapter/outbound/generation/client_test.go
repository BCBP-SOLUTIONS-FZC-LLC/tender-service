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
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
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
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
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

func TestReadExtraction(t *testing.T) {
	version := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/artefacts/a1/versions/v2", r.URL.Path)
		_, _ = w.Write([]byte(`{"evidence_tier":"SUPPORTED","fields":{
			"submission_deadline":{"value":"2027-01-15","provenance":[{"document_id":"d1","document_version":"` + version.String() + `",
				"chunk_id":"c7","clause_ref":"2.1","page":3,"path":"/tender.pdf","excerpt":"Bids are due on 15 January 2027"}]},
			"offer_validity":{"value":90,"provenance":[{"document_version":"not-a-uuid","chunk_id":"c9","excerpt":"valid for 90 days"}]},
			"site_visit":{"value":null,"gap":true,"gap_reason":"not_applicable"},
			"insurance":{"value":null,"gap":true,"gap_reason":"no_supporting_evidence"}}}`))
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
	info, err := c.ReadExtraction(context.Background(), uuid.New(), "a1", "v2")
	require.NoError(t, err)
	assert.Equal(t, "SUPPORTED", info.EvidenceGrade)
	require.Len(t, info.Fields, 4)

	due, _ := info.Field("submission_deadline")
	assert.Equal(t, documents.OutcomeFound, due.Outcome)
	assert.Equal(t, documents.Unverified, due.Verification)
	assert.Equal(t, map[string]any{"value": "2027-01-15"}, due.Interpretation, "the value is the interpretation")
	page, path := 3, "/tender.pdf"
	assert.Equal(t, []documents.Extract{{ID: "c7", Text: "Bids are due on 15 January 2027", DocumentVersionID: &version, Page: &page, Path: &path}},
		due.Extracts, "each provenance excerpt is an extract with its source")

	validity, _ := info.Field("offer_validity")
	assert.Equal(t, map[string]any{"value": float64(90)}, validity.Interpretation)
	require.Len(t, validity.Extracts, 1)
	assert.Nil(t, validity.Extracts[0].DocumentVersionID, "a version that is not an id is left out")

	visit, _ := info.Field("site_visit")
	assert.Equal(t, documents.OutcomeNotApplicable, visit.Outcome)
	assert.Nil(t, visit.Interpretation)
	assert.NotNil(t, visit.Extracts)
	ins, _ := info.Field("insurance")
	assert.Equal(t, documents.OutcomeNoSupport, ins.Outcome)
}

func TestStartExtractionSendsNoDocumentsAsAnEmptyList(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
	require.NoError(t, c.StartExtraction(context.Background(), portdoc.ExtractionCall{TenantID: uuid.New(), TenderID: uuid.New(), IdempotencyKey: "k"}))
	assert.Equal(t, []any{}, got["document_ids"], "no documents go as an empty list, never null")
	assert.Equal(t, []any{}, got["recipients"])
}

func TestStartExtractionRefusals(t *testing.T) {
	var code string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		problem(w, http.StatusConflict, code)
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
	call := portdoc.ExtractionCall{TenantID: uuid.New(), TenderID: uuid.New(), IdempotencyKey: "k"}
	for answer, want := range map[string]errcode.Code{
		"TENDER_CLOSED":     errcode.TenderClosed,
		"TENANT_NOT_ACTIVE": errcode.TenantNotActive,
		"SOMETHING_NEW":     errcode.InternalError,
	} {
		code = answer
		e, ok := errcode.As(c.StartExtraction(context.Background(), call))
		require.True(t, ok, answer)
		assert.Equal(t, want, e.Code, answer)
	}
}

func TestStartExtractionCountsOnlyACodeNoMappingCovers(t *testing.T) {
	tests := []struct {
		status  int
		code    string
		counted bool
	}{
		{status: http.StatusConflict, code: "SOMETHING_NEW", counted: true},
		{status: http.StatusConflict, code: "IDEMPOTENCY_KEY_CONFLICT"},
		{status: http.StatusConflict, code: "TENDER_CLOSED"},
		{status: http.StatusConflict, code: "GATE_NOT_OPEN"},
		{status: http.StatusTooManyRequests, code: "QUOTA_EXHAUSTED"},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { problem(w, tt.status, tt.code) }))
			defer srv.Close()
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.counted {
				m.EXPECT().PeerUnmapped("llm_generation", tt.code)
			}
			c := New(peer.New("llm_generation", srv.URL, nil, peer.WithMetrics(m)), time.Second, time.Second)

			err := c.StartExtraction(context.Background(), portdoc.ExtractionCall{TenantID: uuid.New(), TenderID: uuid.New(), IdempotencyKey: "k"})
			require.Error(t, err)
		})
	}
}

func TestReadExtractionTakesAStructuredValueWholeAndMapsRefusals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/artefacts/a1/versions/v2" {
			problem(w, http.StatusConflict, "TENDER_CLOSED")
			return
		}
		_, _ = w.Write([]byte(`{"fields":{"bid_bond":{"value":{"percent":2,"currency":"AED"}},"retention":{"value":null}}}`))
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)

	info, err := c.ReadExtraction(context.Background(), uuid.New(), "a1", "v2")
	require.NoError(t, err)
	bond, ok := info.Field("bid_bond")
	require.True(t, ok)
	assert.Equal(t, map[string]any{"percent": float64(2), "currency": "AED"}, bond.Interpretation, "an object value is the interpretation as it is")
	retention, _ := info.Field("retention")
	assert.Equal(t, documents.OutcomeNoSupport, retention.Outcome, "a null value with no gap flag has no support")

	_, err = c.ReadExtraction(context.Background(), uuid.New(), "a2", "v2")
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.TenderClosed, e.Code)
}
