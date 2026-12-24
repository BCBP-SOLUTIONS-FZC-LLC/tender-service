package documents

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
)

// ScanRequest is one attempt to have one stored version of a file scanned (LLD §7.2.22 step 4). The same request is
// sent again under the same RequestID.
type ScanRequest struct {
	RequestID       uuid.UUID
	TenantID        uuid.UUID
	Bucket          string
	ObjectKey       string
	ObjectVersionID string
	SizeBytes       int64
	SHA256          string
	CorrelationID   string
}

// ScanReport is what the Document Scan Service holds about a request. The fields after Completed are set only on a
// completed one.
type ScanReport struct {
	Completed       bool
	ObjectKey       string
	ObjectVersionID string
	SHA256          string
	Verdict         documents.ScanState
	Reason          string
	Threats         []string
	Engine          string
	ScannedAt       time.Time
}

var (
	// ErrScanUnavailable is no usable answer: the same request is sent again, and no attempt is counted.
	ErrScanUnavailable = errors.New("document scan service unavailable")
	// ErrScanRefused is a 401 or 403.
	ErrScanRefused = errors.New("document scan service refused the caller")
	// ErrScanRejected is a 400 or 409, which counts as a failed attempt (LLD §7.2.22 step 4).
	ErrScanRejected = errors.New("document scan service rejected the request")
	// ErrScanUnknown is a status read of a request the service does not hold.
	ErrScanUnknown = errors.New("document scan service holds no such request")
)

// ScanBusyError is an ErrScanUnavailable that names how long to wait before the next send.
type ScanBusyError struct{ RetryAfter time.Duration }

func (e *ScanBusyError) Error() string { return ErrScanUnavailable.Error() + ": rate limited" }

func (e *ScanBusyError) Unwrap() error { return ErrScanUnavailable }

// ScanClient is the Document Scan Service (LLD §16.14). Neither call is retried: the scan job sends again (§16.1.2).
type ScanClient interface {
	RequestScan(ctx context.Context, r ScanRequest) (ScanReport, error)
	ScanStatus(ctx context.Context, tenantID, requestID uuid.UUID) (ScanReport, error)
}
