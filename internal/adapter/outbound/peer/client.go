// Package peer is the shared HTTP client of every outbound peer call (LLD §16.1):
// identity headers, trace and request ids, per-call timeouts within the request
// budget, and the retry rule.
package peer

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/problem"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

var ErrUnavailable = errors.New("peer unavailable")

// UnavailableError is a peer's 5xx answer. It matches ErrUnavailable and keeps the errorCode of the answer's body, for
// a caller whose mapping names a code on a 5xx.
type UnavailableError struct {
	Peer   string
	Status int
	Code   string
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("%s: %s answered %d", ErrUnavailable, e.Peer, e.Status)
}

func (e *UnavailableError) Unwrap() error { return ErrUnavailable }

// serverError reads a 5xx answer's body for its errorCode.
func (c *Client) serverError(resp *http.Response) *UnavailableError {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	return &UnavailableError{Peer: c.name, Status: resp.StatusCode, Code: problemCode(bytes.NewReader(raw))}
}

// ErrNotModified is a 304 answer to a conditional read (LLD §16.12).
var ErrNotModified = errors.New("peer answered not modified")

const (
	maxErrorBody = 64 << 10
	// maxBody bounds a peer's answer; the largest is a page of 500 grant entries.
	maxBody = 4 << 20
)

type StatusError struct {
	Peer   string
	Status int
	Code   string
	// RetryAfter is the answer's Retry-After in seconds, or zero.
	RetryAfter time.Duration
	// Body is the answer's body, kept only for a call that sets KeepErrorBody. Error leaves it out.
	Body []byte
}

// statusError reads a refusal. A 401 is counted here whatever mapping follows, because it means the service sent the
// wrong identity (§16.1.5 rule 5).
func (c *Client) statusError(resp *http.Response, keepBody bool) *StatusError {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	e := &StatusError{Peer: c.name, Status: resp.StatusCode, Code: problemCode(bytes.NewReader(raw))}
	if keepBody {
		e.Body = raw
	}
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		e.RetryAfter = time.Duration(s) * time.Second
	}
	if e.Status == http.StatusUnauthorized {
		c.metrics.PeerUnmapped(c.name, e.label())
	}
	return e
}

// label is the code the peer's answer is counted under: its errorCode, else its HTTP status.
func (e *StatusError) label() string {
	if e.Code != "" {
		return e.Code
	}
	return strconv.Itoa(e.Status)
}

// PeerCode is the code the peer answered, else its HTTP status.
func (e *StatusError) PeerCode() string { return e.label() }

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s answered %d %s", e.Peer, e.Status, e.Code)
}

type Caller int

const (
	System Caller = iota
	Person
	PersonWithDepartments
	// Workload sends no identity header: the transit engine, timestamp service and object storage (§16.1.1).
	Workload
	// SystemInternal is the system caller of a route that takes the tenant in tenant_id, without x-tenant-id (§16.2.1).
	SystemInternal
)

type Call struct {
	Method   string
	Path     string
	Tenant   uuid.UUID
	Caller   Caller
	Body     any
	Timeout  time.Duration
	Retries  int
	Header   http.Header
	Response any
	// KeepErrorBody keeps the body of a refusal in StatusError.Body, for a classifier that reads the engine's own
	// error text, as the transit engine's has no error code.
	KeepErrorBody bool
	// MaxBytes bounds a []byte answer in place of maxBody.
	MaxBytes int64
	// Only is the one status below 300 the call accepts; any other answers a StatusError. Zero accepts them all.
	Only int
	// Operation names the call in platform_dependency_request_seconds (LLD §13.1).
	Operation string
	// RetryCode is a refusal the retry also follows: the peer still works on the same key (LLD §16.19).
	RetryCode string
}

// Recorder records a call to a peer on platform_dependency_request_seconds. A Metrics that is one gets every attempt
// (LLD §13.1, §16.1.2).
type Recorder interface {
	DependencyRequest(dependency, operation, outcome string, d time.Duration)
}

// Raw is a request body sent as is, with its media type. A Response of type *[]byte reads the answer as is.
type Raw struct {
	Type string
	Data []byte
}

type Client struct {
	name     string
	base     string
	http     *http.Client
	metrics  Metrics
	recorder Recorder
	wait     func(context.Context, time.Duration) error
}

// WithWait replaces the wait before a retry.
func WithWait(wait func(context.Context, time.Duration) error) Option {
	return func(c *Client) { c.wait = wait }
}

// sleep waits for d, and ends with the context.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Metrics counts the answers that no mapping covers. port.Metrics is one.
type Metrics interface {
	PeerUnmapped(dependency, code string)
}

type nopMetrics struct{}

func (nopMetrics) PeerUnmapped(string, string) {}

// Option sets a part of a Client that has a default.
type Option func(*Client)

// WithMetrics sets where the client counts the answers that no mapping covers, and records its calls when m is a
// Recorder.
func WithMetrics(m Metrics) Option {
	return func(c *Client) {
		c.metrics = m
		c.recorder, _ = m.(Recorder)
	}
}

// record puts one attempt on the dependency metric: a refusal is a failure, a missing or unreadable answer an error.
func (c *Client) record(operation string, started time.Time, err error) {
	if c.recorder == nil {
		return
	}
	var refused *StatusError
	outcome := "error"
	switch {
	case err == nil, errors.Is(err, ErrNotModified):
		outcome = "success"
	case errors.As(err, &refused):
		outcome = "failure"
	}
	c.recorder.DependencyRequest(c.name, operation, outcome, time.Since(started))
}

// New builds the client of one peer. name is the peer's `dependency` value of LLD §13.1.
func New(name, baseURL string, transport http.RoundTripper, opts ...Option) *Client {
	if transport == nil {
		transport = http.DefaultTransport
	}
	c := &Client{name: name, base: strings.TrimRight(baseURL, "/"), http: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, metrics: nopMetrics{}, wait: sleep}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Unmapped answers a peer's refusal that no mapping of the adapter covers with 500 INTERNAL_ERROR, and counts it by
// the peer's errorCode, else its HTTP status (§16.1.5 rule 4).
func (c *Client) Unmapped(se *StatusError) error {
	c.CountUnmapped(se)
	return errcode.Wrap(errcode.InternalError, "", se)
}

// CountUnmapped counts a refusal that no mapping covers when the adapter's own answer for it is not 500. A 401 is
// counted when the client reads it, so it is not counted twice.
func (c *Client) CountUnmapped(se *StatusError) {
	if se.Status != http.StatusUnauthorized {
		c.metrics.PeerUnmapped(c.name, se.label())
	}
}

func (c *Client) Do(ctx context.Context, call Call) error {
	var err error
	for attempt := 0; attempt <= call.Retries; attempt++ {
		err = c.once(ctx, call)
		if attempt == call.Retries || !retried(call, err) || ctx.Err() != nil {
			return err
		}
		delay := retryWait + rand.N(retryWait) //nolint:gosec // jitter needs no secure source
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline)-delay < 2*call.Timeout {
			return err
		}
		if c.wait(ctx, delay) != nil {
			return err
		}
	}
	return err
}

// retryWait is the wait before a retry, and the bound of its jitter (LLD §16.1.3 rule 4).
const retryWait = 100 * time.Millisecond

// retried reports whether a retry may follow err: no connection, a timeout, 502, 503 or 504 (LLD §16.1.3 rule 3), or
// the refusal the call names.
func retried(call Call, err error) bool {
	var refused *StatusError
	if errors.As(err, &refused) {
		return call.RetryCode != "" && refused.Code == call.RetryCode
	}
	var down *UnavailableError
	if errors.As(err, &down) {
		return down.Status == http.StatusBadGateway || down.Status == http.StatusServiceUnavailable ||
			down.Status == http.StatusGatewayTimeout
	}
	return errors.Is(err, ErrUnavailable)
}

func (c *Client) once(ctx context.Context, call Call) (err error) {
	defer func(started time.Time) { c.record(call.Operation, started, err) }(time.Now())
	ctx, cancel := context.WithTimeout(ctx, call.Timeout)
	defer cancel()
	req, err := c.request(ctx, call)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrUnavailable, c.name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotModified:
		return ErrNotModified
	case resp.StatusCode >= 500:
		return c.serverError(resp)
	case resp.StatusCode >= 300, call.Only != 0 && resp.StatusCode != call.Only:
		return c.statusError(resp, call.KeepErrorBody)
	}
	if call.Response == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	out, raw := call.Response.(*[]byte)
	limit := int64(maxBody)
	if raw {
		limit = cmp.Or(call.MaxBytes, maxBody)
	}
	// The answer is read before it is decoded, so a connection lost or timed out on the way is not a malformed body.
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return fmt.Errorf("%w: %s: read answer: %w", ErrUnavailable, c.name, err)
	}
	if raw {
		*out = b
		return nil
	}
	if err := json.NewDecoder(bytes.NewReader(b)).Decode(call.Response); err != nil {
		return fmt.Errorf("%s: decode answer: %w", c.name, err)
	}
	return nil
}

// Stream makes one call whose answer is a stream and returns its open body; the caller closes it. Call.Timeout bounds
// the wait for the answer's headers only, and ctx bounds the stream. The call is recorded when the headers arrive.
func (c *Client) Stream(ctx context.Context, call Call) (body io.ReadCloser, err error) {
	defer func(started time.Time) { c.record(call.Operation, started, err) }(time.Now())
	ctx, cancel := context.WithCancel(ctx)
	req, err := c.request(ctx, call)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	timer := time.AfterFunc(call.Timeout, cancel)
	resp, err := c.http.Do(req)
	timer.Stop()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%w: %s: %w", ErrUnavailable, c.name, err)
	}
	switch {
	case resp.StatusCode >= 500:
		err := c.serverError(resp)
		_ = resp.Body.Close()
		cancel()
		return nil, err
	case resp.StatusCode >= 300:
		defer cancel()
		defer func() { _ = resp.Body.Close() }()
		return nil, c.statusError(resp, call.KeepErrorBody)
	}
	return stream{ReadCloser: resp.Body, cancel: cancel}, nil
}

type stream struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (s stream) Close() error {
	defer s.cancel()
	return s.ReadCloser.Close()
}

func (c *Client) request(ctx context.Context, call Call) (*http.Request, error) {
	var body io.Reader
	raw, isRaw := call.Body.(Raw)
	if isRaw {
		body = bytes.NewReader(raw.Data)
	} else if call.Body != nil {
		raw, err := json.Marshal(call.Body)
		if err != nil {
			return nil, fmt.Errorf("%s: encode request: %w", c.name, err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, call.Method, c.base+call.Path, body)
	if err != nil {
		return nil, fmt.Errorf("%s: build request: %w", c.name, err)
	}
	for k, v := range call.Header {
		req.Header[k] = v
	}
	req.Header.Set("Accept", "application/json")
	if _, ok := call.Response.(*[]byte); ok {
		req.Header.Set("Accept", "*/*")
	}
	switch {
	case isRaw:
		req.Header.Set("Content-Type", raw.Type)
	case call.Body != nil:
		req.Header.Set("Content-Type", "application/json")
	}
	setIdentity(ctx, req.Header, call)
	gincommon.InjectTraceContext(ctx, req.Header)
	return req, nil
}

func setIdentity(ctx context.Context, h http.Header, call Call) {
	id, _ := identity.From(ctx)
	if id.RequestID != "" {
		h.Set(gincommon.HeaderRequestID, id.RequestID)
	}
	if id.CorrelationID != "" {
		h.Set("x-correlation-id", id.CorrelationID)
	}
	if call.Caller == Workload {
		return
	}
	if call.Caller == System || call.Caller == SystemInternal || id.System {
		h.Set(gincommon.HeaderUserID, identity.SystemUser)
		h.Set(gincommon.HeaderTenantRoles, identity.SystemUser)
		if call.Caller != SystemInternal {
			h.Set(gincommon.HeaderTenantID, call.Tenant.String())
		}
		return
	}
	h.Set(gincommon.HeaderUserID, id.UserID.String())
	h.Set(gincommon.HeaderTenantID, id.TenantID.String())
	h.Set(gincommon.HeaderTenantRoles, strings.Join(id.Roles, ","))
	if call.Caller == PersonWithDepartments {
		h.Set("x-departments", departments(id.Departments))
	}
}

var levelNames = map[identity.Level]string{
	identity.LevelPreparator: "preparator", identity.LevelReviewer: "reviewer", identity.LevelApprover: "approver",
}

func departments(d map[uuid.UUID]identity.Level) string {
	parts := make([]string, 0, len(d))
	for id, lvl := range d {
		parts = append(parts, id.String()+":"+levelNames[lvl])
	}
	return strings.Join(parts, ",")
}

// problemCode reads errorCode from a problem body, or the older code member.
func problemCode(body io.Reader) string {
	p, err := problem.Decode(body)
	if err != nil {
		return ""
	}
	if p.ErrorCode != "" {
		return p.ErrorCode
	}
	var code string
	_, _ = p.Extension("code", &code)
	return code
}
