package commercial

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/filecontent"
)

const (
	packagingJob = "packaging"
	// packageAttempts is how many failed attempts end a package that waits on a peer (§7.4.26 step 9).
	packageAttempts = 3
)

type PackagingJobDeps struct {
	Tx      port.Transactor
	Store   portcomm.PackageStore
	Sealed  port.SealedObjects
	Files   portcomm.NativeFiles
	Objects port.PackageObjects
	// Crypto reads the Deliverable files; RecordKeys opens sealed artifacts and keys the packages (§3.10).
	Crypto     port.KeyService
	RecordKeys port.RecordKeys
	Converter  portcomm.Converter
	Profiles   port.ProfileSource
	Evidence   port.EvidenceLog
	Log        port.Logger
	// MaxBytes is PACKAGE_MAX_BYTES, the largest archive.
	MaxBytes int64
	// Policy is the backoff of §15.1 rule 9.
	Policy lifecycle.RetryPolicy
	// Lease is the run's deadline of 30 minutes (§7.4.26 step 10).
	Lease time.Duration
	// TempDir holds the archive while it is written; empty uses the system's.
	TempDir string
	// Metrics counts a tampered object read; nil counts nothing.
	Metrics port.Metrics
}

// PackagingJob assembles the submission packages in assembling (§7.4.26).
type PackagingJob struct {
	d   PackagingJobDeps
	now func() time.Time
}

func NewPackagingJob(d PackagingJobDeps) *PackagingJob {
	if d.Metrics == nil {
		d.Metrics = port.NopMetrics{}
	}
	return &PackagingJob{d: d, now: time.Now}
}

// packageFailure ends an attempt. A transient one is a peer that did not answer and is tried again after the backoff; the
// others end the package.
type packageFailure struct {
	reason    string
	transient bool
	cause     error
}

func (f *packageFailure) Error() string { return f.reason + ": " + f.cause.Error() }
func (f *packageFailure) Unwrap() error { return f.cause }

func terminal(reason string, cause error) *packageFailure {
	return &packageFailure{reason: reason, cause: cause}
}
func transient(reason string, cause error) *packageFailure {
	return &packageFailure{reason: reason, transient: true, cause: cause}
}

// RunOnce claims one due package and assembles it. It answers the packages it moved to assembled.
func (j *PackagingJob) RunOnce(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, j.d.Lease)
	defer cancel()
	refs, err := j.d.Store.Claim(ctx, j.d.Lease, 1)
	if err != nil {
		return 0, err
	}
	done := 0
	var failed error
	for _, ref := range refs {
		ok, err := j.assemble(ctx, ref)
		if ok {
			done++
		}
		failed = errors.Join(failed, err)
	}
	return done, failed
}

func (j *PackagingJob) assemble(ctx context.Context, ref portcomm.PackageRef) (bool, error) {
	var p commercial.SubmissionPackage
	err := j.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		var e error
		p, e = j.d.Store.Package(ctx, ref.TenantID, ref.ID)
		return e
	})
	if err != nil || p.State != commercial.PackageAssembling {
		return false, err
	}
	b, err := j.build(ctx, p)
	if err == nil {
		moved, err := j.record(ctx, p, b)
		if err == nil && !moved {
			j.discard(ctx, p, b)
		}
		return moved, err
	}
	// An attempt ended by its own context is left to the lease.
	if ctx.Err() != nil {
		return false, err
	}
	var f *packageFailure
	if !errors.As(err, &f) {
		// Whatever no step names, such as a full temporary disk, is tried again, and the third attempt ends the package.
		f = transient(commercial.FailObjectStore, err)
	}
	err = j.fail(ctx, p, f)
	j.delete(ctx, p, "failed package attempt object left behind", b)
	return false, err
}

// discard deletes the objects written for a package superseded while the job worked: no row names them, so the Tender's
// purge could not find them (§7.4.26 step 11).
func (j *PackagingJob) discard(ctx context.Context, p commercial.SubmissionPackage, b built) {
	j.delete(ctx, p, "superseded package object left behind", b)
}

// delete removes the objects of a built package or a failed attempt. A failed attempt deletes them whether it retries or
// gives up, because the retry converts and stores again and may keep fewer copies than this attempt did. An object left
// behind is logged and not retried.
func (j *PackagingJob) delete(ctx context.Context, p commercial.SubmissionPackage, msg string, b built) {
	for _, key := range b.storedKeys() {
		info, err := j.d.Objects.Head(ctx, key)
		if err == nil {
			err = j.d.Objects.DeleteVersion(ctx, key, info.VersionID)
		}
		if err != nil && !errors.Is(err, port.ErrObjectMissing) {
			j.log(msg, p, map[string]any{"key": key, "error": err.Error()})
		}
	}
}

// fail records a failed attempt: the backoff for a peer that did not answer, the third such attempt or a terminal reason
// as failed (§7.4.26 step 9).
func (j *PackagingJob) fail(ctx context.Context, p commercial.SubmissionPackage, f *packageFailure) error {
	giveUp := !f.transient || p.Attempts+1 >= packageAttempts
	next := j.d.Policy.NextAttempt(j.now(), p.Attempts)
	var state string
	err := j.d.Tx.RunInTenantTx(ctx, p.TenantID, func(ctx context.Context) error {
		var e error
		state, e = j.d.Store.RecordAttemptFailed(ctx, p.TenantID, p.ID, next, giveUp, f.reason)
		return e
	})
	if err != nil {
		return err
	}
	j.log("package attempt failed", p, map[string]any{"reason": f.reason, "transient": f.transient, "state": state, "error": f.cause.Error()})
	if f.transient {
		return f
	}
	return nil
}

func (j *PackagingJob) log(msg string, p commercial.SubmissionPackage, f map[string]any) {
	if j.d.Log == nil {
		return
	}
	f["cronjob"], f["package_id"], f["tenant_id"] = packagingJob, p.ID.String(), p.TenantID.String()
	j.d.Log.Warn(msg, f)
}

type built struct {
	assembled portcomm.Assembled
	// stored names the objects the attempt wrote, kept when the attempt fails so that they can be deleted.
	stored []string
}

// source is one file of the request, read from its row.
type source struct {
	artifact *portcomm.SourceArtifact
	native   *portcomm.SourceNative
}

func (s source) file() commercial.File {
	if s.artifact != nil {
		return commercial.File{Kind: commercial.SourceArtifact, ID: s.artifact.ID, DeliverableKey: s.artifact.DeliverableKey, DeliverableTitle: s.artifact.Title,
			OriginalName: s.artifact.Title + ".pdf", Hash: s.artifact.SealedHash, PDF: true, Sealed: true}
	}
	return commercial.File{Kind: commercial.SourceNativeFile, ID: s.native.ID, DeliverableKey: s.native.DeliverableKey, DeliverableTitle: s.native.Title,
		OriginalName: s.native.FileName, Hash: s.native.ContentHash}
}

// build reads every file, places it, converts what the rules need, writes the archive and stores it (§7.4.26 steps 1 to 7).
func (j *PackagingJob) build(ctx context.Context, p commercial.SubmissionPackage) (built, error) {
	rules, err := commercial.ParseRules(p.Rules)
	if err != nil {
		return built{}, err
	}
	sources, err := j.sources(ctx, p)
	if err != nil {
		return built{}, err
	}
	prof, err := j.d.Profiles.Latest(ctx, p.TenantID)
	if err != nil {
		return built{}, err
	}
	roles := prof.DeliverableRoles()
	var clientRef string
	err = j.d.Tx.RunInTenantTx(ctx, p.TenantID, func(ctx context.Context) error {
		var e error
		clientRef, e = j.d.Store.ClientReference(ctx, p.TenantID, p.TenderID)
		return e
	})
	if err != nil {
		return built{}, err
	}
	files := make([]commercial.File, len(sources))
	for i, s := range sources {
		data, err := j.fetch(ctx, p, s)
		if err != nil {
			return built{}, err
		}
		f := s.file()
		f.Role, f.Size = roles[f.DeliverableKey], int64(len(data))
		if !f.Sealed {
			f.PDF, f.PDFA = commercial.IsPDF(data), commercial.IsPDFA(data)
		}
		files[i] = f
	}
	placed := rules.Place(files, commercial.NameValues{ClientReference: clientRef})
	return j.archive(ctx, p, rules, sources, placed)
}

// storedKeys lists the objects a built package, or a failed attempt, holds: the archive and the converted copies.
func (b built) storedKeys() []string {
	keys := slices.Clone(b.stored)
	if b.assembled.ObjectKey != "" {
		keys = append(keys, b.assembled.ObjectKey)
	}
	for _, e := range b.assembled.Manifest {
		if e.ConvertedKey != "" {
			keys = append(keys, e.ConvertedKey)
		}
	}
	return keys
}

func (j *PackagingJob) sources(ctx context.Context, p commercial.SubmissionPackage) ([]source, error) {
	var arts []portcomm.SourceArtifact
	var natives []portcomm.SourceNative
	var unclean []string
	err := j.d.Tx.RunInTenantTx(ctx, p.TenantID, func(ctx context.Context) error {
		var e error
		if unclean, e = j.d.Store.UncleanFileStates(ctx, p.TenantID, p.ArtifactIDs, p.NativeFileVersionIDs); e != nil {
			return e
		}
		arts, natives, e = j.d.Store.Sources(ctx, p.TenantID, p.TenderID, p.ArtifactIDs, p.NativeFileVersionIDs)
		return e
	})
	if err != nil {
		return nil, err
	}
	if len(unclean) > 0 {
		return nil, terminal(commercial.FailSourceUnread, errors.New("the scan has blocked a file since the request"))
	}
	out := make([]source, 0, len(p.ArtifactIDs)+len(p.NativeFileVersionIDs))
	for _, id := range p.ArtifactIDs {
		i := indexOf(arts, func(a portcomm.SourceArtifact) bool { return a.ID == id })
		if i < 0 {
			return nil, terminal(commercial.FailSourceUnread, fmt.Errorf("artifact %s is not a sealed artifact of the Tender", id))
		}
		out = append(out, source{artifact: &arts[i]})
	}
	for _, id := range p.NativeFileVersionIDs {
		i := indexOf(natives, func(n portcomm.SourceNative) bool { return n.ID == id })
		if i < 0 {
			return nil, terminal(commercial.FailSourceUnread, fmt.Errorf("native file version %s is not an approved version of the Tender", id))
		}
		out = append(out, source{native: &natives[i]})
	}
	return out, nil
}

func indexOf[T any](list []T, match func(T) bool) int {
	for i, v := range list {
		if match(v) {
			return i
		}
	}
	return -1
}

// fetch reads a file's bytes and checks their SHA-256 against its row (§7.4.26 step 1). An object that is missing or
// differs ends the package; a store or key service that does not answer is tried again.
func (j *PackagingJob) fetch(ctx context.Context, p commercial.SubmissionPackage, s source) ([]byte, error) {
	var plain []byte
	var want string
	if s.artifact != nil {
		body, meta, err := j.d.Sealed.GetSealed(ctx, s.artifact.SealedObjectKey)
		if err != nil {
			return nil, objectFailure(err)
		}
		key, err := j.d.RecordKeys.UnwrapRecordsDataKey(ctx, p.TenantID, commercial.TableArtifact, s.artifact.ID, meta[metaWrappedKey])
		if err != nil {
			return nil, transient(commercial.FailObjectStore, err)
		}
		defer key.Close()
		plain, err = io.ReadAll(envelope.NewDecryptReader(key, envelope.PlainSize(int64(len(body))), bytes.NewReader(body)))
		if errors.Is(err, envelope.ErrTampered) {
			_ = port.CountTampered(j.d.Metrics, err)
			return nil, terminal(commercial.FailSourceUnread, err)
		}
		if err != nil {
			return nil, transient(commercial.FailObjectStore, err)
		}
		want = s.artifact.SealedHash
	} else {
		var err error
		plain, err = filecontent.Read(ctx, j.d.Files, j.d.Crypto, s.native.Stored)
		if errors.Is(err, envelope.ErrTampered) {
			_ = port.CountTampered(j.d.Metrics, envelope.ErrTampered)
			return nil, terminal(commercial.FailSourceUnread, err)
		}
		if err != nil {
			return nil, objectFailure(err)
		}
		want = s.native.ContentHash
	}
	if sum := sha256.Sum256(plain); hex.EncodeToString(sum[:]) != want {
		return nil, terminal(commercial.FailSourceUnread, errors.New("the object differs from the hash its row keeps"))
	}
	return plain, nil
}

func objectFailure(err error) *packageFailure {
	if errors.Is(err, port.ErrObjectMissing) {
		return terminal(commercial.FailSourceUnread, err)
	}
	return transient(commercial.FailObjectStore, err)
}

// archive converts, checks and writes the files in manifest order, then stores the archive (§7.4.26 steps 3 to 7).
func (j *PackagingJob) archive(ctx context.Context, p commercial.SubmissionPackage, rules commercial.PackagingRules, sources []source, placed []commercial.Placed) (res built, err error) {
	var stored []string
	defer func() {
		if err != nil {
			res = built{stored: stored}
		}
	}()
	tmp, err := os.CreateTemp(j.d.TempDir, "package-*.zip")
	if err != nil {
		return built{}, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	defer func() { _ = tmp.Close() }()
	hasher := sha256.New()
	zw := zip.NewWriter(io.MultiWriter(tmp, hasher))
	var manifest []commercial.ManifestEntry
	var checks []commercial.Check
	var included []commercial.Placed
	converted := 0
	for i, pl := range placed {
		data, err := j.fetch(ctx, p, sources[i])
		if err != nil {
			return built{}, err
		}
		entry := commercial.ManifestEntry{Path: pl.Path, SourceKind: pl.File.Kind, SourceID: pl.File.ID, SourceHash: pl.File.Hash, Format: pl.Format}
		out, outcome := data, commercial.FileOutcome{Included: true}
		if pl.Convert {
			converted++
			conv, reason, err := j.convert(ctx, p, pl, data, converted)
			switch {
			case err != nil:
				return built{}, err
			case reason != "":
				outcome = commercial.FileOutcome{Reason: reason}
			default:
				out = conv.bytes
				stored = append(stored, conv.key)
				entry.Converted, entry.ConvertedKey, entry.ConvertedHash = true, conv.key, conv.hash
			}
		}
		checks = append(checks, rules.FileChecks(pl, int64(len(out)), outcome)...)
		if !outcome.Included {
			continue
		}
		entry.SizeBytes = int64(len(out))
		w, err := zw.CreateHeader(&zip.FileHeader{Name: pl.Path, Method: zip.Deflate, Modified: p.CreatedAt})
		if err != nil {
			return built{}, err
		}
		if _, err := w.Write(out); err != nil {
			return built{}, err
		}
		manifest = append(manifest, entry)
		included = append(included, pl)
	}
	checks = append(checks, rules.FormChecks(included)...)
	if err := zw.Close(); err != nil {
		return built{}, err
	}
	info, err := tmp.Stat()
	if err != nil {
		return built{}, err
	}
	size := info.Size()
	if size > j.d.MaxBytes {
		return built{}, terminal(commercial.FailLimitExceeded, fmt.Errorf("the archive is %d bytes", size))
	}
	checks = append(checks, rules.SizeCheck(size)...)
	hash := hex.EncodeToString(hasher.Sum(nil))
	key := commercial.ArchiveKey(p.TenantID, p.ID)
	open := func() (io.Reader, error) {
		_, err := tmp.Seek(0, io.SeekStart)
		return tmp, err
	}
	if err := j.store(ctx, p, key, size, hash, open); err != nil {
		return built{}, err
	}
	return built{assembled: portcomm.Assembled{
		Manifest: manifest, Checks: checks, Failed: commercial.FailedChecks(checks), ObjectKey: key, PackageHash: hash, SizeBytes: size,
	}}, nil
}

type convertedFile struct {
	bytes []byte
	key   string
	hash  string
}

// convert returns the converted copy stored as an object, or the reason the file is left out of the package. An
// unavailable converter is a failure of the attempt (§7.4.26 steps 3 to 5).
func (j *PackagingJob) convert(ctx context.Context, p commercial.SubmissionPackage, pl commercial.Placed, data []byte, n int) (convertedFile, string, error) {
	out, err := j.d.Converter.Convert(ctx, "input"+path.Ext(pl.File.OriginalName), data, pl.Format)
	switch {
	case errors.Is(err, portcomm.ErrConversionTooLarge):
		return convertedFile{}, "the file is larger than the conversion accepts", nil
	case errors.Is(err, portcomm.ErrConversionTimeout):
		return convertedFile{}, "the conversion ran past its time limit", nil
	case errors.Is(err, portcomm.ErrConversionInvalid):
		return convertedFile{}, "the converted file failed its PDF/A validation", nil
	case errors.Is(err, portcomm.ErrConversionFailed):
		return convertedFile{}, "the file could not be converted", nil
	case err != nil:
		return convertedFile{}, "", transient(commercial.FailConverter, err)
	}
	sum := sha256.Sum256(out)
	c := convertedFile{bytes: out, key: commercial.ConvertedKey(p.TenantID, p.ID, n), hash: hex.EncodeToString(sum[:])}
	err = j.store(ctx, p, c.key, int64(len(out)), c.hash, func() (io.Reader, error) { return bytes.NewReader(out), nil })
	return c, "", err
}

// store encrypts the bytes under a data key of the tenant's erasure key and writes them with a conditional put. An object
// an earlier attempt left under the key is removed and written again (§7.4.26 step 10).
func (j *PackagingJob) store(ctx context.Context, p commercial.SubmissionPackage, key string, size int64, plainHash string, open func() (io.Reader, error)) error {
	dataKey, err := j.d.RecordKeys.RecordsDataKey(ctx, p.TenantID, TablePackage, p.ID)
	if err != nil {
		return transient(commercial.FailObjectStore, err)
	}
	defer dataKey.Close()
	// A rewrite after an earlier attempt seals the same bytes under the same part numbers, which the key allows
	// (LLD §7.2.19).
	meta := map[string]string{metaWrappedKey: string(dataKey.Wrapped()), metaPlainHash: plainHash}
	for attempt := 0; ; attempt++ {
		body, err := open()
		if err != nil {
			return err
		}
		err = j.d.Objects.PutIfAbsent(ctx, key, envelope.NewEncryptReader(dataKey, body), envelope.SealedSize(size), meta)
		if !errors.Is(err, port.ErrObjectExists) {
			if err != nil {
				return transient(commercial.FailObjectStore, err)
			}
			return nil
		}
		if attempt > 0 {
			return transient(commercial.FailObjectStore, err)
		}
		info, err := j.d.Objects.Head(ctx, key)
		if err == nil {
			err = j.d.Objects.DeleteVersion(ctx, key, info.VersionID)
		}
		if err != nil && !errors.Is(err, port.ErrObjectMissing) {
			return transient(commercial.FailObjectStore, err)
		}
	}
}

// record moves the package to assembled and appends its entry in one transaction. A package that is no longer assembling,
// superseded while the job worked, is left alone (§7.4.26 steps 8 and 11).
func (j *PackagingJob) record(ctx context.Context, p commercial.SubmissionPackage, b built) (bool, error) {
	moved := false
	err := j.d.Tx.RunInTenantTx(ctx, p.TenantID, func(ctx context.Context) error {
		moved = false
		ok, err := j.d.Store.RecordAssembled(ctx, p.TenantID, p.ID, b.assembled)
		if err != nil || !ok {
			return err
		}
		moved = true
		_, err = j.d.Evidence.Append(ctx, evidence.Draft{
			ID: uuid.Must(uuid.NewV7()), TenantID: p.TenantID, ChainKey: p.TenderID, OccurredAt: j.now().UTC(), EntryType: commercial.EntrySubmissionPackageAssembled,
			Actor: evidence.JobActor(packagingJob), Payload: commercial.PackageFacts(p, b.assembled.PackageHash, b.assembled.Failed),
		})
		return err
	})
	return moved && err == nil, err
}
