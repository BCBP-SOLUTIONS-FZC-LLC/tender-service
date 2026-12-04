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

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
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
