package documents

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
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

// ScanRefusedError is an ErrScanRefused with the status of the refusal, 401 or 403.
type ScanRefusedError struct{ Status int }

func (e *ScanRefusedError) Error() string { return ErrScanRefused.Error() }

func (e *ScanRefusedError) Unwrap() error { return ErrScanRefused }

// FileStore holds the scan and encryption columns of Deliverable file versions (LLD §7.3.7 steps 11 to 13). It reads a
// row as a documents.Version marked File, so the jobs treat both kinds alike. Its writes run in the caller's tenant
// transaction.
type FileStore interface {
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	GetForUpdate(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	OpenScanRequest(ctx context.Context, tenantID, versionID, requestID uuid.UUID, objectVersionID string) (documents.Version, error)
	MarkScanAccepted(ctx context.Context, tenantID, versionID, requestID uuid.UUID) error
	ScheduleScan(ctx context.Context, tenantID, versionID uuid.UUID, delay time.Duration) error
	EndScanAttempt(ctx context.Context, tenantID, versionID, requestID uuid.UUID, counted bool) (int, error)
	LockPendingSharers(ctx context.Context, tenantID uuid.UUID, objectKey string) ([]documents.Version, error)
	// MarkScanClean clears a pending version, which stays pending until its object is stored.
	MarkScanClean(ctx context.Context, tenantID, versionID uuid.UUID, engine string) error
	StartEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID, wrappedKey, stagingVersion string) error
	ClearEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID string) error
	AdvanceEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID string, nextPart int) error
	// CompleteFileEncryption makes every cleared version that shares the object clean under the key bound to the named
	// row, and answers their ids. ErrNotFound means the named version is no longer pending.
	CompleteFileEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID, objectVersionID string, keyVersion int) ([]uuid.UUID, error)
	FailEncryption(ctx context.Context, tenantID, versionID uuid.UUID, next time.Time) (int, error)
	ResetEncryption(ctx context.Context, tenantID, versionID uuid.UUID) error
	// Block writes a blocking verdict on a version that is not yet infected.
	Block(ctx context.Context, tenantID, versionID uuid.UUID, b Block) error
}

// ScanRestoreStore is what the post-restore reconciliation needs of the files of one kind (LLD §20.6 row Scan states).
// Its writes run in the caller's tenant transaction.
type ScanRestoreStore interface {
	// PendingScans pages the pending versions of the tenant by id.
	PendingScans(ctx context.Context, tenantID, after uuid.UUID, limit int) ([]documents.Version, error)
	// ReaskScan drops the request, the cleared verdict and the upload of every pending version that shares the object, so
	// the scan job asks under a new request.
	ReaskScan(ctx context.Context, tenantID uuid.UUID, objectKey string) error
	// RestoreEncrypted sets every pending version that shares the object clean with the columns of its stored object, and
	// answers them.
	RestoreEncrypted(ctx context.Context, tenantID uuid.UUID, objectKey string, o StoredObject) ([]documents.Version, error)
}

// StoredObject is a final object and what its metadata proves.
type StoredObject struct {
	VersionID    string
	WrappedKey   string
	KeyVersion   int
	BoundVersion uuid.UUID
}

// SealedCopies lists the sealed objects that carry a file the scan blocked (LLD §20.6).
type SealedCopies interface {
	BlockedSealedCopies(ctx context.Context, tenantID uuid.UUID) ([]string, error)
}

// FileHooks is the Authoring module's part of a verdict on a Deliverable file: the Section moves, the evidence, the
// events and the artifact (LLD §7.3.7 steps 11 to 16). PrepareFiles makes the peer calls and runs outside a transaction;
// the rest run in the caller's, LockFiles before any content version row is written.
type FileHooks interface {
	PrepareFiles(ctx context.Context, tenantID, tenderID uuid.UUID, versionIDs []uuid.UUID) (authoring.FileNotice, error)
	LockFiles(ctx context.Context, tenantID, tenderID uuid.UUID, versionIDs []uuid.UUID) error
	FilesCleared(ctx context.Context, tenantID, tenderID uuid.UUID, versionIDs []uuid.UUID, notice authoring.FileNotice) error
	// FilesBlocked takes late, the versions that were clean, whose Deliverable's artifact is voided.
	FilesBlocked(ctx context.Context, tenantID, tenderID uuid.UUID, versionIDs, late []uuid.UUID, reason string, notice authoring.FileNotice) error
}

// ContentRef is one file that holds the bytes of an infected answer, of either kind. TenderID is nil for a
// tenant-level version and for one on a held handover.
type ContentRef struct {
	Kind     string
	ID       uuid.UUID
	TenderID *uuid.UUID
}

// SweptRef is one file whose plain bytes are to be removed.
type SweptRef struct {
	TenantID  uuid.UUID
	Kind      string
	VersionID uuid.UUID
}

// SweptFile is a Deliverable file as the sweep sees it. UploadID names an encryption upload a block left under way.
type SweptFile struct {
	ObjectKey string
	UploadID  *string
	State     documents.ScanState
	Reason    *string
}

// Block is what a blocking verdict writes on a file.
type Block struct {
	State   documents.ScanState
	Reason  string
	Threats []string
	Engine  string
}

// ScanStore holds the columns of the malware scan (LLD §7.2.22). Its writes run in the caller's tenant transaction.
type ScanStore interface {
	ClaimScans(ctx context.Context, batch int, lease time.Duration) ([]VersionRef, error)
	Now(ctx context.Context) (time.Time, error)
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	GetForUpdate(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	// OpenScanRequest starts an attempt on a pending version with no open one and keeps it in scan_request. It answers
	// ErrNotFound when the version is no longer such a version.
	OpenScanRequest(ctx context.Context, tenantID, versionID, requestID uuid.UUID, objectVersionID string) (documents.Version, error)
	ScanRequest(ctx context.Context, tenantID, requestID uuid.UUID) (documents.ScanRequestRecord, error)
	// RecordScanVerdict keeps the applied verdict on the request. An empty reason is none.
	RecordScanVerdict(ctx context.Context, tenantID, requestID uuid.UUID, verdict documents.ScanState, reason string) error
	MarkScanAccepted(ctx context.Context, tenantID, versionID, requestID uuid.UUID) error
	ScheduleScan(ctx context.Context, tenantID, versionID uuid.UUID, delay time.Duration) error
	// EndScanAttempt closes the open attempt, counts it when asked, and answers the attempts counted so far. It answers
	// ErrNotFound when the attempt is no longer the version's.
	EndScanAttempt(ctx context.Context, tenantID, versionID, requestID uuid.UUID, counted bool) (int, error)
	LockPendingSharers(ctx context.Context, tenantID uuid.UUID, objectKey string) ([]documents.Version, error)
	MarkScanClean(ctx context.Context, tenantID, versionID uuid.UUID, engine string) error
	// BlockVersion quarantines a version that is not yet infected, or answers ErrNotFound.
	BlockVersion(ctx context.Context, tenantID, versionID uuid.UUID, b Block) (documents.Version, error)
	UninfectedContent(ctx context.Context, tenantID uuid.UUID, hash string) ([]ContentRef, error)
	// Uploader is the person who recorded the version, or nil when none is on record.
	Uploader(ctx context.Context, tenantID, chainKey, versionID uuid.UUID) (*uuid.UUID, error)
}

// SweepStore holds the columns of the sweep of plain bytes (LLD §7.2.22 step 16).
type SweepStore interface {
	ClaimSwept(ctx context.Context, batch int) ([]SweptRef, error)
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	SweptContent(ctx context.Context, tenantID, versionID uuid.UUID) (SweptFile, error)
	// MarkBytesRemoved sets the column and clears the upload columns while the file is still in the state whose bytes
	// were removed.
	MarkBytesRemoved(ctx context.Context, tenantID uuid.UUID, kind string, versionID uuid.UUID, state documents.ScanState) error
}

// ScanClient is the Document Scan Service (LLD §16.14). Neither call is retried: the scan job sends again (§16.1.2).
type ScanClient interface {
	RequestScan(ctx context.Context, r ScanRequest) (ScanReport, error)
	ScanStatus(ctx context.Context, tenantID, requestID uuid.UUID) (ScanReport, error)
}
