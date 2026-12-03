// Package peer is the shared HTTP client of every outbound peer call (LLD §16.1):
// identity headers, trace and request ids, per-call timeouts within the request
// budget, and the retry rule.
package peer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

// ErrUnavailable marks a timeout, a transport error or a 5xx answer (§16.1.2 rule 4).
var ErrUnavailable = errors.New("peer unavailable")

// maxErrorBody bounds how much of a peer's error answer is read.
const maxErrorBody = 64 << 10

// StatusError is a 4xx answer of a peer, with the peer's error code when its
// body is a problem document. The peer's text is never shown to a user (§12.1).
type StatusError struct {
	Peer   string
	Status int
	Code   string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s answered %d %s", e.Peer, e.Status, e.Code)
}

// Caller selects the identity headers of a call (§16.1.1).
type Caller int

// Identity header sets.
const (
	// System sends x-user-id and x-tenant-roles iam-system with the call's tenant.
	System Caller = iota
	// Person forwards the acting person's x-user-id, x-tenant-id and x-tenant-roles.
	Person
	// PersonWithDepartments adds x-departments, for Workflow Engine user routes.
	PersonWithDepartments
)

// Call is one outbound request.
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
}

// Client calls one peer.
type Client struct {
	name string
	base string
	http *http.Client
}

// New returns a client of the peer named name at baseURL.
func New(name, baseURL string, transport http.RoundTripper) *Client {
	if transport == nil {
		transport = http.DefaultTransport
	}
	return &Client{name: name, base: strings.TrimRight(baseURL, "/"), http: &http.Client{Transport: transport}}
}

// Do runs the call, retrying a failed attempt as often as call.Retries allows.
// Only unavailability is retried; a 4xx answer is returned at once.
func (c *Client) Do(ctx context.Context, call Call) error {
	var err error
	for attempt := 0; attempt <= call.Retries; attempt++ {
		err = c.once(ctx, call)
		if err == nil || !errors.Is(err, ErrUnavailable) || ctx.Err() != nil {
			return err
		}
	}
	return err
}

func (c *Client) once(ctx context.Context, call Call) error {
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
	case resp.StatusCode >= 500:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
		return fmt.Errorf("%w: %s answered %d", ErrUnavailable, c.name, resp.StatusCode)
	case resp.StatusCode >= 400:
		return &StatusError{Peer: c.name, Status: resp.StatusCode, Code: problemCode(resp.Body)}
	}
	if call.Response == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(call.Response); err != nil {
		return fmt.Errorf("%s: decode answer: %w", c.name, err)
	}
	return nil
}

func (c *Client) request(ctx context.Context, call Call) (*http.Request, error) {
	var body io.Reader
	if call.Body != nil {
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
	if call.Body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	setIdentity(ctx, req.Header, call)
	gincommon.InjectTraceContext(ctx, req.Header)
	return req, nil
}

func setIdentity(ctx context.Context, h http.Header, call Call) {
	id, _ := identity.From(ctx)
	if id.RequestID != "" {
		h.Set("x-request-id", id.RequestID)
	}
	if id.CorrelationID != "" {
		h.Set("x-correlation-id", id.CorrelationID)
	}
	if call.Caller == System || id.System {
		h.Set("x-user-id", identity.SystemUser)
		h.Set("x-tenant-roles", identity.SystemUser)
		h.Set("x-tenant-id", call.Tenant.String())
		return
	}
	h.Set("x-user-id", id.UserID.String())
	h.Set("x-tenant-id", id.TenantID.String())
	h.Set("x-tenant-roles", strings.Join(id.Roles, ","))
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

func problemCode(body io.Reader) string {
	var p struct {
		ErrorCode string `json:"errorCode"`
		Code      string `json:"code"`
	}
	_ = json.NewDecoder(io.LimitReader(body, maxErrorBody)).Decode(&p)
	if p.ErrorCode != "" {
		return p.ErrorCode
	}
	return p.Code
}
