package commercial

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"testing/iotest"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

var pjNow = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

const (
	pjRoleRules   = `{"entries":[{"source":"document_role:tech_role","format":"pdf_a"}]}`
	pjArtPlain    = "%PDF-1.7 the sealed technical offer"
	pjNativePlain = "native workbook bytes"
	pjConverted   = "%PDF-1.7 converted pdfaid:part"
)

type pjFail struct {
	next   time.Time
	giveUp bool
	reason string
}

// pjRig is the packaging job over mocks and the in-memory package bucket. The package holds one sealed artifact of the
// Deliverable "tech" and one native file of "price".
type pjRig struct {
	job       *PackagingJob
	store     *commercialmocks.MockPackageStore
	sealed    *mocks.MockSealedObjects
	files     *commercialmocks.MockNativeFiles
	conv      *commercialmocks.MockConverter
	objects   *pkgObjects
	crypto    *pkgCrypto
	log       *pkgLog
	p         commercial.SubmissionPackage
	art       portcomm.SourceArtifact
	native    portcomm.SourceNative
	sealedRaw []byte
	// sealedWrapped is the wrapped data key that sealedRaw is sealed under.
	sealedWrapped string
	// nativeRaw is the encrypted object of the native file.
	nativeRaw []byte
	unclean   []string

	uncleanErr error

	claimErr, pkgErr, sourcesErr, profErr, clientErr error
	dropArtifact, dropNative                         bool
	sealedErr, nativeErr, convErr, recordErr         error
	nativeBody                                       func() io.ReadCloser
	onSealed                                         func()
	recorded                                         bool
	attemptState                                     string
	attemptErr, evErr                                error
	reference                                        string

	sourcesCalls int
	convCalls    []pjConv
	assembled    []portcomm.Assembled
	fails        []pjFail
	entries      []evidence.Draft
}

type pjConv struct {
	name   string
	body   []byte
	format string
}

func newPJRig(t *testing.T) *pjRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &pjRig{
		store: commercialmocks.NewMockPackageStore(ctrl), sealed: mocks.NewMockSealedObjects(ctrl), files: commercialmocks.NewMockNativeFiles(ctrl),
		conv: commercialmocks.NewMockConverter(ctrl), objects: newPkgObjects(), crypto: newPkgCrypto(t), log: &pkgLog{},
		recorded: true, attemptState: "assembling", reference: "CL-1",
	}
	tenant, pkgID, tender := uuid.New(), uuid.New(), uuid.New()
	r.art = portcomm.SourceArtifact{ID: uuid.New(), DeliverableKey: "tech", Title: "Technical Offer", SealedObjectKey: "sealed/1", SealedHash: pkgHex([]byte(pjArtPlain))}
	r.native = portcomm.SourceNative{ID: uuid.New(), DeliverableKey: "price", Title: "Price Schedule", ObjectKey: "docs/1", ContentHash: pkgHex([]byte(pjNativePlain)),
		FileName: "price.xlsx"}
	r.p = commercial.SubmissionPackage{ID: pkgID, TenantID: tenant, TenderID: tender, Kind: "main_offer", State: commercial.PackageAssembling,
		ArtifactIDs: []uuid.UUID{r.art.ID}, NativeFileVersionIDs: []uuid.UUID{r.native.ID}, Rules: []byte(pjRoleRules), RulesHash: "rules-hash", CreatedAt: pjNow}
	r.sealedRaw, r.sealedWrapped = r.crypto.seal(t, r.art.ID, []byte(pjArtPlain))
	var wrapped string
	r.nativeRaw, wrapped = r.crypto.seal(t, r.native.ID, []byte(pjNativePlain))
	r.native.Stored = envelope.StoredFile{TenantID: tenant, ObjectKey: "docs/1", ObjectVersionID: "v3", WrappedKey: wrapped, BoundRowID: r.native.ID,
		Size: int64(len(pjNativePlain)), SHA256: r.native.ContentHash}
	r.store.EXPECT().UncleanFileStates(gomock.Any(), tenant, r.p.ArtifactIDs, r.p.NativeFileVersionIDs).DoAndReturn(
		func(context.Context, uuid.UUID, []uuid.UUID, []uuid.UUID) ([]string, error) {
			return r.unclean, r.uncleanErr
		}).AnyTimes()

	r.store.EXPECT().Claim(gomock.Any(), gomock.Any(), 1).DoAndReturn(
		func(context.Context, time.Duration, int) ([]portcomm.PackageRef, error) {
			if r.claimErr != nil {
				return nil, r.claimErr
			}
			return []portcomm.PackageRef{{TenantID: tenant, ID: pkgID}}, nil
		}).AnyTimes()
	r.store.EXPECT().Package(gomock.Any(), tenant, pkgID).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (commercial.SubmissionPackage, error) {
			return r.p, r.pkgErr
		}).AnyTimes()
	r.store.EXPECT().Sources(gomock.Any(), tenant, tender, gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, []uuid.UUID, []uuid.UUID) ([]portcomm.SourceArtifact, []portcomm.SourceNative, error) {
			r.sourcesCalls++
			var arts []portcomm.SourceArtifact
			var natives []portcomm.SourceNative
			if !r.dropArtifact {
				arts = append(arts, r.art)
			}
			if !r.dropNative {
				natives = append(natives, r.native)
			}
			return arts, natives, r.sourcesErr
		}).AnyTimes()
	r.store.EXPECT().ClientReference(gomock.Any(), tenant, tender).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (string, error) { return r.reference, r.clientErr }).AnyTimes()
	r.store.EXPECT().RecordAssembled(gomock.Any(), tenant, pkgID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, a portcomm.Assembled) (bool, error) {
			r.assembled = append(r.assembled, a)
			return r.recorded, r.recordErr
		}).AnyTimes()
	r.store.EXPECT().RecordAttemptFailed(gomock.Any(), tenant, pkgID, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, next time.Time, giveUp bool, reason string) (string, error) {
			r.fails = append(r.fails, pjFail{next, giveUp, reason})
			return r.attemptState, r.attemptErr
		}).AnyTimes()
	r.sealed.EXPECT().GetSealed(gomock.Any(), "sealed/1").DoAndReturn(
		func(context.Context, string) ([]byte, map[string]string, error) {
			if r.onSealed != nil {
				r.onSealed()
			}
			if r.sealedErr != nil {
				return nil, nil, r.sealedErr
			}
			return r.sealedRaw, map[string]string{metaWrappedKey: r.sealedWrapped}, nil
		}).AnyTimes()
	r.files.EXPECT().Get(gomock.Any(), "docs/1", "v3").DoAndReturn(
		func(context.Context, string, string) (io.ReadCloser, error) {
			if r.nativeErr != nil {
				return nil, r.nativeErr
			}
			if r.nativeBody != nil {
				return r.nativeBody(), nil
			}
			return io.NopCloser(bytes.NewReader(r.nativeRaw)), nil
		}).AnyTimes()
	r.conv.EXPECT().Convert(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, name string, body []byte, format string) ([]byte, error) {
			r.convCalls = append(r.convCalls, pjConv{name, body, format})
			if r.convErr != nil {
				return nil, r.convErr
			}
			return []byte(pjConverted), nil
		}).AnyTimes()
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), tenant).DoAndReturn(
		func(context.Context, uuid.UUID) (profile.Profile, error) {
			if r.profErr != nil {
				return profile.Profile{}, r.profErr
			}
			return pkgProfileOf(t), nil
		}).AnyTimes()
	ev := mocks.NewMockEvidenceLog(ctrl)
	ev.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		if r.evErr != nil {
			return evidence.Entry{}, r.evErr
		}
		r.entries = append(r.entries, d)
		return evidence.Entry{Draft: d}, nil
	}).AnyTimes()
	r.job = NewPackagingJob(PackagingJobDeps{
		Tx: tx, Store: r.store, Sealed: r.sealed, Files: r.files, Objects: r.objects, Crypto: r.crypto, RecordKeys: r.crypto, Converter: r.conv, Profiles: profiles,
		Evidence: ev, Log: r.log, MaxBytes: 1 << 20, Policy: lifecycle.RetryPolicy{Base: time.Minute, Cap: 24 * time.Hour}, Lease: 30 * time.Minute,
		TempDir: t.TempDir(),
	})
	r.job.now = func() time.Time { return pjNow }
	return r
}

// archive decrypts the stored archive and lists its files by path.
func (r *pjRig) archive(t *testing.T, key string) map[string]string {
	t.Helper()
	obj, ok := r.objects.objs[key]
	require.True(t, ok, "archive stored")
	dataKey := r.crypto.src.Unwrap(r.p.ID, keys.WrappedKey(obj.meta[metaWrappedKey]))
	plain, err := io.ReadAll(envelope.NewDecryptReader(dataKey, envelope.PlainSize(int64(len(obj.data))), bytes.NewReader(obj.data)))
	require.NoError(t, err)
	assert.Equal(t, pkgHex(plain), obj.meta[metaPlainHash])
	zr, err := zip.NewReader(bytes.NewReader(plain), int64(len(plain)))
	require.NoError(t, err)
	out := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		require.NoError(t, err)
		b, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
		out[f.Name] = string(b)
	}
	return out
}

func (r *pjRig) run(ctx context.Context) (int, error) { return r.job.RunOnce(ctx) }

func TestPackagingJob_RunOnce_Assembles(t *testing.T) {
	r := newPJRig(t)
	done, err := r.run(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, done)

	require.Len(t, r.convCalls, 1, "only the artifact needs PDF/A")
	assert.Equal(t, pjConv{"input.pdf", []byte(pjArtPlain), commercial.FormatPDFA}, r.convCalls[0])
	require.Len(t, r.assembled, 1)
	a := r.assembled[0]
	key := commercial.ArchiveKey(r.p.TenantID, r.p.ID)
	assert.Equal(t, key, a.ObjectKey)
	assert.Zero(t, a.Failed)
	files := r.archive(t, key)
	assert.Equal(t, map[string]string{"Technical Offer/Technical Offer.pdf": pjConverted, "Price Schedule/price.xlsx": pjNativePlain}, files)
	assert.Equal(t, r.objects.objs[key].meta[metaPlainHash], a.PackageHash)
	assert.EqualValues(t, len(r.objects.objs[key].data), envelope.SealedSize(a.SizeBytes))

	require.Len(t, a.Manifest, 2)
	convKey := commercial.ConvertedKey(r.p.TenantID, r.p.ID, 1)
	assert.Equal(t, commercial.ManifestEntry{Path: "Technical Offer/Technical Offer.pdf", SourceKind: commercial.SourceArtifact, SourceID: r.art.ID,
		SourceHash: r.art.SealedHash, Format: commercial.FormatPDFA, Converted: true, ConvertedKey: convKey, ConvertedHash: pkgHex([]byte(pjConverted)),
		SizeBytes: int64(len(pjConverted))}, a.Manifest[0])
	assert.Equal(t, commercial.ManifestEntry{Path: "Price Schedule/price.xlsx", SourceKind: commercial.SourceNativeFile, SourceID: r.native.ID,
		SourceHash: r.native.ContentHash, Format: commercial.FormatOriginal, SizeBytes: int64(len(pjNativePlain))}, a.Manifest[1])
	assert.Contains(t, r.objects.objs, convKey, "the converted copy is its own object")
	assert.Equal(t, 2, r.objects.puts)

	require.Len(t, r.entries, 1)
	assert.Equal(t, commercial.EntrySubmissionPackageAssembled, r.entries[0].EntryType)
	assert.Equal(t, r.p.TenderID, r.entries[0].ChainKey)
	assert.Equal(t, a.PackageHash, r.entries[0].Payload["package_hash"])
	assert.Equal(t, 0, r.entries[0].Payload["failed_check_count"])
	assert.Equal(t, pjNow, r.entries[0].OccurredAt)
	assert.Empty(t, r.fails)
}

func TestPackagingJob_RunOnce_NumbersConvertedCopiesAndChecksRules(t *testing.T) {
	r := newPJRig(t)
	r.p.Rules = []byte(`{"entries":[{"source":"deliverable:tech","format":"pdf_a","folder":"Part A","file_name":"{client_reference}-{n}"},` +
		`{"source":"deliverable:price","format":"pdf"}],"max_file_bytes":4,"max_package_bytes":4,` +
		`"required_forms":[{"form_key":"f1","title":"Form 1","source":"deliverable:missing"},{"form_key":"f2","title":"Form 2","source":"deliverable:price"}]}`)
	done, err := r.run(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, done)
	require.Len(t, r.convCalls, 2)
	assert.Equal(t, "input.xlsx", r.convCalls[1].name)
	assert.Equal(t, commercial.FormatPDF, r.convCalls[1].format)
	a := r.assembled[0]
	assert.Equal(t, map[string]bool{commercial.ConvertedKey(r.p.TenantID, r.p.ID, 1): true, commercial.ConvertedKey(r.p.TenantID, r.p.ID, 2): true},
		map[string]bool{a.Manifest[0].ConvertedKey: true, a.Manifest[1].ConvertedKey: true})
	assert.Equal(t, "Part A/CL-1-1.pdf", a.Manifest[0].Path)

	failed := map[string]int{}
	for _, c := range a.Checks {
		if !c.Passed {
			failed[c.RuleKind]++
		}
	}
	assert.Equal(t, map[string]int{commercial.RuleFileSize: 2, commercial.RuleRequiredForm: 1, commercial.RulePackageSize: 1}, failed)
	assert.Equal(t, 4, a.Failed)
	assert.Equal(t, 4, r.entries[0].Payload["failed_check_count"])
}

func TestPackagingJob_RunOnce_ConversionRefusalLeavesTheFileOut(t *testing.T) {
	tests := []struct {
		err    error
		reason string
	}{
		{portcomm.ErrConversionTooLarge, "the file is larger than the conversion accepts"},
		{portcomm.ErrConversionTimeout, "the conversion ran past its time limit"},
		{portcomm.ErrConversionInvalid, "the converted file failed its PDF/A validation"},
		{fmt.Errorf("converter said no: %w", portcomm.ErrConversionFailed), "the file could not be converted"},
	}
	for _, tt := range tests {
		t.Run(tt.reason, func(t *testing.T) {
			r := newPJRig(t)
			r.convErr = tt.err
			done, err := r.run(context.Background())
			require.NoError(t, err)
			assert.Equal(t, 1, done)
			a := r.assembled[0]
			require.Len(t, a.Manifest, 1)
			assert.Equal(t, "Price Schedule/price.xlsx", a.Manifest[0].Path)
			assert.Equal(t, 1, a.Failed)
			require.Len(t, a.Checks, 1)
			assert.Equal(t, commercial.Check{RuleKind: commercial.RuleFormat, Path: "Technical Offer/Technical Offer.pdf", Reason: tt.reason}, a.Checks[0])
			assert.Equal(t, map[string]string{"Price Schedule/price.xlsx": pjNativePlain}, r.archive(t, a.ObjectKey))
			assert.NotContains(t, r.objects.objs, commercial.ConvertedKey(r.p.TenantID, r.p.ID, 1))
		})
	}
}

func TestPackagingJob_RunOnce_AttemptFailures(t *testing.T) {
	tamper := func(r *pjRig) {
		raw := bytes.Clone(r.sealedRaw)
		raw[0] ^= 1
		r.sealedRaw = raw
	}
	tests := []struct {
		name      string
		attempts  int
		setup     func(r *pjRig)
		reason    string
		transient bool
		giveUp    bool
	}{
		{name: "source hash differs", setup: func(r *pjRig) { r.art.SealedHash = pkgHex([]byte("other")) }, reason: commercial.FailSourceUnread, giveUp: true},
		{name: "native hash differs", setup: func(r *pjRig) { r.native.ContentHash = pkgHex([]byte("other")) }, reason: commercial.FailSourceUnread, giveUp: true},
		{name: "sealed object missing", setup: func(r *pjRig) { r.sealedErr = port.ErrObjectMissing }, reason: commercial.FailSourceUnread, giveUp: true},
		{name: "native object missing", setup: func(r *pjRig) { r.nativeErr = port.ErrObjectMissing }, reason: commercial.FailSourceUnread, giveUp: true},
		{name: "sealed object tampered", setup: tamper, reason: commercial.FailSourceUnread, giveUp: true},
		{name: "native object tampered", setup: func(r *pjRig) { r.nativeRaw = bytes.Clone(r.nativeRaw); r.nativeRaw[0] ^= 1 },
			reason: commercial.FailSourceUnread, giveUp: true},
		{name: "a file the scan blocked since the request", setup: func(r *pjRig) { r.unclean = []string{"infected"} },
			reason: commercial.FailSourceUnread, giveUp: true},
		{name: "scan states unreadable", setup: func(r *pjRig) { r.uncleanErr = io.ErrClosedPipe }, reason: commercial.FailObjectStore, transient: true},
		{name: "artifact not a sealed artifact of the tender", setup: func(r *pjRig) { r.dropArtifact = true }, reason: commercial.FailSourceUnread, giveUp: true},
		{name: "native not an approved version", setup: func(r *pjRig) { r.dropNative = true }, reason: commercial.FailSourceUnread, giveUp: true},
		{name: "archive over the limit", setup: func(r *pjRig) { r.job.d.MaxBytes = 1 }, reason: commercial.FailLimitExceeded, giveUp: true},
		{name: "store down, first attempt", setup: func(r *pjRig) { r.sealedErr = io.ErrClosedPipe }, reason: commercial.FailObjectStore, transient: true},
		{name: "store down, second attempt", attempts: 1, setup: func(r *pjRig) { r.sealedErr = io.ErrClosedPipe }, reason: commercial.FailObjectStore, transient: true},
		{name: "store down, third attempt gives up", attempts: 2, setup: func(r *pjRig) { r.sealedErr = io.ErrClosedPipe }, reason: commercial.FailObjectStore,
			transient: true, giveUp: true},
		{name: "native store down", setup: func(r *pjRig) { r.nativeErr = io.ErrClosedPipe }, reason: commercial.FailObjectStore, transient: true},
		{name: "native read breaks", setup: func(r *pjRig) {
			r.nativeBody = func() io.ReadCloser { return io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)) }
		}, reason: commercial.FailObjectStore, transient: true},
		{name: "data key unusable", setup: func(r *pjRig) { r.crypto.nilKey = true }, reason: commercial.FailObjectStore, transient: true},
		{name: "key service unwrap fails", setup: func(r *pjRig) { r.crypto.unwrapErr = io.ErrNoProgress }, reason: commercial.FailObjectStore, transient: true},
		{name: "key service issues no data key", setup: func(r *pjRig) { r.crypto.dataErr = io.ErrNoProgress }, reason: commercial.FailObjectStore, transient: true},
		{name: "bucket refuses the archive", setup: func(r *pjRig) { r.objects.putErr = io.ErrClosedPipe }, reason: commercial.FailObjectStore, transient: true},
		{name: "converter unavailable", setup: func(r *pjRig) { r.convErr = portcomm.ErrConverterUnavailable }, reason: commercial.FailConverter, transient: true},
		{name: "converter unavailable, third attempt", attempts: 2, setup: func(r *pjRig) { r.convErr = portcomm.ErrConverterUnavailable },
			reason: commercial.FailConverter, transient: true, giveUp: true},
		{name: "bucket keeps the key occupied", setup: func(r *pjRig) {
			r.objects.objs[commercial.ConvertedKey(r.p.TenantID, r.p.ID, 1)] = &pkgObject{version: "old"}
			r.objects.stuck = true
		}, reason: commercial.FailObjectStore, transient: true},
		{name: "head of the occupying object fails", setup: func(r *pjRig) {
			r.objects.objs[commercial.ConvertedKey(r.p.TenantID, r.p.ID, 1)] = &pkgObject{version: "old"}
			r.objects.headErr = io.ErrClosedPipe
		}, reason: commercial.FailObjectStore, transient: true},
		{name: "delete of the occupying object fails", setup: func(r *pjRig) {
			r.objects.objs[commercial.ConvertedKey(r.p.TenantID, r.p.ID, 1)] = &pkgObject{version: "old"}
			r.objects.deleteEr = io.ErrClosedPipe
		}, reason: commercial.FailObjectStore, transient: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newPJRig(t)
			r.p.Attempts = tt.attempts
			tt.setup(r)
			done, err := r.run(context.Background())
			assert.Zero(t, done)
			var f *packageFailure
			if tt.transient {
				require.ErrorAs(t, err, &f)
				assert.Equal(t, tt.reason, f.reason)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, r.fails, 1)
			assert.Equal(t, pjFail{next: pjNow.Add(time.Minute << tt.attempts), giveUp: tt.giveUp, reason: tt.reason}, r.fails[0])
			assert.Empty(t, r.assembled)
			assert.Empty(t, r.entries)
			require.Len(t, r.log.lines, 1)
			assert.Equal(t, "warn", r.log.lines[0].level)
			assert.Equal(t, tt.reason, r.log.lines[0].fields["reason"])
			assert.Equal(t, tt.transient, r.log.lines[0].fields["transient"])
			assert.Equal(t, r.p.ID.String(), r.log.lines[0].fields["package_id"])
			assert.Equal(t, packagingJob, r.log.lines[0].fields["cronjob"])
		})
	}
}

func TestPackagingJob_RunOnce_CountsATamperedSourceOnce(t *testing.T) {
	t.Run("a tampered sealed object is counted once", func(t *testing.T) {
		r := newPJRig(t)
		raw := bytes.Clone(r.sealedRaw)
		raw[0] ^= 1
		r.sealedRaw = raw
		m := mocks.NewMockMetrics(gomock.NewController(t))
		m.EXPECT().DecryptFailure("tampered").Times(1)
		r.job.d.Metrics = m
		_, _ = r.run(context.Background())
		require.Len(t, r.fails, 1)
	})
	t.Run("clean sources count nothing", func(t *testing.T) {
		r := newPJRig(t)
		r.job.d.Metrics = mocks.NewMockMetrics(gomock.NewController(t))
		done, err := r.run(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 1, done)
	})
}

func TestPackagingJob_RunOnce_ClosesTheDataKeyOfASealedSource(t *testing.T) {
	for _, tampered := range []bool{false, true} {
		r := newPJRig(t)
		if tampered {
			raw := bytes.Clone(r.sealedRaw)
			raw[0] ^= 1
			r.sealedRaw = raw
		}
		var handed []*libenv.DataKey
		r.job.d.RecordKeys = pkgHanded{RecordKeys: r.job.d.RecordKeys, handed: &handed}
		_, _ = r.run(context.Background())
		require.NotEmpty(t, handed, "tampered=%v", tampered)
		for _, key := range handed {
			assert.True(t, datakey.Closed(key), "tampered=%v", tampered)
		}
	}
}

func TestPackagingJob_RunOnce_RetriesAnOccupiedKey(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(r *pjRig, key string)
		wantDeleted []string
	}{
		{name: "an object of an earlier attempt is replaced", setup: func(r *pjRig, key string) {
			r.objects.objs[key] = &pkgObject{data: []byte("stale"), version: "old-1"}
		}, wantDeleted: []string{"old-1"}},
		{name: "the object is gone when it is deleted", setup: func(r *pjRig, key string) {
			r.objects.objs[key] = &pkgObject{data: []byte("stale"), version: "old-1"}
			r.objects.deleteRaces = true
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newPJRig(t)
			key := commercial.ArchiveKey(r.p.TenantID, r.p.ID)
			tt.setup(r, key)
			done, err := r.run(context.Background())
			require.NoError(t, err)
			assert.Equal(t, 1, done)
			assert.Equal(t, tt.wantDeleted, r.objects.deleted)
			assert.Len(t, r.archive(t, key), 2)
		})
	}
}

func TestPackagingJob_RunOnce_HeadFindsTheOccupantGone(t *testing.T) {
	r := newPJRig(t)
	key := commercial.ArchiveKey(r.p.TenantID, r.p.ID)
	r.objects.objs[key] = &pkgObject{data: []byte("stale"), version: "old-1"}
	r.objects.headErr = port.ErrObjectMissing
	_, err := r.run(context.Background())
	var f *packageFailure
	require.ErrorAs(t, err, &f)
	assert.Equal(t, commercial.FailObjectStore, f.reason, "the second put finds the key still taken")
	assert.Empty(t, r.objects.deleted)
}

func TestPackagingJob_RunOnce_NoFailureRecordedFor(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(r *pjRig)
		wantIs error
	}{
		{name: "claim fails", setup: func(r *pjRig) { r.claimErr = io.ErrClosedPipe }, wantIs: io.ErrClosedPipe},
		{name: "package read fails", setup: func(r *pjRig) { r.pkgErr = io.ErrNoProgress }, wantIs: io.ErrNoProgress},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newPJRig(t)
			tt.setup(r)
			done, err := r.run(context.Background())
			require.Error(t, err)
			if tt.wantIs != nil {
				require.ErrorIs(t, err, tt.wantIs)
			}
			assert.Zero(t, done)
			assert.Empty(t, r.fails)
			assert.Empty(t, r.assembled)
		})
	}
}

// A failure that no step names, such as a full temporary disk, backs off and ends the package on the third attempt, so
// the converted copies are never left behind (§7.4.26 step 9).
func TestPackagingJob_RunOnce_AnUnnamedFailureIsATransientAttempt(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(r *pjRig)
		wantIs error
	}{
		{name: "sources read fails", setup: func(r *pjRig) { r.sourcesErr = io.ErrNoProgress }, wantIs: io.ErrNoProgress},
		{name: "profile read fails", setup: func(r *pjRig) { r.profErr = io.ErrShortWrite }, wantIs: io.ErrShortWrite},
		{name: "client reference read fails", setup: func(r *pjRig) { r.clientErr = io.ErrShortBuffer }, wantIs: io.ErrShortBuffer},
		{name: "rules stored with the package do not parse", setup: func(r *pjRig) { r.p.Rules = []byte(`{"bogus":1}`) }},
		{name: "temporary directory missing", setup: func(r *pjRig) { r.job.d.TempDir = filepath.Join(r.job.d.TempDir, "absent") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newPJRig(t)
			tt.setup(r)

			done, err := r.run(context.Background())

			require.Error(t, err)
			if tt.wantIs != nil {
				require.ErrorIs(t, err, tt.wantIs)
			}
			assert.Zero(t, done)
			require.Len(t, r.fails, 1)
			assert.False(t, r.fails[0].giveUp)
			assert.Equal(t, commercial.FailObjectStore, r.fails[0].reason)
			assert.NotContains(t, r.objects.objs, commercial.ConvertedKey(r.p.TenantID, r.p.ID, 1))
		})
	}
}

func TestPackagingJob_RunOnce_Skips(t *testing.T) {
	t.Run("package no longer assembling", func(t *testing.T) {
		r := newPJRig(t)
		r.p.State = commercial.PackageSuperseded
		done, err := r.run(context.Background())
		require.NoError(t, err)
		assert.Zero(t, done)
		assert.Zero(t, r.sourcesCalls)
		assert.Empty(t, r.fails)
	})
	t.Run("nothing due", func(t *testing.T) {
		r := newPJRig(t)
		empty := commercialmocks.NewMockPackageStore(gomock.NewController(t))
		empty.EXPECT().Claim(gomock.Any(), gomock.Any(), 1).Return(nil, nil)
		r.job.d.Store = empty
		done, err := r.run(context.Background())
		require.NoError(t, err)
		assert.Zero(t, done)
	})
	t.Run("run cancelled while a peer fails is left for the next claim", func(t *testing.T) {
		r := newPJRig(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r.sealedErr, r.onSealed = io.ErrClosedPipe, cancel
		done, err := r.run(ctx)
		assert.Zero(t, done)
		var f *packageFailure
		require.ErrorAs(t, err, &f)
		assert.Empty(t, r.fails)
	})
}

func TestPackagingJob_RunOnce_RecordsOnlyWhatIsStillAssembling(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(r *pjRig)
		wantDone int
		wantIs   error
	}{
		{name: "superseded while the job worked", setup: func(r *pjRig) { r.recorded = false }},
		{name: "record fails", setup: func(r *pjRig) { r.recordErr = io.ErrClosedPipe }, wantIs: io.ErrClosedPipe},
		{name: "evidence fails", setup: func(r *pjRig) { r.evErr = io.ErrShortWrite }, wantIs: io.ErrShortWrite},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newPJRig(t)
			tt.setup(r)
			done, err := r.run(context.Background())
			assert.Equal(t, tt.wantDone, done)
			if tt.wantIs != nil {
				require.ErrorIs(t, err, tt.wantIs)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, r.assembled, 1, "the record was tried once")
			assert.Empty(t, r.entries, "no evidence is appended for a package that did not move")
		})
	}
}

func TestPackagingJob_RunOnce_DeletesTheObjectsOfAPackageSupersededWhileItWorked(t *testing.T) {
	archive := func(r *pjRig) string { return commercial.ArchiveKey(r.p.TenantID, r.p.ID) }
	converted := func(r *pjRig) string { return commercial.ConvertedKey(r.p.TenantID, r.p.ID, 1) }
	t.Run("both objects deleted", func(t *testing.T) {
		r := newPJRig(t)
		r.recorded = false
		_, err := r.run(context.Background())
		require.NoError(t, err)
		assert.NotContains(t, r.objects.objs, archive(r))
		assert.NotContains(t, r.objects.objs, converted(r))
		assert.Empty(t, r.log.lines)
	})
	t.Run("a delete that fails is logged and the run ends without error", func(t *testing.T) {
		r := newPJRig(t)
		r.recorded = false
		r.objects.deleteEr = io.ErrUnexpectedEOF
		_, err := r.run(context.Background())
		require.NoError(t, err)
		require.Len(t, r.log.lines, 2, "one line per object left behind")
		assert.Equal(t, "warn", r.log.lines[0].level)
	})
	t.Run("a package that moved keeps its objects", func(t *testing.T) {
		r := newPJRig(t)
		_, err := r.run(context.Background())
		require.NoError(t, err)
		assert.Contains(t, r.objects.objs, archive(r))
		assert.Contains(t, r.objects.objs, converted(r))
	})
}

func TestPackagingJob_RunOnce_DeletesTheObjectsOfAFailedAttempt(t *testing.T) {
	converted := func(r *pjRig) string { return commercial.ConvertedKey(r.p.TenantID, r.p.ID, 1) }
	// breakSecondRead serves the native file whole to the first read and breaks the second, which the archive step makes after
	// the artifact's converted copy is stored.
	breakSecondRead := func(r *pjRig) {
		reads := 0
		r.nativeBody = func() io.ReadCloser {
			reads++
			if reads == 1 {
				return io.NopCloser(bytes.NewReader(r.nativeRaw))
			}
			return io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
		}
	}
	t.Run("a terminal failure deletes the converted copy", func(t *testing.T) {
		r := newPJRig(t)
		r.job.d.MaxBytes = 1
		_, err := r.run(context.Background())
		require.NoError(t, err)
		require.Len(t, r.fails, 1)
		assert.True(t, r.fails[0].giveUp)
		assert.NotContains(t, r.objects.objs, converted(r), "no row names the copy, so the Tender's purge could not find it (LLD §7.4.26 step 11)")
		assert.Len(t, r.objects.deleted, 1)
	})
	t.Run("a transient failure deletes it too, because the retry converts again", func(t *testing.T) {
		r := newPJRig(t)
		breakSecondRead(r)
		_, err := r.run(context.Background())
		var f *packageFailure
		require.ErrorAs(t, err, &f)
		require.Len(t, r.fails, 1)
		assert.False(t, r.fails[0].giveUp)
		assert.NotContains(t, r.objects.objs, converted(r))
	})
	t.Run("a failure that stored nothing deletes nothing", func(t *testing.T) {
		r := newPJRig(t)
		r.art.SealedHash = pkgHex([]byte("other"))
		_, err := r.run(context.Background())
		require.NoError(t, err)
		assert.Empty(t, r.objects.deleted)
	})
	t.Run("a delete that fails is logged after the failure and the run still ends as the failure says", func(t *testing.T) {
		r := newPJRig(t)
		r.job.d.MaxBytes = 1
		r.objects.deleteEr = io.ErrUnexpectedEOF
		_, err := r.run(context.Background())
		require.NoError(t, err)
		require.Len(t, r.log.lines, 2)
		assert.Equal(t, "package attempt failed", r.log.lines[0].msg)
		assert.Equal(t, converted(r), r.log.lines[1].fields["key"])
	})
}

// pjRerunTx runs a transaction function twice, as the transactor does after a deadlock, and calls between after the first
// run that reached RecordAssembled.
type pjRerunTx struct {
	r *pjRig
}

func (x pjRerunTx) RunInTenantTx(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
	if err := fn(ctx); err != nil {
		return err
	}
	if len(x.r.assembled) > 0 {
		x.r.recorded = false
	}
	return fn(ctx)
}

func (pjRerunTx) RunInTx(context.Context, func(context.Context) error) error { return nil }

func (pjRerunTx) RunSerializable(context.Context, func(context.Context) error) error { return nil }

func TestPackagingJob_RunOnce_ARerunThatFindsThePackageSupersededDiscardsItsObjects(t *testing.T) {
	r := newPJRig(t)
	r.job.d.Tx = pjRerunTx{r: r}

	done, err := r.run(context.Background())

	require.NoError(t, err)
	assert.Zero(t, done, "the re-run found the package superseded, so nothing moved")
	assert.NotContains(t, r.objects.objs, commercial.ArchiveKey(r.p.TenantID, r.p.ID), "the objects of a package that did not move are deleted")
	assert.NotContains(t, r.objects.objs, commercial.ConvertedKey(r.p.TenantID, r.p.ID, 1))
}

func TestPackagingJob_RunOnce_FailureWrite(t *testing.T) {
	t.Run("recording the failure fails", func(t *testing.T) {
		r := newPJRig(t)
		r.art.SealedHash = pkgHex([]byte("other"))
		r.attemptErr = io.ErrClosedPipe
		_, err := r.run(context.Background())
		require.ErrorIs(t, err, io.ErrClosedPipe)
		assert.Empty(t, r.log.lines)
	})
	t.Run("no logger", func(t *testing.T) {
		r := newPJRig(t)
		r.job.d.Log = nil
		r.art.SealedHash = pkgHex([]byte("other"))
		done, err := r.run(context.Background())
		require.NoError(t, err)
		assert.Zero(t, done)
		require.Len(t, r.fails, 1)
	})
	t.Run("final state of a give-up is logged", func(t *testing.T) {
		r := newPJRig(t)
		r.attemptState = commercial.PackageFailed
		r.art.SealedHash = pkgHex([]byte("other"))
		_, err := r.run(context.Background())
		require.NoError(t, err)
		require.Len(t, r.log.lines, 1)
		assert.Equal(t, commercial.PackageFailed, r.log.lines[0].fields["state"])
	})
}

func TestPackagingJob_PackageFailure(t *testing.T) {
	cause := errors.New("cause")
	f := transient("r", cause)
	assert.Equal(t, "r: cause", f.Error())
	assert.ErrorIs(t, f, cause)
	assert.False(t, terminal("r", cause).transient)
	_, ok := errcode.As(f)
	assert.False(t, ok)
}

func TestPackagingJob_IndexOf(t *testing.T) {
	list := []int{4, 5, 6}
	assert.Equal(t, 1, indexOf(list, func(v int) bool { return v == 5 }))
	assert.Equal(t, -1, indexOf(list, func(v int) bool { return v == 9 }))
	assert.Equal(t, -1, indexOf([]int(nil), func(int) bool { return true }))
}

func TestPackagingJob_ArchiveListsPathsInManifestOrder(t *testing.T) {
	r := newPJRig(t)
	_, err := r.run(context.Background())
	require.NoError(t, err)
	paths := make([]string, 0, 2)
	for _, m := range r.assembled[0].Manifest {
		paths = append(paths, m.Path)
	}
	assert.Equal(t, []string{"Technical Offer/Technical Offer.pdf", "Price Schedule/price.xlsx"}, paths, "artifacts first, then native files")
}
