package commercial

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	resultPackage = "submission_package"
	// TablePackage and the package id name the data key of every package object in the key service's context.
	TablePackage = "submission_package"
	// mechanicsGroup is the Key Tender Information group of the submission mechanics (§7.4.24 item 6).
	mechanicsGroup = "submission"

	metaWrappedKey = "wrapped-data-key"
	metaPlainHash  = "plain-hash"
)

type PackagingDeps struct {
	Tx       port.Transactor
	Store    portcomm.PackageStore
	Tenders  portlc.TenderAccess
	Checks   portcomm.PackageRequestChecks
	Keys     portcomm.KeyInfoReader
	Profiles port.ProfileSource
	Objects  port.PackageObjects
	// RecordKeys opens the stored packages (§3.10).
	RecordKeys port.RecordKeys
	Evidence   port.EvidenceLog
	Writes     *write.Runner
	Log        port.Logger
	// MaxFiles and MaxBytes are PACKAGE_MAX_FILES and PACKAGE_MAX_BYTES.
	MaxFiles int
	MaxBytes int64
	// Metrics counts a tampered archive read; nil counts nothing.
	Metrics port.Metrics
}

// Packaging serves the packaging rules and the submission packages (§7.4.24, §7.4.25, §7.4.27).
type Packaging struct {
	d     PackagingDeps
	newID func() uuid.UUID
	now   func() time.Time
}

func NewPackaging(d PackagingDeps) *Packaging {
	if d.Metrics == nil {
		d.Metrics = port.NopMetrics{}
	}
	return &Packaging{d: d, now: time.Now, newID: func() uuid.UUID { return uuid.Must(uuid.NewV7()) }}
}

// Mechanic is one Key Tender Information field of the submission mechanics group.
type Mechanic struct {
	FieldKey     string
	Value        string
	Verification string
}

// RulesView is the rule set in force for a Tender (§5.2.4.6.1).
type RulesView struct {
	Rules         json.RawMessage
	Source        string
	Hash          string
	Mechanics     []Mechanic
	RecordVersion int64
}

// inForce is the rule set a Tender is packaged under: its own, else its client's, else none (§2.13.9 items 1 to 3).
type inForce struct {
	rules  commercial.PackagingRules
	raw    json.RawMessage
	source string
	hash   string
}

func (s *Packaging) inForce(ctx context.Context, tenantID, tenderID uuid.UUID) (inForce, error) {
	stored, err := s.d.Store.Rules(ctx, tenantID, tenderID)
	if errors.Is(err, commercial.ErrNotFound) {
		return inForce{}, errcode.New(errcode.TenderNotFound, "")
	}
	if err != nil {
		return inForce{}, err
	}
	out := inForce{source: commercial.RulesFromNone}
	switch {
	case isSet(stored.Tender):
		out.source = commercial.RulesFromTender
		out.rules, err = commercial.ParseRules(stored.Tender)
	case isSet(stored.Client):
		out.source = commercial.RulesFromClient
		out.rules, err = commercial.ParseRules(stored.Client)
		if err != nil {
			return inForce{}, errcode.Wrap(errcode.PackagingRulesInvalid, "the client's rule set is not a rule set", err).With("path", "client.packaging_rules")
		}
	}
	if err != nil {
		return inForce{}, err
	}
	out.raw, out.hash = out.rules.Canonical()
	return out, nil
}

func isSet(raw []byte) bool { return len(raw) > 0 && string(raw) != "null" }

// Rules reads the rule set in force with the submission mechanics fields (§5.2.4.6.1).
func (s *Packaging) Rules(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (RulesView, error) {
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false)
	if err != nil {
		return RulesView{}, err
	}
	return s.view(ctx, t)
}

func (s *Packaging) view(ctx context.Context, t lifecycle.Tender) (RulesView, error) {
	in, err := s.inForce(ctx, t.TenantID, t.ID)
	if err != nil {
		return RulesView{}, err
	}
	v := RulesView{Source: in.source, Hash: in.hash, RecordVersion: t.RecordVersion, Mechanics: []Mechanic{}}
	if in.source != commercial.RulesFromNone {
		v.Rules = in.raw
	}
	_, info, err := s.d.Keys.LatestKeyInformation(ctx, t.TenantID, t.ID)
	if errors.Is(err, documents.ErrNotFound) {
		return v, nil
	}
	if err != nil {
		return RulesView{}, err
	}
	for _, f := range info.Fields {
		if f.Group != mechanicsGroup {
			continue
		}
		value, _ := f.Interpretation["value"].(string)
		v.Mechanics = append(v.Mechanics, Mechanic{FieldKey: f.Key, Value: value, Verification: f.Verification})
	}
	return v, nil
}

// SetRules replaces the Tender's rule set, or clears it with nil (§7.4.24 steps 1 to 4).
func (s *Packaging) SetRules(ctx context.Context, id identity.Identity, tenderID uuid.UUID, version int64, raw json.RawMessage) (RulesView, error) {
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return RulesView{}, err
	}
	if !id.HasRole(identity.RoleTenderAdmin) {
		return RulesView{}, errcode.New(errcode.RoleInsufficient, "")
	}
	if t.State.Closed() {
		return RulesView{}, errcode.New(errcode.TenderClosed, "")
	}
	var stored []byte
	var set commercial.PackagingRules
	if isSet(raw) {
		if set, err = commercial.ParseRules(raw); err != nil {
			return RulesView{}, err
		}
		p, err := s.d.Profiles.Latest(ctx, id.TenantID)
		if err != nil {
			return RulesView{}, err
		}
		known := commercial.Sources{DeliverableKeys: p.DeliverableKeys(), DocumentRoles: roleSet(p.DocumentRoles(), p.DeliverableRoles())}
		if err := set.Validate(known, s.d.MaxBytes); err != nil {
			return RulesView{}, err
		}
		stored, _ = set.Canonical()
	}
	_, hash := set.Canonical()
	at := s.now().UTC()
	err = s.d.Tx.RunInTenantTx(ctx, id.TenantID, func(ctx context.Context) error {
		locked, err := s.d.Tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return err
		}
		if locked.State.Closed() {
			return errcode.New(errcode.TenderClosed, "")
		}
		if _, err := s.d.Store.SetRules(ctx, id.TenantID, tenderID, version, stored); err != nil {
			if errors.Is(err, commercial.ErrNotFound) {
				return errcode.New(errcode.OptimisticLockConflict, "").With("current_record_version", locked.RecordVersion)
			}
			return err
		}
		_, err = s.d.Evidence.Append(ctx, evidence.Draft{
			ID: s.newID(), TenantID: id.TenantID, ChainKey: tenderID, OccurredAt: at, EntryType: commercial.EntryPackagingRulesChanged,
			Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: id.UserID}, Payload: commercial.RulesFacts(tenderID, hash), TraceID: id.RequestID,
		})
		return err
	})
	if err != nil {
		return RulesView{}, err
	}
	t, err = s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, false)
	if err != nil {
		return RulesView{}, err
	}
	return s.view(ctx, t)
}

// roleSet is every document role a source can name: the taxonomy's and the roles the stage types give a Deliverable.
func roleSet(taxonomy []string, deliverable map[string]string) map[string]bool {
	out := map[string]bool{}
	for _, r := range taxonomy {
		out[r] = true
	}
	for _, r := range deliverable {
		out[r] = true
	}
	return out
}

// NewPackage is a package request (§5.2.4.6.3).
type NewPackage struct {
	Kind                 string
	Envelope             *string
	ArtifactIDs          []uuid.UUID
	NativeFileVersionIDs []uuid.UUID
}

// Request records a package in assembling for the packaging job (§7.4.25). A repeated key answers the first package.
func (s *Packaging) Request(ctx context.Context, id identity.Identity, key *write.Key, tenderID uuid.UUID, in NewPackage) (commercial.SubmissionPackage, bool, error) {
	if res, done, err := s.d.Writes.Replay(ctx, id.TenantID, key); done || err != nil {
		if err != nil {
			return commercial.SubmissionPackage{}, false, err
		}
		got, err := s.read(ctx, id, tenderID, res.ID)
		return got, true, err
	}
	t, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelEdit, true)
	if err != nil {
		return commercial.SubmissionPackage{}, false, err
	}
	if !id.HasRole(identity.RoleTenderAdmin) {
		if err := s.d.Tenders.RequireTenderBDOrAdmin(ctx, id); err != nil {
			return commercial.SubmissionPackage{}, false, err
		}
	}
	if err := packageState(t); err != nil {
		return commercial.SubmissionPackage{}, false, err
	}
	in.ArtifactIDs, in.NativeFileVersionIDs = distinct(in.ArtifactIDs), distinct(in.NativeFileVersionIDs)
	if len(in.ArtifactIDs)+len(in.NativeFileVersionIDs) > s.d.MaxFiles {
		return commercial.SubmissionPackage{}, false, errcode.New(errcode.PackageLimitExceeded, "").With("limit", s.d.MaxFiles)
	}
	if err := s.d.Checks.CheckPackageRequest(ctx, t, in.Kind, in.Envelope, in.ArtifactIDs); err != nil {
		return commercial.SubmissionPackage{}, false, err
	}
	if err := s.checkNatives(ctx, t, in.NativeFileVersionIDs); err != nil {
		return commercial.SubmissionPackage{}, false, err
	}
	if err := s.requireCleanFiles(ctx, id.TenantID, in.ArtifactIDs, in.NativeFileVersionIDs); err != nil {
		return commercial.SubmissionPackage{}, false, err
	}
	p := commercial.SubmissionPackage{
		ID: s.newID(), TenantID: id.TenantID, TenderID: tenderID, Kind: in.Kind, Envelope: in.Envelope, RequestedBy: id.UserID,
		ArtifactIDs: in.ArtifactIDs, NativeFileVersionIDs: in.NativeFileVersionIDs,
	}
	res, replayed, err := s.d.Writes.Local(ctx, id.TenantID, key, func(ctx context.Context) (idempotency.Result, error) {
		locked, err := s.d.Tenders.Lock(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		if err := packageState(locked); err != nil {
			return idempotency.Result{}, err
		}
		rules, err := s.inForce(ctx, id.TenantID, tenderID)
		if err != nil {
			return idempotency.Result{}, err
		}
		p.Rules, p.RulesSource, p.RulesHash = rules.raw, rules.source, rules.hash
		if err := s.d.Store.Supersede(ctx, id.TenantID, tenderID, p.Kind, p.Envelope); err != nil {
			return idempotency.Result{}, err
		}
		if _, err := s.d.Store.Insert(ctx, p); err != nil {
			return idempotency.Result{}, err
		}
		return idempotency.Result{Status: 202, Type: resultPackage, ID: p.ID}, nil
	})
	if err != nil {
		return commercial.SubmissionPackage{}, false, err
	}
	got, err := s.read(ctx, id, tenderID, res.ID)
	return got, replayed, err
}

// packageState admits an Active Tender (§7.4.25 step 3).
func packageState(t lifecycle.Tender) error {
	switch {
	case t.State.Closed():
		return errcode.New(errcode.TenderClosed, "")
	case t.State != lifecycle.StateActive:
		return errcode.New(errcode.SubmissionNotAllowedInState, "")
	}
	return nil
}

// requireCleanFiles refuses a step over a file that is not clean, or over an artifact made from one (§7.3.7 step 16):
// a blocked file ahead of a waiting one.
func (s *Packaging) requireCleanFiles(ctx context.Context, tenantID uuid.UUID, artifactIDs, nativeIDs []uuid.UUID) error {
	if len(artifactIDs)+len(nativeIDs) == 0 {
		return nil
	}
	states, err := s.d.Store.UncleanFileStates(ctx, tenantID, artifactIDs, nativeIDs)
	if err != nil || len(states) == 0 {
		return err
	}
	for _, state := range states {
		if state != scanPending {
			return errcode.New(errcode.DocumentBlocked, "")
		}
	}
	return errcode.New(errcode.DocumentScanPending, "")
}

const scanPending = "pending"

// checkNatives refuses a content version that is not the current version of an approved native-file Deliverable of the
// Tender (§7.4.25 step 4).
func (s *Packaging) checkNatives(ctx context.Context, t lifecycle.Tender, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	ok, err := s.d.Store.NativeVersionsOK(ctx, t.TenantID, t.ID, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if !slices.Contains(ok, id) {
			return errcode.New(errcode.SubmissionReferenceInvalid, "a native file version is not the current version of an approved native-file Deliverable of the Tender")
		}
	}
	return nil
}

func distinct(ids []uuid.UUID) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// read answers one package of the Tender with its manifest and checks (§5.2.4.6.5).
func (s *Packaging) read(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID) (commercial.SubmissionPackage, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return commercial.SubmissionPackage{}, err
	}
	p, err := s.d.Store.Get(ctx, id.TenantID, tenderID, packageID)
	if errors.Is(err, commercial.ErrPackageNotFound) {
		return p, errcode.New(errcode.SubmissionPackageNotFound, "")
	}
	return p, err
}

// Get reads one package (§7.4.27 steps 1 and 2).
func (s *Packaging) Get(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID) (commercial.SubmissionPackage, error) {
	return s.read(ctx, id, tenderID, packageID)
}

// List reads a page of the Tender's packages, newest first, without manifest and checks. More is true when another page
// follows.
func (s *Packaging) List(ctx context.Context, id identity.Identity, tenderID uuid.UUID, after *portcomm.PackageCursor, limit int) ([]commercial.SubmissionPackage, bool, error) {
	if _, err := s.d.Tenders.Load(ctx, id, tenderID, access.LevelView, false); err != nil {
		return nil, false, err
	}
	rows, err := s.d.Store.List(ctx, id.TenantID, tenderID, after, limit+1)
	if err != nil {
		return nil, false, err
	}
	if len(rows) > limit {
		return rows[:limit], true, nil
	}
	return rows, false, nil
}

// Download is the decrypted archive of an assembled package, from Start for Length bytes (§7.4.27 steps 3 to 5).
type Download struct {
	Name   string
	Size   int64
	Start  int64
	Length int64
	Body   io.ReadCloser
}

// ByteRange is a requested range; a negative Length asks for everything from Start.
type ByteRange struct{ Start, Length int64 }

// Open streams the archive. A range outside the archive answers ErrRangeNotSatisfiable.
func (s *Packaging) Open(ctx context.Context, id identity.Identity, tenderID, packageID uuid.UUID, rng *ByteRange) (Download, error) {
	p, err := s.read(ctx, id, tenderID, packageID)
	if err != nil {
		return Download{}, err
	}
	if p.State != commercial.PackageAssembled || p.ObjectKey == nil || p.SizeBytes == nil || p.PackageHash == nil {
		return Download{}, errcode.New(errcode.SubmissionPackageNotReady, "")
	}
	if err := s.requireCleanFiles(ctx, id.TenantID, p.ArtifactIDs, p.NativeFileVersionIDs); err != nil {
		return Download{}, err
	}
	size := *p.SizeBytes
	start, length := int64(0), size
	if rng != nil {
		start, length = rng.Start, rng.Length
		if length < 0 {
			length = size - start
		}
		if start < 0 || start >= size && size > 0 || start+length > size {
			return Download{}, &RangeError{Size: size}
		}
	}
	info, err := s.d.Objects.Head(ctx, *p.ObjectKey)
	if err != nil {
		return Download{}, s.objectFailure(p, err)
	}
	key, err := s.d.RecordKeys.UnwrapRecordsDataKey(ctx, id.TenantID, TablePackage, p.ID, info.Metadata[metaWrappedKey])
	if err != nil {
		return Download{}, err
	}
	body := &checkedBody{key: key, pkg: p, s: s}
	var src io.Reader
	if start == 0 && length == size {
		obj, _, err := s.d.Objects.Open(ctx, *p.ObjectKey)
		if err != nil {
			_ = body.Close()
			return Download{}, s.objectFailure(p, err)
		}
		body.object = obj
		// A whole download holds its last part back until it matched the recorded hash (§7.2.19, §7.4.27 step 5).
		plain, err := envelope.NewVerifiedReader(key, size, *p.PackageHash, obj)
		if err != nil {
			_ = body.Close()
			return Download{}, s.readFailure(p, err)
		}
		body.plain = plain
		src = port.TamperCounting(s.d.Metrics, plain)
	} else {
		at := port.TamperCountingAt(s.d.Metrics, envelope.NewReaderAt(key, size, func(off, n int64) ([]byte, error) { return s.d.Objects.ReadRange(ctx, *p.ObjectKey, off, n) }))
		src = io.NewSectionReader(at, start, length)
	}
	body.src = bufio.NewReader(src)
	if _, err := body.src.Peek(1); err != nil && !errors.Is(err, io.EOF) {
		_ = body.Close()
		return Download{}, s.readFailure(p, err)
	}
	return Download{Name: "submission-package-" + p.ID.String() + ".zip", Size: size, Start: start, Length: length, Body: body}, nil
}

// ErrRangeNotSatisfiable is a range that starts outside the archive.
var ErrRangeNotSatisfiable = errors.New("the range is outside the archive")

// RangeError is ErrRangeNotSatisfiable with the size of the archive, which the 416 answer names in Content-Range.
type RangeError struct{ Size int64 }

func (e *RangeError) Error() string { return ErrRangeNotSatisfiable.Error() }

func (e *RangeError) Unwrap() error { return ErrRangeNotSatisfiable }

func (s *Packaging) objectFailure(p commercial.SubmissionPackage, err error) error {
	if errors.Is(err, port.ErrObjectMissing) {
		s.logIntegrity(p, err)
		return errcode.Wrap(errcode.PackageIntegrityFailed, "", err)
	}
	return errcode.Wrap(errcode.ObjectStoreUnavailable, "", err)
}

func (s *Packaging) readFailure(p commercial.SubmissionPackage, err error) error {
	if errors.Is(err, envelope.ErrTampered) {
		s.logIntegrity(p, err)
		return errcode.Wrap(errcode.PackageIntegrityFailed, "", err)
	}
	return s.objectFailure(p, err)
}

func (s *Packaging) logIntegrity(p commercial.SubmissionPackage, err error) {
	if s.d.Log != nil {
		s.d.Log.Error("package archive failed its integrity check", map[string]any{"package_id": p.ID.String(), "error": err.Error()})
	}
}

// checkedBody is a download's plain bytes: it logs a check that fails while they go out (§7.4.27 step 5) and closes the
// data key, the reader and the stored object with the stream.
type checkedBody struct {
	src    *bufio.Reader
	plain  io.Closer
	object io.Closer
	key    *libenv.DataKey
	pkg    commercial.SubmissionPackage
	s      *Packaging
}

func (b *checkedBody) Read(p []byte) (int, error) {
	n, err := b.src.Read(p)
	if errors.Is(err, envelope.ErrTampered) {
		b.s.logIntegrity(b.pkg, err)
	}
	return n, err
}

func (b *checkedBody) Close() error {
	if b.plain != nil {
		_ = b.plain.Close()
	}
	b.key.Close()
	if b.object != nil {
		return b.object.Close()
	}
	return nil
}
