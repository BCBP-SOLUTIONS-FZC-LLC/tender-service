package documents

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"hash/crc32"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

func TestArchivesCountATamperedObjectOnce(t *testing.T) {
	var zipped bytes.Buffer
	zw := zip.NewWriter(&zipped)
	w, err := zw.Create("a.txt")
	require.NoError(t, err)
	_, err = w.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	wrapped, objectVersion := "wrapped", "v1"
	v := documents.Version{ID: uuid.New(), TenantID: uuid.New(), ObjectKey: "tenants/x/archive.zip", ObjectVersionID: &objectVersion,
		WrappedDataKey: &wrapped, SizeBytes: int64(zipped.Len())}
	for _, tamper := range []bool{true, false} {
		t.Run(map[bool]string{true: "a tampered archive is counted once", false: "a clean archive counts nothing"}[tamper], func(t *testing.T) {
			key := datakey.New(t)
			sealed, err := envelope.SealAll(key, zipped.Bytes())
			require.NoError(t, err)
			ctrl := gomock.NewController(t)
			body := bytes.Clone(sealed)
			m := mocks.NewMockMetrics(ctrl)
			if tamper {
				body[len(body)-1] ^= 1
				m.EXPECT().DecryptFailure("tampered").Times(1)
			}
			keys, objects := mocks.NewMockKeyService(ctrl), mocks.NewMockObjectStore(ctrl)
			keys.EXPECT().UnwrapDataKey(gomock.Any(), v.TenantID, versionTable, gomock.Any(), wrapped).Return(key, nil)
			objects.EXPECT().GetRange(gomock.Any(), v.ObjectKey, objectVersion, gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, _, _ string, off, n int64) ([]byte, error) {
					return body[off:min(off+n, int64(len(body)))], nil
				}).AnyTimes()
			a := NewArchives(ArchiveConfig{}, nil, nil, &Documents{keys: keys, objects: objects}, nil, nil).WithMetrics(m)

			zr, opened, err := a.open(context.Background(), v)

			if tamper {
				require.ErrorIs(t, err, envelope.ErrTampered)
				assert.True(t, datakey.Closed(key), "a refused archive keeps no key")
				return
			}
			require.NoError(t, err)
			defer opened.Close()
			rc, err := zr.File[0].Open()
			require.NoError(t, err)
			_, err = io.ReadAll(rc)
			require.NoError(t, err)
		})
	}
}

// expansionOf runs process over the zipped bytes, failing the object read of the first part with readErr when it is set.
func expansionOf(t *testing.T, zipped []byte, readErr error, quarantined string) error {
	t.Helper()
	ctrl := gomock.NewController(t)
	key := datakey.New(t)
	sealed, err := envelope.SealAll(key, zipped)
	require.NoError(t, err)
	tender, wrapped, objectVersion := uuid.New(), "wrapped", "v1"
	v := documents.Version{ID: uuid.New(), TenantID: uuid.New(), TenderID: &tender, ObjectKey: "tenants/x/archive.zip",
		ObjectVersionID: &objectVersion, WrappedDataKey: &wrapped, SizeBytes: int64(len(zipped))}
	store, profiles := docmocks.NewMockArchiveStore(ctrl), mocks.NewMockProfileSource(ctrl)
	keys, objects, tx := mocks.NewMockKeyService(ctrl), mocks.NewMockObjectStore(ctrl), mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys.EXPECT().UnwrapDataKey(gomock.Any(), v.TenantID, versionTable, gomock.Any(), wrapped).Return(key, nil)
	objects.EXPECT().GetRange(gomock.Any(), v.ObjectKey, objectVersion, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ string, off, n int64) ([]byte, error) {
			if off == 0 && readErr != nil {
				return nil, readErr
			}
			return sealed[off:min(off+n, int64(len(sealed)))], nil
		}).AnyTimes()
	objects.EXPECT().StartUpload(gomock.Any(), gomock.Any(), gomock.Any()).Return("upload", nil).AnyTimes()
	objects.EXPECT().UploadPart(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	objects.EXPECT().CompleteUpload(gomock.Any(), gomock.Any(), gomock.Any()).Return("v1", nil).AnyTimes()
	profiles.EXPECT().Latest(gomock.Any(), v.TenantID).Return(profile.Profile{}, nil)
	store.EXPECT().EntryRecorded(gomock.Any(), v.TenantID, v.ID, gomock.Any(), gomock.Any()).Return(false, nil)
	if quarantined != "" {
		store.EXPECT().QuarantineArchive(gomock.Any(), v.TenantID, v.ID, quarantined).Return(nil)
	}
	docs := &Documents{keys: keys, objects: objects, profiles: profiles, newID: uuid.New}
	cfg := ArchiveConfig{MaxEntries: 10, MaxExpandedBytes: 4 * envelope.PartSize, MaxRatio: 100}
	err = NewArchives(cfg, tx, store, docs, nil, nil).process(context.Background(), v)
	assert.True(t, datakey.Closed(key), "the expansion closes the archive's data key on every path")
	return err
}

func TestArchivesAStorageFailureWhileAnEntryInflatesIsNotAnUnreadableArchive(t *testing.T) {
	var zipped bytes.Buffer
	zw := zip.NewWriter(&zipped)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: "a.bin", Method: zip.Store})
	require.NoError(t, err)
	// The entry starts in the first part and the central directory sits in the second, so opening reads only the second.
	_, err = w.Write(make([]byte, envelope.PartSize+1<<17))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	for name, cause := range map[string]error{
		"the store is down":           assert.AnError,
		"the store's body is cut":     fmt.Errorf("get range: %w", io.ErrUnexpectedEOF),
		"the pass is out of its time": context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, expansionOf(t, zipped.Bytes(), cause, ""), cause, "the pass counts an attempt and backs off (§7.2.3 step 8)")
		})
	}
}

func TestArchivesAnEntryShorterThanItDeclaresIsUnreadable(t *testing.T) {
	var zipped bytes.Buffer
	zw := zip.NewWriter(&zipped)
	body := []byte("short")
	w, err := zw.CreateRaw(&zip.FileHeader{Name: "a.txt", Method: zip.Store, CRC32: crc32.ChecksumIEEE(body),
		CompressedSize64: uint64(len(body)), UncompressedSize64: uint64(len(body)) + 5})
	require.NoError(t, err)
	_, err = w.Write(body)
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	assert.NoError(t, expansionOf(t, zipped.Bytes(), nil, documents.ArchiveUnreadable))
}

func TestArchivesRunTheStageTriggerCheckAfterABatchCommits(t *testing.T) {
	ctrl := gomock.NewController(t)
	tender := uuid.New()
	archive := documents.Version{ID: uuid.New(), TenantID: uuid.New(), TenderID: &tender}
	staged := documents.Version{ID: uuid.New(), TenantID: archive.TenantID, TenderID: &tender, Role: "drawings"}
	tx, gate := mocks.NewMockTransactor(ctrl), lifecyclemocks.NewMockTenderAccess(ctrl)
	store, log := docmocks.NewMockStore(ctrl), mocks.NewMockEvidenceLog(ctrl)
	triggers := lifecyclemocks.NewMockStageTriggers(ctrl)
	committed := false
	tx.EXPECT().RunInTenantTx(gomock.Any(), archive.TenantID, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
			committed = false
			err := fn(ctx)
			committed = err == nil
			return err
		}).Times(2)
	gate.EXPECT().Lock(gomock.Any(), archive.TenantID, tender).Return(lifecycle.Tender{ID: tender, TenantID: archive.TenantID, State: lifecycle.StateReceived}, nil).Times(2)
	gate.EXPECT().Holders(gomock.Any(), gomock.Any(), uuid.Nil).Return(nil)
	store.EXPECT().LiveOriginal(gomock.Any(), archive.TenantID, tender, gomock.Any()).Return(documents.Version{}, documents.ErrNotFound)
	store.EXPECT().Insert(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, v documents.Version) (documents.Version, bool, error) {
		return v, true, nil
	})
	log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)
	triggers.EXPECT().DocumentRole(gomock.Any(), archive.TenantID, tender, staged.ID, "drawings").Do(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string) {
			assert.True(t, committed, "the check runs after the batch commits (§7.1.34 step 2)")
		})
	docs := &Documents{tenders: gate, store: store, evidence: log, now: time.Now, newID: uuid.New}
	docs.WithStageTriggers(triggers)

	require.NoError(t, NewArchives(ArchiveConfig{}, tx, nil, docs, nil, nil).flush(context.Background(), archive, []documents.Version{staged}))
}

func TestArchivesCountEachExpansionByItsResult(t *testing.T) {
	var zipped bytes.Buffer
	zw := zip.NewWriter(&zipped)
	_, err := zw.Create("docs/")
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	tender, wrapped, objectVersion := uuid.New(), "wrapped", "v1"
	v := documents.Version{ID: uuid.New(), TenantID: uuid.New(), TenderID: &tender, ObjectKey: "tenants/x/archive.zip",
		ObjectVersionID: &objectVersion, WrappedDataKey: &wrapped, SizeBytes: int64(zipped.Len())}
	tests := []struct {
		name  string
		cfg   ArchiveConfig
		run   func(a *Archives) error
		setup func(store *docmocks.MockArchiveStore, failures *lifecyclemocks.MockFailureRecorder, profiles *mocks.MockProfileSource)
		want  string
	}{
		{name: "an expanded archive", cfg: ArchiveConfig{MaxEntries: 10, MaxExpandedBytes: 1000, MaxRatio: 100},
			run: func(a *Archives) error { return a.process(context.Background(), v) }, want: "archive/done",
			setup: func(store *docmocks.MockArchiveStore, _ *lifecyclemocks.MockFailureRecorder, profiles *mocks.MockProfileSource) {
				profiles.EXPECT().Latest(gomock.Any(), v.TenantID).Return(profile.Profile{}, nil)
				store.EXPECT().FinishArchive(gomock.Any(), v.TenantID, v.ID).Return(nil)
			}},
		{name: "an archive refused for its limits is counted by the reason", cfg: ArchiveConfig{MaxEntries: 0},
			run: func(a *Archives) error { return a.process(context.Background(), v) }, want: "archive/" + documents.ArchiveTooManyFiles,
			setup: func(store *docmocks.MockArchiveStore, _ *lifecyclemocks.MockFailureRecorder, _ *mocks.MockProfileSource) {
				store.EXPECT().QuarantineArchive(gomock.Any(), v.TenantID, v.ID, documents.ArchiveTooManyFiles).Return(nil)
			}},
		{name: "an archive that fails at its bound", cfg: ArchiveConfig{Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 3}},
			run: func(a *Archives) error {
				_, err := a.fail(context.Background(), v, assert.AnError)
				assert.ErrorIs(t, err, assert.AnError, "the failure is still the job's error")
				return nil
			}, want: "archive/" + documents.ArchiveFailed,
			setup: func(store *docmocks.MockArchiveStore, failures *lifecyclemocks.MockFailureRecorder, _ *mocks.MockProfileSource) {
				store.EXPECT().FailArchive(gomock.Any(), v.TenantID, v.ID, gomock.Any()).Return(3, nil)
				failures.EXPECT().Record(gomock.Any(), gomock.Any()).Return(nil)
				store.EXPECT().QuarantineArchive(gomock.Any(), v.TenantID, v.ID, documents.ArchiveFailed).Return(nil)
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store, failures, profiles := docmocks.NewMockArchiveStore(ctrl), lifecyclemocks.NewMockFailureRecorder(ctrl), mocks.NewMockProfileSource(ctrl)
			keys, objects, tx := mocks.NewMockKeyService(ctrl), mocks.NewMockObjectStore(ctrl), mocks.NewMockTransactor(ctrl)
			tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
			key := datakey.New(t)
			sealed, err := envelope.SealAll(key, zipped.Bytes())
			require.NoError(t, err)
			keys.EXPECT().UnwrapDataKey(gomock.Any(), v.TenantID, versionTable, gomock.Any(), wrapped).Return(key, nil).AnyTimes()
			objects.EXPECT().GetRange(gomock.Any(), v.ObjectKey, objectVersion, gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, _, _ string, off, n int64) ([]byte, error) {
					return sealed[off:min(off+n, int64(len(sealed)))], nil
				}).AnyTimes()
			tt.setup(store, failures, profiles)
			m := &metricCalls{}
			a := NewArchives(tt.cfg, tx, store, &Documents{keys: keys, objects: objects, profiles: profiles}, failures, nil).WithMetrics(m)

			require.NoError(t, tt.run(a))

			assert.Equal(t, []string{tt.want}, m.calls)
		})
	}
}

func TestArchivesReportTheirItemResults(t *testing.T) {
	tender, wrapped, objectVersion := uuid.New(), "vault:v1:k", "v1"
	pending, expanded := "pending", "done"
	archive := func(state *string) documents.Version {
		return documents.Version{ID: uuid.New(), TenantID: uuid.New(), TenderID: &tender, ArchiveExpansion: state,
			WrappedDataKey: &wrapped, ObjectVersionID: &objectVersion, ScanState: documents.ScanClean}
	}
	infected := archive(&pending)
	infected.ScanState = documents.ScanInfected
	type rig struct {
		store    *docmocks.MockArchiveStore
		keys     *mocks.MockKeyService
		failures *lifecyclemocks.MockFailureRecorder
	}
	unwrap := func(r rig, err error) {
		r.keys.EXPECT().UnwrapDataKey(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, err)
	}
	tests := []struct {
		name   string
		v      documents.Version
		getErr error
		setup  func(r rig)
		done   int
		result string
	}{
		{"an archive already expanded is skipped", archive(&expanded), nil, func(rig) {}, 0, port.ItemSkipped},
		{"an archive the scan closed is not unpacked", infected, nil, func(rig) {}, 0, port.ItemSkipped},
		{"a failed read is retry", documents.Version{}, assert.AnError, func(rig) {}, 0, port.ItemRetry},
		{"a failure under its bound is retry", archive(&pending), nil, func(r rig) {
			unwrap(r, assert.AnError)
			r.store.EXPECT().FailArchive(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(1, nil)
		}, 0, port.ItemRetry},
		{"a failure that cannot be counted is retry", archive(&pending), nil, func(r rig) {
			unwrap(r, assert.AnError)
			r.store.EXPECT().FailArchive(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(3, nil)
			r.failures.EXPECT().Record(gomock.Any(), gomock.Any()).Return(assert.AnError)
		}, 0, port.ItemRetry},
		{"a failure at its bound is terminal", archive(&pending), nil, func(r rig) {
			unwrap(r, assert.AnError)
			r.store.EXPECT().FailArchive(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(3, nil)
			r.failures.EXPECT().Record(gomock.Any(), gomock.Any()).Return(nil)
			r.store.EXPECT().QuarantineArchive(gomock.Any(), gomock.Any(), gomock.Any(), documents.ArchiveFailed).Return(nil)
		}, 0, port.ItemTerminal},
		{"a refused archive is done", archive(&pending), nil, func(r rig) {
			unwrap(r, envelope.ErrTampered)
			r.store.EXPECT().QuarantineArchive(gomock.Any(), gomock.Any(), gomock.Any(), documents.ArchiveUnreadable).Return(nil)
		}, 1, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			r := rig{docmocks.NewMockArchiveStore(ctrl), mocks.NewMockKeyService(ctrl), lifecyclemocks.NewMockFailureRecorder(ctrl)}
			tx, log := mocks.NewMockTransactor(ctrl), mocks.NewMockLogger(ctrl)
			tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
			log.EXPECT().Error("archive expansion failed", gomock.Any()).AnyTimes()
			ref := portdoc.VersionRef{TenantID: uuid.New(), VersionID: uuid.New()}
			r.store.EXPECT().ClaimArchives(gomock.Any(), 1, time.Minute).Return([]portdoc.VersionRef{ref}, nil)
			r.store.EXPECT().Get(gomock.Any(), ref.TenantID, ref.VersionID).Return(tt.v, tt.getErr)
			tt.setup(r)
			cfg := ArchiveConfig{Lease: time.Minute, Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 3}}
			job := NewArchives(cfg, tx, r.store, &Documents{keys: r.keys}, r.failures, log)
			ctx, items := port.WithItemResults(context.Background())

			n, err := job.RunOnce(ctx)

			require.NoError(t, err)
			assert.Equal(t, tt.done, n, "only a finished archive counts as done")
			want := map[string]int{port.ItemSkipped: 0, port.ItemRetry: 0, port.ItemTerminal: 0}
			if tt.result != "" {
				want[tt.result] = 1
			}
			assert.Equal(t, want, items.Counts())
		})
	}
}
