package documents

import (
	"archive/zip"
	"compress/flate"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"mime"
	"path"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	archiveJob   = "archive_expansion"
	archiveBatch = 50
)

type ArchiveConfig struct {
	MaxEntries       int64
	MaxExpandedBytes int64
	MaxRatio         int64
	Lease            time.Duration
	Policy           lifecycle.RetryPolicy
}

func (c ArchiveConfig) limits() documents.ArchiveLimits {
	return documents.ArchiveLimits{
		MaxEntries: int(c.MaxEntries), MaxExpandedBytes: uint64(c.MaxExpandedBytes), MaxRatio: uint64(c.MaxRatio), //nolint:gosec // positive configured values
	}
}

// Archives is the archive expansion job (§7.2.3). It records each file of an encrypted archive as a
// new version of the archive's Tender, which the document encryption job then encrypts.
type Archives struct {
	cfg      ArchiveConfig
	tx       port.Transactor
	store    portdoc.ArchiveStore
	docs     *Documents
	failures portlc.FailureRecorder
	log      port.Logger
	metrics  port.Metrics
	now      func() time.Time
}

// NewArchives records through docs, which needs its key service and a Tender gate that locks without a caller.
func NewArchives(cfg ArchiveConfig, tx port.Transactor, store portdoc.ArchiveStore, docs *Documents, failures portlc.FailureRecorder,
	log port.Logger,
) *Archives {
	return &Archives{cfg: cfg, tx: tx, store: store, docs: docs, failures: failures, log: log, metrics: port.NopMetrics{}, now: time.Now}
}

func (a *Archives) WithMetrics(m port.Metrics) *Archives {
	a.metrics = m
	return a
}

// RunOnce expands one claimed archive. It returns 1 when the archive was expanded or refused, and reports any other
// result of the item (§13.5).
func (a *Archives) RunOnce(ctx context.Context) (int, error) {
	refs, err := a.store.ClaimArchives(ctx, 1, a.cfg.Lease)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, ref := range refs {
		result, err := a.expand(ctx, ref)
		if err != nil {
			a.log.Error("archive expansion failed", map[string]any{
				"cronjob": archiveJob, "tenant_id": ref.TenantID.String(), "document_version_id": ref.VersionID.String(), "error": err.Error(),
			})
		}
		if result == "" {
			done++
			continue
		}
		port.ItemResult(ctx, result)
	}
	return done, nil
}

// expand returns the item's result, empty once the archive was expanded or refused, and the cause of a failed pass.
func (a *Archives) expand(ctx context.Context, ref portdoc.VersionRef) (string, error) {
	var v documents.Version
	err := a.tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		var err error
		v, err = a.store.Get(ctx, ref.TenantID, ref.VersionID)
		return err
	})
	if err != nil {
		return port.ItemRetry, err
	}
	if v.TenderID == nil || v.ArchiveExpansion == nil || *v.ArchiveExpansion != "pending" || !v.Encrypted() ||
		v.ScanState != documents.ScanClean {
		return port.ItemSkipped, nil
	}
	err = a.process(ctx, v)
	if err == nil {
		return "", nil
	}
	if ctx.Err() != nil {
		return port.ItemRetry, err
	}
	return a.fail(ctx, v, err)
}

// fail counts the failed pass, moves the next attempt out with the backoff of §7.1.20 step 14, and at the bound records a
// terminal failure and quarantines the archive (§7.2.3 step 8). It returns the item's result, terminal at the bound and
// retry before it, and the cause.
func (a *Archives) fail(ctx context.Context, v documents.Version, cause error) (string, error) {
	terminal := false
	err := a.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		terminal = false
		n, err := a.store.FailArchive(ctx, v.TenantID, v.ID, a.cfg.Policy.NextAttempt(a.now(), v.ArchiveAttempts))
		if err != nil || n != a.cfg.Policy.MaxTries {
			return err
		}
		id := v.ID
		if err := a.failures.Record(ctx, portlc.TerminalFailure{
			TenantID: v.TenantID, TenderID: v.TenderID, Operation: archiveJob, SubjectID: &id,
			Inputs: map[string]any{"document_version_id": v.ID}, Attempts: n, ErrorCode: codeOf(cause), At: a.now(),
		}); err != nil {
			return err
		}
		terminal = true
		return a.store.QuarantineArchive(ctx, v.TenantID, v.ID, documents.ArchiveFailed)
	})
	if err != nil {
		return port.ItemRetry, err
	}
	if terminal {
		a.metrics.ArchiveExpansion(documents.ArchiveFailed)
		return port.ItemTerminal, cause
	}
	return port.ItemRetry, cause
}

func (a *Archives) process(ctx context.Context, v documents.Version) error {
	zr, key, err := a.open(ctx, v)
	if unreadable(err) {
		return a.quarantine(ctx, v, documents.ArchiveUnreadable)
	}
	if err != nil {
		return err
	}
	defer key.Close()
	entries := make([]documents.ArchiveEntry, len(zr.File))
	for i, f := range zr.File {
		entries[i] = entryOf(f)
	}
	if reason := documents.CheckArchive(entries, a.cfg.limits()); reason != "" {
		return a.quarantine(ctx, v, reason)
	}
	prof, err := a.docs.profiles.Latest(ctx, v.TenantID)
	if err != nil {
		return err
	}
	reason, err := a.record(ctx, v, zr.File, entries, prof)
	switch {
	case err != nil:
		return err
	case reason != "":
		return a.quarantine(ctx, v, reason)
	}
	err = a.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		return a.store.FinishArchive(ctx, v.TenantID, v.ID)
	})
	if err == nil {
		a.metrics.ArchiveExpansion("done")
	}
	return err
}

// storageRead is a failure to fetch the archive's bytes or their key. It says nothing about the archive, whatever the
// store's error wraps.
type storageRead struct{ error }

func (s storageRead) Unwrap() error { return s.error }

// unreadable reports an archive whose own bytes are at fault: its format, a checksum or a tampered part (§7.2.3).
func unreadable(err error) bool {
	var fetch storageRead
	var corrupt flate.CorruptInputError
	if errors.As(err, &fetch) {
		return false
	}
	return errors.As(err, &corrupt) || errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrChecksum) ||
		errors.Is(err, zip.ErrAlgorithm) || errors.Is(err, envelope.ErrTampered) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// open reads the archive's central directory through ranged reads of the encrypted object. The caller closes the data
// key once it has read the entries.
func (a *Archives) open(ctx context.Context, v documents.Version) (*zip.Reader, *libenv.DataKey, error) {
	key, err := a.docs.keys.UnwrapDataKey(ctx, v.TenantID, versionTable, v.KeyRowID(), *v.WrappedDataKey)
	if err != nil {
		if errors.Is(err, envelope.ErrTampered) {
			return nil, nil, err
		}
		return nil, nil, storageRead{err}
	}
	ra := port.TamperCountingAt(a.metrics, envelope.NewReaderAt(key, v.SizeBytes, func(off, n int64) ([]byte, error) {
		b, err := a.docs.objects.GetRange(ctx, v.ObjectKey, *v.ObjectVersionID, off, n)
		if err != nil {
			err = storageRead{err}
		}
		return b, err
	}))
	zr, err := zip.NewReader(ra, v.SizeBytes)
	if err != nil {
		key.Close()
		return nil, nil, err
	}
	return zr, key, nil
}

func entryOf(f *zip.File) documents.ArchiveEntry {
	return documents.ArchiveEntry{
		Name: f.Name, Dir: f.FileInfo().IsDir(), Encrypted: f.Flags&0x1 != 0, Link: f.Mode()&fs.ModeSymlink != 0,
		Size: f.UncompressedSize64, CompressedSize: f.CompressedSize64,
	}
}

// record stages each file not yet recorded from this archive and records them archiveBatch at a time.
// It returns a quarantine reason when an entry inflates past its limits; the files before it stay recorded.
func (a *Archives) record(ctx context.Context, v documents.Version, files []*zip.File, entries []documents.ArchiveEntry,
	prof profile.Profile,
) (string, error) {
	limit := documents.ExpansionLimit{Limits: a.cfg.limits()}
	var batch []documents.Version
	for i, f := range files {
		if entries[i].Dir {
			continue
		}
		folder, name := documents.SplitEntry(f.Name)
		var recorded bool
		err := a.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
			var err error
			recorded, err = a.store.EntryRecorded(ctx, v.TenantID, v.ID, folder, name)
			return err
		})
		if err != nil {
			return "", err
		}
		if recorded {
			limit.Total += entries[i].Size
			continue
		}
		draft, reason, err := a.stage(ctx, v, f, entries[i], &limit)
		if err != nil || reason != "" {
			return reason, errors.Join(err, a.flush(ctx, v, batch))
		}
		draft.Name, draft.FolderPath = &name, folder
		draft.Role, draft.RoleConfidence = claimRole(prof, name, draft.MediaType)
		if batch = append(batch, draft); len(batch) == archiveBatch {
			if err := a.flush(ctx, v, batch); err != nil {
				return "", err
			}
			batch = batch[:0]
		}
	}
	return "", a.flush(ctx, v, batch)
}

// stage streams one entry to the staging key of a new version, hashing and counting it as it inflates.
func (a *Archives) stage(ctx context.Context, archive documents.Version, f *zip.File, e documents.ArchiveEntry,
	limit *documents.ExpansionLimit,
) (documents.Version, string, error) {
	id := a.docs.newID()
	key := documents.StagingKey(archive.TenantID, id)
	r, err := f.Open()
	if err != nil {
		return rejected(err)
	}
	defer func() { _ = r.Close() }()
	upload, err := a.docs.objects.StartUpload(ctx, key, nil)
	if err != nil {
		return documents.Version{}, "", err
	}
	hash := sha256.New()
	buf := make([]byte, envelope.PartSize)
	var size uint64
	for part := int32(1); ; part++ {
		n, rerr := io.ReadFull(r, buf)
		var fetch storageRead
		if rerr != nil && (errors.As(rerr, &fetch) || !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF)) {
			return rejected(rerr)
		}
		size += uint64(n) //nolint:gosec // n is not negative
		if reason := limit.Check(e, size); reason != "" {
			return documents.Version{}, reason, nil
		}
		hash.Write(buf[:n])
		if n > 0 || part == 1 {
			if err := a.docs.objects.UploadPart(ctx, key, upload, part, buf[:n]); err != nil {
				return documents.Version{}, "", err
			}
		}
		if n < len(buf) {
			break
		}
	}
	if size != e.Size {
		return documents.Version{}, documents.ArchiveUnreadable, nil
	}
	if _, err := a.docs.objects.CompleteUpload(ctx, key, upload); err != nil {
		return documents.Version{}, "", err
	}
	limit.Total += size
	tenderID, archiveID := *archive.TenderID, archive.ID
	return documents.Version{
		ID: id, TenantID: archive.TenantID, TenderID: &tenderID, ArchiveVersionID: &archiveID, DocumentID: a.docs.newID(), VersionNo: 1,
		PackageID: archive.PackageID, VendorID: archive.VendorID, PartnerID: archive.PartnerID,
		HandoverID: archive.HandoverID, Source: archive.Source, MailLinkNo: archive.MailLinkNo, UploadedBy: archive.UploadedBy,
		ObjectKey: documents.ObjectKey(archive.TenantID, tenderID, id), ContentHash: hex.EncodeToString(hash.Sum(nil)),
		SizeBytes: int64(size), MediaType: mediaTypeOf(f.Name), RoleSource: documents.RoleClaim, //nolint:gosec // bounded by the limits
	}, "", nil
}

// rejected is stage's answer to a failed read of an entry: the archive is unreadable, or the pass failed.
func rejected(err error) (documents.Version, string, error) {
	if unreadable(err) {
		return documents.Version{}, documents.ArchiveUnreadable, nil
	}
	return documents.Version{}, "", err
}

// flush records staged versions in one transaction under the Tender lock (§7.2.3 steps 5 and 6).
func (a *Archives) flush(ctx context.Context, archive documents.Version, batch []documents.Version) error {
	if len(batch) == 0 {
		return nil
	}
	required, holders, err := a.prepare(ctx, archive)
	if err != nil {
		return err
	}
	var recorded []documents.Version
	var dups []string
	err = rerunOnOriginal(func() error {
		return a.tx.RunInTenantTx(ctx, archive.TenantID, func(ctx context.Context) error {
			recorded, dups = nil, nil
			t, err := a.docs.tenders.Lock(ctx, archive.TenantID, *archive.TenderID)
			if err != nil {
				return err
			}
			for _, v := range batch {
				out, dup, err := a.docs.insert(ctx, evidence.JobActor(archiveJob), "", t, v, nil, holders)
				if err != nil {
					return err
				}
				recorded = append(recorded, out)
				if dup {
					dups = append(dups, documents.StagingKey(v.TenantID, v.ID))
				}
			}
			if a.docs.hooks == nil {
				return nil
			}
			system := identity.Identity{TenantID: archive.TenantID, System: true, RequestID: archiveJob}
			return a.docs.hooks.CheckRequiredDocuments(ctx, system, *archive.TenderID, required)
		})
	})
	if err != nil {
		recorded = nil
	}
	a.docs.settle(ctx, archive.TenantID, *archive.TenderID, recorded, dups)
	return err
}

// prepare reads the Tender in its own short transaction, then the Domain Profile and the sealed gap descriptions of
// the required-document check (§7.2.20 step 2), and the grant holders a restricted Tender's addendum notice names
// (§6.2.3.1), before the flush transaction opens.
func (a *Archives) prepare(ctx context.Context, archive documents.Version) (profile.RequiredDocumentsInput, []uuid.UUID, error) {
	var t lifecycle.Tender
	if err := a.tx.RunInTenantTx(ctx, archive.TenantID, func(ctx context.Context) error {
		var err error
		t, err = a.docs.tenders.Lock(ctx, archive.TenantID, *archive.TenderID)
		return err
	}); err != nil {
		return profile.RequiredDocumentsInput{}, nil, err
	}
	holders := a.docs.tenders.Holders(ctx, t, uuid.Nil)
	if a.docs.hooks == nil || t.Regime == nil {
		return profile.RequiredDocumentsInput{}, holders, nil
	}
	required, err := a.docs.hooks.PrepareRequiredDocuments(ctx, archive.TenantID, t.Regime)
	return required, holders, err
}

func (a *Archives) quarantine(ctx context.Context, v documents.Version, reason string) error {
	a.metrics.ArchiveExpansion(reason)
	return a.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		return a.store.QuarantineArchive(ctx, v.TenantID, v.ID, reason)
	})
}

func mediaTypeOf(name string) string {
	if t, _, err := mime.ParseMediaType(mime.TypeByExtension(path.Ext(name))); err == nil {
		return t
	}
	return "application/octet-stream"
}
