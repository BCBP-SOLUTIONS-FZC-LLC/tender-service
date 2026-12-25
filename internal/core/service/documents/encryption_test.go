package documents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	pekeys "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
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
	if v.PurgedAt != nil {
		store.EXPECT().ObjectSharers(gomock.Any(), v.TenantID, v.ID, v.ObjectKey).Return(0, nil)
	}
	if setup != nil {
		setup(keys, store, failures)
	}
	cfg := EncryptionConfig{Batch: 10, Lease: time.Minute, Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 3}}
	objects := newBucket(v, []byte("staged"))
	job := NewEncryption(cfg, tx, store, nil, objects, keys, nil, failures, log)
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
	scanned := "s1"
	unencrypted := documents.Version{ID: uuid.New(), TenantID: uuid.New(), ScanState: documents.ScanClean, ScanObjectVersionID: &scanned}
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

// §7.2.19 steps 5 and 8: a mail filed after the job read its version is committed with that Tender locked, so the event
// says it is restricted and names no uploader.
func TestEncryptionRunsAgainWhenTheMailIsFiledMeanwhile(t *testing.T) {
	tenant, tender, uploader, handover := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	wrapped := "vault:v1:k"
	read := documents.Version{ID: uuid.New(), TenantID: tenant, HandoverID: &handover, WrappedDataKey: &wrapped, ObjectKey: "k"}
	filed := read
	filed.TenderID = &tender

	setup := func(t *testing.T) (*docmocks.MockEncryptionStore, *lifecyclemocks.MockTenderAccess, *[]port.Event, *Encryption) {
		ctrl := gomock.NewController(t)
		store, tx, out := docmocks.NewMockEncryptionStore(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockOutbox(ctrl)
		tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
		tx.EXPECT().RunInTenantTx(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
			func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).Times(2)
		var sent []port.Event
		out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
			sent = append(sent, evs...)
			return nil
		})
		tenders.EXPECT().Lock(gomock.Any(), tenant, tender).Return(lifecycle.Tender{ID: tender, Restricted: true}, nil)
		return store, tenders, &sent, NewEncryption(EncryptionConfig{}, tx, store, tenders, nil, nil, out, nil, nil)
	}

	t.Run("the commit", func(t *testing.T) {
		store, _, sent, e := setup(t)
		store.EXPECT().CompleteEncryption(gomock.Any(), tenant, read.ID, "up", "ov", 1).Return(filed, nil, nil).Times(2)

		_, err := e.finish(context.Background(), read, "up", "ov", 1)

		require.NoError(t, err)
		require.Len(t, *sent, 1)
		assert.Equal(t, true, (*sent)[0].Payload.(map[string]any)["tender_restricted"])
	})

	t.Run("the quarantine", func(t *testing.T) {
		store, _, sent, e := setup(t)
		store.EXPECT().QuarantineMismatch(gomock.Any(), tenant, read.ID).Return(filed, nil).Times(2)
		store.EXPECT().Uploader(gomock.Any(), tenant, tender, read.ID).Return(&uploader, nil)

		require.NoError(t, e.quarantine(context.Background(), read))

		require.Len(t, *sent, 1)
		assert.Empty(t, (*sent)[0].Payload.(map[string]any)["recipients"])
	})
}

func TestEncryptionFinishCountsEachRecordedVersionWithItsWaitSinceReceipt(t *testing.T) {
	tenant, tender := uuid.New(), uuid.New()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	wrapped := "vault:v1:k"
	version := func(waited time.Duration) documents.Version {
		return documents.Version{ID: uuid.New(), TenantID: tenant, TenderID: &tender, WrappedDataKey: &wrapped, ObjectKey: "k", ReceivedAt: now.Add(-waited)}
	}
	done, dup := version(5*time.Second), version(9*time.Second)
	ctrl := gomock.NewController(t)
	store, tx, out, tenders := docmocks.NewMockEncryptionStore(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockOutbox(ctrl), lifecyclemocks.NewMockTenderAccess(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) })
	tenders.EXPECT().Lock(gomock.Any(), tenant, tender).Return(lifecycle.Tender{}, nil)
	store.EXPECT().CompleteEncryption(gomock.Any(), tenant, done.ID, "up", "ov", 1).Return(done, []documents.Version{dup}, nil)
	out.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	m := &metricCalls{}
	e := NewEncryption(EncryptionConfig{}, tx, store, tenders, nil, nil, out, nil, nil).WithMetrics(m)
	e.now = func() time.Time { return now }

	_, err := e.finish(context.Background(), done, "up", "ov", 1)

	require.NoError(t, err)
	assert.Equal(t, []string{"recorded/5s", "recorded/9s"}, m.calls, "§13.4 the version and its duplicate are each counted by the time since they were received")
}

func TestEncryptionCountsAStagingObjectThatDiffersFromItsRecordedHash(t *testing.T) {
	r := newEncryptionRun(t, []byte("tender pack"))
	r.store.v.ContentHash = hex.EncodeToString(make([]byte, sha256.Size))
	m := &metricCalls{}
	r.job.WithMetrics(m)

	result, err := r.job.process(context.Background(), portdoc.VersionRef{TenantID: r.store.v.TenantID, VersionID: r.store.v.ID})

	require.NoError(t, err)
	assert.Equal(t, port.ItemTerminal, result)
	assert.True(t, r.store.quarantined, "§7.2.19 the version is quarantined")
	assert.Equal(t, []string{"mismatch"}, m.calls)
}

// bucket is the document bucket in memory: a versioned staging object, uploads under way with the SHA-256 of each
// part, and the final object with its metadata.
type bucket struct {
	port.ObjectStore
	stagingKey, finalKey string
	staging              map[string][]byte // storage version → bytes
	latest               string
	uploads              map[string]map[int32][]byte
	meta                 map[string]map[string]string
	final                []byte
	finalMeta            map[string]string
	finalVersion         string
	uploaded             []int32
	aborted, deleted     []string
	started              int
	onStart              func()
	omitListed           int32 // a part the listing leaves out
	cutFinal             bool  // the completed object loses its last byte
	failFinalDelete      bool
	failPart             int32 // the part whose upload fails once
}

func newBucket(v documents.Version, staged []byte) *bucket {
	return &bucket{
		stagingKey: documents.StagingKey(v.TenantID, v.ID), finalKey: v.ObjectKey,
		staging: map[string][]byte{"s1": staged}, latest: "s1",
		uploads: map[string]map[int32][]byte{}, meta: map[string]map[string]string{},
	}
}

func (b *bucket) Head(_ context.Context, key string) (port.ObjectInfo, error) {
	if key == b.stagingKey {
		if b.latest == "" {
			return port.ObjectInfo{}, port.ErrObjectMissing
		}
		return port.ObjectInfo{Size: int64(len(b.staging[b.latest])), VersionID: b.latest}, nil
	}
	if b.finalVersion == "" {
		return port.ObjectInfo{}, port.ErrObjectMissing
	}
	return port.ObjectInfo{Size: int64(len(b.final)), VersionID: b.finalVersion, Metadata: b.finalMeta}, nil
}

func (b *bucket) Get(_ context.Context, key, version string) (io.ReadCloser, error) {
	if version == "" {
		version = b.latest
	}
	data, ok := b.staging[version]
	if key != b.stagingKey || !ok {
		return nil, port.ErrObjectMissing
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (b *bucket) Delete(_ context.Context, key, version string) error {
	if b.failFinalDelete && key == b.finalKey {
		return assert.AnError
	}
	b.deleted = append(b.deleted, key+"@"+version)
	return nil
}

// DeleteStaged records the key with "@*", for every version of it.
func (b *bucket) DeleteStaged(_ context.Context, key string) error {
	b.deleted = append(b.deleted, key+"@*")
	return nil
}

func (b *bucket) StartUpload(_ context.Context, _ string, metadata map[string]string) (string, error) {
	id := fmt.Sprintf("up-%d", b.started+1)
	b.started++
	b.uploads[id], b.meta[id] = map[int32][]byte{}, metadata
	if b.onStart != nil {
		b.onStart()
	}
	return id, nil
}

func (b *bucket) UploadPart(_ context.Context, _, uploadID string, part int32, body []byte) error {
	if part == b.failPart {
		b.failPart = 0
		return assert.AnError
	}
	b.uploads[uploadID][part] = bytes.Clone(body)
	b.uploaded = append(b.uploaded, part)
	return nil
}

func (b *bucket) ListParts(_ context.Context, _, uploadID string) ([]port.UploadedPart, error) {
	parts, ok := b.uploads[uploadID]
	if !ok {
		return nil, port.ErrObjectMissing
	}
	var out []port.UploadedPart
	for n, body := range parts {
		if n != b.omitListed {
			out = append(out, port.UploadedPart{Number: n, SHA256: sum64(body)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out, nil
}

func (b *bucket) CompleteUpload(_ context.Context, _, uploadID string) (string, error) {
	parts := b.uploads[uploadID]
	b.final = nil
	for n := int32(1); n <= int32(len(parts)); n++ {
		b.final = append(b.final, parts[n]...)
	}
	if b.cutFinal {
		b.final = b.final[:len(b.final)-1]
	}
	b.finalMeta, b.finalVersion = b.meta[uploadID], "ov-"+uploadID
	delete(b.uploads, uploadID)
	return b.finalVersion, nil
}

func (b *bucket) AbortUpload(_ context.Context, _, uploadID string) error {
	delete(b.uploads, uploadID)
	b.aborted = append(b.aborted, uploadID)
	return nil
}

func sum64(b []byte) string {
	s := sha256.Sum256(b)
	return base64.StdEncoding.EncodeToString(s[:])
}

// encStore is the version row the job reads and writes.
type encStore struct {
	portdoc.EncryptionStore
	v           documents.Version
	started     []string // staging versions recorded by each start
	cleared     int
	done        *documents.Version
	completeAs  *documents.Version // what a completion answers, when set
	dups        []documents.Version
	failed      int
	quarantined bool
	// What the writes of a version no longer clean answer.
	startErr, advanceErr, completeErr, failErr, quarantineErr, uploaderErr error
}

func (s *encStore) Get(context.Context, uuid.UUID, uuid.UUID) (documents.Version, error) {
	return s.v, nil
}

func (s *encStore) StartEncryption(_ context.Context, _, _ uuid.UUID, uploadID, wrapped, staging string) error {
	if s.startErr != nil {
		return s.startErr
	}
	next := 1
	s.v.UploadID, s.v.PendingKey, s.v.StagingVersion, s.v.NextPart = &uploadID, &wrapped, &staging, &next
	s.started = append(s.started, staging)
	return nil
}

func (s *encStore) ClearEncryption(_ context.Context, _, _ uuid.UUID, uploadID string) error {
	if s.v.UploadID != nil && *s.v.UploadID == uploadID {
		s.v.UploadID, s.v.PendingKey, s.v.StagingVersion, s.v.NextPart = nil, nil, nil, nil
	}
	s.cleared++
	return nil
}

func (s *encStore) AdvanceEncryption(_ context.Context, _, _ uuid.UUID, _ string, next int) error {
	s.v.NextPart = &next
	return s.advanceErr
}

func (s *encStore) CompleteEncryption(_ context.Context, _, _ uuid.UUID, uploadID, objectVersion string, keyVersion int) (documents.Version, []documents.Version, error) {
	if s.completeErr != nil {
		return documents.Version{}, nil, s.completeErr
	}
	if s.v.UploadID == nil || *s.v.UploadID != uploadID {
		return documents.Version{}, nil, documents.ErrNotFound
	}
	done := s.v
	done.ObjectVersionID, done.WrappedDataKey, done.DataKeyVersion = &objectVersion, s.v.PendingKey, &keyVersion
	s.done = &done
	if s.completeAs != nil {
		return *s.completeAs, s.dups, nil
	}
	return done, s.dups, nil
}

func (s *encStore) FailEncryption(context.Context, uuid.UUID, uuid.UUID, time.Time) (int, error) {
	if s.failErr != nil {
		return 0, s.failErr
	}
	s.failed++
	return s.failed, nil
}

func (s *encStore) QuarantineMismatch(context.Context, uuid.UUID, uuid.UUID) (documents.Version, error) {
	s.quarantined = true
	return s.v, s.quarantineErr
}

func (s *encStore) Uploader(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (*uuid.UUID, error) {
	return nil, s.uploaderErr
}

// sourceKeys issues and unwraps the data keys of one tenant's document key on a test transit server.
type sourceKeys struct {
	port.KeyService
	src    *datakey.Source
	issued int
}

func (k *sourceKeys) DataKey(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID) (*libenv.DataKey, error) {
	k.issued++
	return k.src.Key(row), nil
}

func (k *sourceKeys) UnwrapDataKeyForResume(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	return k.src.UnwrapForResume(row, pekeys.WrappedKey(wrapped)), nil
}

type encryptionRun struct {
	t      *testing.T
	job    *Encryption
	bucket *bucket
	store  *encStore
	keys   *sourceKeys
	plain  []byte
}

// newEncryptionRun sets up the job over one tenant-level version whose staging object holds plain.
func newEncryptionRun(t *testing.T, plain []byte) *encryptionRun {
	t.Helper()
	ctrl := gomock.NewController(t)
	src := datakey.NewSource(t)
	hash := sha256.Sum256(plain)
	scanned := "s1"
	v := documents.Version{ID: uuid.New(), TenantID: src.Tenant, TenantLevel: true, ObjectKey: "final/key",
		ContentHash: hex.EncodeToString(hash[:]), SizeBytes: int64(len(plain)), ScanState: documents.ScanClean, ScanObjectVersionID: &scanned}
	tx, log := mocks.NewMockTransactor(ctrl), mocks.NewMockLogger(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), v.TenantID, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	log.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	r := &encryptionRun{bucket: newBucket(v, plain), store: &encStore{v: v}, keys: &sourceKeys{src: src}, plain: plain}
	cfg := EncryptionConfig{Batch: 1, Lease: time.Minute, Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 24}}
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).AnyTimes()
	r.job = NewEncryption(cfg, tx, r.store, nil, r.bucket, r.keys, outbox, nil, log)
	return r
}

// fileStore is the content version row the job reads and writes, for a Deliverable file of §7.3.7.
type fileStore struct {
	portdoc.FileStore
	enc       *encStore
	sharers   []documents.Version
	completed []uuid.UUID
	blocked   []portdoc.Block
	reset     bool
}

func (f *fileStore) Get(context.Context, uuid.UUID, uuid.UUID) (documents.Version, error) {
	return f.enc.v, nil
}

func (f *fileStore) StartEncryption(ctx context.Context, t, v uuid.UUID, uploadID, wrapped, staging string) error {
	return f.enc.StartEncryption(ctx, t, v, uploadID, wrapped, staging)
}

func (f *fileStore) ClearEncryption(ctx context.Context, t, v uuid.UUID, uploadID string) error {
	return f.enc.ClearEncryption(ctx, t, v, uploadID)
}

func (f *fileStore) AdvanceEncryption(ctx context.Context, t, v uuid.UUID, uploadID string, next int) error {
	return f.enc.AdvanceEncryption(ctx, t, v, uploadID, next)
}

func (f *fileStore) FailEncryption(ctx context.Context, t, v uuid.UUID, next time.Time) (int, error) {
	return f.enc.FailEncryption(ctx, t, v, next)
}

func (f *fileStore) LockPendingSharers(context.Context, uuid.UUID, string) ([]documents.Version, error) {
	return f.sharers, nil
}

func (f *fileStore) CompleteFileEncryption(context.Context, uuid.UUID, uuid.UUID, string, string, int) ([]uuid.UUID, error) {
	if f.enc.completeErr != nil {
		return nil, f.enc.completeErr
	}
	for _, v := range f.sharers {
		f.completed = append(f.completed, v.ID)
	}
	return f.completed, nil
}

func (f *fileStore) Block(_ context.Context, _, _ uuid.UUID, b portdoc.Block) error {
	f.blocked = append(f.blocked, b)
	return nil
}

func (f *fileStore) ResetEncryption(context.Context, uuid.UUID, uuid.UUID) error {
	f.reset = true
	return nil
}

type fileEncryptionRun struct {
	*encryptionRun
	files *fileStore
	hooks *docmocks.MockFileHooks
}

// newFileEncryptionRun is the job over one cleared, pending file of a Tender.
func newFileEncryptionRun(t *testing.T, plain []byte) *fileEncryptionRun {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := newEncryptionRun(t, plain)
	tender, upload := uuid.New(), uuid.New()
	cleared := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	r.store.v.File, r.store.v.TenantLevel, r.store.v.TenderID = true, false, &tender
	r.store.v.ScanState, r.store.v.ScanClearedAt = documents.ScanPending, &cleared
	r.store.v.ObjectKey = "tenants/t/content/" + upload.String()
	r.bucket.stagingKey, r.bucket.finalKey = documents.StagingKey(r.store.v.TenantID, upload), r.store.v.ObjectKey
	files := &fileStore{enc: r.store, sharers: []documents.Version{r.store.v}}
	hooks := docmocks.NewMockFileHooks(ctrl)
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), tender).Return(lifecycle.Tender{ID: tender}, nil).AnyTimes()
	hooks.EXPECT().PrepareFiles(gomock.Any(), gomock.Any(), tender, []uuid.UUID{r.store.v.ID}).Return(authoring.FileNotice{}, nil).AnyTimes()
	hooks.EXPECT().LockFiles(gomock.Any(), gomock.Any(), tender, []uuid.UUID{r.store.v.ID}).Return(nil).AnyTimes()
	r.job.tenders = tenders
	r.job.WithFiles(files, hooks)
	return &fileEncryptionRun{encryptionRun: r, files: files, hooks: hooks}
}

func (r *fileEncryptionRun) process() (string, error) {
	return r.job.process(context.Background(), portdoc.VersionRef{
		TenantID: r.store.v.TenantID, VersionID: r.store.v.ID, Kind: documents.TargetContentVersion,
	})
}

// §7.3.7 step 12: the file becomes clean only once its encrypted object is stored under its own key.
func TestEncryptionOfAFile(t *testing.T) {
	plain := []byte("technical response")

	t.Run("a cleared file is stored sealed and its Section moves", func(t *testing.T) {
		r := newFileEncryptionRun(t, plain)
		r.hooks.EXPECT().FilesCleared(gomock.Any(), r.store.v.TenantID, *r.store.v.TenderID, []uuid.UUID{r.store.v.ID},
			authoring.FileNotice{}).Return(nil)

		result, err := r.process()

		require.NoError(t, err)
		assert.Empty(t, result)
		assert.NotContains(t, string(r.bucket.final), string(plain))
		assert.Equal(t, r.store.v.ID.String(), r.bucket.finalMeta["bound-version-id"])
		assert.Equal(t, r.store.v.ContentHash, r.bucket.finalMeta["content-sha256"])
		assert.Contains(t, r.bucket.deleted, r.bucket.stagingKey+"@*")
	})
	t.Run("a file whose scan has not answered is skipped", func(t *testing.T) {
		r := newFileEncryptionRun(t, plain)
		r.store.v.ScanClearedAt = nil

		result, err := r.process()

		require.NoError(t, err)
		assert.Equal(t, port.ItemSkipped, result)
		assert.Zero(t, r.bucket.started)
	})
	t.Run("a file blocked while it was written is not made clean", func(t *testing.T) {
		r := newFileEncryptionRun(t, plain)
		r.files.sharers = nil

		result, err := r.process()

		require.NoError(t, err)
		assert.Equal(t, port.ItemSkipped, result)
		assert.Empty(t, r.files.completed)
	})
	t.Run("staged bytes that are not the recorded ones block the file", func(t *testing.T) {
		r := newFileEncryptionRun(t, plain)
		r.store.v.ContentHash = hex.EncodeToString(make([]byte, sha256.Size))
		r.files.sharers = []documents.Version{r.store.v}
		r.hooks.EXPECT().FilesBlocked(gomock.Any(), r.store.v.TenantID, *r.store.v.TenderID, []uuid.UUID{r.store.v.ID},
			[]uuid.UUID(nil), documents.ReasonStagingMismatch, authoring.FileNotice{}).Return(nil)

		result, err := r.process()

		require.NoError(t, err)
		assert.Equal(t, port.ItemTerminal, result)
		assert.Equal(t, []portdoc.Block{{State: documents.ScanFailed, Reason: documents.ReasonStagingMismatch}}, r.files.blocked)
		assert.Empty(t, r.bucket.final)
	})
	t.Run("the last failure names the content version", func(t *testing.T) {
		r := newFileEncryptionRun(t, plain)
		r.bucket.failPart = 1
		r.store.failed = 23
		failures := lifecyclemocks.NewMockFailureRecorder(gomock.NewController(t))
		r.job.failures = failures
		failures.EXPECT().Record(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, f portlc.TerminalFailure) error {
			assert.Equal(t, map[string]any{"content_version_id": r.store.v.ID}, f.Inputs)
			return nil
		})

		result, err := r.process()

		assert.Equal(t, port.ItemTerminal, result)
		require.Error(t, err)
	})
}

// §7.2.19 step 5: a version blocked while the job writes it is skipped, its upload aborted and no failure counted.
func TestEncryptionSkipsAVersionThatStopsBeingClean(t *testing.T) {
	plain := []byte("bill of quantities")
	for name, c := range map[string]struct {
		refuse  func(*encStore)
		open    int // uploads left for the sweep
		outcome string
	}{
		"at the start":          {refuse: func(s *encStore) { s.startErr = documents.ErrNotFound }},
		"after a part":          {refuse: func(s *encStore) { s.advanceErr = documents.ErrNotFound }},
		"at the completion":     {refuse: func(s *encStore) { s.completeErr = documents.ErrNotFound }},
		"when a failure counts": {refuse: func(s *encStore) { s.advanceErr, s.failErr = assert.AnError, documents.ErrNotFound }, open: 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := newEncryptionRun(t, plain)
			c.refuse(r.store)

			result, err := r.job.process(context.Background(), portdoc.VersionRef{TenantID: r.store.v.TenantID, VersionID: r.store.v.ID})

			require.NoError(t, err)
			assert.Equal(t, port.ItemSkipped, result)
			assert.Zero(t, r.store.failed)
			assert.Len(t, r.bucket.uploads, c.open)
		})
	}
}

// pending leaves an upload of an earlier pass: its data key sealed the given parts of the source.
func (r *encryptionRun) pending(t *testing.T, parts ...int32) {
	t.Helper()
	key := r.keys.src.Key(r.store.v.ID)
	wrapped, staging, next, id := string(key.Wrapped()), "s1", len(parts)+1, "up-0"
	r.bucket.uploads[id] = map[int32][]byte{}
	r.bucket.meta[id] = map[string]string{"wrapped-data-key": wrapped}
	for _, n := range parts {
		lo := int(n-1) * envelope.PartSize
		sealed, err := envelope.SealPart(key, uint64(n), r.plain[lo:min(lo+envelope.PartSize, len(r.plain))]) //nolint:gosec // test parts
		require.NoError(t, err)
		r.bucket.uploads[id][n] = sealed
	}
	r.store.v.UploadID, r.store.v.PendingKey, r.store.v.StagingVersion, r.store.v.NextPart = &id, &wrapped, &staging, &next
}

// opened decrypts the final object with the data key the row records.
func (r *encryptionRun) opened(t *testing.T) []byte {
	t.Helper()
	require.NotNil(t, r.store.done, "the version is recorded as encrypted")
	key := r.keys.src.Unwrap(r.store.v.ID, pekeys.WrappedKey(*r.store.done.WrappedDataKey))
	got, err := io.ReadAll(envelope.NewDecryptReader(key, r.store.v.SizeBytes, bytes.NewReader(r.bucket.final)))
	require.NoError(t, err)
	return got
}

func TestEncryptionReadsTheStagingVersionItRecorded(t *testing.T) {
	r := newEncryptionRun(t, []byte("tender pack"))
	r.bucket.onStart = func() {
		r.bucket.staging["s2"], r.bucket.latest = []byte("a later write"), "s2"
	}

	require.NoError(t, r.job.encrypt(context.Background(), r.store.v))
	assert.Equal(t, []string{"s1"}, r.store.started, "the start records the staging version it read")
	assert.Equal(t, r.plain, r.opened(t), "the object holds the recorded version, not a later write")
	assert.Equal(t, "ov-up-1", *r.store.done.ObjectVersionID)
	assert.Equal(t, *r.store.done.WrappedDataKey, r.bucket.finalMeta["wrapped-data-key"])
	proof, ok := envelope.ProofOf(r.bucket.finalMeta, r.store.v.ContentHash)
	require.True(t, ok, "a document's object proves its key, its row and its bytes, so a restore can rebuild the row")
	assert.Equal(t, r.store.v.ID, proof.BoundVersion)
	assert.Contains(t, r.bucket.deleted, r.bucket.stagingKey+"@*", "the staging object is deleted after the commit")
}

// §7.2.22 step 7: the job reads exactly the version the scan answered clean for, never a later write.
func TestEncryptionReadsNoOtherVersionWhenTheScannedOneIsGone(t *testing.T) {
	r := newEncryptionRun(t, []byte("tender pack"))
	r.bucket.staging["s2"], r.bucket.latest = []byte("a later write"), "s2"
	delete(r.bucket.staging, "s1")

	err := r.job.encrypt(context.Background(), r.store.v)

	require.ErrorIs(t, err, port.ErrObjectMissing)
	assert.Nil(t, r.store.done, "nothing is recorded as encrypted")
}

func TestEncryptionSkipsAVersionThatIsNotClean(t *testing.T) {
	for _, state := range []documents.ScanState{documents.ScanPending, documents.ScanInfected, documents.ScanUnscannable, documents.ScanFailed} {
		t.Run(string(state), func(t *testing.T) {
			r := newEncryptionRun(t, []byte("unscanned"))
			r.store.v.ScanState = state

			result, err := r.job.process(context.Background(), portdoc.VersionRef{TenantID: r.store.v.TenantID, VersionID: r.store.v.ID})

			require.NoError(t, err)
			assert.Equal(t, port.ItemSkipped, result)
			assert.Zero(t, r.bucket.started, "no upload of bytes that are not clean")
		})
	}
}

func TestEncryptionResumesFromTheListedPartsWhenTheyMatchTheSource(t *testing.T) {
	r := newEncryptionRun(t, bytes.Repeat([]byte("p"), envelope.PartSize+3))
	r.bucket.failPart = 2
	require.ErrorIs(t, r.job.encrypt(context.Background(), r.store.v), assert.AnError, "the first run stops after part 1")
	require.Equal(t, []int32{1}, r.bucket.uploaded)

	require.NoError(t, r.job.encrypt(context.Background(), r.store.v))
	assert.Equal(t, []int32{1, 2}, r.bucket.uploaded, "the second run sends only the part the first did not upload")
	assert.Equal(t, 1, r.keys.issued, "the pending data key is reused")
	assert.Zero(t, r.store.cleared, "the upload is resumed, not started again")
	assert.Equal(t, r.plain, r.opened(t))
}

func TestEncryptionStartsAgainWhenTheUploadCannotBeResumed(t *testing.T) {
	plain := bytes.Repeat([]byte("q"), envelope.PartSize+3)
	tests := []struct {
		name  string
		spoil func(r *encryptionRun)
	}{
		{"the pending key is missing", func(r *encryptionRun) { r.store.v.PendingKey = nil }},
		{"a listed part differs from the source sealed again", func(r *encryptionRun) {
			r.bucket.uploads["up-0"][1] = append(r.bucket.uploads["up-0"][1][:10:10], r.bucket.uploads["up-0"][1][11:]...)
		}},
		{"the upload is gone and no object holds its key", func(r *encryptionRun) { delete(r.bucket.uploads, "up-0") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newEncryptionRun(t, plain)
			r.pending(t, 1)
			tt.spoil(r)

			require.NoError(t, r.job.encrypt(context.Background(), r.store.v))
			assert.Contains(t, r.bucket.aborted, "up-0", "the old upload is aborted")
			assert.Equal(t, 1, r.store.cleared, "the upload columns are cleared")
			assert.Equal(t, 1, r.keys.issued, "a new data key is issued")
			assert.Equal(t, []int32{1, 2}, r.bucket.uploaded, "every part is sent to the new upload")
			assert.Equal(t, "ov-up-1", *r.store.done.ObjectVersionID)
			assert.Equal(t, r.plain, r.opened(t))
		})
	}
}

func TestEncryptionRecordsAnObjectAnEarlierPassCompleted(t *testing.T) {
	r := newEncryptionRun(t, []byte("completed before the commit failed"))
	r.pending(t, 1)
	_, err := r.bucket.CompleteUpload(context.Background(), r.bucket.finalKey, "up-0")
	require.NoError(t, err)

	require.NoError(t, r.job.encrypt(context.Background(), r.store.v))
	assert.Zero(t, r.keys.issued, "no new data key for an object that exists")
	assert.Empty(t, r.bucket.uploaded)
	assert.Equal(t, "ov-up-0", *r.store.done.ObjectVersionID)
	assert.Equal(t, *r.store.v.PendingKey, *r.store.done.WrappedDataKey)
	assert.Equal(t, r.plain, r.opened(t))
}

func TestEncryptionQuarantinesAVersionWhoseObjectFailsItsChecks(t *testing.T) {
	tests := []struct {
		name        string
		arrange     func(r *encryptionRun)
		wantAborted bool
	}{
		{"a staging object that differs from its hash", func(r *encryptionRun) { r.store.v.ContentHash = "00" }, true},
		{"a completed object of the wrong length", func(r *encryptionRun) { r.bucket.cutFinal = true }, false},
		{"an object an earlier pass completed with the wrong length", func(r *encryptionRun) {
			r.pending(r.t, 1)
			_, _ = r.bucket.CompleteUpload(context.Background(), r.bucket.finalKey, "up-0")
			r.bucket.final = r.bucket.final[1:]
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newEncryptionRun(t, []byte("staged bytes"))
			r.t = t
			tt.arrange(r)

			result, err := r.job.process(context.Background(), portdoc.VersionRef{TenantID: r.store.v.TenantID, VersionID: r.store.v.ID})
			require.NoError(t, err)
			assert.Equal(t, port.ItemTerminal, result)
			assert.True(t, r.store.quarantined)
			assert.Nil(t, r.store.done, "nothing is recorded as encrypted")
			if tt.wantAborted {
				assert.Contains(t, r.bucket.aborted, "up-1", "the upload under way is aborted")
			}
		})
	}
}

func TestEncryptionDoesNotCompleteAnUploadThatLacksAPart(t *testing.T) {
	r := newEncryptionRun(t, []byte("one part"))
	r.bucket.omitListed = 1

	result, err := r.job.process(context.Background(), portdoc.VersionRef{TenantID: r.store.v.TenantID, VersionID: r.store.v.ID})
	require.Error(t, err)
	assert.Equal(t, port.ItemRetry, result)
	assert.Nil(t, r.store.done)
	assert.Empty(t, r.bucket.final, "the upload is not completed")
	assert.Contains(t, r.bucket.aborted, "up-1")
	assert.Equal(t, 1, r.store.cleared, "the next attempt starts a new upload")
	assert.Equal(t, 1, r.store.failed, "the attempt counts as a failure")
}

func TestEncryptionOfAVersionPurgedMeanwhileDeletesTheFinalObject(t *testing.T) {
	at := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		dups       func(tenant uuid.UUID) []documents.Version
		wantDelete bool
	}{
		{"with no duplicate", func(uuid.UUID) []documents.Version { return nil }, true},
		{"with a purged duplicate", func(tenant uuid.UUID) []documents.Version {
			return []documents.Version{{ID: uuid.New(), TenantID: tenant, DeletedAt: &at, PurgedAt: &at}}
		}, true},
		{"with a duplicate that still needs it", func(tenant uuid.UUID) []documents.Version {
			return []documents.Version{{ID: uuid.New(), TenantID: tenant, DeletedAt: &at, PurgedAt: &at}, {ID: uuid.New(), TenantID: tenant, DeletedAt: &at}}
		}, false},
		{"and logs a failed delete", func(uuid.UUID) []documents.Version { return nil }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newEncryptionRun(t, []byte("library item"))
			purged := r.store.v
			purged.DeletedAt, purged.PurgedAt = &at, &at
			r.store.completeAs, r.store.dups = &purged, tt.dups(r.store.v.TenantID)
			r.bucket.failFinalDelete = tt.name == "and logs a failed delete"

			require.NoError(t, r.job.encrypt(context.Background(), r.store.v), "a failed delete of the unused object is logged only")
			if tt.wantDelete {
				assert.Contains(t, r.bucket.deleted, "final/key@ov-up-1")
			} else {
				assert.NotContains(t, r.bucket.deleted, "final/key@ov-up-1")
			}
		})
	}
}
