package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
)

var scannedAt = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

type published struct {
	mu   sync.Mutex
	sent []events.Envelope[json.RawMessage]
	err  error
}

func (p *published) Publish(_ context.Context, env events.Envelope[json.RawMessage]) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, env)
	return p.err
}

func (p *published) PublishBatch(context.Context, []events.Envelope[json.RawMessage]) error {
	return nil
}

func (p *published) take() []events.Envelope[json.RawMessage] {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.sent
	p.sent = nil
	return out
}

type scanRig struct {
	t       *testing.T
	stub    *stub
	handler http.Handler
	events  *published
	tenant  string
	mu      sync.Mutex
	objects map[string][]byte
	broken  bool
}

func newRig(t *testing.T) *scanRig {
	t.Helper()
	r := &scanRig{t: t, events: &published{}, tenant: uuid.NewString(), objects: map[string][]byte{}}
	r.stub = newStub(r.read, r.events, func() time.Time { return scannedAt }, t.Logf)
	r.handler = r.stub.handler()
	return r
}

func (r *scanRig) read(_ context.Context, bucket, key, version string) (io.ReadCloser, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.broken {
		return nil, errors.New("store down")
	}
	b, ok := r.objects[bucket+"/"+key+"@"+version]
	if !ok {
		return nil, errNoSuchObject
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// store puts content as one stored version and answers the request that names it.
func (r *scanRig) store(content string) map[string]any {
	r.t.Helper()
	key, version := "staging/tenants/"+r.tenant+"/"+uuid.NewString(), uuid.NewString()
	r.mu.Lock()
	r.objects["docs/"+key+"@"+version] = []byte(content)
	r.mu.Unlock()
	sum := sha256.Sum256([]byte(content))
	return map[string]any{
		"request_id": uuid.NewString(), "tenant_id": r.tenant, "bucket": "docs", "object_key": key,
		"object_version_id": version, "size_bytes": len(content), "sha256": hex.EncodeToString(sum[:]),
		"correlation_id": "corr-1",
	}
}

func (r *scanRig) call(method, path, tenant string, body any) (int, map[string]any) {
	r.t.Helper()
	var in io.Reader
	if raw, ok := body.(string); ok {
		in = strings.NewReader(raw)
	} else if body != nil {
		b, err := json.Marshal(body)
		require.NoError(r.t, err)
		in = bytes.NewReader(b)
	}
	req := httptest.NewRequestWithContext(r.t.Context(), method, path, in)
	req.Header.Set("x-tenant-id", tenant)
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	r.stub.scans.Wait()
	out := map[string]any{}
	if rec.Body.Len() > 0 {
		require.NoError(r.t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	}
	return rec.Code, out
}

func (r *scanRig) send(body map[string]any) (int, map[string]any) {
	return r.call(http.MethodPost, "/api/v1/internal/scans", r.tenant, body)
}

func (r *scanRig) status(body map[string]any) (int, map[string]any) {
	return r.call(http.MethodGet, "/api/v1/internal/scans/"+body["request_id"].(string), r.tenant, nil)
}

func again(body map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range body {
		out[k] = v
	}
	out["request_id"] = uuid.NewString()
	return out
}

func data(t *testing.T, env events.Envelope[json.RawMessage]) map[string]any {
	t.Helper()
	out := map[string]any{}
	require.NoError(t, json.Unmarshal(env.Payload, &out))
	return out
}

func TestACleanFileIsAnsweredByEventAndStatus(t *testing.T) {
	r := newRig(t)
	req := r.store("a plain document")

	code, accepted := r.send(req)
	require.Equal(t, http.StatusAccepted, code)
	assert.Equal(t, map[string]any{"request_id": req["request_id"], "status": "pending"}, accepted)

	sent := r.events.take()
	require.Len(t, sent, 1)
	env := sent[0]
	assert.Equal(t, "DocumentScanCompleted", env.Type)
	assert.Equal(t, "document-scan", env.Source)
	assert.Equal(t, r.tenant, env.TenantID)
	assert.Equal(t, req["request_id"], env.Subject)
	assert.Equal(t, "corr-1", env.CorrelationID)
	fields := map[string]any{
		"request_id": req["request_id"], "object_key": req["object_key"], "object_version_id": req["object_version_id"],
		"sha256": req["sha256"], "verdict": "clean", "engine": engine, "scanned_at": "2026-12-24T10:00:00Z",
	}
	assert.Equal(t, fields, data(t, env))

	code, got := r.status(req)
	require.Equal(t, http.StatusOK, code)
	fields["status"] = "completed"
	assert.Equal(t, fields, got)

	code, got = r.send(req)
	require.Equal(t, http.StatusOK, code, "a repeat of a stored request")
	assert.Equal(t, fields, got)
	assert.Empty(t, r.events.take(), "a repeat of the request scans nothing")
}

func TestTheContentChoosesTheAnswer(t *testing.T) {
	tests := []struct {
		name, content, verdict string
		reason                 any
		threats                any
	}{
		{name: "antivirus test file", content: eicar, verdict: "infected", reason: "malware_found", threats: []any{"Eicar-Test-Signature"}},
		{name: "unscannable", content: "SCAN-STUB:unscannable:password_protected\n", verdict: "unscannable", reason: "password_protected"},
		{name: "too large", content: "SCAN-STUB:unscannable:too_large", verdict: "unscannable", reason: "too_large"},
		{name: "failed", content: "SCAN-STUB:failed:engine_error", verdict: "failed", reason: "engine_error"},
		{name: "a marker with no reason", content: "SCAN-STUB:failed:", verdict: "failed", reason: "engine_error"},
		{name: "a marker it does not know", content: "SCAN-STUB:other", verdict: "clean"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			req := r.store(tt.content)

			code, _ := r.send(req)
			require.Equal(t, http.StatusAccepted, code)

			sent := r.events.take()
			require.Len(t, sent, 1)
			got := data(t, sent[0])
			assert.Equal(t, tt.verdict, got["verdict"])
			assert.Equal(t, tt.reason, got["reason"])
			assert.Equal(t, tt.threats, got["threats"])
		})
	}
}

func TestTheStoredBytesAreChecked(t *testing.T) {
	r := newRig(t)
	wrongSize := r.store("four")
	wrongSize["size_bytes"] = 5
	wrongHash := r.store("four")
	wrongHash["sha256"] = strings.Repeat("0", 64)
	missing := r.store("four")
	missing["object_version_id"] = "gone"

	for reason, req := range map[string]map[string]any{"hash_mismatch": wrongSize, "object_missing": missing} {
		r.send(req)
		sent := r.events.take()
		require.Len(t, sent, 1, reason)
		assert.Equal(t, "failed", data(t, sent[0])["verdict"])
		assert.Equal(t, reason, data(t, sent[0])["reason"])
	}
	r.send(wrongHash)
	sent := r.events.take()
	require.Len(t, sent, 1)
	assert.Equal(t, "hash_mismatch", data(t, sent[0])["reason"])
	assert.NotEqual(t, wrongHash["sha256"], data(t, sent[0])["sha256"], "the event carries the hash of the bytes read")

	r.broken = true
	unread := r.store("four")
	r.send(unread)
	sent = r.events.take()
	require.Len(t, sent, 1)
	assert.Equal(t, "engine_error", data(t, sent[0])["reason"])
}

func TestFailOnceSucceedsOnTheSecondAttempt(t *testing.T) {
	r := newRig(t)
	req := r.store("SCAN-STUB:fail-once")

	r.send(req)
	r.send(again(req))

	sent := r.events.take()
	require.Len(t, sent, 2)
	assert.Equal(t, "failed", data(t, sent[0])["verdict"])
	assert.Equal(t, "engine_error", data(t, sent[0])["reason"])
	assert.Equal(t, "clean", data(t, sent[1])["verdict"])
}

func TestASilentScanStaysPending(t *testing.T) {
	r := newRig(t)
	req := r.store("SCAN-STUB:silent")

	r.send(req)

	assert.Empty(t, r.events.take())
	_, got := r.status(req)
	assert.Equal(t, map[string]any{"request_id": req["request_id"], "status": "pending"}, got)
}

func TestALostEventLeavesACleanStatus(t *testing.T) {
	r := newRig(t)
	req := r.store("SCAN-STUB:event-lost")

	r.send(req)

	assert.Empty(t, r.events.take())
	_, got := r.status(req)
	assert.Equal(t, "completed", got["status"])
	assert.Equal(t, "clean", got["verdict"])
}

func TestARepeatedEventIsTheSameMessage(t *testing.T) {
	r := newRig(t)

	r.send(r.store("SCAN-STUB:twice"))

	sent := r.events.take()
	require.Len(t, sent, 2)
	assert.Equal(t, sent[0], sent[1])
}

func TestALateInfectedAnswerFollowsTheCleanOne(t *testing.T) {
	r := newRig(t)
	first := r.store("SCAN-STUB:late-infected")
	second := again(first)

	r.send(first)
	assert.Empty(t, r.events.take(), "the first request gets no answer")
	r.send(second)

	sent := r.events.take()
	require.Len(t, sent, 2)
	assert.Equal(t, second["request_id"], sent[0].Subject)
	assert.Equal(t, "clean", data(t, sent[0])["verdict"])
	assert.Equal(t, first["request_id"], sent[1].Subject)
	assert.Equal(t, "infected", data(t, sent[1])["verdict"])
	_, got := r.status(first)
	assert.Equal(t, "infected", got["verdict"])

	r.send(again(first))
	require.Len(t, r.events.take(), 1, "the late answer is given once")
}

func TestAPublishFailureKeepsTheStatus(t *testing.T) {
	r := newRig(t)
	r.events.err = errors.New("topic down")
	req := r.store("plain")

	r.send(req)

	_, got := r.status(req)
	assert.Equal(t, "clean", got["verdict"])
}

func TestRequestsAreChecked(t *testing.T) {
	r := newRig(t)
	stored := r.store("plain")
	r.send(stored)

	changed := again(stored)
	changed["request_id"] = stored["request_id"]
	changed["size_bytes"] = 6
	code, got := r.send(changed)
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "SCAN_REQUEST_CONFLICT", got["errorCode"])

	bad := map[string]any{
		"request_id": "x", "tenant_id": uuid.NewString(), "bucket": "", "object_key": "tenants/other/u",
		"object_version_id": "", "size_bytes": int64(2147483649), "sha256": "AB",
	}
	for field, value := range bad {
		req := r.store("plain")
		req[field] = value
		code, got := r.send(req)
		assert.Equal(t, http.StatusBadRequest, code, field)
		assert.Equal(t, "VALIDATION_FAILED", got["errorCode"], field)
	}
	code, _ = r.call(http.MethodPost, "/api/v1/internal/scans", r.tenant, "{")
	assert.Equal(t, http.StatusBadRequest, code)

	code, got = r.status(again(stored))
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "SCAN_NOT_FOUND", got["errorCode"])
	code, _ = r.call(http.MethodGet, "/api/v1/internal/scans/"+stored["request_id"].(string), uuid.NewString(), nil)
	assert.Equal(t, http.StatusNotFound, code, "another tenant's request")
}

func TestTheOutageSwitchRefusesBothRoutes(t *testing.T) {
	r := newRig(t)
	req := r.store("plain")

	code, _ := r.call(http.MethodPut, "/control/unavailable", "", map[string]any{"unavailable": true})
	require.Equal(t, http.StatusNoContent, code)
	code, got := r.send(req)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, "SCAN_UNAVAILABLE", got["errorCode"])
	code, _ = r.status(req)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	code, _ = r.call(http.MethodGet, "/healthz", "", nil)
	assert.Equal(t, http.StatusNoContent, code, "the stub itself stays healthy")
	code, _ = r.call(http.MethodGet, "/readyz", "", nil)
	assert.Equal(t, http.StatusOK, code, "the harness waits for /readyz")

	code, _ = r.call(http.MethodPut, "/control/unavailable", "", map[string]any{"unavailable": false})
	require.Equal(t, http.StatusNoContent, code)
	code, _ = r.send(req)
	assert.Equal(t, http.StatusAccepted, code, "the refused request was not stored")
	code, _ = r.call(http.MethodPut, "/control/unavailable", "", "{")
	assert.Equal(t, http.StatusBadRequest, code)
}
