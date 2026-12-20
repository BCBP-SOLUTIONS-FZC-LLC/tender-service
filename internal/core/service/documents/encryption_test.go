package documents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

// encryptionResults runs the job over one claimed version that the store returns as v, and gives the items it
// reported as skipped, retry or terminal.
func encryptionResults(t *testing.T, v documents.Version, getErr error, setup func(keys *mocks.MockKeyService, store *docmocks.MockEncryptionStore, failures *lifecyclemocks.MockFailureRecorder)) map[string]int {
	t.Helper()
	ctrl := gomock.NewController(t)
	store, tx, keys := docmocks.NewMockEncryptionStore(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockKeyService(ctrl)
	failures, log := lifecyclemocks.NewMockFailureRecorder(ctrl), mocks.NewMockLogger(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	log.EXPECT().Error("document encryption failed", gomock.Any()).AnyTimes()
	ref := portdoc.VersionRef{TenantID: uuid.New(), VersionID: uuid.New()}
	store.EXPECT().ClaimEncryptions(gomock.Any(), 10, time.Minute).Return([]portdoc.VersionRef{ref}, nil)
	store.EXPECT().Get(gomock.Any(), ref.TenantID, ref.VersionID).Return(v, getErr)
	if setup != nil {
		setup(keys, store, failures)
	}
	cfg := EncryptionConfig{Batch: 10, Lease: time.Minute, Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 3}}
	job := NewEncryption(cfg, tx, store, nil, nil, keys, nil, failures, log)
	ctx, items := port.WithItemResults(context.Background())

	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	return items.Counts()
}

func TestEncryptionReportsItsItemResults(t *testing.T) {
	with := func(result string) map[string]int {
		return map[string]int{port.ItemSkipped: 0, port.ItemRetry: 0, port.ItemTerminal: 0, result: 1}
	}
	purged := time.Now()
	unencrypted := documents.Version{ID: uuid.New(), TenantID: uuid.New()}
	failDataKey := func(keys *mocks.MockKeyService, _ *docmocks.MockEncryptionStore, _ *lifecyclemocks.MockFailureRecorder) {
		keys.EXPECT().DataKey(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, assert.AnError)
	}

	t.Run("a version that is gone is skipped", func(t *testing.T) {
		assert.Equal(t, with(port.ItemSkipped), encryptionResults(t, documents.Version{}, documents.ErrNotFound, nil))
	})
	t.Run("a purged version is skipped", func(t *testing.T) {
		assert.Equal(t, with(port.ItemSkipped), encryptionResults(t, documents.Version{PurgedAt: &purged}, nil, nil))
	})
	t.Run("a failed read is retry", func(t *testing.T) {
		assert.Equal(t, with(port.ItemRetry), encryptionResults(t, documents.Version{}, assert.AnError, nil))
	})
	t.Run("a failure under its bound is retry", func(t *testing.T) {
		assert.Equal(t, with(port.ItemRetry), encryptionResults(t, unencrypted, nil,
			func(keys *mocks.MockKeyService, store *docmocks.MockEncryptionStore, failures *lifecyclemocks.MockFailureRecorder) {
				failDataKey(keys, store, failures)
				store.EXPECT().FailEncryption(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(1, nil)
			}))
	})
	t.Run("a failure at its bound is terminal", func(t *testing.T) {
		assert.Equal(t, with(port.ItemTerminal), encryptionResults(t, unencrypted, nil,
			func(keys *mocks.MockKeyService, store *docmocks.MockEncryptionStore, failures *lifecyclemocks.MockFailureRecorder) {
				failDataKey(keys, store, failures)
				store.EXPECT().FailEncryption(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(3, nil)
				failures.EXPECT().Record(gomock.Any(), gomock.Any()).Return(nil)
			}))
	})
}

func TestEncryptionReportsABacklogForAFullBatch(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, tx := docmocks.NewMockEncryptionStore(ctrl), mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	store.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(documents.Version{}, documents.ErrNotFound).AnyTimes()
	job := NewEncryption(EncryptionConfig{Batch: 1, Lease: time.Minute}, tx, store, nil, nil, nil, nil, nil, mocks.NewMockLogger(ctrl))
	raised := 0
	ctx := port.WithBacklog(context.Background(), func() { raised++ })
	ref := portdoc.VersionRef{TenantID: uuid.New(), VersionID: uuid.New()}

	store.EXPECT().ClaimEncryptions(gomock.Any(), 1, time.Minute).Return([]portdoc.VersionRef{ref}, nil)
	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 1, raised, "a claim that returned its whole batch may leave due versions")

	store.EXPECT().ClaimEncryptions(gomock.Any(), 1, time.Minute).Return(nil, nil)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, raised, "a short claim leaves none")
}

func TestEncryptionFinishAnnouncesATenantLevelLibraryItemWithNoTender(t *testing.T) {
	purpose := func(p string) *string { return &p }
	tenant, tender := uuid.New(), uuid.New()
	wrapped := "vault:v1:k"
	version := func(p *string, tenderID *uuid.UUID, archive *string) documents.Version {
		return documents.Version{ID: uuid.New(), TenantID: tenant, TenderID: tenderID, TenantLevel: tenderID == nil, TenantPurpose: p,
			WrappedDataKey: &wrapped, ArchiveExpansion: archive, ObjectKey: "k"}
	}
	pending := "pending"
	libraryDup := version(purpose(documents.PurposeLibraryItem), nil, nil)
	tests := []struct {
		name       string
		done       documents.Version
		dup        *documents.Version
		wantEvents int
	}{
		{"a library_item version", version(purpose(documents.PurposeLibraryItem), nil, nil), nil, 1},
		{"a vendor_prequalification version", version(purpose(documents.PurposeVendorPrequalification), nil, nil), nil, 0},
		{"a library_item version and its duplicate", version(purpose(documents.PurposeLibraryItem), nil, nil), &libraryDup, 2},
		{"a version of a Tender", version(nil, &tender, nil), nil, 1},
		{"an archive of a Tender", version(nil, &tender, &pending), nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store, tx, out, tenders := docmocks.NewMockEncryptionStore(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockOutbox(ctrl), lifecyclemocks.NewMockTenderAccess(ctrl)
			tx.EXPECT().RunInTenantTx(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) })
			if tt.done.TenderID != nil {
				tenders.EXPECT().Lock(gomock.Any(), tenant, tender).Return(lifecycle.Tender{}, nil)
			}
			var dups []documents.Version
			if tt.dup != nil {
				dups = append(dups, *tt.dup)
			}
			store.EXPECT().CompleteEncryption(gomock.Any(), tenant, tt.done.ID, "up", "ov", 1).Return(tt.done, dups, nil)
			if tt.wantEvents > 0 {
				out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
					require.Len(t, evs, tt.wantEvents)
					for _, ev := range evs {
						assert.Equal(t, documents.EventDocumentVersionReceived, ev.Type)
						if tt.done.TenderID == nil {
							assert.Equal(t, tenant, ev.OrderingKey, "a tenant-level version is ordered by the tenant")
							assert.NotContains(t, ev.Payload, "tender_id")
						}
					}
					return nil
				})
			}
			e := NewEncryption(EncryptionConfig{}, tx, store, tenders, nil, nil, out, nil, nil)

			unused, err := e.finish(context.Background(), tt.done, "up", "ov", 1)
			require.NoError(t, err)
			assert.False(t, unused)
		})
	}
}

func TestEncryptionOfAVersionPurgedMeanwhileDeletesTheFinalObject(t *testing.T) {
	tenant, at := uuid.New(), time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	plain := []byte("library item")
	sum := sha256.Sum256(plain)
	version := documents.Version{ID: uuid.New(), TenantID: tenant, TenantLevel: true, ObjectKey: "final/key", ContentHash: hex.EncodeToString(sum[:])}
	live, gone := documents.Version{ID: uuid.New(), TenantID: tenant, DeletedAt: &at}, documents.Version{ID: uuid.New(), TenantID: tenant, DeletedAt: &at, PurgedAt: &at}

	tests := []struct {
		name       string
		dups       []documents.Version
		wantDelete bool
		deleteErr  error
	}{
		{"with no duplicate", nil, true, nil},
		{"with a purged duplicate", []documents.Version{gone}, true, nil},
		{"with a duplicate that still needs it", []documents.Version{gone, live}, false, nil},
		{"and logs a failed delete", nil, true, assert.AnError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store, tx, keys := docmocks.NewMockEncryptionStore(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockKeyService(ctrl)
			objects, log := mocks.NewMockObjectStore(ctrl), mocks.NewMockLogger(ctrl)
			tx.EXPECT().RunInTenantTx(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) })
			key := datakey.New(t)
			wrapped := string(key.Wrapped())
			purged := version
			purged.WrappedDataKey, purged.DeletedAt, purged.PurgedAt = &wrapped, &at, &at
			keys.EXPECT().DataKey(gomock.Any(), tenant, versionTable, version.ID).Return(key, nil)
			objects.EXPECT().StartUpload(gomock.Any(), "final/key", gomock.Any()).Return("up", nil)
			store.EXPECT().StartEncryption(gomock.Any(), tenant, version.ID, "up", wrapped).Return(nil)
			staging := documents.StagingKey(tenant, version.ID)
			objects.EXPECT().Get(gomock.Any(), staging, "").Return(io.NopCloser(bytes.NewReader(plain)), nil)
			objects.EXPECT().UploadPart(gomock.Any(), "final/key", "up", int32(1), gomock.Any()).Return(nil)
			store.EXPECT().AdvanceEncryption(gomock.Any(), tenant, version.ID, "up", 2).Return(nil)
			objects.EXPECT().CompleteUpload(gomock.Any(), "final/key", "up").Return("ov", nil)
			store.EXPECT().CompleteEncryption(gomock.Any(), tenant, version.ID, "up", "ov", key.Version()).Return(purged, tt.dups, nil)
			objects.EXPECT().Delete(gomock.Any(), staging, "").Return(nil)
			if tt.wantDelete {
				objects.EXPECT().Delete(gomock.Any(), "final/key", "ov").Return(tt.deleteErr)
			}
			if tt.deleteErr != nil {
				log.EXPECT().Error("the final object of a version purged while it was encrypted was not deleted", gomock.Any())
			}

			require.NoError(t, NewEncryption(EncryptionConfig{}, tx, store, nil, objects, keys, nil, nil, log).encrypt(context.Background(), version))
		})
	}
}
