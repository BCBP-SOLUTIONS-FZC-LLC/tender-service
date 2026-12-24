package commercial

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

const pkgProfile = `{"version":"1","taxonomy":{"document_roles":["role_a"]},"intake_flow":{"stage_types":{"s":{` +
	`"deliverables":[{"key":"tech","title":"Technical"},{"key":"price","title":"Price"}],"deliverable_roles":{"tech":"tech_role"}}}}}`

func pkgHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func pkgKey() *write.Key { return &write.Key{Value: "k-1", Fingerprint: "f-1"} }

func pkgProfileOf(t *testing.T) profile.Profile {
	t.Helper()
	p, err := profile.Parse([]byte(pkgProfile))
	require.NoError(t, err)
	return p
}

type pkgLine struct {
	level, msg string
	fields     map[string]any
}

// pkgLog records what the service logged.
type pkgLog struct {
	port.Logger
	lines []pkgLine
}

func (l *pkgLog) Error(msg string, f map[string]any) {
	l.lines = append(l.lines, pkgLine{"error", msg, f})
}
func (l *pkgLog) Warn(msg string, f map[string]any) {
	l.lines = append(l.lines, pkgLine{"warn", msg, f})
}

// pkgCrypto issues a fresh data key for every object (a data key seals one content per part number, LLD §7.2.19) and
// opens a wrapped key again as a later reader does.
type pkgCrypto struct {
	port.KeyService
	src                *datakey.Source
	dataErr, unwrapErr error
	// nilKey answers no key at all, which the cipher refuses.
	nilKey bool
}

func newPkgCrypto(t *testing.T) *pkgCrypto { return &pkgCrypto{src: datakey.NewSource(t)} }

// pkgDocumentTable refuses a records object asked for under the document key, which Ingestion can decrypt (LLD §3.10).
func pkgDocumentTable(table string) error {
	if table != "document_version" && table != "content_version" {
		return fmt.Errorf("table %q does not use the document key", table)
	}
	return nil
}

func (c *pkgCrypto) UnwrapDataKey(ctx context.Context, tenant uuid.UUID, table string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	if err := pkgDocumentTable(table); err != nil {
		return nil, err
	}
	return c.UnwrapRecordsDataKey(ctx, tenant, table, row, wrapped)
}

func (c *pkgCrypto) RecordsDataKey(_ context.Context, _ uuid.UUID, table string, row uuid.UUID) (*libenv.DataKey, error) {
	if pkgDocumentTable(table) == nil {
		return nil, fmt.Errorf("table %q does not use the erasure key", table)
	}
	if c.dataErr != nil {
		return nil, c.dataErr
	}
	return c.src.Key(row), nil
}

func (c *pkgCrypto) UnwrapRecordsDataKey(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	if c.unwrapErr != nil {
		return nil, c.unwrapErr
	}
	if c.nilKey {
		return nil, nil
	}
	return c.src.Unwrap(row, keys.WrappedKey(wrapped)), nil
}

// seal seals plain under a new data key of the row and gives the sealed bytes and the key's wrapped form.
func (c *pkgCrypto) seal(t *testing.T, row uuid.UUID, plain []byte) ([]byte, string) {
	t.Helper()
	key := c.src.Key(row)
	sealed, err := envelope.SealAll(key, plain)
	require.NoError(t, err)
	return sealed, string(key.Wrapped())
}

type pkgObject struct {
	data    []byte
	meta    map[string]string
	version string
}

type pkgReadCloser struct {
	io.Reader
	closed *int
}

func (c pkgReadCloser) Close() error { *c.closed++; return nil }

// pkgObjects is an in-memory artifact bucket for package objects. Each failure field makes that one call fail.
type pkgObjects struct {
	objs                                         map[string]*pkgObject
	putErr, headErr, openErr, rangeErr, deleteEr error
	// stuck keeps a key occupied whatever is deleted; deleteRaces removes the object and reports it gone.
	stuck, deleteRaces bool
	deleted            []string
	closed             int
	puts               int
}

func newPkgObjects() *pkgObjects { return &pkgObjects{objs: map[string]*pkgObject{}} }

func (o *pkgObjects) PutIfAbsent(_ context.Context, key string, body io.Reader, size int64, meta map[string]string) error {
	if o.putErr != nil {
		return o.putErr
	}
	if _, held := o.objs[key]; held || o.stuck {
		return port.ErrObjectExists
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("declared size %d, body %d", size, len(data))
	}
	o.puts++
	o.objs[key] = &pkgObject{data: data, meta: meta, version: fmt.Sprintf("v%d", o.puts)}
	return nil
}

func (o *pkgObjects) Open(_ context.Context, key string) (io.ReadCloser, map[string]string, error) {
	if o.openErr != nil {
		return nil, nil, o.openErr
	}
	obj, ok := o.objs[key]
	if !ok {
		return nil, nil, port.ErrObjectMissing
	}
	return pkgReadCloser{Reader: bytes.NewReader(obj.data), closed: &o.closed}, obj.meta, nil
}

func (o *pkgObjects) ReadRange(_ context.Context, key string, off, n int64) ([]byte, error) {
	if o.rangeErr != nil {
		return nil, o.rangeErr
	}
	obj, ok := o.objs[key]
	if !ok {
		return nil, port.ErrObjectMissing
	}
	return obj.data[off:min(off+n, int64(len(obj.data)))], nil
}

func (o *pkgObjects) Head(_ context.Context, key string) (port.PackageObjectInfo, error) {
	if o.headErr != nil {
		return port.PackageObjectInfo{}, o.headErr
	}
	obj, ok := o.objs[key]
	if !ok {
		return port.PackageObjectInfo{}, port.ErrObjectMissing
	}
	return port.PackageObjectInfo{Size: int64(len(obj.data)), VersionID: obj.version, Metadata: obj.meta}, nil
}

func (o *pkgObjects) DeleteVersion(_ context.Context, key, version string) error {
	if o.deleteEr != nil {
		return o.deleteEr
	}
	if o.deleteRaces {
		delete(o.objs, key)
		return port.ErrObjectMissing
	}
	if !o.stuck {
		delete(o.objs, key)
	}
	o.deleted = append(o.deleted, version)
	return nil
}

func (o *pkgObjects) LockUntil(context.Context, string, time.Time) error { return nil }

// pkgRig is the packaging service over mocks. Each field the mocks read is set by a case before it calls the service.
type pkgRig struct {
	svc      *Packaging
	store    *commercialmocks.MockPackageStore
	tenders  *lifecyclemocks.MockTenderAccess
	checks   *commercialmocks.MockPackageRequestChecks
	kti      *commercialmocks.MockKeyInfoReader
	profiles *mocks.MockProfileSource
	idem     *mocks.MockIdempotencyStore
	objects  *pkgObjects
	crypto   *pkgCrypto
	log      *pkgLog
	id       identity.Identity
	tender   uuid.UUID
	pkgID    uuid.UUID

	state     lifecycle.State
	lockState lifecycle.State
	version   int64
	loadErr   error
	// failLoadAt makes only the n-th Tender read fail; 0 fails every read.
	failLoadAt, loads int
	lockErr, bdErr    error

	rules        portcomm.RulesInForce
	rulesErr     error
	setErr       error
	setCalls     []pkgSet
	supersedeErr error
	supersedes   []string
	insertErr    error
	held         commercial.SubmissionPackage
	getErr       error
	listRows     []commercial.SubmissionPackage
	listErr      error
	listLimit    int
	nativeOK     []uuid.UUID
	nativeErr    error
	unclean      []string
	uncleanErr   error
	checkErr     error
	infoVersion  documents.KeyVersion
	info         documents.KeyInformation
	infoErr      error
	profErr      error
	lookup       *idempotency.Record
	lookupErr    error
	claim        *idempotency.Record
	claimErr     error
	evErr        error
	entries      []evidence.Draft
}

type pkgSet struct {
	version int64
	rules   []byte
}

func newPkgRig(t *testing.T) *pkgRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	run := func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(run).AnyTimes()
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &pkgRig{
		store: commercialmocks.NewMockPackageStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
		checks: commercialmocks.NewMockPackageRequestChecks(ctrl), kti: commercialmocks.NewMockKeyInfoReader(ctrl),
		profiles: mocks.NewMockProfileSource(ctrl), idem: mocks.NewMockIdempotencyStore(ctrl),
		objects: newPkgObjects(), crypto: newPkgCrypto(t), log: &pkgLog{},
		id:     identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}, RequestID: "req-1"},
		tender: uuid.New(), pkgID: uuid.New(), state: lifecycle.StateActive, version: 3,
	}
	r.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), r.tender, gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, identity.Identity, uuid.UUID, access.Level, bool) (lifecycle.Tender, error) {
			r.loads++
			if r.loadErr != nil && (r.failLoadAt == 0 || r.loads == r.failLoadAt) {
				return lifecycle.Tender{}, r.loadErr
			}
			return lifecycle.Tender{ID: r.tender, TenantID: r.id.TenantID, State: r.state, RecordVersion: r.version}, nil
		}).AnyTimes()
	r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) {
			state := r.state
			if r.lockState != "" {
				state = r.lockState
			}
			return lifecycle.Tender{ID: r.tender, TenantID: r.id.TenantID, State: state, RecordVersion: r.version}, r.lockErr
		}).AnyTimes()
	r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, identity.Identity) error { return r.bdErr }).AnyTimes()
	r.store.EXPECT().Rules(gomock.Any(), r.id.TenantID, r.tender).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (portcomm.RulesInForce, error) { return r.rules, r.rulesErr }).AnyTimes()
	r.store.EXPECT().SetRules(gomock.Any(), r.id.TenantID, r.tender, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, version int64, rules []byte) (int64, error) {
			r.setCalls = append(r.setCalls, pkgSet{version, rules})
			return version + 1, r.setErr
		}).AnyTimes()
	r.store.EXPECT().Supersede(gomock.Any(), r.id.TenantID, r.tender, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, kind string, env *string) error {
			e := "-"
			if env != nil {
				e = *env
			}
			r.supersedes = append(r.supersedes, kind+"/"+e)
			return r.supersedeErr
		}).AnyTimes()
	r.store.EXPECT().Insert(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, p commercial.SubmissionPackage) (commercial.SubmissionPackage, error) {
			if r.insertErr != nil {
				return commercial.SubmissionPackage{}, r.insertErr
			}
			p.State = commercial.PackageAssembling
			r.held = p
			return p, nil
		}).AnyTimes()
	r.store.EXPECT().Get(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (commercial.SubmissionPackage, error) {
			return r.held, r.getErr
		}).AnyTimes()
	r.store.EXPECT().List(gomock.Any(), r.id.TenantID, r.tender, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, _ *portcomm.PackageCursor, limit int) ([]commercial.SubmissionPackage, error) {
			r.listLimit = limit
			return r.listRows, r.listErr
		}).AnyTimes()
	r.store.EXPECT().NativeVersionsOK(gomock.Any(), r.id.TenantID, r.tender, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, []uuid.UUID) ([]uuid.UUID, error) {
			return r.nativeOK, r.nativeErr
		}).AnyTimes()
	r.store.EXPECT().UncleanFileStates(gomock.Any(), r.id.TenantID, gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, []uuid.UUID, []uuid.UUID) ([]string, error) {
			return r.unclean, r.uncleanErr
		}).AnyTimes()
	r.checks.EXPECT().CheckPackageRequest(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, lifecycle.Tender, string, *string, []uuid.UUID) error { return r.checkErr }).AnyTimes()
	r.kti.EXPECT().LatestKeyInformation(gomock.Any(), r.id.TenantID, r.tender).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (documents.KeyVersion, documents.KeyInformation, error) {
			return r.infoVersion, r.info, r.infoErr
		}).AnyTimes()
	r.profiles.EXPECT().Latest(gomock.Any(), r.id.TenantID).DoAndReturn(
		func(context.Context, uuid.UUID) (profile.Profile, error) {
			if r.profErr != nil {
				return profile.Profile{}, r.profErr
			}
			return pkgProfileOf(t), nil
		}).AnyTimes()
	r.idem.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, string) (*idempotency.Record, error) { return r.lookup, r.lookupErr }).AnyTimes()
	r.idem.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, string, string, *time.Time) (*idempotency.Record, error) {
			return r.claim, r.claimErr
		}).AnyTimes()
	r.idem.EXPECT().Complete(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	ev := mocks.NewMockEvidenceLog(ctrl)
	ev.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		if r.evErr != nil {
			return evidence.Entry{}, r.evErr
		}
		r.entries = append(r.entries, d)
		return evidence.Entry{Draft: d}, nil
	}).AnyTimes()
	r.svc = NewPackaging(PackagingDeps{
		Tx: tx, Store: r.store, Tenders: r.tenders, Checks: r.checks, Keys: r.kti, Profiles: r.profiles, Objects: r.objects, RecordKeys: r.crypto,
		Evidence: ev, Writes: write.NewRunner(tx, r.idem), Log: r.log, MaxFiles: 3, MaxBytes: 10 << 20,
	})
	r.svc.newID = func() uuid.UUID { return r.pkgID }
	r.svc.now = func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) }
	return r
}

// storeArchive seals plain into the fake bucket and holds the assembled package that names it.
func (r *pkgRig) storeArchive(t *testing.T, plain []byte) {
	t.Helper()
	sealed, wrapped := r.crypto.seal(t, r.pkgID, plain)
	key := commercial.ArchiveKey(r.id.TenantID, r.pkgID)
	r.objects.objs[key] = &pkgObject{data: sealed, meta: map[string]string{metaWrappedKey: wrapped}, version: "v1"}
	size, hash := int64(len(plain)), pkgHex(plain)
	r.held = commercial.SubmissionPackage{ID: r.pkgID, TenantID: r.id.TenantID, TenderID: r.tender, State: commercial.PackageAssembled,
		ObjectKey: &key, SizeBytes: &size, PackageHash: &hash}
}

func rulesJSON(t *testing.T, r commercial.PackagingRules) json.RawMessage {
	t.Helper()
	raw, _ := r.Canonical()
	return raw
}

func TestPackagingRules_SourceInForce(t *testing.T) {
	const tenderRules = `{"max_file_bytes":2097152}`
	clientRules := `{"max_package_bytes":3145728}`
	tests := []struct {
		name       string
		stored     portcomm.RulesInForce
		setup      func(r *pkgRig)
		wantSource string
		wantRules  string
		wantCode   errcode.Code
		wantIs     error
		wantMech   []Mechanic
		wantPath   string
	}{
		{name: "no rules", wantSource: commercial.RulesFromNone},
		{name: "client rules", stored: portcomm.RulesInForce{Client: []byte(clientRules)}, wantSource: commercial.RulesFromClient, wantRules: clientRules},
		{name: "tender rules win over client rules", stored: portcomm.RulesInForce{Tender: []byte(tenderRules), Client: []byte(clientRules)},
			wantSource: commercial.RulesFromTender, wantRules: tenderRules},
		{name: "a null tender rule set falls to the client's", stored: portcomm.RulesInForce{Tender: []byte("null"), Client: []byte(clientRules)},
			wantSource: commercial.RulesFromClient, wantRules: clientRules},
		{name: "client rule set that does not parse", stored: portcomm.RulesInForce{Client: []byte(`{"bogus":1}`)}, wantCode: errcode.PackagingRulesInvalid, wantPath: "client.packaging_rules"},
		{name: "tender rule set that does not parse", stored: portcomm.RulesInForce{Tender: []byte(`{"bogus":1}`)}, wantCode: errcode.PackagingRulesInvalid, wantPath: "rules"},
		{name: "tender not found", setup: func(r *pkgRig) { r.rulesErr = commercial.ErrNotFound }, wantCode: errcode.TenderNotFound},
		{name: "store failure", setup: func(r *pkgRig) { r.rulesErr = io.ErrClosedPipe }, wantIs: io.ErrClosedPipe},
		{name: "tender read refused", setup: func(r *pkgRig) { r.loadErr = io.ErrNoProgress }, wantIs: io.ErrNoProgress},
		{name: "key information read fails", setup: func(r *pkgRig) { r.infoErr = io.ErrShortWrite }, wantIs: io.ErrShortWrite},
		{name: "no key information version", setup: func(r *pkgRig) { r.infoErr = documents.ErrNotFound }, wantSource: commercial.RulesFromNone},
		{name: "mechanics of the submission group only", setup: func(r *pkgRig) {
			r.info = documents.KeyInformation{Fields: []documents.KeyField{
				{Key: "delivery", Group: "submission", Interpretation: map[string]any{"value": "hand"}, Verification: "verified"},
				{Key: "closing", Group: "dates", Interpretation: map[string]any{"value": "x"}},
				{Key: "copies", Group: "submission", Verification: "unverified"},
			}}
		}, wantSource: commercial.RulesFromNone, wantMech: []Mechanic{{"delivery", "hand", "verified"}, {"copies", "", "unverified"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newPkgRig(t)
			r.rules = tt.stored
			if tt.setup != nil {
				tt.setup(r)
			}
			got, err := r.svc.Rules(context.Background(), r.id, r.tender)
			switch {
			case tt.wantCode != errcode.Code{}:
				assertCode(t, err, tt.wantCode)
				if tt.wantPath != "" {
					e, _ := errcode.As(err)
					assert.Equal(t, tt.wantPath, e.Extensions["path"])
				}
				return
			case tt.wantIs != nil:
				require.ErrorIs(t, err, tt.wantIs)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantSource, got.Source)
			assert.Equal(t, r.version, got.RecordVersion)
			if tt.wantRules == "" {
				assert.Nil(t, got.Rules)
			} else {
				assert.JSONEq(t, tt.wantRules, string(got.Rules))
			}
			parsed, perr := commercial.ParseRules([]byte(tt.wantRules))
			if tt.wantRules == "" {
				parsed, perr = commercial.PackagingRules{}, nil
			}
			require.NoError(t, perr)
			_, hash := parsed.Canonical()
			assert.Equal(t, hash, got.Hash)
			if tt.wantMech == nil {
				assert.Empty(t, got.Mechanics)
			} else {
				assert.Equal(t, tt.wantMech, got.Mechanics)
			}
		})
	}
}

func TestPackagingSetRules(t *testing.T) {
	valid := rulesJSON(t, commercial.PackagingRules{Entries: []commercial.RuleEntry{
		{Source: "deliverable:tech", Folder: "Tech", FileName: "{source_title}-{n}", Format: commercial.FormatPDF},
		{Source: "document_role:role_a"}, {Source: "document_role:tech_role"},
	}})
	tests := []struct {
		name     string
		raw      json.RawMessage
		id       func(identity.Identity) identity.Identity
		setup    func(r *pkgRig)
		wantCode errcode.Code
		wantIs   error
		// wantCleared is a write of no rule set.
		wantCleared bool
		wantStored  bool
		wantEntry   bool
		check       func(t *testing.T, err error)
	}{
		{name: "set", raw: valid, wantStored: true, wantEntry: true, setup: func(r *pkgRig) { r.rules.Tender = valid }},
		{name: "an empty rule set replaces the client's", raw: json.RawMessage(`{}`), wantStored: true, wantEntry: true, setup: func(r *pkgRig) {
			r.rules = portcomm.RulesInForce{Tender: []byte(`{}`), Client: []byte(`{"max_file_bytes":2097152}`)}
		}},
		{name: "clear with nil", raw: nil, wantCleared: true, wantEntry: true},
		{name: "clear with null", raw: json.RawMessage("null"), wantCleared: true, wantEntry: true},
		{name: "tender not found at read", setup: func(r *pkgRig) { r.loadErr = errcode.New(errcode.TenderNotFound, "") }, wantCode: errcode.TenderNotFound},
		{name: "not a tender admin", raw: valid, id: func(i identity.Identity) identity.Identity { i.Roles = nil; return i }, wantCode: errcode.RoleInsufficient},
		{name: "closed tender", raw: valid, setup: func(r *pkgRig) { r.state = lifecycle.StateLost }, wantCode: errcode.TenderClosed},
		{name: "closed under the lock", raw: valid, setup: func(r *pkgRig) { r.lockState = lifecycle.StateWithdrawn }, wantCode: errcode.TenderClosed},
		{name: "lock fails", raw: valid, setup: func(r *pkgRig) { r.lockErr = io.ErrClosedPipe }, wantIs: io.ErrClosedPipe},
		{name: "optimistic conflict", raw: valid, setup: func(r *pkgRig) { r.setErr = commercial.ErrNotFound }, wantCode: errcode.OptimisticLockConflict,
			check: func(t *testing.T, err error) {
				e, _ := errcode.As(err)
				assert.EqualValues(t, 3, e.Extensions["current_record_version"])
			}},
		{name: "store failure", raw: valid, setup: func(r *pkgRig) { r.setErr = io.ErrClosedPipe }, wantIs: io.ErrClosedPipe},
		{name: "evidence failure", raw: valid, setup: func(r *pkgRig) { r.evErr = io.ErrShortWrite }, wantIs: io.ErrShortWrite},
		{name: "unknown field", raw: json.RawMessage(`{"bogus":1}`), wantCode: errcode.PackagingRulesInvalid},
		{name: "source the profile does not name", raw: json.RawMessage(`{"entries":[{"source":"deliverable:nope"}]}`), wantCode: errcode.PackagingRulesInvalid},
		{name: "file limit above the platform ceiling", raw: json.RawMessage(`{"max_file_bytes":20971520}`), wantCode: errcode.PackagingRulesInvalid},
		{name: "profile unavailable", raw: valid, setup: func(r *pkgRig) { r.profErr = io.ErrNoProgress }, wantIs: io.ErrNoProgress},
		{name: "tender read after the write fails", raw: valid, setup: func(r *pkgRig) { r.loadErr, r.failLoadAt = io.ErrShortBuffer, 2 }, wantIs: io.ErrShortBuffer},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newPkgRig(t)
			if tt.setup != nil {
				tt.setup(r)
			}
			id := r.id
			if tt.id != nil {
				id = tt.id(id)
			}
			got, err := r.svc.SetRules(context.Background(), id, r.tender, 3, tt.raw)
			switch {
			case tt.wantCode != errcode.Code{}:
				assertCode(t, err, tt.wantCode)
				if tt.check != nil {
					tt.check(t, err)
				}
				assert.Empty(t, r.entries)
				return
			case tt.wantIs != nil:
				require.ErrorIs(t, err, tt.wantIs)
				return
			}
			require.NoError(t, err)
			require.Len(t, r.setCalls, 1)
			assert.EqualValues(t, 3, r.setCalls[0].version)
			if tt.wantCleared {
				assert.Empty(t, r.setCalls[0].rules)
			}
			if tt.wantStored {
				assert.JSONEq(t, string(tt.raw), string(r.setCalls[0].rules))
			}
			require.Len(t, r.entries, 1)
			assert.Equal(t, commercial.EntryPackagingRulesChanged, r.entries[0].EntryType)
			assert.Equal(t, r.tender, r.entries[0].ChainKey)
			assert.Equal(t, got.Hash, r.entries[0].Payload["rules_hash"])
			assert.Equal(t, r.tender, r.entries[0].Payload["tender_id"])
			if string(tt.raw) == "{}" {
				_, empty := commercial.PackagingRules{}.Canonical()
				assert.Equal(t, commercial.RulesFromTender, got.Source)
				assert.JSONEq(t, "{}", string(got.Rules))
				assert.Equal(t, empty, got.Hash, "the hash a clear records")
			}
			assert.Equal(t, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), r.entries[0].OccurredAt)
		})
	}
}

func TestPackagingRequest(t *testing.T) {
	a1, a2, n1 := uuid.New(), uuid.New(), uuid.New()
	env := "technical"
	tests := []struct {
		name         string
		in           NewPackage
		key          *write.Key
		setup        func(r *pkgRig)
		wantCode     errcode.Code
		wantIs       error
		wantReplayed bool
		wantInserted bool
	}{
		{name: "new package", in: NewPackage{Kind: "main_offer", Envelope: &env, ArtifactIDs: []uuid.UUID{a1, a1, a2}, NativeFileVersionIDs: []uuid.UUID{n1, n1}},
			key: pkgKey(), setup: func(r *pkgRig) {
				r.nativeOK = []uuid.UUID{n1}
				r.rules = portcomm.RulesInForce{Client: []byte(`{"max_file_bytes":2097152}`)}
			}, wantInserted: true},
		{name: "no key", in: NewPackage{Kind: "main_offer"}, wantInserted: true},
		{name: "business developer who is not a tender admin", in: NewPackage{Kind: "main_offer"}, key: pkgKey(),
			setup: func(r *pkgRig) { r.id.Roles = nil }, wantInserted: true},
		{name: "replay of a finished key", in: NewPackage{Kind: "main_offer"}, key: pkgKey(), wantReplayed: true, setup: func(r *pkgRig) {
			r.lookup = &idempotency.Record{Fingerprint: "f-1", Result: &idempotency.Result{Status: 202, Type: resultPackage, ID: r.pkgID}}
			r.held = commercial.SubmissionPackage{ID: r.pkgID, State: commercial.PackageAssembled}
		}},
		{name: "replay whose package is gone", in: NewPackage{Kind: "main_offer"}, key: pkgKey(), wantCode: errcode.SubmissionPackageNotFound, setup: func(r *pkgRig) {
			r.lookup = &idempotency.Record{Fingerprint: "f-1", Result: &idempotency.Result{ID: r.pkgID}}
			r.getErr = commercial.ErrPackageNotFound
		}},
		{name: "key used with another body", in: NewPackage{Kind: "main_offer"}, key: pkgKey(), wantCode: errcode.IdempotencyKeyReused,
			setup: func(r *pkgRig) { r.lookup = &idempotency.Record{Fingerprint: "other"} }},
		{name: "key lookup fails", in: NewPackage{Kind: "main_offer"}, key: pkgKey(), wantIs: io.ErrClosedPipe, setup: func(r *pkgRig) { r.lookupErr = io.ErrClosedPipe }},
		{name: "key finished between the checks and the claim", in: NewPackage{Kind: "main_offer"}, key: pkgKey(), wantReplayed: true, setup: func(r *pkgRig) {
			r.claim = &idempotency.Record{Fingerprint: "f-1", Result: &idempotency.Result{ID: r.pkgID}}
			r.held = commercial.SubmissionPackage{ID: r.pkgID}
		}},
		{name: "key in flight at the claim", in: NewPackage{Kind: "main_offer"}, key: pkgKey(), wantCode: errcode.IdempotencyKeyInFlight,
			setup: func(r *pkgRig) { r.claim = &idempotency.Record{Fingerprint: "f-1"} }},
		{name: "claim fails", in: NewPackage{Kind: "main_offer"}, key: pkgKey(), wantIs: io.ErrNoProgress, setup: func(r *pkgRig) { r.claimErr = io.ErrNoProgress }},
		{name: "tender read refused", in: NewPackage{Kind: "main_offer"}, wantIs: io.ErrNoProgress, setup: func(r *pkgRig) { r.loadErr = io.ErrNoProgress }},
		{name: "neither admin nor business developer", in: NewPackage{Kind: "main_offer"}, wantCode: errcode.RoleInsufficient, setup: func(r *pkgRig) {
			r.id.Roles, r.bdErr = nil, errcode.New(errcode.RoleInsufficient, "")
		}},
		{name: "departments unavailable for a caller who is no tender admin", in: NewPackage{Kind: "main_offer"}, wantCode: errcode.DepartmentsUnavailable,
			setup: func(r *pkgRig) { r.id.Roles, r.bdErr = nil, errcode.New(errcode.DepartmentsUnavailable, "") }},
		{name: "a rule set of the tender is copied", in: NewPackage{Kind: "main_offer"}, key: pkgKey(), wantInserted: true, setup: func(r *pkgRig) {
			r.rules = portcomm.RulesInForce{Tender: []byte(`{"max_file_bytes":3145728}`), Client: []byte(`{"max_file_bytes":2097152}`)}
		}},
		{name: "tender not active", in: NewPackage{Kind: "main_offer"}, wantCode: errcode.SubmissionNotAllowedInState, setup: func(r *pkgRig) { r.state = lifecycle.StateAssessing }},
		{name: "tender closed", in: NewPackage{Kind: "main_offer"}, wantCode: errcode.TenderClosed, setup: func(r *pkgRig) { r.state = lifecycle.StateLapsed }},
		{name: "state moved under the lock", in: NewPackage{Kind: "main_offer"}, wantCode: errcode.SubmissionNotAllowedInState,
			setup: func(r *pkgRig) { r.lockState = lifecycle.StateOnHold }},
		{name: "lock fails", in: NewPackage{Kind: "main_offer"}, wantIs: io.ErrClosedPipe, setup: func(r *pkgRig) { r.lockErr = io.ErrClosedPipe }},
		{name: "too many files", in: NewPackage{Kind: "main_offer", ArtifactIDs: []uuid.UUID{a1, a2}, NativeFileVersionIDs: []uuid.UUID{n1, uuid.New()}},
			wantCode: errcode.PackageLimitExceeded},
		{name: "duplicates do not count against the limit", in: NewPackage{Kind: "main_offer", ArtifactIDs: []uuid.UUID{a1, a1, a1, a1}}, wantInserted: true},
		{name: "checks refuse", in: NewPackage{Kind: "main_offer"}, wantCode: errcode.SubmissionReferenceInvalid,
			setup: func(r *pkgRig) { r.checkErr = errcode.New(errcode.SubmissionReferenceInvalid, "") }},
		{name: "native version not current", in: NewPackage{Kind: "main_offer", NativeFileVersionIDs: []uuid.UUID{n1}}, wantCode: errcode.SubmissionReferenceInvalid},
		{name: "native check fails", in: NewPackage{Kind: "main_offer", NativeFileVersionIDs: []uuid.UUID{n1}}, wantIs: io.ErrClosedPipe,
			setup: func(r *pkgRig) { r.nativeErr = io.ErrClosedPipe }},
		{name: "native file the scan blocked", in: NewPackage{Kind: "main_offer", NativeFileVersionIDs: []uuid.UUID{n1}}, wantCode: errcode.DocumentBlocked,
			setup: func(r *pkgRig) { r.nativeOK, r.unclean = []uuid.UUID{n1}, []string{"pending", "infected"} }},
		{name: "native file that waits for its scan", in: NewPackage{Kind: "main_offer", NativeFileVersionIDs: []uuid.UUID{n1}}, wantCode: errcode.DocumentScanPending,
			setup: func(r *pkgRig) { r.nativeOK, r.unclean = []uuid.UUID{n1}, []string{"pending"} }},
		{name: "sealed artifact of a blocked native file", in: NewPackage{Kind: "main_offer", ArtifactIDs: []uuid.UUID{a1}}, wantCode: errcode.DocumentBlocked,
			setup: func(r *pkgRig) { r.unclean = []string{"infected"} }},
		{name: "scan states unreadable", in: NewPackage{Kind: "main_offer", ArtifactIDs: []uuid.UUID{a1}}, wantIs: io.ErrClosedPipe,
			setup: func(r *pkgRig) { r.uncleanErr = io.ErrClosedPipe }},
		{name: "rule sets unreadable", in: NewPackage{Kind: "main_offer"}, wantCode: errcode.PackagingRulesInvalid,
			setup: func(r *pkgRig) { r.rules.Client = []byte(`{"bogus":1}`) }},
		{name: "supersede fails", in: NewPackage{Kind: "main_offer"}, wantIs: io.ErrClosedPipe, setup: func(r *pkgRig) { r.supersedeErr = io.ErrClosedPipe }},
		{name: "insert fails", in: NewPackage{Kind: "main_offer"}, wantIs: io.ErrShortWrite, setup: func(r *pkgRig) { r.insertErr = io.ErrShortWrite }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newPkgRig(t)
			if tt.setup != nil {
				tt.setup(r)
			}
			got, replayed, err := r.svc.Request(context.Background(), r.id, tt.key, r.tender, tt.in)
			switch {
			case tt.wantCode != errcode.Code{}:
				assertCode(t, err, tt.wantCode)
				assert.Empty(t, r.supersedes)
				e, _ := errcode.As(err)
				switch tt.wantCode {
				case errcode.PackageLimitExceeded:
					assert.EqualValues(t, r.svc.d.MaxFiles, e.Extensions["limit"])
				case errcode.PackagingRulesInvalid:
					assert.Equal(t, "client.packaging_rules", e.Extensions["path"])
				}
				return
			case tt.wantIs != nil:
				require.ErrorIs(t, err, tt.wantIs)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantReplayed, replayed)
			if !tt.wantInserted {
				assert.Empty(t, r.supersedes)
				assert.Equal(t, r.pkgID, got.ID)
				return
			}
			assert.Equal(t, r.pkgID, got.ID)
			assert.Equal(t, commercial.PackageAssembling, got.State)
			assert.Equal(t, r.id.UserID, got.RequestedBy)
			assert.Equal(t, tt.in.Kind, got.Kind)
			assert.Equal(t, distinct(tt.in.ArtifactIDs), got.ArtifactIDs)
			assert.Equal(t, distinct(tt.in.NativeFileVersionIDs), got.NativeFileVersionIDs)
			wantEnv := "-"
			if tt.in.Envelope != nil {
				wantEnv = *tt.in.Envelope
			}
			assert.Equal(t, []string{tt.in.Kind + "/" + wantEnv}, r.supersedes)
			source, raw := commercial.RulesFromNone, r.rules.Tender
			switch {
			case r.rules.Tender != nil:
				source = commercial.RulesFromTender
			case r.rules.Client != nil:
				source, raw = commercial.RulesFromClient, r.rules.Client
			}
			assert.Equal(t, source, got.RulesSource)
			if raw == nil {
				return
			}
			set, err := commercial.ParseRules(raw)
			require.NoError(t, err)
			whole, hash := set.Canonical()
			assert.JSONEq(t, string(whole), string(got.Rules), "the whole rule set is copied into the package")
			assert.Equal(t, hash, got.RulesHash)
		})
	}
}

func TestPackagingList(t *testing.T) {
	rows := func(n int) []commercial.SubmissionPackage {
		out := make([]commercial.SubmissionPackage, n)
		for i := range out {
			out[i].ID = uuid.New()
		}
		return out
	}
	tests := []struct {
		name     string
		stored   int
		limit    int
		setup    func(r *pkgRig)
		wantLen  int
		wantMore bool
		wantIs   error
	}{
		{name: "another page follows", stored: 3, limit: 2, wantLen: 2, wantMore: true},
		{name: "last page exactly full", stored: 2, limit: 2, wantLen: 2},
		{name: "short page", stored: 1, limit: 2, wantLen: 1},
		{name: "empty", limit: 2},
		{name: "tender read refused", limit: 2, setup: func(r *pkgRig) { r.loadErr = io.ErrNoProgress }, wantIs: io.ErrNoProgress},
		{name: "store failure", limit: 2, setup: func(r *pkgRig) { r.listErr = io.ErrClosedPipe }, wantIs: io.ErrClosedPipe},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newPkgRig(t)
			r.listRows = rows(tt.stored)
			if tt.setup != nil {
				tt.setup(r)
			}
			got, more, err := r.svc.List(context.Background(), r.id, r.tender, &portcomm.PackageCursor{ID: uuid.New()}, tt.limit)
			if tt.wantIs != nil {
				require.ErrorIs(t, err, tt.wantIs)
				return
			}
			require.NoError(t, err)
			assert.Len(t, got, tt.wantLen)
			assert.Equal(t, tt.wantMore, more)
			assert.Equal(t, tt.limit+1, r.listLimit, "the store is asked for one row more than the page")
		})
	}
}

func TestPackagingGet(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(r *pkgRig)
		wantCode errcode.Code
		wantIs   error
	}{
		{name: "found"},
		{name: "a superseded package is still read", setup: func(r *pkgRig) { r.held.State = commercial.PackageSuperseded }},
		{name: "no such package", setup: func(r *pkgRig) { r.getErr = commercial.ErrPackageNotFound }, wantCode: errcode.SubmissionPackageNotFound},
		{name: "store failure", setup: func(r *pkgRig) { r.getErr = io.ErrClosedPipe }, wantIs: io.ErrClosedPipe},
		{name: "tender read refused", setup: func(r *pkgRig) { r.loadErr = io.ErrNoProgress }, wantIs: io.ErrNoProgress},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newPkgRig(t)
			r.held = commercial.SubmissionPackage{ID: r.pkgID, State: commercial.PackageAssembled}
			if tt.setup != nil {
				tt.setup(r)
			}
			got, err := r.svc.Get(context.Background(), r.id, r.tender, r.pkgID)
			switch {
			case tt.wantCode != errcode.Code{}:
				assertCode(t, err, tt.wantCode)
			case tt.wantIs != nil:
				require.ErrorIs(t, err, tt.wantIs)
			default:
				require.NoError(t, err)
				assert.Equal(t, r.pkgID, got.ID)
				assert.Equal(t, r.held.State, got.State)
			}
		})
	}
}

func TestPackagingOpen(t *testing.T) {
	plain := bytes.Repeat([]byte("0123456789"), 10)
	const (
		integrity = "package archive failed its integrity check"
	)
	tests := []struct {
		name     string
		rng      *ByteRange
		setup    func(r *pkgRig)
		want     []byte
		wantCode errcode.Code
		wantIs   error
		wantLog  string
	}{
		{name: "whole archive", want: plain},
		{name: "ranged download", rng: &ByteRange{Start: 10, Length: 10}, want: plain[10:20]},
		{name: "range from the start to the end", rng: &ByteRange{Start: 90, Length: -1}, want: plain[90:]},
		{name: "range that is the whole archive", rng: &ByteRange{Start: 0, Length: 100}, want: plain},
		{name: "range starts at the end", rng: &ByteRange{Start: 100, Length: 1}, wantIs: ErrRangeNotSatisfiable},
		{name: "range starts before the archive", rng: &ByteRange{Start: -1, Length: 1}, wantIs: ErrRangeNotSatisfiable},
		{name: "range runs past the end", rng: &ByteRange{Start: 50, Length: 60}, wantIs: ErrRangeNotSatisfiable},
		{name: "not assembled", setup: func(r *pkgRig) { r.held.State = commercial.PackageAssembling }, wantCode: errcode.SubmissionPackageNotReady},
		{name: "failed", setup: func(r *pkgRig) { r.held.State = commercial.PackageFailed }, wantCode: errcode.SubmissionPackageNotReady},
		{name: "superseded", setup: func(r *pkgRig) { r.held.State = commercial.PackageSuperseded }, wantCode: errcode.SubmissionPackageNotReady},
		{name: "no object key", setup: func(r *pkgRig) { r.held.ObjectKey = nil }, wantCode: errcode.SubmissionPackageNotReady},
		{name: "no size", setup: func(r *pkgRig) { r.held.SizeBytes = nil }, wantCode: errcode.SubmissionPackageNotReady},
		{name: "no hash", setup: func(r *pkgRig) { r.held.PackageHash = nil }, wantCode: errcode.SubmissionPackageNotReady},
		{name: "no such package", setup: func(r *pkgRig) { r.getErr = commercial.ErrPackageNotFound }, wantCode: errcode.SubmissionPackageNotFound},
		{name: "holds a file blocked since its assembly", setup: func(r *pkgRig) {
			r.held.NativeFileVersionIDs, r.unclean = []uuid.UUID{uuid.New()}, []string{"infected"}
		}, wantCode: errcode.DocumentBlocked},
		{name: "scan states unreadable", setup: func(r *pkgRig) {
			r.held.ArtifactIDs, r.uncleanErr = []uuid.UUID{uuid.New()}, io.ErrClosedPipe
		}, wantIs: io.ErrClosedPipe},
		{name: "tender access check refuses", setup: func(r *pkgRig) { r.loadErr = errcode.New(errcode.TenderNotFound, "") }, wantCode: errcode.TenderNotFound},
		{name: "object missing at head", setup: func(r *pkgRig) { r.objects.headErr = port.ErrObjectMissing }, wantCode: errcode.PackageIntegrityFailed, wantLog: integrity},
		{name: "object store down at head", setup: func(r *pkgRig) { r.objects.headErr = io.ErrClosedPipe }, wantCode: errcode.ObjectStoreUnavailable},
		{name: "key service refuses", setup: func(r *pkgRig) { r.crypto.unwrapErr = io.ErrNoProgress }, wantIs: io.ErrNoProgress},
		{name: "object missing at open", setup: func(r *pkgRig) { r.objects.openErr = port.ErrObjectMissing }, wantCode: errcode.PackageIntegrityFailed, wantLog: integrity},
		{name: "object store down at open", setup: func(r *pkgRig) { r.objects.openErr = io.ErrClosedPipe }, wantCode: errcode.ObjectStoreUnavailable},
		{name: "tampered archive", setup: func(r *pkgRig) { r.objects.objs[*r.held.ObjectKey].data[0] ^= 1 }, wantCode: errcode.PackageIntegrityFailed, wantLog: integrity},
		{name: "tampered archive in a range", rng: &ByteRange{Start: 10, Length: 10},
			setup: func(r *pkgRig) { r.objects.objs[*r.held.ObjectKey].data[0] ^= 1 }, wantCode: errcode.PackageIntegrityFailed, wantLog: integrity},
		{name: "range read finds the object gone", rng: &ByteRange{Start: 10, Length: 10}, setup: func(r *pkgRig) { r.objects.rangeErr = port.ErrObjectMissing },
			wantCode: errcode.PackageIntegrityFailed, wantLog: integrity},
		{name: "range read with the object store down", rng: &ByteRange{Start: 10, Length: 10}, setup: func(r *pkgRig) { r.objects.rangeErr = io.ErrClosedPipe },
			wantCode: errcode.ObjectStoreUnavailable},
		{name: "recorded hash differs", setup: func(r *pkgRig) { h := pkgHex([]byte("other")); r.held.PackageHash = &h },
			wantCode: errcode.PackageIntegrityFailed, wantLog: integrity},
		{name: "recorded hash differs, no logger", setup: func(r *pkgRig) {
			h := pkgHex([]byte("other"))
			r.held.PackageHash = &h
			r.svc.d.Log = nil
		}, wantCode: errcode.PackageIntegrityFailed},
		{name: "missing object, no logger", setup: func(r *pkgRig) { r.objects.headErr, r.svc.d.Log = port.ErrObjectMissing, nil }, wantCode: errcode.PackageIntegrityFailed},
		{name: "range does not check the whole-archive hash", rng: &ByteRange{Start: 10, Length: 10}, want: plain[10:20],
			setup: func(r *pkgRig) { h := pkgHex([]byte("other")); r.held.PackageHash = &h }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newPkgRig(t)
			r.storeArchive(t, plain)
			if tt.setup != nil {
				tt.setup(r)
			}
			got, err := r.svc.Open(context.Background(), r.id, r.tender, r.pkgID, tt.rng)
			switch {
			case tt.wantCode != errcode.Code{}:
				assertCode(t, err, tt.wantCode)
			case tt.wantIs != nil:
				require.ErrorIs(t, err, tt.wantIs)
			default:
				require.NoError(t, err)
				body, rerr := io.ReadAll(got.Body)
				require.NoError(t, rerr)
				require.NoError(t, got.Body.Close())
				assert.Equal(t, tt.want, body)
				assert.Equal(t, int64(len(plain)), got.Size)
				assert.Equal(t, int64(len(tt.want)), got.Length)
				assert.Equal(t, "submission-package-"+r.pkgID.String()+".zip", got.Name)
				if tt.rng == nil || got.Length == got.Size {
					assert.Equal(t, 1, r.objects.closed, "the stored object is closed with the body")
				}
			}
			if tt.wantLog == "" {
				assert.Empty(t, r.log.lines)
				return
			}
			require.Len(t, r.log.lines, 1)
			assert.Equal(t, tt.wantLog, r.log.lines[0].msg)
			assert.Equal(t, r.pkgID.String(), r.log.lines[0].fields["package_id"])
		})
	}
}

func TestPackagingOpenCountsATamperedArchiveOnce(t *testing.T) {
	plain := bytes.Repeat([]byte("0123456789"), 10)
	tests := []struct {
		name     string
		rng      *ByteRange
		tamper   bool
		wantCode errcode.Code
	}{
		{name: "whole archive tampered", tamper: true, wantCode: errcode.PackageIntegrityFailed},
		{name: "ranged archive tampered", rng: &ByteRange{Start: 10, Length: 10}, tamper: true, wantCode: errcode.PackageIntegrityFailed},
		{name: "whole archive clean"},
		{name: "ranged archive clean", rng: &ByteRange{Start: 10, Length: 10}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newPkgRig(t)
			r.storeArchive(t, plain)
			m := mocks.NewMockMetrics(gomock.NewController(t))
			if tt.tamper {
				r.objects.objs[*r.held.ObjectKey].data[0] ^= 1
				m.EXPECT().DecryptFailure("tampered").Times(1)
			}
			r.svc.d.Metrics = m
			got, err := r.svc.Open(context.Background(), r.id, r.tender, r.pkgID, tt.rng)
			if tt.wantCode != (errcode.Code{}) {
				assertCode(t, err, tt.wantCode)
				return
			}
			require.NoError(t, err)
			_, err = io.ReadAll(got.Body)
			require.NoError(t, err)
		})
	}
}

func TestPackagingOpenRefusesAnArchiveThatLostItsTrailingParts(t *testing.T) {
	r := newPkgRig(t)
	r.storeArchive(t, bytes.Repeat([]byte("0123456789"), 10))
	m := mocks.NewMockMetrics(gomock.NewController(t))
	m.EXPECT().DecryptFailure("tampered").Times(1)
	r.svc.d.Metrics = m
	*r.held.SizeBytes += envelope.PartSize
	_, err := r.svc.Open(context.Background(), r.id, r.tender, r.pkgID, nil)
	assertCode(t, err, errcode.PackageIntegrityFailed)
	assert.ErrorIs(t, err, envelope.ErrTampered, "the row records more plain bytes than the object holds (LLD §7.2.19)")
}

// §7.4.27 step 5, §7.2.19: an archive of more than one part that fails the check ends in an error before its last part,
// is logged, and its data key is closed with the body.
func TestPackagingOpenWithholdsTheLastPartOfAWrongArchive(t *testing.T) {
	r := newPkgRig(t)
	r.storeArchive(t, bytes.Repeat([]byte("a"), envelope.PartSize+5))
	other := pkgHex([]byte("other"))
	r.held.PackageHash = &other
	var handed []*libenv.DataKey
	r.svc.d.RecordKeys = pkgHanded{RecordKeys: r.svc.d.RecordKeys, handed: &handed}

	got, err := r.svc.Open(context.Background(), r.id, r.tender, r.pkgID, nil)
	require.NoError(t, err)
	sent, err := io.ReadAll(got.Body)
	require.ErrorIs(t, err, envelope.ErrTampered)
	assert.Len(t, sent, envelope.PartSize)
	require.NoError(t, got.Body.Close())

	require.Len(t, r.log.lines, 1)
	assert.Equal(t, "package archive failed its integrity check", r.log.lines[0].msg)
	require.Len(t, handed, 1)
	assert.True(t, datakey.Closed(handed[0]))
}

func TestPackagingOpenClosesTheDataKeyOnEveryPath(t *testing.T) {
	plain := bytes.Repeat([]byte("0123456789"), 10)
	cases := map[string]struct {
		rng   *ByteRange
		setup func(r *pkgRig)
		fails bool
	}{
		"a whole download":                    {},
		"a ranged one":                        {rng: &ByteRange{Start: 10, Length: 10}},
		"an open that fails":                  {setup: func(r *pkgRig) { r.objects.openErr = io.ErrClosedPipe }, fails: true},
		"a tampered archive":                  {setup: func(r *pkgRig) { r.objects.objs[*r.held.ObjectKey].data[0] ^= 1 }, fails: true},
		"a recorded hash that cannot be read": {setup: func(r *pkgRig) { h := "not hex"; r.held.PackageHash = &h }, fails: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newPkgRig(t)
			r.storeArchive(t, plain)
			if c.setup != nil {
				c.setup(r)
			}
			var handed []*libenv.DataKey
			r.svc.d.RecordKeys = pkgHanded{RecordKeys: r.svc.d.RecordKeys, handed: &handed}
			got, err := r.svc.Open(context.Background(), r.id, r.tender, r.pkgID, c.rng)
			if c.fails {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				_, err = io.ReadAll(got.Body)
				require.NoError(t, err)
				require.NoError(t, got.Body.Close())
			}
			require.Len(t, handed, 1)
			assert.True(t, datakey.Closed(handed[0]))
		})
	}
}

// pkgHanded keeps every data key the key service handed out.
type pkgHanded struct {
	port.RecordKeys
	handed *[]*libenv.DataKey
}

func (k pkgHanded) UnwrapRecordsDataKey(ctx context.Context, tenant uuid.UUID, table string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	key, err := k.RecordKeys.UnwrapRecordsDataKey(ctx, tenant, table, row, wrapped)
	if key != nil {
		*k.handed = append(*k.handed, key)
	}
	return key, err
}

func TestPackagingOpen_FailedOpenClosesTheObject(t *testing.T) {
	r := newPkgRig(t)
	r.storeArchive(t, []byte("short"))
	r.objects.objs[*r.held.ObjectKey].data[0] ^= 1
	_, err := r.svc.Open(context.Background(), r.id, r.tender, r.pkgID, nil)
	assertCode(t, err, errcode.PackageIntegrityFailed)
	assert.Equal(t, 1, r.objects.closed)
}

func TestPackagingPackageState(t *testing.T) {
	tests := []struct {
		state lifecycle.State
		want  errcode.Code
	}{
		{lifecycle.StateActive, errcode.Code{}},
		{lifecycle.StateWon, errcode.SubmissionNotAllowedInState},
		{lifecycle.StateSubmitted, errcode.SubmissionNotAllowedInState},
		{lifecycle.StateRejected, errcode.TenderClosed},
		{lifecycle.StateContracted, errcode.TenderClosed},
	}
	for _, tt := range tests {
		t.Run(string(tt.state), func(t *testing.T) {
			err := packageState(lifecycle.Tender{State: tt.state})
			if tt.want == (errcode.Code{}) {
				require.NoError(t, err)
				return
			}
			assertCode(t, err, tt.want)
		})
	}
}

func TestPackagingNew_DefaultsMintVersion7IDs(t *testing.T) {
	s := NewPackaging(PackagingDeps{})
	id := s.newID()
	assert.Equal(t, uuid.Version(7), id.Version())
	assert.NotEqual(t, id, s.newID())
	assert.NotNil(t, s.now)
}

func TestPackagingDistinct(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	tests := []struct {
		name     string
		in, want []uuid.UUID
	}{
		{"nil", nil, []uuid.UUID{}},
		{"unique", []uuid.UUID{a, b}, []uuid.UUID{a, b}},
		{"repeats keep first position", []uuid.UUID{b, a, b, a}, []uuid.UUID{b, a}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { assert.Equal(t, tt.want, distinct(tt.in)) })
	}
}

func TestPackagingRoleSet(t *testing.T) {
	got := roleSet([]string{"a", "b"}, map[string]string{"k1": "b", "k2": "c"})
	assert.Equal(t, map[string]bool{"a": true, "b": true, "c": true}, got)
}
