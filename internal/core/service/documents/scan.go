package documents

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
)

type ScanJobConfig struct {
	Batch          int
	Lease          time.Duration
	StatusAfter    time.Duration
	AttemptTimeout time.Duration
	Policy         lifecycle.RetryPolicy // the wait before a request is sent again (§7.1.20 step 14)
	Bucket         string
}

// ScanJob asks the Document Scan Service for the scan of every pending received file (LLD §7.2.22 steps 2 to 5).
type ScanJob struct {
	cfg      ScanJobConfig
	tx       port.Transactor
	store    portdoc.ScanStore
	objects  port.ObjectStore
	tags     port.StagingTagger
	client   portdoc.ScanClient
	verdicts *ScanVerdicts
	log      port.Logger
	metrics  port.Metrics
	files    portdoc.FileStore
}

// WithFiles adds the Deliverable file versions of §7.3.7 to the job.
func (j *ScanJob) WithFiles(f portdoc.FileStore) *ScanJob {
	j.files = f
	return j
}

// scanRows are the writes of one attempt, on the table of the file's kind.
type scanRows interface {
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	GetForUpdate(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	OpenScanRequest(ctx context.Context, tenantID, versionID, requestID uuid.UUID, objectVersionID string) (documents.Version, error)
	MarkScanAccepted(ctx context.Context, tenantID, versionID, requestID uuid.UUID) error
	ScheduleScan(ctx context.Context, tenantID, versionID uuid.UUID, delay time.Duration) error
	EndScanAttempt(ctx context.Context, tenantID, versionID, requestID uuid.UUID, counted bool) (int, error)
}

func (j *ScanJob) rows(file bool) scanRows {
	if file {
		return j.files
	}
	return j.store
}

func NewScanJob(cfg ScanJobConfig, tx port.Transactor, store portdoc.ScanStore, objects port.ObjectStore, tags port.StagingTagger,
	client portdoc.ScanClient, verdicts *ScanVerdicts, log port.Logger,
) *ScanJob {
	return &ScanJob{cfg: cfg, tx: tx, store: store, objects: objects, tags: tags, client: client, verdicts: verdicts, log: log,
		metrics: port.NopMetrics{}}
}

func (j *ScanJob) WithMetrics(m port.Metrics) *ScanJob {
	j.metrics = m
	return j
}

func (j *ScanJob) RunOnce(ctx context.Context) (int, error) {
	refs, err := j.store.ClaimScans(ctx, j.cfg.Batch, j.cfg.Lease)
	if err != nil {
		return 0, err
	}
	port.FullBatch(ctx, len(refs), j.cfg.Batch)
	for _, ref := range refs {
		result, err := j.process(ctx, ref)
		port.ItemResult(ctx, result)
		if err != nil {
			j.log.Error("document scan failed", map[string]any{
				"workload": scanJob, "tenant_id": ref.TenantID.String(), "document_version_id": ref.VersionID.String(), "error": err.Error(),
			})
		}
		port.Tick(ctx)
	}
	return len(refs), nil
}

func (j *ScanJob) process(ctx context.Context, ref portdoc.VersionRef) (string, error) {
	var v documents.Version
	var now time.Time
	err := j.tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		var err error
		if v, err = j.rows(ref.Kind == documents.TargetContentVersion).Get(ctx, ref.TenantID, ref.VersionID); err != nil {
			return err
		}
		now, err = j.store.Now(ctx)
		return err
	})
	if errors.Is(err, documents.ErrNotFound) || (err == nil && (v.ScanState != documents.ScanPending || v.ScanClearedAt != nil)) {
		return port.ItemSkipped, nil
	}
	if err != nil {
		return port.ItemRetry, err
	}
	if v.ScanRequestID == nil || v.ScanRequestedAt == nil || v.ScanObjectVersionID == nil {
		return j.open(ctx, v, now)
	}
	if now.Sub(*v.ScanRequestedAt) >= j.cfg.AttemptTimeout {
		return j.expire(ctx, v, now)
	}
	if v.ScanAcceptedAt == nil {
		return j.send(ctx, v, now)
	}
	if wait := j.cfg.StatusAfter - now.Sub(*v.ScanAcceptedAt); wait > 0 {
		return port.ItemSkipped, j.schedule(ctx, v, wait)
	}
	report, err := j.client.ScanStatus(ctx, v.TenantID, *v.ScanRequestID)
	switch {
	case errors.Is(err, portdoc.ErrScanUnknown):
		return j.send(ctx, v, now)
	case err != nil:
		j.refused(err)
		return port.ItemRetry, errors.Join(err, j.schedule(ctx, v, j.cfg.StatusAfter))
	case !report.Completed:
		return "", j.schedule(ctx, v, j.cfg.StatusAfter)
	}
	return j.answer(ctx, v, report)
}

// open starts an attempt: the request is stored before it is sent (§7.2.22 step 3).
func (j *ScanJob) open(ctx context.Context, v documents.Version, now time.Time) (string, error) {
	rows := j.rows(v.File)
	staged, err := j.objects.Head(ctx, stagedKey(v.TenantID, v))
	if err == nil && staged.VersionID == "" {
		err = errNoStagingVersion
	}
	// Only the storage's definite answer blocks: a timeout or a refused call says nothing about the object (§7.2.22 step 3).
	if errors.Is(err, port.ErrObjectMissing) {
		if err = j.tags.CheckBucket(ctx); err == nil {
			if err = j.verdicts.BlockMissing(ctx, v); err == nil {
				return port.ItemTerminal, nil
			}
		}
	}
	if err != nil {
		return port.ItemRetry, errors.Join(err, j.schedule(ctx, v, j.cfg.Policy.Cap))
	}
	err = j.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		locked, err := rows.GetForUpdate(ctx, v.TenantID, v.ID)
		if err != nil {
			return err
		}
		if locked.ScanState != documents.ScanPending || locked.ScanRequestedAt != nil || locked.ScanClearedAt != nil {
			return documents.ErrNotFound
		}
		v, err = rows.OpenScanRequest(ctx, v.TenantID, v.ID, uuid.Must(uuid.NewV7()), staged.VersionID)
		return err
	})
	if errors.Is(err, documents.ErrNotFound) {
		return port.ItemSkipped, nil
	}
	if err != nil {
		return port.ItemRetry, err
	}
	return j.send(ctx, v, now)
}

// send tags the staging version recorded and then asks for the scan, so the lifecycle rule never removes a file that
// waits for its verdict (§7.2.22 steps 3 and 4).
func (j *ScanJob) send(ctx context.Context, v documents.Version, now time.Time) (string, error) {
	key := stagedKey(v.TenantID, v)
	if err := j.tags.MarkRecorded(ctx, key, *v.ScanObjectVersionID); err != nil {
		return port.ItemRetry, errors.Join(err, j.backoff(ctx, v, now, 0))
	}
	report, err := j.client.RequestScan(ctx, portdoc.ScanRequest{
		RequestID: *v.ScanRequestID, TenantID: v.TenantID, Bucket: j.cfg.Bucket, ObjectKey: key, ObjectVersionID: *v.ScanObjectVersionID,
		SizeBytes: v.SizeBytes, SHA256: v.ContentHash, CorrelationID: v.ID.String(),
	})
	var busy *portdoc.ScanBusyError
	switch {
	case errors.Is(err, portdoc.ErrScanRejected):
		return port.ItemRetry, errors.Join(err, j.verdicts.Resolve(ctx, v.TenantID, failedAnswer(v)))
	case errors.As(err, &busy):
		return port.ItemRetry, errors.Join(err, j.backoff(ctx, v, now, busy.RetryAfter))
	case err != nil:
		j.refused(err)
		return port.ItemRetry, errors.Join(err, j.backoff(ctx, v, now, 0))
	case report.Completed:
		return j.answer(ctx, v, report)
	}
	err = j.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		if err := j.rows(v.File).MarkScanAccepted(ctx, v.TenantID, v.ID, *v.ScanRequestID); err != nil {
			return err
		}
		return j.rows(v.File).ScheduleScan(ctx, v.TenantID, v.ID, j.cfg.StatusAfter)
	})
	if err != nil {
		return port.ItemRetry, err
	}
	return "", nil
}

// expire ends an attempt that got no answer in time. The attempt counts only when the service could be asked and held
// no verdict that applies, so an outage quarantines nothing (§7.2.22 step 5).
func (j *ScanJob) expire(ctx context.Context, v documents.Version, _ time.Time) (string, error) {
	report, err := j.client.ScanStatus(ctx, v.TenantID, *v.ScanRequestID)
	switch {
	case err == nil && report.Completed && requestOf(v).Matches(verdictOf(v, report)):
		return j.answer(ctx, v, report)
	case err == nil, errors.Is(err, portdoc.ErrScanUnknown):
		return port.ItemRetry, j.verdicts.Resolve(ctx, v.TenantID, failedAnswer(v))
	}
	j.refused(err)
	ended := j.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		_, err := j.rows(v.File).EndScanAttempt(ctx, v.TenantID, v.ID, *v.ScanRequestID, false)
		if errors.Is(err, documents.ErrNotFound) {
			return nil
		}
		return err
	})
	return port.ItemRetry, errors.Join(err, ended)
}

// answer applies a completed report. One that does not name the request's object is counted and waits (§7.2.22 step 6).
func (j *ScanJob) answer(ctx context.Context, v documents.Version, r portdoc.ScanReport) (string, error) {
	if err := j.verdicts.Resolve(ctx, v.TenantID, verdictOf(v, r)); err != nil {
		return port.ItemRetry, err
	}
	return "", nil
}

func verdictOf(v documents.Version, r portdoc.ScanReport) documents.ScanVerdict {
	return documents.ScanVerdict{
		RequestID: *v.ScanRequestID, ObjectKey: r.ObjectKey, ObjectVersionID: r.ObjectVersionID, SHA256: r.SHA256,
		State: r.Verdict, Reason: r.Reason, Threats: r.Threats, Engine: r.Engine, ScannedAt: r.ScannedAt,
	}
}

// requestOf is the open attempt as its request names it.
func requestOf(v documents.Version) documents.ScanRequestRecord {
	return documents.ScanRequestRecord{
		RequestID: *v.ScanRequestID, ObjectKey: stagedKey(v.TenantID, v), ObjectVersionID: *v.ScanObjectVersionID, ContentHash: v.ContentHash,
	}
}

// failedAnswer is a counted failure the service decided on itself: a rejected request or an attempt that ran out.
func failedAnswer(v documents.Version) documents.ScanVerdict {
	return documents.ScanVerdict{
		RequestID: *v.ScanRequestID, ObjectKey: stagedKey(v.TenantID, v), ObjectVersionID: *v.ScanObjectVersionID,
		State: documents.ScanFailed, Reason: documents.ReasonEngineError,
	}
}

func (j *ScanJob) refused(err error) {
	var r *portdoc.ScanRefusedError
	if errors.As(err, &r) {
		j.metrics.ScanRequestRefused(r.Status)
	}
}

// backoff grows with the age of the attempt, as no column counts the sends.
func (j *ScanJob) backoff(ctx context.Context, v documents.Version, now time.Time, atLeast time.Duration) error {
	wait := max(now.Sub(*v.ScanRequestedAt), j.cfg.Policy.Base, atLeast)
	return j.schedule(ctx, v, min(wait, max(j.cfg.Policy.Cap, atLeast)))
}

func (j *ScanJob) schedule(ctx context.Context, v documents.Version, wait time.Duration) error {
	return j.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		return j.rows(v.File).ScheduleScan(ctx, v.TenantID, v.ID, wait)
	})
}
