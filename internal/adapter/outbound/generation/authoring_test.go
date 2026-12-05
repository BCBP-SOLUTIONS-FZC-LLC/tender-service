package generation

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func problem(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Retry-After", "30")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "about:blank", "title": code, "status": status, "errorCode": code})
}

func TestStartRunCarriesTheStarterAndMapsRefusals(t *testing.T) {
	dept := uuid.New()
	who := portauth.Caller{UserID: uuid.New(), Roles: []string{"member"}, Departments: map[uuid.UUID]identity.Level{dept: identity.LevelReviewer},
		Plan: "pro", FeatureFlags: []string{"assist"}, Residency: "eu"}
	run := uuid.New()
	answer := func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"generation_id": "g1", "artefact_id": "a1"})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/generations", r.URL.Path)
		assert.Equal(t, who.UserID.String(), r.Header.Get("x-user-id"), "the starter's own headers (§7.3.17 step 7)")
		assert.Equal(t, dept.String()+":reviewer", r.Header.Get("x-departments"))
		assert.Equal(t, "eu", r.Header.Get("x-residency-mode"))
		assert.Equal(t, run.String(), r.Header.Get("Idempotency-Key"), "the run id is the key")
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "automation", body["requested_mode"])
		assert.Equal(t, true, body["outline_gate"])
		answer(w)
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
	got, err := c.StartRun(context.Background(), uuid.New(), who, portauth.RunCall{RunID: run, Capability: "offer_db"})
	require.NoError(t, err)
	assert.Equal(t, "g1", got.GenerationID)

	cases := []struct {
		status     int
		code       string
		want       errcode.Code
		definitive bool
	}{
		{http.StatusTooManyRequests, "QUOTA_EXHAUSTED", errcode.GenerationQuotaExhausted, true},
		{http.StatusUnprocessableEntity, "PACK_INVALID", errcode.GenerationProfileInvalid, true},
		{http.StatusServiceUnavailable, "PACK_UNAVAILABLE", errcode.LlmUnavailable, false},
		{http.StatusNotFound, "PROFILE_VERSION_NOT_FOUND", errcode.ProfileVersionNotFound, true},
		{http.StatusConflict, "IDEMPOTENCY_KEY_CONFLICT", errcode.InternalError, true},
		{http.StatusBadRequest, "VALIDATION_FAILED", errcode.LlmUnavailable, false},
	}
	for _, tc := range cases {
		answer = func(w http.ResponseWriter) { problem(w, tc.status, tc.code) }
		_, err := c.StartRun(context.Background(), uuid.New(), who, portauth.RunCall{RunID: run})
		e, ok := errcode.As(err)
		require.True(t, ok, tc.code)
		assert.Equal(t, tc.want, e.Code, tc.code)
		assert.Equal(t, tc.definitive, errors.Is(err, portauth.ErrRefused), tc.code)
	}
}

// §16.10 answers any other failure 503 LLM_UNAVAILABLE, and §16.1.5 rule 5 answers a 401 500 INTERNAL_ERROR. Each answer
// that no row of §16.10 names is counted.
func TestRunAnswersCountACodeNoMappingCovers(t *testing.T) {
	tests := []struct {
		status  int
		code    string
		counted string
		want    errcode.Code
	}{
		{status: http.StatusBadRequest, code: "VALIDATION_FAILED", counted: "VALIDATION_FAILED", want: errcode.LlmUnavailable},
		{status: http.StatusUnauthorized, code: "MISSING_IDENTITY_HEADERS", counted: "MISSING_IDENTITY_HEADERS", want: errcode.InternalError},
		{status: http.StatusForbidden, code: "PLAN_NOT_RECOGNISED", want: errcode.InternalError},
		{status: http.StatusTooManyRequests, code: "QUOTA_EXHAUSTED", want: errcode.GenerationQuotaExhausted},
		{status: http.StatusNotFound, code: "ARTEFACT_NOT_FOUND", want: errcode.LlmUnavailable},
		{status: http.StatusTooManyRequests, code: "", want: errcode.LlmUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { problem(w, tt.status, tt.code) }))
			defer srv.Close()
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.counted != "" {
				m.EXPECT().PeerUnmapped("llm_generation", tt.counted)
			}
			c := New(peer.New("llm_generation", srv.URL, nil, peer.WithMetrics(m)), time.Second, time.Second)

			err := c.CancelRun(context.Background(), uuid.New(), portauth.Caller{UserID: uuid.New()}, "g1", "k")
			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, tt.want, e.Code)
		})
	}
}

func TestOutlineApprovalAnswers(t *testing.T) {
	var status int
	var code string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/generations/g1/outline/approve", r.URL.Path)
		if status == http.StatusAccepted {
			w.WriteHeader(status)
			return
		}
		problem(w, status, code)
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
	status = http.StatusAccepted
	require.NoError(t, c.ApproveOutline(context.Background(), uuid.New(), portauth.Caller{}, "g1", 2, "k"))
	status, code = http.StatusConflict, "WORKFLOW_STATE_CONFLICT"
	e, _ := errcode.As(c.ApproveOutline(context.Background(), uuid.New(), portauth.Caller{}, "g1", 2, "k"))
	assert.Equal(t, errcode.OutlineVersionStale, e.Code, "§16.10")
	code = "GATE_NOT_OPEN"
	e, _ = errcode.As(c.ApproveOutline(context.Background(), uuid.New(), portauth.Caller{}, "g1", 2, "k"))
	assert.Equal(t, errcode.OutlineNotReady, e.Code)
}

func TestSectionVersionReadsTextAndGroundedness(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/artefacts/a1/sections/scope/versions/3/content":
			_ = json.NewEncoder(w).Encode(map[string]any{"content": "Scope text."})
		case "/api/v1/artefacts/a1/versions/3":
			_ = json.NewEncoder(w).Encode(map[string]any{"sections": []map[string]any{
				{"section_ref": "method", "groundedness": map[string]any{"unsupported": 5}},
				{"section_ref": "scope", "groundedness": map[string]any{"unsupported": 2}},
			}})
		default:
			problem(w, http.StatusNotFound, "ARTEFACT_NOT_FOUND")
		}
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
	v, err := c.SectionVersion(context.Background(), uuid.New(), "a1", "scope", "3")
	require.NoError(t, err)
	assert.Equal(t, "Scope text.", v.Text)
	assert.Equal(t, 2, v.Unsupported, "the Section's own groundedness (§7.3.20 step 15)")
	_, err = c.SectionVersion(context.Background(), uuid.New(), "a2", "scope", "3")
	e, _ := errcode.As(err)
	assert.Equal(t, errcode.GenerationVersionNotFound, e.Code)
}

func TestDraftStreamsTheFrames(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
		if r.URL.Path == "/api/v1/artefacts/a1/sections/scope/regenerate" {
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			assert.Equal(t, "v2", body["base_version_id"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: draft\ndata: {}\n\n")
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
	for _, call := range []portauth.DraftCall{
		{SectionRef: "scope", Key: "k"},
		{SectionRef: "scope", Key: "k", Regenerate: &portauth.Regeneration{ArtefactID: "a1", BaseVersionID: "v2"}},
	} {
		body, err := c.Draft(context.Background(), uuid.New(), portauth.Caller{}, call)
		require.NoError(t, err)
		got, err := io.ReadAll(body)
		require.NoError(t, err)
		require.NoError(t, body.Close())
		assert.Equal(t, "event: draft\ndata: {}\n\n", string(got))
	}
}

func TestDraftSendsTheRecipientsAndRefusals(t *testing.T) {
	dept := uuid.New()
	var recipients any
	status, code := http.StatusOK, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		recipients = body["recipients"]
		if status != http.StatusOK {
			problem(w, status, code)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: draft\ndata: {}\n\n")
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
	open := func(rs []portauth.Recipient) error {
		body, err := c.Draft(context.Background(), uuid.New(), portauth.Caller{}, portauth.DraftCall{SectionRef: "scope", Key: "k", Recipients: rs})
		if err == nil {
			require.NoError(t, body.Close())
		}
		return err
	}

	require.NoError(t, open(nil))
	assert.Equal(t, []any{}, recipients, "no recipients go as an empty list, never null")
	require.NoError(t, open([]portauth.Recipient{{Kind: "department", ID: dept}}))
	assert.Equal(t, []any{map[string]any{"kind": "department", "id": dept.String()}}, recipients)

	status, code = http.StatusRequestEntityTooLarge, "USER_INPUT_OVER_BUDGET"
	e, ok := errcode.As(open(nil))
	require.True(t, ok)
	assert.Equal(t, errcode.UserInputOverBudget, e.Code, "a refused stream opens no body (§16.10)")
	status, code = http.StatusServiceUnavailable, ""
	e, ok = errcode.As(open(nil))
	require.True(t, ok)
	assert.Equal(t, errcode.LlmUnavailable, e.Code)
}

func TestRunReadsTheRunState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/generations/g1" {
			problem(w, http.StatusNotFound, "GENERATION_NOT_FOUND")
			return
		}
		assert.Equal(t, "iam-system", r.Header.Get("x-user-id"))
		_, _ = w.Write([]byte(`{"generation_id":"g1","artefact_id":"a1","status":"running","current_stage":"drafting",
			"failure_reason":null,"outline":{"state":"awaiting_approval","version":3,"sections":[{"ref":"scope","type":"narrative"}]},
			"progress":{"complete":2,"total":5}}`))
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)

	got, err := c.Run(context.Background(), uuid.New(), "g1")
	require.NoError(t, err)
	assert.Equal(t, "g1", got.GenerationID)
	assert.Equal(t, "a1", got.ArtefactID)
	assert.Equal(t, "running", got.Status)
	assert.Equal(t, "awaiting_approval", got.OutlineState)
	require.NotNil(t, got.OutlineVersion)
	assert.Equal(t, 3, *got.OutlineVersion)
	assert.Equal(t, []portauth.OutlineEntry{{Ref: "scope", Type: "narrative"}}, got.OutlineSections)
	require.NotNil(t, got.Stage)
	assert.Equal(t, "drafting", *got.Stage)
	assert.Nil(t, got.Reason)
	assert.Equal(t, 2, got.SectionsComplete)
	assert.Equal(t, 5, got.SectionsTotal)

	_, err = c.Run(context.Background(), uuid.New(), "g2")
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.GenerationNotFound, e.Code, "a missing run is its own answer")
}

func TestCancelRunSendsTheKeyAndMapsRefusals(t *testing.T) {
	var gotKey, gotPath string
	status, code := http.StatusAccepted, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotPath = r.Header.Get("Idempotency-Key"), r.URL.Path
		if status == http.StatusAccepted {
			w.WriteHeader(status)
			return
		}
		problem(w, status, code)
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
	cancel := func() error {
		return c.CancelRun(context.Background(), uuid.New(), portauth.Caller{UserID: uuid.New()}, "g1", "key-1")
	}

	require.NoError(t, cancel())
	assert.Equal(t, "/api/v1/generations/g1/cancel", gotPath)
	assert.Equal(t, "key-1", gotKey)

	cases := []struct {
		status int
		code   string
		want   errcode.Code
	}{
		{http.StatusConflict, "TENDER_CLOSED", errcode.TenderClosed},
		{http.StatusForbidden, "TENANT_NOT_ACTIVE", errcode.TenantNotActive},
		{http.StatusUnprocessableEntity, "PACK_UNAVAILABLE", errcode.ProfileUnresolvable},
		{http.StatusNotFound, "GENERATION_NOT_FOUND", errcode.LlmUnavailable},
		{http.StatusConflict, "SOMETHING_NEW", errcode.LlmUnavailable},
	}
	for _, tc := range cases {
		status, code = tc.status, tc.code
		err := cancel()
		e, ok := errcode.As(err)
		require.True(t, ok, tc.code)
		assert.Equal(t, tc.want, e.Code, tc.code)
	}

	status, code = http.StatusTooManyRequests, "QUOTA_EXHAUSTED"
	err := cancel()
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.GenerationQuotaExhausted, e.Code)
	assert.Equal(t, 30*time.Second, e.RetryAfter, "the answer's Retry-After rides on the error")
	assert.ErrorIs(t, err, portauth.ErrRefused)
}

func TestSectionVersionAnswersAMissingVersionRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/artefacts/a1/sections/scope/versions/3/content" {
			_ = json.NewEncoder(w).Encode(map[string]any{"content": "Scope text."})
			return
		}
		problem(w, http.StatusNotFound, "ARTEFACT_NOT_FOUND")
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
	_, err := c.SectionVersion(context.Background(), uuid.New(), "a1", "scope", "3")
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.GenerationVersionNotFound, e.Code, "the text read, the groundedness read refused")
}
