// Package documentscan is the client of the Document Scan Service (LLD §16.14).
package documentscan

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	port "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

// Dependency is the service's `dependency` metric value (LLD §13.1).
const Dependency = "document-scan"

const scans = "/api/v1/internal/scans"

type Client struct {
	peer    *peer.Client
	timeout time.Duration
}

var _ port.ScanClient = (*Client)(nil)

func New(p *peer.Client, timeout time.Duration) *Client { return &Client{peer: p, timeout: timeout} }

type scanRequest struct {
	RequestID       uuid.UUID `json:"request_id"`
	TenantID        uuid.UUID `json:"tenant_id"`
	Bucket          string    `json:"bucket"`
	ObjectKey       string    `json:"object_key"`
	ObjectVersionID string    `json:"object_version_id"`
	SizeBytes       int64     `json:"size_bytes"`
	SHA256          string    `json:"sha256"`
	CorrelationID   string    `json:"correlation_id,omitempty"`
}

type scanStatus struct {
	Status          string    `json:"status"`
	ObjectKey       string    `json:"object_key"`
	ObjectVersionID string    `json:"object_version_id"`
	SHA256          string    `json:"sha256"`
	Verdict         string    `json:"verdict"`
	Reason          string    `json:"reason"`
	Threats         []string  `json:"threats"`
	Engine          string    `json:"engine"`
	ScannedAt       time.Time `json:"scanned_at"`
}

// RequestScan sends the request. A repeat of a stored one answers what the service holds about it.
func (c *Client) RequestScan(ctx context.Context, r port.ScanRequest) (port.ScanReport, error) {
	var out scanStatus
	err := c.peer.Do(ctx, peer.Call{
		Operation: "request_scan", Method: http.MethodPost, Path: scans, Tenant: r.TenantID, Caller: peer.System,
		Timeout: c.timeout, Body: scanRequest(r), Response: &out,
	})
	if err != nil {
		var se *peer.StatusError
		if errors.As(err, &se) && (se.Status == http.StatusBadRequest || se.Status == http.StatusConflict) {
			return port.ScanReport{}, fmt.Errorf("%w: %w", port.ErrScanRejected, err)
		}
		return port.ScanReport{}, c.failure(err)
	}
	return report(out)
}

// ScanStatus reads a request, for the event that did not arrive (LLD §7.2.22 step 5).
func (c *Client) ScanStatus(ctx context.Context, tenantID, requestID uuid.UUID) (port.ScanReport, error) {
	var out scanStatus
	err := c.peer.Do(ctx, peer.Call{
		Operation: "scan_status", Method: http.MethodGet, Path: scans + "/" + requestID.String(), Tenant: tenantID,
		Caller: peer.System, Timeout: c.timeout, Response: &out,
	})
	if err != nil {
		var se *peer.StatusError
		if errors.As(err, &se) && se.Status == http.StatusNotFound {
			return port.ScanReport{}, fmt.Errorf("%w: %w", port.ErrScanUnknown, err)
		}
		return port.ScanReport{}, c.failure(err)
	}
	return report(out)
}

// failure maps what both calls share. A refusal that nothing names holds the file, so it never costs an attempt.
func (c *Client) failure(err error) error {
	var se *peer.StatusError
	if errors.As(err, &se) {
		switch se.Status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return fmt.Errorf("%w: %w", &port.ScanRefusedError{Status: se.Status}, err)
		case http.StatusTooManyRequests:
			return fmt.Errorf("%w: %w", &port.ScanBusyError{RetryAfter: se.RetryAfter}, err)
		}
		c.peer.CountUnmapped(se)
	}
	return fmt.Errorf("%w: %w", port.ErrScanUnavailable, err)
}

func report(s scanStatus) (port.ScanReport, error) {
	switch s.Status {
	case "pending":
		return port.ScanReport{}, nil
	case "completed":
		switch v := documents.ScanState(s.Verdict); v {
		case documents.ScanClean, documents.ScanInfected, documents.ScanUnscannable, documents.ScanFailed:
			return port.ScanReport{
				Completed: true, ObjectKey: s.ObjectKey, ObjectVersionID: s.ObjectVersionID, SHA256: s.SHA256,
				Verdict: v, Reason: s.Reason, Threats: s.Threats, Engine: s.Engine, ScannedAt: s.ScannedAt,
			}, nil
		case documents.ScanPending:
			// A completed scan has a verdict.
		}
		return port.ScanReport{}, fmt.Errorf("%w: unknown verdict %q", port.ErrScanUnavailable, s.Verdict)
	}
	return port.ScanReport{}, fmt.Errorf("%w: unknown status %q", port.ErrScanUnavailable, s.Status)
}
