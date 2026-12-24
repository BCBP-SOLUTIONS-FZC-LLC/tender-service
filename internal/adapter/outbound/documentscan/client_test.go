package documentscan

import (
	"context"
	"encoding/json"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	port "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

type answer struct {
	status int
	body   string
	header map[string]string
}

// scanServer answers every call with a, and hands the call it got to seen.
func scanServer(t *testing.T, a answer, seen func(*http.Request, []byte), opts ...peer.Option) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		if seen != nil {
			seen(r, body)
		}
		for k, v := range a.header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(a.status)
		_, _ = io.WriteString(w, a.body)
	}))
	t.Cleanup(srv.Close)
	return New(peer.New(Dependency, srv.URL, nil, opts...), time.Second)
}

func request() port.ScanRequest {
	tenant := uuid.New()
	return port.ScanRequest{
		RequestID: uuid.New(), TenantID: tenant, Bucket: "docs",
		ObjectKey: "staging/tenants/" + tenant.String() + "/u1", ObjectVersionID: "v1",
		SizeBytes: 12, SHA256: "ab", CorrelationID: "corr-1",
	}
}

func TestRequestScanSendsTheContractsRequest(t *testing.T) {
	req := request()
	calls := 0
	c := scanServer(t, answer{status: http.StatusAccepted, body: `{"request_id":"` + req.RequestID.String() + `","status":"pending"}`},
		func(r *http.Request, body []byte) {
			calls++
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/api/v1/internal/scans", r.URL.Path)
			assert.Equal(t, "iam-system", r.Header.Get("x-user-id"))
			assert.Equal(t, req.TenantID.String(), r.Header.Get("x-tenant-id"))
			var got map[string]any
			assert.NoError(t, json.Unmarshal(body, &got))
			assert.Equal(t, map[string]any{
				"request_id": req.RequestID.String(), "tenant_id": req.TenantID.String(), "bucket": "docs",
				"object_key": req.ObjectKey, "object_version_id": "v1", "size_bytes": float64(12), "sha256": "ab",
				"correlation_id": "corr-1",
			}, got)
		})

	report, err := c.RequestScan(context.Background(), req)
	require.NoError(t, err)
	assert.False(t, report.Completed)
	assert.Equal(t, 1, calls)
}

func TestRequestScanOfAStoredRequestReadsItsAnswer(t *testing.T) {
	c := scanServer(t, answer{status: http.StatusOK, body: `{"request_id":"` + uuid.NewString() + `","status":"completed",
		"object_key":"k","object_version_id":"v1","sha256":"ab","verdict":"infected","reason":"malware_found",
		"threats":["Eicar-Test-Signature"],"engine":"stub 1","scanned_at":"2026-12-24T10:00:00Z"}`}, nil)

	report, err := c.RequestScan(context.Background(), request())
	require.NoError(t, err)
	assert.Equal(t, port.ScanReport{
		Completed: true, ObjectKey: "k", ObjectVersionID: "v1", SHA256: "ab", Verdict: documents.ScanInfected,
		Reason: "malware_found", Threats: []string{"Eicar-Test-Signature"}, Engine: "stub 1",
		ScannedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
	}, report)
}

func TestScanStatusReadsTheRequest(t *testing.T) {
	tenant, id := uuid.New(), uuid.New()
	c := scanServer(t, answer{status: http.StatusOK, body: `{"request_id":"` + id.String() + `","status":"pending"}`},
		func(r *http.Request, _ []byte) {
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "/api/v1/internal/scans/"+id.String(), r.URL.Path)
			assert.Equal(t, tenant.String(), r.Header.Get("x-tenant-id"))
		})

	report, err := c.ScanStatus(context.Background(), tenant, id)
	require.NoError(t, err)
	assert.Equal(t, port.ScanReport{}, report)
}

func TestScanFailuresTellTheJobWhatToDo(t *testing.T) {
	const post, status = "request", "status"
	tests := []struct {
		name    string
		call    string
		answer  answer
		want    error
		counted string
	}{
		{name: "invalid request", call: post, answer: answer{status: http.StatusBadRequest}, want: port.ErrScanRejected},
		{name: "conflicting request", call: post, answer: answer{status: http.StatusConflict}, want: port.ErrScanRejected},
		{name: "unauthenticated", call: post, answer: answer{status: http.StatusUnauthorized}, want: port.ErrScanRefused, counted: "401"},
		{name: "forbidden", call: status, answer: answer{status: http.StatusForbidden}, want: port.ErrScanRefused},
		{name: "unknown request", call: status, answer: answer{status: http.StatusNotFound}, want: port.ErrScanUnknown},
		{name: "unknown route", call: post, answer: answer{status: http.StatusNotFound}, want: port.ErrScanUnavailable, counted: "404"},
		{name: "rate limited", call: post, answer: answer{status: http.StatusTooManyRequests}, want: port.ErrScanUnavailable},
		{name: "server error", call: post, answer: answer{status: http.StatusInternalServerError}, want: port.ErrScanUnavailable},
		{name: "not stored", call: post, answer: answer{status: http.StatusServiceUnavailable}, want: port.ErrScanUnavailable},
		{name: "unreadable answer", call: status, answer: answer{status: http.StatusOK, body: "{"}, want: port.ErrScanUnavailable},
		{name: "unknown status", call: status, answer: answer{status: http.StatusOK, body: `{"status":"queued"}`}, want: port.ErrScanUnavailable},
		{name: "unknown verdict", call: status, answer: answer{status: http.StatusOK, body: `{"status":"completed","verdict":"maybe"}`}, want: port.ErrScanUnavailable},
		{name: "verdict pending", call: status, answer: answer{status: http.StatusOK, body: `{"status":"completed","verdict":"pending"}`}, want: port.ErrScanUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.counted != "" {
				m.EXPECT().PeerUnmapped(Dependency, tt.counted)
			}
			calls := 0
			c := scanServer(t, tt.answer, func(*http.Request, []byte) { calls++ }, peer.WithMetrics(m))

			var err error
			if tt.call == post {
				_, err = c.RequestScan(context.Background(), request())
			} else {
				_, err = c.ScanStatus(context.Background(), uuid.New(), uuid.New())
			}
			require.ErrorIs(t, err, tt.want)
			if tt.want == port.ErrScanRefused {
				var refused *port.ScanRefusedError
				require.ErrorAs(t, err, &refused)
				assert.Equal(t, tt.answer.status, refused.Status)
			}
			assert.Equal(t, 1, calls, "the client does not retry")
		})
	}
}

func TestARateLimitNamesItsWait(t *testing.T) {
	c := scanServer(t, answer{status: http.StatusTooManyRequests, header: map[string]string{"Retry-After": "7"}}, nil)

	_, err := c.RequestScan(context.Background(), request())
	var busy *port.ScanBusyError
	require.ErrorAs(t, err, &busy)
	assert.Equal(t, 7*time.Second, busy.RetryAfter)
	assert.ErrorIs(t, err, port.ErrScanUnavailable)
}

func TestAServiceThatCannotBeReachedIsUnavailable(t *testing.T) {
	c := New(peer.New(Dependency, "http://127.0.0.1:1", nil), time.Second)

	_, err := c.RequestScan(context.Background(), request())
	assert.ErrorIs(t, err, port.ErrScanUnavailable)
}
