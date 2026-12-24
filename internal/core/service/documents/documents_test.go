package documents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

// metricCalls records the service counters of the documents module, as name/label in call order.
type metricCalls struct {
	port.NopMetrics
	calls []string
}

func (m *metricCalls) DocumentRecorded(d time.Duration) {
	m.calls = append(m.calls, "recorded/"+d.String())
}
func (m *metricCalls) ArchiveExpansion(result string) { m.calls = append(m.calls, "archive/"+result) }
func (m *metricCalls) IngestionRetry(outcome string)  { m.calls = append(m.calls, "retry/"+outcome) }
func (m *metricCalls) ExtractionCall(result string)   { m.calls = append(m.calls, "extraction/"+result) }
func (m *metricCalls) StagingHashMismatch()           { m.calls = append(m.calls, "mismatch") }

func TestSourceGetReadsTheVersionRow(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := documentsmocks.NewMockStore(ctrl)
	tenant, id := uuid.New(), uuid.New()
	want := documents.Version{ID: id, TenantID: tenant}
	store.EXPECT().Get(gomock.Any(), tenant, id).Return(want, nil)
	got, err := (&Documents{store: store}).Source().Get(context.Background(), tenant, id)
	require.NoError(t, err)
	assert.Equal(t, want, got)

	missing := errors.New("missing")
	store.EXPECT().Get(gomock.Any(), tenant, id).Return(documents.Version{}, missing)
	_, err = (&Documents{store: store}).Source().Get(context.Background(), tenant, id)
	assert.ErrorIs(t, err, missing)
}

func hexSum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestSourceOpen(t *testing.T) {
	tenant := uuid.New()
	tender := uuid.New()
	plain := []byte("bill of quantities")
	source := datakey.NewSource(t)
	row := uuid.New()
	sealing := source.Key(row)
	sealed, err := envelope.SealAll(sealing, plain)
	require.NoError(t, err)
	// Each open unwraps a key of its own, which the stream then closes.
	fresh := func() *libenv.DataKey { return source.Unwrap(row, sealing.Wrapped()) }
	unwrap := func(context.Context, uuid.UUID, string, uuid.UUID, string) (*libenv.DataKey, error) {
		return fresh(), nil
	}
	wrapped, objectVersion := "wrapped-key", "obj-v1"
	encrypted := documents.Version{ID: uuid.New(), TenantID: tenant, TenderID: &tender, ObjectKey: "tenants/x/doc", ObjectVersionID: &objectVersion,
		WrappedDataKey: &wrapped, SizeBytes: int64(len(plain)), ContentHash: hexSum(plain), ScanState: documents.ScanClean}

	read := func(t *testing.T, body io.ReadCloser, err error) string {
		t.Helper()
		require.NoError(t, err)
		defer func() { _ = body.Close() }()
		got, err := io.ReadAll(body)
		require.NoError(t, err)
		return string(got)
	}
	newDocs := func(t *testing.T) (*Documents, *mocks.MockObjectStore, *mocks.MockKeyService) {
		ctrl := gomock.NewController(t)
		objects, keys := mocks.NewMockObjectStore(ctrl), mocks.NewMockKeyService(ctrl)
		return &Documents{objects: objects, keys: keys}, objects, keys
	}

	t.Run("an encrypted version is decrypted with the key its row wraps", func(t *testing.T) {
		d, objects, keys := newDocs(t)
		keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, encrypted.ID, wrapped).DoAndReturn(unwrap)
		objects.EXPECT().Get(gomock.Any(), "tenants/x/doc", objectVersion).Return(io.NopCloser(bytes.NewReader(sealed)), nil)
		body, err := d.Source().Open(context.Background(), tenant, encrypted)
		assert.Equal(t, string(plain), read(t, body, err))
	})
	// §7.2.19: the whole plaintext is checked against the row's size and SHA-256 before its last part is released.
	t.Run("a file of the right size and another hash gives no byte of its last part", func(t *testing.T) {
		d, objects, keys := newDocs(t)
		m := mocks.NewMockMetrics(gomock.NewController(t))
		m.EXPECT().DecryptFailure("tampered").Times(1)
		d.metrics = m
		other := encrypted
		other.ContentHash = hexSum([]byte("another file of one size"))
		k := datakey.NewSource(t).Key(uuid.New())
		otherSealed, err := envelope.SealAll(k, plain)
		require.NoError(t, err)
		keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, encrypted.ID, wrapped).Return(k, nil)
		objects.EXPECT().Get(gomock.Any(), "tenants/x/doc", objectVersion).Return(io.NopCloser(bytes.NewReader(otherSealed)), nil)
		body, err := d.Source().Open(context.Background(), tenant, other)
		require.NoError(t, err)
		got, err := io.ReadAll(body)
		require.ErrorIs(t, err, envelope.ErrTampered)
		assert.Empty(t, got)
		require.NoError(t, body.Close())
		assert.True(t, datakey.Closed(k))
	})
	t.Run("the data key is closed with the stream and on every refusal after it was unwrapped", func(t *testing.T) {
		for name, object := range map[string]error{"a served file": nil, "a missing object": port.ErrObjectMissing} {
			d, objects, keys := newDocs(t)
			k := datakey.NewSource(t).Key(uuid.New())
			own, err := envelope.SealAll(k, plain)
			require.NoError(t, err)
			keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, encrypted.ID, wrapped).Return(k, nil)
			objects.EXPECT().Get(gomock.Any(), "tenants/x/doc", objectVersion).Return(io.NopCloser(bytes.NewReader(own)), object)
			body, err := d.Source().Open(context.Background(), tenant, encrypted)
			if object != nil {
				require.Error(t, err, name)
				assert.True(t, datakey.Closed(k), name)
				continue
			}
			assert.Equal(t, string(plain), read(t, body, err), name)
			assert.True(t, datakey.Closed(k), name)
		}
		d, _, keys := newDocs(t)
		k := datakey.NewSource(t).Key(uuid.New())
		damaged := encrypted
		damaged.ContentHash = "not hex"
		keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, encrypted.ID, wrapped).Return(k, nil)
		objects := mocks.NewMockObjectStore(gomock.NewController(t))
		objects.EXPECT().Get(gomock.Any(), "tenants/x/doc", objectVersion).Return(io.NopCloser(bytes.NewReader(sealed)), nil)
		d.objects = objects
		_, err := d.Source().Open(context.Background(), tenant, damaged)
		require.Error(t, err)
		assert.True(t, datakey.Closed(k), "a row whose hash cannot be read")
	})
	t.Run("a tampered object is counted once while it streams, and a clean one is not", func(t *testing.T) {
		d, objects, keys := newDocs(t)
		m := mocks.NewMockMetrics(gomock.NewController(t))
		m.EXPECT().DecryptFailure("tampered").Times(1)
		d.metrics = m
		flipped := bytes.Clone(sealed)
		flipped[len(flipped)-1] ^= 1
		keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, encrypted.ID, wrapped).DoAndReturn(unwrap).Times(2)
		objects.EXPECT().Get(gomock.Any(), "tenants/x/doc", objectVersion).Return(io.NopCloser(bytes.NewReader(flipped)), nil)
		body, err := d.Source().Open(context.Background(), tenant, encrypted)
		require.NoError(t, err)
		_, err = io.ReadAll(body)
		require.ErrorIs(t, err, envelope.ErrTampered)

		d.metrics = mocks.NewMockMetrics(gomock.NewController(t))
		objects.EXPECT().Get(gomock.Any(), "tenants/x/doc", objectVersion).Return(io.NopCloser(bytes.NewReader(sealed)), nil)
		body, err = d.Source().Open(context.Background(), tenant, encrypted)
		assert.Equal(t, string(plain), read(t, body, err))
	})
	t.Run("an object shorter than its row's size is counted as tampered", func(t *testing.T) {
		d, objects, keys := newDocs(t)
		m := mocks.NewMockMetrics(gomock.NewController(t))
		m.EXPECT().DecryptFailure("tampered").Times(1)
		d.metrics = m
		longer := encrypted
		longer.SizeBytes += envelope.PartSize
		keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, encrypted.ID, wrapped).DoAndReturn(unwrap)
		objects.EXPECT().Get(gomock.Any(), "tenants/x/doc", objectVersion).Return(io.NopCloser(bytes.NewReader(sealed)), nil)
		body, err := d.Source().Open(context.Background(), tenant, longer)
		require.NoError(t, err)
		_, err = io.ReadAll(body)
		assert.ErrorIs(t, err, envelope.ErrTampered, "an object that lost its trailing parts is not complete (LLD §7.2.19)")
	})
	// §7.2.22 step 1: no byte of a file is read until its scan answered clean, and none from the staging area.
	t.Run("a file that is not clean, encrypted and unblocked is not opened", func(t *testing.T) {
		mismatch := "staging_hash_mismatch"
		closed := map[string]struct {
			change func(v *documents.Version)
			want   errcode.Code
		}{
			"waiting for its scan":        {func(v *documents.Version) { v.ScanState, v.WrappedDataKey = documents.ScanPending, nil }, errcode.DocumentScanPending},
			"clean and not yet encrypted": {func(v *documents.Version) { v.WrappedDataKey = nil }, errcode.DocumentScanPending},
			"infected":                    {func(v *documents.Version) { v.ScanState = documents.ScanInfected }, errcode.DocumentBlocked},
			"unscannable":                 {func(v *documents.Version) { v.ScanState = documents.ScanUnscannable }, errcode.DocumentBlocked},
			"failed":                      {func(v *documents.Version) { v.ScanState = documents.ScanFailed }, errcode.DocumentBlocked},
			"a staging mismatch":          {func(v *documents.Version) { v.QuarantineReason = &mismatch }, errcode.DocumentBlocked},
		}
		for name, c := range closed {
			t.Run(name, func(t *testing.T) {
				d, _, _ := newDocs(t)
				v := encrypted
				c.change(&v)
				_, err := d.Source().Open(context.Background(), tenant, v)
				e, ok := errcode.As(err)
				require.True(t, ok)
				assert.Equal(t, c.want, e.Code)
			})
		}
	})
	t.Run("a data key that cannot be unwrapped fails", func(t *testing.T) {
		d, _, keys := newDocs(t)
		down := errors.New("key service down")
		keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, encrypted.ID, wrapped).Return(nil, down)
		_, err := d.Source().Open(context.Background(), tenant, encrypted)
		assert.ErrorIs(t, err, down)
	})
	t.Run("a missing data key is refused before any byte is read", func(t *testing.T) {
		d, _, keys := newDocs(t)
		keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, encrypted.ID, wrapped).Return(nil, nil)
		_, err := d.Source().Open(context.Background(), tenant, encrypted)
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.EncryptionUnavailable, e.Code)
	})
	t.Run("an encrypted object that is gone is a version that is not found", func(t *testing.T) {
		d, objects, keys := newDocs(t)
		keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, versionTable, encrypted.ID, wrapped).DoAndReturn(unwrap)
		objects.EXPECT().Get(gomock.Any(), "tenants/x/doc", objectVersion).Return(nil, port.ErrObjectMissing)
		_, err := d.Source().Open(context.Background(), tenant, encrypted)
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.DocumentVersionNotFound, e.Code)
	})
}

func TestPrepareOffersAppliesEveryItemThatNamesAPackageAndAVendor(t *testing.T) {
	ctx := context.Background()
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	tender, pkg, vendor := uuid.New(), uuid.New(), uuid.New()
	received := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	items := []documents.Recording{
		{UploadID: uuid.New()},
		{UploadID: uuid.New(), Archive: true, PackageID: &pkg, VendorID: &vendor},
		{UploadID: uuid.New(), PackageID: &pkg},
		{UploadID: uuid.New(), VendorID: &vendor},
	}

	t.Run("an archive that names both counts as the vendor's offer", func(t *testing.T) {
		var appliedAt time.Time
		offers := documentsmocks.NewMockOfferArrivals(gomock.NewController(t))
		offers.EXPECT().PrepareOffer(gomock.Any(), id, tender, pkg, vendor).Return(
			func(_ context.Context, at time.Time) error { appliedAt = at; return nil }, nil).Times(1)

		got, err := (&Documents{}).WithOffers(offers).prepareOffers(ctx, id, tender, items)

		require.NoError(t, err)
		require.Len(t, got, 1, "an item with no vendor or no Package is not an offer")
		require.Contains(t, got, 1)
		require.NoError(t, got[1](ctx, received))
		assert.Equal(t, received, appliedAt, "the step receives the time the version was recorded")
	})
	t.Run("a refusal of the Package or vendor check reaches the caller", func(t *testing.T) {
		for _, code := range []errcode.Code{errcode.PackageNotFound, errcode.VendorNotFound} {
			offers := documentsmocks.NewMockOfferArrivals(gomock.NewController(t))
			offers.EXPECT().PrepareOffer(gomock.Any(), id, tender, pkg, vendor).Return(nil, errcode.New(code, ""))

			_, err := (&Documents{}).WithOffers(offers).prepareOffers(ctx, id, tender, items)

			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, code, e.Code)
		}
	})
	t.Run("a build with no offer service counts no offer", func(t *testing.T) {
		got, err := (&Documents{}).prepareOffers(ctx, id, tender, items)
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

func TestRecordReplayOfAnOfferReturnsTheStoredVersionsAndMovesNothing(t *testing.T) {
	ctrl := gomock.NewController(t)
	tenant, tender, pkg, vendor, upload := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	store := documentsmocks.NewMockStore(ctrl)
	offers := documentsmocks.NewMockOfferArrivals(ctrl) // no expected call: a replay must not reach the invitation or the Package
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	d := (&Documents{tenders: tenders, store: store, writes: write.NewRunner(tx, keys)}).WithOffers(offers)
	keys.EXPECT().Lookup(gomock.Any(), tenant, "k").Return(&idempotency.Record{Fingerprint: "f",
		Result: &idempotency.Result{Status: 201, Type: resultVersion, ID: upload}}, nil)
	// View access is enough for the stored answer (§10.3 rule 8).
	tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender}, nil)
	stored := documents.Version{ID: upload, TenantID: tenant, PackageID: &pkg, VendorID: &vendor}
	store.EXPECT().Get(gomock.Any(), tenant, upload).Return(stored, nil)

	got, replayed, err := d.Record(context.Background(), identity.Identity{TenantID: tenant}, &write.Key{Value: "k", Fingerprint: "f"}, tender,
		[]documents.Recording{{UploadID: upload, PackageID: &pkg, VendorID: &vendor}})

	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, []documents.Version{stored}, got)
}

func TestReplayOfACompletedKeyChecksAccess(t *testing.T) {
	ctx := context.Background()
	tenant, tender, target, document, version := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	id := identity.Identity{TenantID: tenant, UserID: uuid.New()}
	key := &write.Key{Value: "k", Fingerprint: "f"}
	routes := []struct {
		name    string
		tenders []uuid.UUID // the Tenders read at view level; the last one is lost
		call    func(tenders portlc.TenderAccess, writes *write.Runner) error
	}{
		{name: "record documents", tenders: []uuid.UUID{tender}, call: func(tenders portlc.TenderAccess, writes *write.Runner) error {
			_, _, err := (&Documents{tenders: tenders, writes: writes}).Record(ctx, id, key, tender, nil)
			return err
		}},
		{name: "decide on an addendum", tenders: []uuid.UUID{tender}, call: func(tenders portlc.TenderAccess, writes *write.Runner) error {
			_, _, err := (&Addenda{tenders: tenders, writes: writes}).Decide(ctx, id, key, tender, document, version, true, nil)
			return err
		}},
		{name: "move a version out of a lost source", tenders: []uuid.UUID{tender}, call: func(tenders portlc.TenderAccess, writes *write.Runner) error {
			_, _, err := (&Versions{tenders: tenders, writes: writes}).Move(ctx, id, key, tender, document, version, target, "r")
			return err
		}},
		{name: "move a version into a lost target", tenders: []uuid.UUID{tender, target}, call: func(tenders portlc.TenderAccess, writes *write.Runner) error {
			_, _, err := (&Versions{tenders: tenders, writes: writes}).Move(ctx, id, key, tender, document, version, target, "r")
			return err
		}},
	}
	for _, r := range routes {
		t.Run(r.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			keys := mocks.NewMockIdempotencyStore(ctrl)
			tx := mocks.NewMockTransactor(ctrl)
			tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
			keys.EXPECT().Lookup(gomock.Any(), tenant, "k").Return(&idempotency.Record{Fingerprint: "f",
				Result: &idempotency.Result{Status: 201, Type: resultVersion, ID: version}}, nil)
			tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
			for i, tid := range r.tenders {
				var err error
				if i == len(r.tenders)-1 {
					err = errcode.New(errcode.TenderNotFound, "")
				}
				tenders.EXPECT().Load(gomock.Any(), id, tid, access.LevelView, false).Return(lifecycle.Tender{ID: tid}, err)
			}

			// No store is wired: reading the stored result would fail the test.
			err := r.call(tenders, write.NewRunner(tx, keys))

			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, errcode.TenderNotFound, got.Code)
		})
	}
}

func TestCheckPartners(t *testing.T) {
	tenant, tender := uuid.New(), uuid.New()
	active, removed, other := uuid.New(), uuid.New(), uuid.New()
	item := func(partner *uuid.UUID) documents.Recording {
		return documents.Recording{UploadID: uuid.New(), PartnerID: partner}
	}

	newDocs := func(t *testing.T, calls int) *Documents {
		check := documentsmocks.NewMockPartnerCheck(gomock.NewController(t))
		check.EXPECT().IsActivePartner(gomock.Any(), tenant, tender, gomock.Any()).DoAndReturn(
			func(_ context.Context, _, _, id uuid.UUID) (bool, error) { return id == active, nil }).Times(calls)
		return (&Documents{}).WithPartners(check)
	}

	t.Run("items that name no partner call nothing", func(t *testing.T) {
		require.NoError(t, newDocs(t, 0).checkPartners(context.Background(), tenant, tender, []documents.Recording{item(nil), item(nil)}))
	})
	t.Run("a partner that is not removed passes", func(t *testing.T) {
		require.NoError(t, newDocs(t, 1).checkPartners(context.Background(), tenant, tender, []documents.Recording{item(nil), item(&active)}))
	})
	t.Run("a removed or unknown partner is refused with the pointer of its item", func(t *testing.T) {
		err := newDocs(t, 3).checkPartners(context.Background(), tenant, tender, []documents.Recording{item(&active), item(&removed), item(&other)})
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.ValidationFailed, e.Code)
		require.Len(t, e.Fields, 2)
		assert.Equal(t, "documents[1].partner_id", e.Fields[0].Field)
		assert.Equal(t, "documents[2].partner_id", e.Fields[1].Field)
	})
	t.Run("the check fails", func(t *testing.T) {
		down := errors.New("key service down")
		check := documentsmocks.NewMockPartnerCheck(gomock.NewController(t))
		check.EXPECT().IsActivePartner(gomock.Any(), tenant, tender, active).Return(false, down)
		err := (&Documents{}).WithPartners(check).checkPartners(context.Background(), tenant, tender, []documents.Recording{item(&active)})
		assert.ErrorIs(t, err, down)
	})
	t.Run("a build with no partner check refuses a partner", func(t *testing.T) {
		err := (&Documents{}).checkPartners(context.Background(), tenant, tender, []documents.Recording{item(&active)})
		e, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, errcode.ValidationFailed, e.Code)
	})
}
