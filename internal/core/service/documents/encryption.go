package documents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	versionTable  = "document_version"
	encryptionJob = "document_encryption"
)

var errHashMismatch = errors.New("staging object differs from the recorded hash")

type EncryptionConfig struct {
	Batch  int
	Lease  time.Duration
	Policy lifecycle.RetryPolicy
}

// Encryption is the document encryption job (§7.2.19): it moves each version's
// staging bytes to its final object under a data key of the tenant's erasure key.
type Encryption struct {
	cfg      EncryptionConfig
	tx       port.Transactor
	store    portdoc.EncryptionStore
	tenders  portlc.TenderAccess
	objects  port.ObjectStore
	keys     port.KeyService
	outbox   port.Outbox
	failures portlc.FailureRecorder
	log      port.Logger
	metrics  port.Metrics
	now      func() time.Time
}

func NewEncryption(cfg EncryptionConfig, tx port.Transactor, store portdoc.EncryptionStore, tenders portlc.TenderAccess,
	objects port.ObjectStore, keys port.KeyService, out port.Outbox, failures portlc.FailureRecorder, log port.Logger,
) *Encryption {
	return &Encryption{cfg: cfg, tx: tx, store: store, tenders: tenders, objects: objects, keys: keys, outbox: out,
		failures: failures, log: log, metrics: port.NopMetrics{}, now: time.Now}
}

func (e *Encryption) WithMetrics(m port.Metrics) *Encryption {
	e.metrics = m
	return e
}

func (e *Encryption) RunOnce(ctx context.Context) (int, error) {
	refs, err := e.store.ClaimEncryptions(ctx, e.cfg.Batch, e.cfg.Lease)
	if err != nil {
		return 0, err
	}
	port.FullBatch(ctx, len(refs), e.cfg.Batch)
	for _, ref := range refs {
		result, err := e.process(ctx, ref)
		port.ItemResult(ctx, result)
		if err != nil {
			e.log.Error("document encryption failed", map[string]any{
				"workload": encryptionJob, "tenant_id": ref.TenantID.String(), "document_version_id": ref.VersionID.String(), "error": err.Error(),
			})
		}
		port.Tick(ctx)
	}
	return len(refs), nil
}

// process encrypts one version and gives the item's result when it is not done: skipped, retry or terminal.
func (e *Encryption) process(ctx context.Context, ref portdoc.VersionRef) (string, error) {
	var v documents.Version
	err := e.tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		var err error
		v, err = e.store.Get(ctx, ref.TenantID, ref.VersionID)
		return err
	})
	if errors.Is(err, documents.ErrNotFound) {
		return port.ItemSkipped, nil
	}
	if err != nil {
		return port.ItemRetry, err
	}
	if v.Encrypted() || v.PurgedAt != nil || v.DuplicateOfID != nil {
		return port.ItemSkipped, nil
	}
	err = e.encrypt(ctx, v)
	switch {
	case err == nil:
		return "", nil
	case errors.Is(err, errHashMismatch):
		e.metrics.StagingHashMismatch()
		if err := e.quarantine(ctx, v); err != nil {
			return port.ItemRetry, err
		}
		return port.ItemTerminal, nil
	case ctx.Err() != nil:
		return port.ItemRetry, nil //nolint:nilerr // the pass budget ran out mid-object; the next pass resumes from the recorded part
	}
	return e.fail(ctx, v, err)
}

func (e *Encryption) encrypt(ctx context.Context, v documents.Version) error {
	key, wrapped, uploadID, next, err := e.dataKey(ctx, v)
	if err != nil {
		return err
	}
	defer key.Close()
	staged, err := e.objects.Get(ctx, documents.StagingKey(v.TenantID, v.ID), "")
	if err != nil {
		return err
	}
	defer func() { _ = staged.Close() }()
	hash := sha256.New()
	buf := make([]byte, envelope.PartSize)
	for part := 1; ; part++ {
		n, rerr := io.ReadFull(staged, buf)
		if rerr != nil && !errors.Is(rerr, io.ErrUnexpectedEOF) && !errors.Is(rerr, io.EOF) {
			return rerr
		}
		hash.Write(buf[:n])
		// An empty file seals as one empty part, as a multipart upload needs at least one.
		if (n > 0 || part == 1) && part >= next {
			sealed, err := envelope.SealPart(key, uint64(part), buf[:n]) //nolint:gosec // part numbers start at 1
			if err != nil {
				return err
			}
			if err := e.objects.UploadPart(ctx, v.ObjectKey, uploadID, int32(part), sealed); err != nil { //nolint:gosec // bounded parts
				return err
			}
			if err := e.store.AdvanceEncryption(ctx, v.TenantID, v.ID, uploadID, part+1); err != nil {
				return err
			}
		}
		if n < len(buf) {
			break
		}
	}
	if hex.EncodeToString(hash.Sum(nil)) != v.ContentHash {
		return errHashMismatch
	}
	objectVersion, err := e.objects.CompleteUpload(ctx, v.ObjectKey, uploadID)
	if err != nil {
		return err
	}
	unused, err := e.finish(ctx, v, uploadID, objectVersion, keyVersionOf(wrapped))
	if err != nil {
		return err
	}
	_ = e.objects.Delete(ctx, documents.StagingKey(v.TenantID, v.ID), "")
	if unused {
		if err := e.objects.Delete(ctx, v.ObjectKey, objectVersion); err != nil && !errors.Is(err, port.ErrObjectMissing) {
			e.log.Error("the final object of a version purged while it was encrypted was not deleted", map[string]any{
				"tenant_id": v.TenantID.String(), "document_version_id": v.ID.String(), "object_key": v.ObjectKey, "error": err.Error(),
			})
		}
	}
	return nil
}

// dataKey returns the plain data key and the upload to continue: a new key and
// upload for a version not started, else the pending key unwrapped (§7.2.19 steps 2 and 4).
func (e *Encryption) dataKey(ctx context.Context, v documents.Version) (key *libenv.DataKey, wrapped, uploadID string, next int, err error) {
	if v.UploadID != nil && v.PendingKey != nil && v.NextPart != nil {
		key, err = e.keys.UnwrapDataKey(ctx, v.TenantID, versionTable, v.ID, *v.PendingKey)
		return key, *v.PendingKey, *v.UploadID, *v.NextPart, err
	}
	key, err = e.keys.DataKey(ctx, v.TenantID, versionTable, v.ID)
	if err != nil {
		return nil, "", "", 0, err
	}
	wrapped = string(key.Wrapped())
	uploadID, err = e.objects.StartUpload(ctx, v.ObjectKey, map[string]string{
		"wrapped-data-key": wrapped, "data-key-version": strconv.Itoa(key.Version()),
	})
	if err == nil {
		err = e.store.StartEncryption(ctx, v.TenantID, v.ID, uploadID, wrapped)
	}
	if err != nil {
		key.Close()
		return nil, "", "", 0, err
	}
	return key, wrapped, uploadID, 1, nil
}

// finish records the final object and announces it, with the duplicates that
// share it, after locking the Tender (§7.2.19 steps 5 and 6). It answers unused when the version and every duplicate
// were purged while the object was written, so no row needs the object.
func (e *Encryption) finish(ctx context.Context, v documents.Version, uploadID, objectVersion string, keyVersion int) (unused bool, err error) {
	var recorded []time.Time
	err = e.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		recorded = recorded[:0]
		var t lifecycle.Tender
		if v.TenderID != nil {
			var err error
			if t, err = e.tenders.Lock(ctx, v.TenantID, *v.TenderID); err != nil {
				return err
			}
		}
		done, dups, err := e.store.CompleteEncryption(ctx, v.TenantID, v.ID, uploadID, objectVersion, keyVersion)
		if err != nil {
			return err
		}
		var events []port.Event
		unused = true
		for _, d := range append([]documents.Version{done}, dups...) {
			unused = unused && d.PurgedAt != nil
			switch {
			case !d.Announceable():
			case d.TenderID == nil:
				// A tenant-level library_item version is announced with no Tender (§7.2.19 step 6).
				events = append(events, TenantReceivedEvent(d))
			default:
				recorded = append(recorded, d.ReceivedAt)
				events = append(events, port.Event{
					Type: documents.EventDocumentVersionReceived, TenantID: d.TenantID, OrderingKey: *d.TenderID, Subject: d.TenderID.String(),
					Payload: documents.ReceivedEvent(d, t.Restricted),
				})
			}
		}
		if len(events) == 0 {
			return nil
		}
		return e.outbox.Enqueue(ctx, events...)
	})
	if err != nil {
		return false, err
	}
	for _, at := range recorded {
		e.metrics.DocumentRecorded(e.now().Sub(at))
	}
	return unused, nil
}

func (e *Encryption) quarantine(ctx context.Context, v documents.Version) error {
	return e.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		if v.TenderID != nil {
			if _, err := e.tenders.Lock(ctx, v.TenantID, *v.TenderID); err != nil {
				return err
			}
		}
		q, err := e.store.QuarantineMismatch(ctx, v.TenantID, v.ID)
		if err != nil || q.TenderID == nil {
			return err
		}
		return e.outbox.Enqueue(ctx, port.Event{
			Type: documents.EventDocumentQuarantined, TenantID: q.TenantID, OrderingKey: *q.TenderID, Subject: q.TenderID.String(),
			Payload: map[string]any{
				"tender_id": *q.TenderID, "document_id": q.DocumentID, "document_version_id": q.ID,
				"reason": "staging_hash_mismatch", "failure_count": q.IngestFailures,
			},
		})
	})
}

// fail backs the version off and records a terminal failure at its bound (§7.2.19 step 9). It returns the item's
// result, terminal at the bound and retry before it, and the cause.
func (e *Encryption) fail(ctx context.Context, v documents.Version, cause error) (string, error) {
	result := port.ItemRetry
	err := e.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		result = port.ItemRetry
		n, err := e.store.FailEncryption(ctx, v.TenantID, v.ID, e.cfg.Policy.NextAttempt(e.now(), v.Attempts))
		if err != nil || n != e.cfg.Policy.MaxTries {
			return err
		}
		id := v.ID
		if err := e.failures.Record(ctx, portlc.TerminalFailure{
			TenantID: v.TenantID, TenderID: v.TenderID, Operation: encryptionJob, SubjectID: &id,
			Inputs: map[string]any{"document_version_id": v.ID}, Attempts: n, ErrorCode: codeOf(cause), At: e.now(),
		}); err != nil {
			return err
		}
		result = port.ItemTerminal
		return nil
	})
	if err != nil {
		return port.ItemRetry, err
	}
	return result, cause
}

// keyVersionOf reads the key version of a transit token, "vault:v<N>:...".
func keyVersionOf(wrapped string) int {
	parts := strings.SplitN(wrapped, ":", 3)
	if len(parts) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimPrefix(parts[1], "v"))
	return n
}

func codeOf(err error) string {
	if e, ok := errcode.As(err); ok {
		return e.Code.Name()
	}
	return "UNAVAILABLE"
}
