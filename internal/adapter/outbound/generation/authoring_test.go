package generation

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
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
		{http.StatusConflict, "TENDER_CLOSED", errcode.TenderClosed, true},
		{http.StatusForbidden, "TENANT_NOT_ACTIVE", errcode.TenantNotActive, true},
		{http.StatusRequestEntityTooLarge, "USER_INPUT_OVER_BUDGET", errcode.UserInputOverBudget, true},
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

func TestAGateNotOpenOutsideAnOutlineApprovalIsAnInternalError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		problem(w, http.StatusConflict, "GATE_NOT_OPEN")
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)

	err := c.CancelRun(context.Background(), uuid.New(), portauth.Caller{UserID: uuid.New()}, "g1", "k")

	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.InternalError, e.Code, "§16.10")
}

func TestOutlineApprovalAnswers(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		code    string
		counted string
		want    errcode.Code
	}{
		{name: "a stale version", status: http.StatusConflict, code: "WORKFLOW_STATE_CONFLICT", want: errcode.OutlineVersionStale},
		{name: "a gate that is not open", status: http.StatusConflict, code: "GATE_NOT_OPEN", want: errcode.OutlineNotReady},
		{name: "a closed Tender", status: http.StatusConflict, code: "TENDER_CLOSED", want: errcode.TenderClosed},
		{name: "a key reused with another body", status: http.StatusConflict, code: "IDEMPOTENCY_KEY_CONFLICT", want: errcode.InternalError},
		{name: "any other conflict is counted", status: http.StatusConflict, code: "SOMETHING_NEW", counted: "SOMETHING_NEW", want: errcode.InternalError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/generations/g1/outline/approve", r.URL.Path)
				problem(w, tt.status, tt.code)
			}))
			defer srv.Close()
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.counted != "" {
				m.EXPECT().PeerUnmapped("llm_generation", tt.counted).Times(1)
			}
			c := New(peer.New("llm_generation", srv.URL, nil, peer.WithMetrics(m)), time.Second, time.Second)

			e, ok := errcode.As(c.ApproveOutline(context.Background(), uuid.New(), portauth.Caller{}, "g1", 2, "k"))

			require.True(t, ok)
			assert.Equal(t, tt.want, e.Code)
		})
	}
	accepted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }))
	defer accepted.Close()
	c := New(peer.New("llm_generation", accepted.URL, nil), time.Second, time.Second)
	require.NoError(t, c.ApproveOutline(context.Background(), uuid.New(), portauth.Caller{}, "g1", 2, "k"))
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

func TestSectionVersionReadsTheSectionsCitedDocumentVersions(t *testing.T) {
	own, other := uuid.New(), uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cited := func(versions ...string) map[string]any {
			list := make([]map[string]any, 0, len(versions))
			for _, v := range versions {
				list = append(list, map[string]any{"document_id": uuid.NewString(), "document_version": v})
			}
			return map[string]any{"unsupported": 0, "cited_document_versions": list}
		}
		switch r.URL.Path {
		case "/api/v1/artefacts/a1/sections/scope/versions/3/content":
			_ = json.NewEncoder(w).Encode(map[string]any{"content": "Scope text."})
		case "/api/v1/artefacts/a1/versions/3":
			_ = json.NewEncoder(w).Encode(map[string]any{"sections": []map[string]any{
				{"section_ref": "method", "groundedness": cited(other.String())},
				{"section_ref": "scope", "groundedness": cited(own.String(), "not-a-version")},
			}})
		}
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
	v, err := c.SectionVersion(context.Background(), uuid.New(), "a1", "scope", "3")
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{own}, v.Cited, "the Section's own cited versions; one that is not a UUID is left out (§7.3.6 step 7)")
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

func TestRunAndCancelRunReportARunTheSubsystemDoesNotHave(t *testing.T) {
	status, code := http.StatusNotFound, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if code == "" {
			w.WriteHeader(status)
			return
		}
		problem(w, status, code)
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
	calls := map[string]func() error{
		"read": func() error {
			_, err := c.Run(context.Background(), uuid.New(), "g1")
			return err
		},
		"cancel": func() error {
			return c.CancelRun(context.Background(), uuid.New(), portauth.Caller{UserID: uuid.New()}, "g1", "k")
		},
	}
	for name, call := range calls {
		for _, unknown := range []string{"GENERATION_NOT_FOUND", "ARTEFACT_NOT_FOUND"} {
			status, code = http.StatusNotFound, unknown
			assert.ErrorIs(t, call(), portauth.ErrRunUnknown, "%s %s", name, unknown)
		}
		for _, other := range []struct {
			status int
			code   string
		}{{http.StatusNotFound, ""}, {http.StatusNotFound, "COLLECTION_NOT_FOUND"}, {http.StatusConflict, "GENERATION_NOT_FOUND"}} {
			status, code = other.status, other.code
			err := call()
			require.Error(t, err)
			assert.NotErrorIs(t, err, portauth.ErrRunUnknown, "%s %d %q", name, other.status, other.code)
		}
	}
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

	status, code = http.StatusConflict, "WORKFLOW_STATE_CONFLICT"
	assert.ErrorIs(t, cancel(), portauth.ErrRunEnded, "the subsystem refuses a cancel of a run that has ended")
	status, code = http.StatusConflict, "TENDER_CLOSED"
	assert.NotErrorIs(t, cancel(), portauth.ErrRunEnded)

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

func TestDraft_ArtefactNotFound_AnswersNotFoundOnARegenerationAndUnavailableOnAPlainDraft(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		problem(w, http.StatusNotFound, "ARTEFACT_NOT_FOUND")
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	c := New(peer.New("llm_generation", srv.URL, nil, peer.WithMetrics(m)), time.Second, time.Second)
	cases := []struct {
		name string
		call portauth.DraftCall
		want errcode.Code
	}{
		{name: "a regeneration", want: errcode.GenerationNotFound,
			call: portauth.DraftCall{SectionRef: "scope", Key: "k", Regenerate: &portauth.Regeneration{ArtefactID: "a1", BaseVersionID: "v2"}}},
		{name: "a plain draft", want: errcode.LlmUnavailable, call: portauth.DraftCall{SectionRef: "scope", Key: "k"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := c.Draft(context.Background(), uuid.New(), portauth.Caller{UserID: uuid.New()}, tc.call)

			assert.Nil(t, body, "a refused stream opens no body")
			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, tc.want, e.Code)
		})
	}
}

func TestDraft_PeerQuotaExhausted_AnswersGenerationQuotaExhaustedWithThePeersRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		problem(w, http.StatusTooManyRequests, "QUOTA_EXHAUSTED")
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	c := New(peer.New("llm_generation", srv.URL, nil, peer.WithMetrics(m)), time.Second, time.Second)

	body, err := c.Draft(context.Background(), uuid.New(), portauth.Caller{UserID: uuid.New()}, portauth.DraftCall{SectionRef: "scope", Key: "k"})

	assert.Nil(t, body, "a refused stream opens no body")
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.GenerationQuotaExhausted, e.Code)
	assert.Equal(t, 30*time.Second, e.RetryAfter)
	assert.ErrorIs(t, err, portauth.ErrRefused)
}

func TestDraft_PeerUnauthorized_AnswersInternalErrorAndCountsTheAnswerOnce(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		problem(w, http.StatusUnauthorized, "MISSING_IDENTITY_HEADERS")
	}))
	defer srv.Close()
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().PeerUnmapped("llm_generation", "MISSING_IDENTITY_HEADERS").Times(1)
	c := New(peer.New("llm_generation", srv.URL, nil, peer.WithMetrics(m)), time.Second, time.Second)

	body, err := c.Draft(context.Background(), uuid.New(), portauth.Caller{UserID: uuid.New()}, portauth.DraftCall{SectionRef: "scope", Key: "k"})

	assert.Nil(t, body)
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.InternalError, e.Code, "a wrong identity is not shown as an outage")
}

func TestDraft_RepeatedKey_ForwardsTheKeyOnEveryOpenedStream(t *testing.T) {
	var mu sync.Mutex
	var keys [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys = append(keys, r.Header.Values("Idempotency-Key"))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: draft\ndata: {}\n\n")
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)
	cases := []struct {
		name string
		key  string
		want []string
	}{
		{"the first call carries the key", "key-1", []string{"key-1"}},
		{"a repeat opens a second stream with the same key", "key-1", []string{"key-1"}},
		{"a call without a key sends none", "", nil},
	}
	for _, tc := range cases {
		body, err := c.Draft(context.Background(), uuid.New(), portauth.Caller{UserID: uuid.New()}, portauth.DraftCall{SectionRef: "scope", Key: tc.key})
		require.NoError(t, err, tc.name)
		_, err = io.ReadAll(body)
		require.NoError(t, err, tc.name)
		require.NoError(t, body.Close())

		mu.Lock()
		assert.Equal(t, tc.want, keys[len(keys)-1], tc.name)
		mu.Unlock()
	}
	mu.Lock()
	defer mu.Unlock()
	assert.Len(t, keys, 3, "the peer is called each time; nothing is replayed locally")
}

func TestApproveOutline_PeerFails_AnswersTheTableCode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		status int
		code   string
		want   errcode.Code
	}{
		{name: "a 500 answer is the generation subsystem being down", status: http.StatusInternalServerError, code: "INTERNAL", want: errcode.LlmUnavailable},
		{name: "a 502 answer is the generation subsystem being down", status: http.StatusBadGateway, code: "UPSTREAM", want: errcode.LlmUnavailable},
		{name: "a 503 answer is the generation subsystem being down", status: http.StatusServiceUnavailable, code: "UNAVAILABLE", want: errcode.LlmUnavailable},
		{name: "a 401 answer is a fault of this service", status: http.StatusUnauthorized, code: "UNAUTHORIZED", want: errcode.InternalError},
		{name: "a 403 answer has no mapping of its own", status: http.StatusForbidden, code: "FORBIDDEN", want: errcode.LlmUnavailable},
		{name: "a 404 answer has no mapping of its own", status: http.StatusNotFound, code: "GENERATION_NOT_FOUND", want: errcode.LlmUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { problem(w, tc.status, tc.code) }))
			defer srv.Close()
			c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)

			err := c.ApproveOutline(context.Background(), uuid.New(), portauth.Caller{}, "g1", 2, "k")

			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, tc.want, e.Code)
		})
	}
}

func TestApproveOutline_PeerUnreachableOrSlow_AnswersLlmUnavailable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		start func(t *testing.T) string
	}{
		{name: "nothing listens", start: func(*testing.T) string { return "http://127.0.0.1:1" }},
		{name: "the peer holds the request until the caller gives up", start: func(t *testing.T) string {
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
			}))
			t.Cleanup(srv.Close)
			return srv.URL
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := New(peer.New("llm_generation", tc.start(t), nil), 50*time.Millisecond, time.Second)

			err := c.ApproveOutline(context.Background(), uuid.New(), portauth.Caller{}, "g1", 2, "k")

			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, errcode.LlmUnavailable, e.Code)
			assert.NotErrorIs(t, err, portauth.ErrRefused, "no answer is not a refusal")
		})
	}
}

func TestRun_IdWithPathCharacters_StaysOneEscapedSegmentOfTheGenerationsRoute(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		id   string
		want string
	}{
		{name: "a slash", id: "a/b", want: "/api/v1/generations/a%2Fb"},
		{name: "a question mark", id: "a?x=1", want: "/api/v1/generations/a%3Fx=1"},
		{name: "a parent-directory segment inside the id", id: "a/../b", want: "/api/v1/generations/a%2F..%2Fb"},
		{name: "a hash", id: "a#b", want: "/api/v1/generations/a%23b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			seen := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case seen <- r.RequestURI:
				default:
				}
				problem(w, http.StatusNotFound, "GENERATION_NOT_FOUND")
			}))
			t.Cleanup(srv.Close)
			c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)

			_, err := c.Run(context.Background(), uuid.New(), tc.id)

			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, errcode.GenerationNotFound, e.Code)
			select {
			case requestURI := <-seen:
				assert.Equal(t, tc.want, requestURI, "the id is one path segment of the peer route, with no query")
			default:
				t.Fatal("the peer was not called")
			}
		})
	}
}

func TestDraft_PeerUnavailableWithAPackCode_AnswersProfileUnresolvableOnlyForPackUnavailable(t *testing.T) {
	cases := []struct {
		name string
		code string
		call portauth.DraftCall
		want errcode.Code
	}{
		{name: "a plain draft", code: "PACK_UNAVAILABLE", call: portauth.DraftCall{SectionRef: "scope", Key: "k"}, want: errcode.ProfileUnresolvable},
		{name: "a regeneration", code: "PACK_UNAVAILABLE", want: errcode.ProfileUnresolvable,
			call: portauth.DraftCall{SectionRef: "scope", Key: "k", Regenerate: &portauth.Regeneration{ArtefactID: "a1", BaseVersionID: "v2"}}},
		{name: "another code on a 503", code: "SOMETHING_NEW", call: portauth.DraftCall{SectionRef: "scope", Key: "k"}, want: errcode.LlmUnavailable},
		{name: "a 503 without a code", code: "", call: portauth.DraftCall{SectionRef: "scope", Key: "k"}, want: errcode.LlmUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				problem(w, http.StatusServiceUnavailable, tc.code)
			}))
			defer srv.Close()
			c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)

			body, err := c.Draft(context.Background(), uuid.New(), portauth.Caller{UserID: uuid.New()}, tc.call)

			assert.Nil(t, body, "a refused stream opens no body")
			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, tc.want, e.Code)
		})
	}
}

func TestStartRun_PeerUnavailableWithPackUnavailable_LeavesTheStartUnanswered(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		problem(w, http.StatusServiceUnavailable, "PACK_UNAVAILABLE")
	}))
	defer srv.Close()
	c := New(peer.New("llm_generation", srv.URL, nil), time.Second, time.Second)

	_, err := c.StartRun(context.Background(), uuid.New(), portauth.Caller{UserID: uuid.New()}, portauth.RunCall{RunID: uuid.New()})

	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.LlmUnavailable, e.Code, "the run start keeps answering 202 starting on any 5xx")
	assert.NotErrorIs(t, err, portauth.ErrRefused)
}
