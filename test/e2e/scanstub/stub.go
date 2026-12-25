package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
)

const (
	engine = "scan-stub 1.0"
	// eicar is the standard antivirus test file, split so this source file is not taken for it.
	eicar = `X5O!P%@AP[4\PZX54(P^)7CC)7}$EICAR-STANDARD-` + `ANTIVIRUS-TEST-FILE!$H+H*`

	maxSize = 2 << 30
	// headBytes is how much of a file the markers are read from.
	headBytes      = 256
	publishTimeout = 10 * time.Second
)

var errNoSuchObject = errors.New("no such object version")

var (
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
	marker    = regexp.MustCompile(`^SCAN-STUB:([a-z-]+)(?::([a-z_]+))?`)
)

// readObject opens one stored version of an object, or answers errNoSuchObject.
type readObject func(ctx context.Context, bucket, key, version string) (io.ReadCloser, error)

type request struct {
	RequestID       string `json:"request_id"`
	TenantID        string `json:"tenant_id"`
	Bucket          string `json:"bucket"`
	ObjectKey       string `json:"object_key"`
	ObjectVersionID string `json:"object_version_id"`
	SizeBytes       int64  `json:"size_bytes"`
	SHA256          string `json:"sha256"`
	CorrelationID   string `json:"correlation_id,omitempty"`
}

func (r request) valid(tenant string) bool {
	_, idErr := uuid.Parse(r.RequestID)
	_, tenantErr := uuid.Parse(r.TenantID)
	return idErr == nil && tenantErr == nil && r.TenantID == tenant && r.Bucket != "" && r.ObjectVersionID != "" &&
		strings.HasPrefix(r.ObjectKey, "staging/tenants/"+r.TenantID+"/") &&
		r.SizeBytes >= 0 && r.SizeBytes <= maxSize && sha256Hex.MatchString(r.SHA256)
}

// result is the DocumentScanCompleted payload of the scan contract §4.1.
type result struct {
	RequestID       string   `json:"request_id"`
	ObjectKey       string   `json:"object_key"`
	ObjectVersionID string   `json:"object_version_id"`
	SHA256          string   `json:"sha256,omitempty"`
	Verdict         string   `json:"verdict"`
	Reason          string   `json:"reason,omitempty"`
	Threats         []string `json:"threats,omitempty"`
	Engine          string   `json:"engine"`
	ScannedAt       string   `json:"scanned_at"`
}

type scan struct {
	request request
	result  *result
}

func (s scan) status() any {
	if s.result == nil {
		return map[string]string{"request_id": s.request.RequestID, "status": "pending"}
	}
	return struct {
		Status string `json:"status"`
		result
	}{"completed", *s.result}
}

type stub struct {
	read      readObject
	publisher events.Publisher
	now       func() time.Time
	logf      func(format string, args ...any)

	unavailable atomic.Bool
	// scans counts the scans that run behind their answer.
	scans sync.WaitGroup

	mu       sync.Mutex
	stored   map[string]*scan
	attempts map[string]int
	// held is the first request of a late-infected object version, until its late answer is given.
	held map[string]*scan
}

func newStub(read readObject, publisher events.Publisher, now func() time.Time, logf func(string, ...any)) *stub {
	return &stub{
		read: read, publisher: publisher, now: now, logf: logf,
		stored: map[string]*scan{}, attempts: map[string]int{}, held: map[string]*scan{},
	}
}

func (s *stub) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/internal/scans", s.available(s.accept))
	mux.HandleFunc("GET /api/v1/internal/scans/{request_id}", s.available(s.status))
	mux.HandleFunc("PUT /control/unavailable", s.outage)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return mux
}

func (s *stub) available(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.unavailable.Load() {
			refuse(w, http.StatusServiceUnavailable, "SCAN_UNAVAILABLE")
			return
		}
		next(w, r)
	}
}

// outage is the switch of the scan contract §9.
func (s *stub) outage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Unavailable bool `json:"unavailable"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		refuse(w, http.StatusBadRequest, "VALIDATION_FAILED")
		return
	}
	s.unavailable.Store(body.Unavailable)
	w.WriteHeader(http.StatusNoContent)
}

func (s *stub) accept(w http.ResponseWriter, r *http.Request) {
	var req request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.valid(r.Header.Get("x-tenant-id")) {
		refuse(w, http.StatusBadRequest, "VALIDATION_FAILED")
		return
	}
	s.mu.Lock()
	if old, ok := s.stored[req.RequestID]; ok {
		same, body := old.request == req, old.status()
		s.mu.Unlock()
		if !same {
			refuse(w, http.StatusConflict, "SCAN_REQUEST_CONFLICT")
			return
		}
		answer(w, http.StatusOK, body)
		return
	}
	entry := &scan{request: req}
	s.stored[req.RequestID] = entry
	accepted := entry.status()
	s.mu.Unlock()

	answer(w, http.StatusAccepted, accepted)
	ctx := context.WithoutCancel(r.Context())
	s.scans.Add(1)
	go func() {
		defer s.scans.Done()
		s.scan(ctx, entry)
	}()
}

func (s *stub) status(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	entry, ok := s.stored[r.PathValue("request_id")]
	if !ok || entry.request.TenantID != r.Header.Get("x-tenant-id") {
		s.mu.Unlock()
		refuse(w, http.StatusNotFound, "SCAN_NOT_FOUND")
		return
	}
	body := entry.status()
	s.mu.Unlock()
	answer(w, http.StatusOK, body)
}

// scan reads the stored version and gives the answer its content asks for (scan contract §9).
func (s *stub) scan(ctx context.Context, entry *scan) {
	req := entry.request
	head, size, sum, err := s.readVersion(ctx, req)
	switch {
	case errors.Is(err, errNoSuchObject):
		s.answerWith(ctx, entry, "", "failed", "object_missing")
		return
	case err != nil:
		s.logf("scan %s: read: %v", req.RequestID, err)
		s.answerWith(ctx, entry, "", "failed", "engine_error")
		return
	case size != req.SizeBytes || sum != req.SHA256:
		s.answerWith(ctx, entry, sum, "failed", "hash_mismatch")
		return
	}
	if strings.HasPrefix(head, eicar) {
		s.answerWith(ctx, entry, sum, "infected", "malware_found")
		return
	}
	var name, reason string
	if m := marker.FindStringSubmatch(head); m != nil {
		name, reason = m[1], m[2]
	}
	object := req.Bucket + "/" + req.ObjectKey + "@" + req.ObjectVersionID
	switch name {
	case "unscannable", "failed":
		if reason == "" {
			s.answerWith(ctx, entry, sum, "failed", "engine_error")
			return
		}
		s.answerWith(ctx, entry, sum, name, reason)
	case "fail-once":
		if s.attempt(object) == 1 {
			s.answerWith(ctx, entry, sum, "failed", "engine_error")
			return
		}
		s.answerWith(ctx, entry, sum, "clean", "")
	case "silent":
	case "event-lost":
		s.complete(entry, sum, "clean", "")
	case "twice":
		env := s.event(entry, s.complete(entry, sum, "clean", ""))
		s.publish(ctx, env)
		s.publish(ctx, env)
	case "late-infected":
		s.lateInfected(ctx, object, entry, sum)
	default:
		s.answerWith(ctx, entry, sum, "clean", "")
	}
}

func (s *stub) lateInfected(ctx context.Context, object string, entry *scan, sum string) {
	s.mu.Lock()
	s.attempts[object]++
	n, first := s.attempts[object], s.held[object]
	switch n {
	case 1:
		s.held[object] = entry
	case 2:
		delete(s.held, object)
	}
	s.mu.Unlock()
	if n == 1 {
		return
	}
	s.answerWith(ctx, entry, sum, "clean", "")
	if n == 2 && first != nil {
		s.answerWith(ctx, first, sum, "infected", "malware_found")
	}
}

func (s *stub) attempt(object string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts[object]++
	return s.attempts[object]
}

func (s *stub) readVersion(ctx context.Context, req request) (head string, size int64, sum string, err error) {
	body, err := s.read(ctx, req.Bucket, req.ObjectKey, req.ObjectVersionID)
	if err != nil {
		return "", 0, "", err
	}
	defer func() { _ = body.Close() }()
	h := sha256.New()
	first := make([]byte, headBytes)
	n, err := io.ReadFull(io.TeeReader(body, h), first)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", 0, "", err
	}
	rest, err := io.Copy(h, body)
	if err != nil {
		return "", 0, "", err
	}
	return string(first[:n]), int64(n) + rest, hex.EncodeToString(h.Sum(nil)), nil
}

// complete records the answer the status read gives from now on.
func (s *stub) complete(entry *scan, sum, verdict, reason string) result {
	res := result{
		RequestID: entry.request.RequestID, ObjectKey: entry.request.ObjectKey,
		ObjectVersionID: entry.request.ObjectVersionID, SHA256: sum, Verdict: verdict, Reason: reason,
		Engine: engine, ScannedAt: s.now().UTC().Format(time.RFC3339),
	}
	if verdict == "infected" {
		res.Threats = []string{"Eicar-Test-Signature"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry.result = &res
	return res
}

func (s *stub) answerWith(ctx context.Context, entry *scan, sum, verdict, reason string) {
	s.publish(ctx, s.event(entry, s.complete(entry, sum, verdict, reason)))
}

func (s *stub) event(entry *scan, res result) events.Envelope[json.RawMessage] {
	payload, err := json.Marshal(res)
	if err != nil {
		panic(err) // a struct of strings always encodes
	}
	return events.NewEnvelope("DocumentScanCompleted", "document-scan", json.RawMessage(payload),
		events.WithTenantID(entry.request.TenantID), events.WithSubject(entry.request.RequestID),
		events.WithCorrelationID(entry.request.CorrelationID))
}

// publish sends the event. A lost one is covered by the status read (scan contract §5).
func (s *stub) publish(ctx context.Context, env events.Envelope[json.RawMessage]) {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	if err := s.publisher.Publish(ctx, env); err != nil {
		s.logf("scan %s: publish: %v", env.Subject, err)
	}
}

func refuse(w http.ResponseWriter, status int, code string) {
	answer(w, status, map[string]any{"status": status, "errorCode": code})
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
