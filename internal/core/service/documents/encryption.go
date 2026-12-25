package documents

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	versionTable   = "document_version"
	encryptionJob  = "document_encryption"
	metaWrappedKey = envelope.MetaWrappedKey
)

var (
	errHashMismatch     = errors.New("staging object differs from the recorded hash")
	errRestart          = errors.New("the upload cannot be completed as it stands")
	errNoStagingVersion = errors.New("the staging object has no storage version")
	// errSuperseded is a version blocked while the job wrote it. The sweep removes what was written (§7.2.22 step 16).
	errSuperseded = errors.New("the version is no longer clean")
)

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
	files    portdoc.FileStore
	hooks    portdoc.FileHooks
}

// WithFiles adds the Deliverable file versions of §7.3.7 to the job.
func (e *Encryption) WithFiles(f portdoc.FileStore, h portdoc.FileHooks) *Encryption {
	e.files, e.hooks = f, h
	return e
}

// uploadRows are the columns of an upload under way, on the table of the file's kind.
type uploadRows interface {
	Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error)
	StartEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID, wrappedKey, stagingVersion string) error
	ClearEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID string) error
	AdvanceEncryption(ctx context.Context, tenantID, versionID uuid.UUID, uploadID string, nextPart int) error
	FailEncryption(ctx context.Context, tenantID, versionID uuid.UUID, next time.Time) (int, error)
}

func (e *Encryption) rows(file bool) uploadRows {
	if file {
		return e.files
	}
	return e.store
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
	sharers := 0
	err := e.tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		var err error
		if v, err = e.rows(ref.Kind == documents.TargetContentVersion).Get(ctx, ref.TenantID, ref.VersionID); err != nil || v.PurgedAt == nil {
			return err
		}
		sharers, err = e.store.ObjectSharers(ctx, v.TenantID, v.ID, v.ObjectKey)
		return err
	})
	if errors.Is(err, documents.ErrNotFound) {
		return port.ItemSkipped, nil
	}
	if err != nil {
		return port.ItemRetry, err
	}
	// A version on another row's object takes that row's key when it is encrypted (LLD §7.2.19 step 5).
	// A purged version is still encrypted for the live rows that share its object (§7.2.19 step 1).
	// Only the bytes a scan answered clean are encrypted and handed on (§7.2.22 step 1).
	// A file is encrypted while pending, once its scan answered clean; its object key names the upload, not the row.
	if v.File {
		if v.Encrypted() || v.ScanState != documents.ScanPending || v.ScanClearedAt == nil {
			return port.ItemSkipped, nil
		}
	} else if v.Encrypted() || v.ScanState != documents.ScanClean || (v.PurgedAt != nil && sharers == 0) || v.KeyRowID() != v.ID {
		return port.ItemSkipped, nil
	}
	err = e.encrypt(ctx, v)
	switch {
	case err == nil:
		return "", nil
	case errors.Is(err, errSuperseded):
		return port.ItemSkipped, nil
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

// upload is an upload of the final object under way: its data key, the staging version it reads and the parts the
// store lists for it. fresh marks an upload this pass started.
type pendingUpload struct {
	key     *libenv.DataKey
	wrapped string
	id      string
	staging string
	listed  map[int32]string
	fresh   bool
}

func (e *Encryption) encrypt(ctx context.Context, v documents.Version) error {
	up, recorded, err := e.resume(ctx, v)
	if err != nil || recorded {
		return err
	}
	for {
		if up == nil {
			if up, err = e.start(ctx, v); err != nil {
				return err
			}
		}
		err = e.write(ctx, v, up)
		up.key.Close()
		if !errors.Is(err, errRestart) {
			return err
		}
		if derr := e.drop(ctx, v, up.id); derr != nil {
			return derr
		}
		if up.fresh {
			return err
		}
		up = nil
	}
}

// resume takes up the upload an earlier pass left. It answers no upload when there is none or it cannot be reused,
// after dropping it (§7.2.19 step 4), and recorded when an earlier pass completed the upload and this pass committed it.
func (e *Encryption) resume(ctx context.Context, v documents.Version) (up *pendingUpload, recorded bool, err error) {
	if v.UploadID == nil {
		return nil, false, nil
	}
	if v.PendingKey == nil || v.StagingVersion == nil {
		return nil, false, e.drop(ctx, v, *v.UploadID)
	}
	parts, err := e.objects.ListParts(ctx, v.ObjectKey, *v.UploadID)
	if errors.Is(err, port.ErrObjectMissing) {
		return e.completedEarlier(ctx, v)
	}
	if err != nil {
		return nil, false, err
	}
	// The staging version is pinned and write compares every listed part with its reseal (§7.2.19 step 4).
	key, err := e.keys.UnwrapDataKeyForResume(ctx, v.TenantID, v.Table(), v.ID, *v.PendingKey)
	if err != nil {
		return nil, false, err
	}
	up = &pendingUpload{key: key, wrapped: *v.PendingKey, id: *v.UploadID, staging: *v.StagingVersion, listed: map[int32]string{}}
	for _, p := range parts {
		up.listed[p.Number] = p.SHA256
	}
	return up, false, nil
}

// completedEarlier handles an upload the store no longer lists: when the final object carries the pending key, an
// earlier pass completed it and its commit failed, so it is recorded with that key (§7.2.19 step 5). Otherwise the
// upload is dropped and the job starts again.
func (e *Encryption) completedEarlier(ctx context.Context, v documents.Version) (*pendingUpload, bool, error) {
	info, err := e.objects.Head(ctx, v.ObjectKey)
	if errors.Is(err, port.ErrObjectMissing) || (err == nil && info.Metadata[metaWrappedKey] != *v.PendingKey) {
		return nil, false, e.drop(ctx, v, *v.UploadID)
	}
	if err != nil {
		return nil, false, err
	}
	return nil, true, e.record(ctx, v, *v.UploadID, *v.PendingKey, info)
}

// start issues a new data key and starts the upload over the staging version the scan read, recording all of it before
// the first part is sealed (§7.2.19 step 2, §7.2.22 step 7).
func (e *Encryption) start(ctx context.Context, v documents.Version) (*pendingUpload, error) {
	staged := deref(v.ScanObjectVersionID)
	if staged == "" {
		return nil, errNoStagingVersion
	}
	key, err := e.keys.DataKey(ctx, v.TenantID, v.Table(), v.ID)
	if err != nil {
		return nil, err
	}
	wrapped := string(key.Wrapped())
	meta := map[string]string{
		envelope.MetaWrappedKey: wrapped, envelope.MetaKeyVersion: strconv.Itoa(key.Version()),
		envelope.MetaBoundVersion: v.ID.String(), envelope.MetaContentHash: v.ContentHash,
	}
	id, err := e.objects.StartUpload(ctx, v.ObjectKey, meta)
	if err == nil {
		if err = e.rows(v.File).StartEncryption(ctx, v.TenantID, v.ID, id, wrapped, staged); errors.Is(err, documents.ErrNotFound) {
			err = e.supersede(ctx, v, id)
		}
	}
	if err != nil {
		key.Close()
		return nil, err
	}
	return &pendingUpload{key: key, wrapped: wrapped, id: id, staging: staged, listed: map[int32]string{}, fresh: true}, nil
}

// write streams the staging version in sealed parts, checks a part the store already lists against the same part
// sealed again, completes the upload when every part is listed with its checksum, and records the object (§7.2.19
// steps 3 to 5). errRestart asks for a new data key and upload.
func (e *Encryption) write(ctx context.Context, v documents.Version, up *pendingUpload) error {
	staged, err := e.objects.Get(ctx, stagedKey(v.TenantID, v), up.staging)
	if errors.Is(err, port.ErrObjectMissing) && !up.fresh {
		return errRestart
	}
	if err != nil {
		return err
	}
	defer func() { _ = staged.Close() }()
	hash := sha256.New()
	var sums []string
	buf := make([]byte, envelope.PartSize)
	for part := int32(1); ; part++ {
		n, rerr := io.ReadFull(staged, buf)
		if rerr != nil && !errors.Is(rerr, io.ErrUnexpectedEOF) && !errors.Is(rerr, io.EOF) {
			return rerr
		}
		hash.Write(buf[:n])
		// An empty file seals as one empty part, as a multipart upload needs at least one.
		if n > 0 || part == 1 {
			sealed, err := envelope.SealPart(up.key, uint64(part), buf[:n]) //nolint:gosec // part numbers start at 1
			if err != nil {
				return err
			}
			sum := checksum(sealed)
			sums = append(sums, sum)
			if listed, ok := up.listed[part]; ok {
				if listed != sum {
					return errRestart
				}
			} else if err := e.uploadPart(ctx, v, up, part, sealed); err != nil {
				return err
			}
		}
		if n < len(buf) {
			break
		}
	}
	if hex.EncodeToString(hash.Sum(nil)) != v.ContentHash {
		if err := e.objects.AbortUpload(ctx, v.ObjectKey, up.id); err != nil {
			return err
		}
		return errHashMismatch
	}
	if err := e.checkParts(ctx, v, up.id, sums); err != nil {
		return err
	}
	if _, err := e.objects.CompleteUpload(ctx, v.ObjectKey, up.id); err != nil {
		return err
	}
	info, err := e.objects.Head(ctx, v.ObjectKey)
	if err != nil {
		return err
	}
	return e.record(ctx, v, up.id, up.wrapped, info)
}

func (e *Encryption) uploadPart(ctx context.Context, v documents.Version, up *pendingUpload, part int32, sealed []byte) error {
	if err := e.objects.UploadPart(ctx, v.ObjectKey, up.id, part, sealed); err != nil {
		return err
	}
	err := e.rows(v.File).AdvanceEncryption(ctx, v.TenantID, v.ID, up.id, int(part)+1)
	if errors.Is(err, documents.ErrNotFound) {
		return e.supersede(ctx, v, up.id)
	}
	return err
}

// supersede aborts the upload of a version that is no longer clean.
func (e *Encryption) supersede(ctx context.Context, v documents.Version, uploadID string) error {
	if err := e.objects.AbortUpload(ctx, v.ObjectKey, uploadID); err != nil {
		return err
	}
	return errSuperseded
}

// checkParts completes an upload only when the store lists exactly parts 1 to n with the checksums sealed here.
func (e *Encryption) checkParts(ctx context.Context, v documents.Version, uploadID string, sums []string) error {
	parts, err := e.objects.ListParts(ctx, v.ObjectKey, uploadID)
	if err != nil {
		return err
	}
	if len(parts) != len(sums) {
		return errRestart
	}
	for i, p := range parts {
		if p.Number != int32(i+1) || p.SHA256 != sums[i] { //nolint:gosec // bounded parts
			return errRestart
		}
	}
	return nil
}

// record checks the completed object's length and storage version, commits it and deletes the staging object
// (§7.2.19 steps 5 and 7). An object that fails the check quarantines the version (step 8).
func (e *Encryption) record(ctx context.Context, v documents.Version, uploadID, wrapped string, info port.ObjectInfo) error {
	if info.Size != envelope.SealedSize(v.SizeBytes) || info.VersionID == "" {
		return errHashMismatch
	}
	finish := e.finish
	if v.File {
		finish = e.finishFile
	}
	unused, err := finish(ctx, v, uploadID, info.VersionID, keyVersionOf(wrapped))
	if err != nil {
		return err
	}
	_ = e.objects.DeleteStaged(ctx, stagedKey(v.TenantID, v))
	if unused {
		if err := e.objects.Delete(ctx, v.ObjectKey, info.VersionID); err != nil && !errors.Is(err, port.ErrObjectMissing) {
			e.log.Error("the final object of a version purged while it was encrypted was not deleted", map[string]any{
				"tenant_id": v.TenantID.String(), "document_version_id": v.ID.String(), "object_key": v.ObjectKey, "error": err.Error(),
			})
		}
	}
	return nil
}

// receivedEvents announces the stored versions of one Tender or of the tenant, and answers when those of a Tender were
// received.
func receivedEvents(t lifecycle.Tender, rows []documents.Version) (events []port.Event, received []time.Time) {
	for _, d := range rows {
		switch {
		case !d.Announceable():
		case d.TenderID == nil:
			// A tenant-level library_item version is announced with no Tender (§7.2.19 step 6).
			events = append(events, TenantReceivedEvent(d))
		default:
			received = append(received, d.ReceivedAt)
			events = append(events, port.Event{
				Type: documents.EventDocumentVersionReceived, TenantID: d.TenantID, OrderingKey: *d.TenderID, Subject: d.TenderID.String(),
				Payload: documents.ReceivedEvent(d, t.Restricted),
			})
		}
	}
	return events, received
}

// drop aborts an upload that will not be completed and clears its columns.
func (e *Encryption) drop(ctx context.Context, v documents.Version, uploadID string) error {
	if err := e.objects.AbortUpload(ctx, v.ObjectKey, uploadID); err != nil {
		return err
	}
	return e.rows(v.File).ClearEncryption(ctx, v.TenantID, v.ID, uploadID)
}

// finishFile makes the versions sharing the object clean and moves their Section in the same transaction (§7.3.7
// step 12). The object is stored whether or not a notice could be read.
func (e *Encryption) finishFile(ctx context.Context, v documents.Version, uploadID, objectVersion string, keyVersion int) (bool, error) {
	notice, err := prepareSharers(ctx, e.tx, e.files, e.hooks, v.TenantID, v.ID)
	if err != nil {
		return false, err
	}
	return false, e.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		if _, _, err := lockFile(ctx, e.files, e.hooks, e.tenders, v.TenantID, v.ID); err != nil {
			if errors.Is(err, documents.ErrNotFound) {
				return errSuperseded
			}
			return err
		}
		ids, err := e.files.CompleteFileEncryption(ctx, v.TenantID, v.ID, uploadID, objectVersion, keyVersion)
		if errors.Is(err, documents.ErrNotFound) {
			return errSuperseded
		}
		if err != nil {
			return err
		}
		return e.hooks.FilesCleared(ctx, v.TenantID, *v.TenderID, ids, notice)
	})
}

// quarantineFile blocks a file whose staged bytes are not the recorded ones (§7.3.7 step 12).
func (e *Encryption) quarantineFile(ctx context.Context, v documents.Version) error {
	notice, err := prepareSharers(ctx, e.tx, e.files, e.hooks, v.TenantID, v.ID)
	if err != nil {
		return err
	}
	return e.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		_, sharers, err := lockFile(ctx, e.files, e.hooks, e.tenders, v.TenantID, v.ID)
		if errors.Is(err, documents.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return blockFiles(ctx, e.files, e.hooks, *v.TenderID, sharers,
			portdoc.Block{State: documents.ScanFailed, Reason: documents.ReasonStagingMismatch}, notice)
	})
}

func checksum(b []byte) string {
	sum := sha256.Sum256(b)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// finish records the final object and announces it, with the duplicates that
// share it, after locking the Tender (§7.2.19 steps 5 and 6). It answers unused when the version and every duplicate
// were purged while the object was written, so no row needs the object.
func (e *Encryption) finish(ctx context.Context, v documents.Version, uploadID, objectVersion string, keyVersion int) (unused bool, err error) {
	var recorded []time.Time
	err = e.withTender(ctx, v, func(ctx context.Context, t lifecycle.Tender, filed func(documents.Version) error) error {
		recorded = recorded[:0]
		done, dups, err := e.store.CompleteEncryption(ctx, v.TenantID, v.ID, uploadID, objectVersion, keyVersion)
		if errors.Is(err, documents.ErrNotFound) {
			return errSuperseded
		}
		if err != nil {
			return err
		}
		if err := filed(done); err != nil {
			return err
		}
		rows := append([]documents.Version{done}, dups...)
		unused = true
		for _, d := range rows {
			unused = unused && d.PurgedAt != nil
		}
		var events []port.Event
		events, recorded = receivedEvents(t, rows)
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
	if v.File {
		return e.quarantineFile(ctx, v)
	}
	return e.withTender(ctx, v, func(ctx context.Context, t lifecycle.Tender, filed func(documents.Version) error) error {
		q, err := e.store.QuarantineMismatch(ctx, v.TenantID, v.ID)
		if errors.Is(err, documents.ErrNotFound) {
			return nil // blocked since it was read, so the scan has quarantined it
		}
		if err != nil {
			return err
		}
		if err := filed(q); err != nil {
			return err
		}
		return enqueueQuarantined(ctx, e.store, e.outbox, t, q, documents.ReasonStagingMismatch)
	})
}

// withTender runs fn in a transaction with the version's Tender locked. fn passes the row it locked to filed, which
// rolls the run back when a decision filed it meanwhile (LLD §7.2.19 step 5).
func (e *Encryption) withTender(ctx context.Context, v documents.Version,
	fn func(ctx context.Context, t lifecycle.Tender, filed func(documents.Version) error) error,
) error {
	tenderID := v.TenderID
	return rerunRefiled(func() error {
		return e.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
			var t lifecycle.Tender
			if tenderID != nil {
				var err error
				if t, err = e.tenders.Lock(ctx, v.TenantID, *tenderID); err != nil {
					return err
				}
			}
			return fn(ctx, t, func(row documents.Version) error {
				if sameTender(row.TenderID, tenderID) {
					return nil
				}
				tenderID = row.TenderID
				return errRefiled
			})
		})
	})
}

// fail backs the version off and records a terminal failure at its bound (§7.2.19 step 9). It returns the item's
// result, terminal at the bound and retry before it, and the cause.
func (e *Encryption) fail(ctx context.Context, v documents.Version, cause error) (string, error) {
	result := port.ItemRetry
	err := e.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		result = port.ItemRetry
		n, err := e.rows(v.File).FailEncryption(ctx, v.TenantID, v.ID, e.cfg.Policy.NextAttempt(e.now(), v.Attempts))
		if err != nil || n != e.cfg.Policy.MaxTries {
			return err
		}
		id := v.ID
		if err := e.failures.Record(ctx, portlc.TerminalFailure{
			TenantID: v.TenantID, TenderID: v.TenderID, Operation: encryptionJob, SubjectID: &id,
			Inputs: map[string]any{v.Table() + "_id": v.ID}, Attempts: n, ErrorCode: codeOf(cause), At: e.now(),
		}); err != nil {
			return err
		}
		result = port.ItemTerminal
		return nil
	})
	if errors.Is(err, documents.ErrNotFound) {
		return port.ItemSkipped, nil // blocked while the job wrote it, which counts no failed attempt
	}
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
