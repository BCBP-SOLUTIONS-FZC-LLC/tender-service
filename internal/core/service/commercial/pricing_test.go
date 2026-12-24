package commercial

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// prNow is the date of the rig's fixed clock.
var prNow = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

// prRig is the Pricing service over mocks whose transactions run their function in place.
type prRig struct {
	svc     *Pricing
	store   *commercialmocks.MockPricingStore
	docs    *commercialmocks.MockPricingDocuments
	ktis    *commercialmocks.MockKeyVersions
	objects *mocks.MockObjectStore
	tenders *lifecyclemocks.MockTenderAccess
	keys    *mocks.MockIdempotencyStore
	id      identity.Identity
	tender  uuid.UUID
	handoff uuid.UUID
	kti     uuid.UUID
	boq     uuid.UUID
	est     uuid.UUID
	pkg     uuid.UUID

	entries   []evidence.Draft
	entryErr  error
	uploads   map[string][]byte
	uploadErr error
	lockErr   error
}

func newPrRig(t *testing.T) *prRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &prRig{
		store: commercialmocks.NewMockPricingStore(ctrl), docs: commercialmocks.NewMockPricingDocuments(ctrl),
		ktis: commercialmocks.NewMockKeyVersions(ctrl), objects: mocks.NewMockObjectStore(ctrl),
		tenders: lifecyclemocks.NewMockTenderAccess(ctrl), keys: mocks.NewMockIdempotencyStore(ctrl),
		id:     identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), RequestID: "req-1"},
		tender: uuid.New(), handoff: uuid.New(), kti: uuid.New(), boq: uuid.New(), est: uuid.New(), pkg: uuid.New(),
		uploads: map[string][]byte{},
	}
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		if r.entryErr != nil {
			return evidence.Entry{}, r.entryErr
		}
		r.entries = append(r.entries, d)
		return evidence.Entry{}, nil
	}).AnyTimes()
	locks := commercialmocks.NewMockVersionLocks(ctrl)
	locks.EXPECT().LockCitable(gomock.Any(), r.id.TenantID, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, []uuid.UUID) error { return r.lockErr }).AnyTimes()
	r.svc = NewPricing(PricingDeps{Tx: tx, Store: r.store, Documents: r.docs, Cited: locks, Keys: r.ktis, Objects: r.objects, Tenders: r.tenders,
		Evidence: log, Writes: write.NewRunner(tx, r.keys), Lease: time.Minute})
	r.svc.now = func() time.Time { return prNow }
	r.svc.newID = func() uuid.UUID { return r.handoff }
	return r
}

func prStr(s string) *string { return &s }

// writer expects the Tender read of a caller who may edit and the department check that admits them.
func (r *prRig) writer(state lifecycle.State) lifecycle.Tender {
	t := lifecycle.Tender{ID: r.tender, TenantID: r.id.TenantID, State: state}
	r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(t, nil)
	r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), r.id).Return(nil)
	return t
}

func (r *prRig) locked(t lifecycle.Tender) {
	r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(t, nil)
}

func (r *prRig) viewer(err error) {
	r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{ID: r.tender}, err)
}

func (r *prRig) entryTypes() []string {
	out := make([]string, len(r.entries))
	for i, e := range r.entries {
		out[i] = e.EntryType
	}
	return out
}

// version is a filed document version of the rig's Tender, named after the file it holds.
func (r *prRig) version(id uuid.UUID, name string) documents.Version {
	return documents.Version{ID: id, TenantID: r.id.TenantID, TenderID: &r.tender, Name: prStr(name), ScanState: documents.ScanClean,
		WrappedDataKey: prStr("vault:v1:k")}
}

// opens expects the bytes of a version to be read once.
func (r *prRig) opens(v documents.Version, body string) {
	r.docs.EXPECT().Open(gomock.Any(), r.id.TenantID, v).Return(io.NopCloser(bytes.NewReader([]byte(body))), nil)
}

// stores expects one object to be put, as one part, and keeps its bytes.
func (r *prRig) stores() {
	r.objects.EXPECT().StartUpload(gomock.Any(), commercial.BundleObjectKey(r.id.TenantID, r.handoff), gomock.Any()).DoAndReturn(
		func(_ context.Context, key string, _ map[string]string) (string, error) {
			return "up-" + key, r.uploadErr
		})
	r.objects.EXPECT().UploadPart(gomock.Any(), commercial.BundleObjectKey(r.id.TenantID, r.handoff), gomock.Any(), int32(1), gomock.Any()).DoAndReturn(
		func(_ context.Context, key, _ string, _ int32, body []byte) error {
			r.uploads[key] = bytes.Clone(body)
			return nil
		}).AnyTimes()
	r.objects.EXPECT().CompleteUpload(gomock.Any(), commercial.BundleObjectKey(r.id.TenantID, r.handoff), gomock.Any()).Return("v1", nil).AnyTimes()
}

func (r *prRig) sent() commercial.Handoff {
	return commercial.Handoff{ID: r.handoff, TenantID: r.id.TenantID, TenderID: r.tender, SentAt: prNow, SentByID: r.id.UserID,
		KTIVersionID: r.kti, VendorPrices: []commercial.VendorPrice{}, BundleObjectKey: commercial.BundleObjectKey(r.id.TenantID, r.handoff),
		BundleHash: "ab", RecordVersion: 1}
}

func (r *prRig) returned() commercial.Handoff {
	h := r.sent()
	at := prNow.Add(-time.Hour)
	d := uuid.New()
	h.ReturnedAt, h.PricedDeliverableID, h.RecordVersion = &at, &d, 2
	h.DirectCost, h.IndirectCost, h.RiskCost, h.Currency = prStr("1.00"), prStr("2.00"), prStr("3.00"), prStr("AED")
	return h
}

func unzip(t *testing.T, b []byte) map[string][]byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	require.NoError(t, err)
	out := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		require.NoError(t, err)
		body, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
		out[f.Name] = body
	}
	return out
}

func TestNewPricingDefaults(t *testing.T) {
	p := NewPricing(PricingDeps{})
	a, b := p.newID(), p.newID()
	assert.NotEqual(t, uuid.Nil, a)
	assert.NotEqual(t, a, b)
	assert.False(t, p.now().IsZero())
}

func TestPricingList(t *testing.T) {
	down := errors.New("database down")
	cursor := &portcomm.HandoffCursor{SentAt: prNow, ID: uuid.New()}
	t.Run("a page of 2 reads 3 and reports that more follow", func(t *testing.T) {
		r := newPrRig(t)
		r.viewer(nil)
		rows := []commercial.Handoff{r.sent(), r.sent(), r.sent()}
		r.store.EXPECT().ListHandoffs(gomock.Any(), r.id.TenantID, r.tender, cursor, 3).Return(rows, nil)
		got, more, err := r.svc.List(context.Background(), r.id, r.tender, cursor, 2)
		require.NoError(t, err)
		assert.True(t, more)
		assert.Equal(t, rows[:2], got)
	})
	t.Run("the last page reports no more", func(t *testing.T) {
		r := newPrRig(t)
		r.viewer(nil)
		r.store.EXPECT().ListHandoffs(gomock.Any(), r.id.TenantID, r.tender, nil, 3).Return([]commercial.Handoff{r.sent()}, nil)
		got, more, err := r.svc.List(context.Background(), r.id, r.tender, nil, 2)
		require.NoError(t, err)
		assert.False(t, more)
		assert.Len(t, got, 1)
	})
	t.Run("a caller without standing is refused before the store is read", func(t *testing.T) {
		r := newPrRig(t)
		r.viewer(errcode.New(errcode.TenderNotFound, ""))
		_, _, err := r.svc.List(context.Background(), r.id, r.tender, nil, 2)
		assertCode(t, err, errcode.TenderNotFound)
	})
	t.Run("the store fails", func(t *testing.T) {
		r := newPrRig(t)
		r.viewer(nil)
		r.store.EXPECT().ListHandoffs(gomock.Any(), r.id.TenantID, r.tender, nil, 3).Return(nil, down)
		_, _, err := r.svc.List(context.Background(), r.id, r.tender, nil, 2)
		assert.ErrorIs(t, err, down)
	})
}

func TestPricingGet(t *testing.T) {
	down := errors.New("signing failed")
	cases := []struct {
		name    string
		stored  func(r *prRig) (commercial.Handoff, error)
		presign error
		wantErr errcode.Code
		wantRaw error
	}{
		{name: "a hand-off of the Tender with a link to its package", stored: func(r *prRig) (commercial.Handoff, error) { return r.sent(), nil }},
		{name: "a hand-off of another Tender is not found", stored: func(r *prRig) (commercial.Handoff, error) {
			h := r.sent()
			h.TenderID = uuid.New()
			return h, nil
		}, wantErr: errcode.PricingHandoffNotFound},
		{name: "a missing hand-off is not found", stored: func(*prRig) (commercial.Handoff, error) {
			return commercial.Handoff{}, commercial.ErrNotFound
		}, wantErr: errcode.PricingHandoffNotFound},
		{name: "the store fails", stored: func(*prRig) (commercial.Handoff, error) { return commercial.Handoff{}, down }, wantRaw: down},
		{name: "a link that cannot be signed", stored: func(r *prRig) (commercial.Handoff, error) { return r.sent(), nil }, presign: down,
			wantErr: errcode.ObjectStoreUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newPrRig(t)
			r.viewer(nil)
			h, err := tc.stored(r)
			r.store.EXPECT().GetHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(h, err)
			if err == nil && h.TenderID == r.tender {
				r.objects.EXPECT().PresignGet(gomock.Any(), h.BundleObjectKey, "", 5*time.Minute).Return("https://objects/bundle", tc.presign)
			}
			got, url, err := r.svc.Get(context.Background(), r.id, r.tender, r.handoff)
			switch {
			case tc.wantRaw != nil:
				assert.ErrorIs(t, err, tc.wantRaw)
			case tc.wantErr != (errcode.Code{}):
				assertCode(t, err, tc.wantErr)
			default:
				require.NoError(t, err)
				assert.Equal(t, h, got)
				assert.Equal(t, "https://objects/bundle", url)
			}
		})
	}
	t.Run("a caller without standing is refused before the store is read", func(t *testing.T) {
		r := newPrRig(t)
		r.viewer(errcode.New(errcode.TenderNotFound, ""))
		_, _, err := r.svc.Get(context.Background(), r.id, r.tender, r.handoff)
		assertCode(t, err, errcode.TenderNotFound)
	})
}

func TestPricingStatus(t *testing.T) {
	down := errors.New("database down")
	change := prNow.Add(-time.Hour)
	before, after := change.Add(-time.Minute), change.Add(time.Minute)
	pkg := uuid.New()
	latest := uuid.New()
	diff := []commercial.StalePrice{{PackageID: pkg, PriceSent: prStr("100.00"), CurrencySent: prStr("AED"), PriceSelected: prStr("120.00"), CurrencySelected: prStr("AED")}}
	decision := uuid.New()
	cases := []struct {
		name     string
		flags    commercial.PricingFlags
		decision *time.Time
		want     PricingStatus
	}{
		{name: "a Tender with no hand-off", want: PricingStatus{Items: []portcomm.StalePrice{}}},
		{name: "a hand-off whose prices still match", flags: commercial.PricingFlags{HasHandoff: true, LatestHandoffID: &latest, LatestChange: &change},
			want: PricingStatus{HasHandoff: true, LatestHandoffID: &latest, LatestChangeAt: &change, Items: []portcomm.StalePrice{}}},
		{name: "a price that moved after the hand-off", flags: commercial.PricingFlags{HasHandoff: true, LatestHandoffID: &latest, Differing: diff, LatestChange: &change},
			want: PricingStatus{HasHandoff: true, Stale: true, LatestHandoffID: &latest, LatestChangeAt: &change, Items: diff}},
		{name: "a price decision sealed after the change clears the flag", flags: commercial.PricingFlags{HasHandoff: true, LatestHandoffID: &latest, Differing: diff, LatestChange: &change},
			decision: &after, want: PricingStatus{HasHandoff: true, LatestHandoffID: &latest, LatestChangeAt: &change, Items: []portcomm.StalePrice{}, DecisionID: &decision}},
		{name: "a price decision sealed before the change rests on superseded prices", flags: commercial.PricingFlags{HasHandoff: true, LatestHandoffID: &latest, Differing: diff, LatestChange: &change},
			decision: &before, want: PricingStatus{HasHandoff: true, Stale: true, LatestHandoffID: &latest, LatestChangeAt: &change, Items: diff, DecisionID: &decision, Superseded: true}},
		{name: "a price decision on a Tender with no hand-off can still rest on superseded prices", flags: commercial.PricingFlags{LatestChange: &change},
			decision: &before, want: PricingStatus{LatestChangeAt: &change, Items: []portcomm.StalePrice{}, DecisionID: &decision, Superseded: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newPrRig(t)
			r.viewer(nil)
			r.store.EXPECT().ReadPricingFlags(gomock.Any(), r.id.TenantID, r.tender).Return(tc.flags, nil)
			var id *uuid.UUID
			if tc.decision != nil {
				id = &decision
			}
			r.store.EXPECT().CurrentPriceDecision(gomock.Any(), r.id.TenantID, r.tender).Return(id, tc.decision, nil)
			got, err := r.svc.Status(context.Background(), r.id, r.tender)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	t.Run("a caller without standing is refused", func(t *testing.T) {
		r := newPrRig(t)
		r.viewer(errcode.New(errcode.TenderNotFound, ""))
		_, err := r.svc.Status(context.Background(), r.id, r.tender)
		assertCode(t, err, errcode.TenderNotFound)
	})
	t.Run("the flags read fails", func(t *testing.T) {
		r := newPrRig(t)
		r.viewer(nil)
		r.store.EXPECT().ReadPricingFlags(gomock.Any(), r.id.TenantID, r.tender).Return(commercial.PricingFlags{}, down)
		_, err := r.svc.Status(context.Background(), r.id, r.tender)
		assert.ErrorIs(t, err, down)
	})
	t.Run("the decision read fails", func(t *testing.T) {
		r := newPrRig(t)
		r.viewer(nil)
		r.store.EXPECT().ReadPricingFlags(gomock.Any(), r.id.TenantID, r.tender).Return(commercial.PricingFlags{}, nil)
		r.store.EXPECT().CurrentPriceDecision(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil, down)
		_, err := r.svc.Status(context.Background(), r.id, r.tender)
		assert.ErrorIs(t, err, down)
	})
}

func TestPricingFlagsAndLatestReturnedAreTheStoresReads(t *testing.T) {
	r := newPrRig(t)
	want := commercial.PricingFlags{HasHandoff: true}
	r.store.EXPECT().ReadPricingFlags(gomock.Any(), r.id.TenantID, r.tender).Return(want, nil)
	got, err := r.svc.Flags(context.Background(), r.id.TenantID, r.tender)
	require.NoError(t, err)
	assert.Equal(t, want, got)

	h := r.returned()
	r.store.EXPECT().LatestReturnedHandoff(gomock.Any(), r.id.TenantID, r.tender).Return(&h, nil)
	back, err := r.svc.LatestReturned(context.Background(), r.id.TenantID, r.tender)
	require.NoError(t, err)
	assert.Equal(t, &h, back)
}

// createSetup expects the reads a creation makes before the claim.
func (r *prRig) createSetup(estimate bool) (boq, est documents.Version) {
	r.writer(lifecycle.StateActive)
	r.ktis.EXPECT().LatestKeyVersion(gomock.Any(), r.id.TenantID, r.tender).Return(documents.KeyVersion{ID: r.kti, TenderID: r.tender}, nil)
	boq = r.version(r.boq, "boq.xlsx")
	r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.boq).Return(boq, nil)
	if estimate {
		est = r.version(r.est, "programme.mpp")
		r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.est).Return(est, nil)
	}
	return boq, est
}

func TestPricingCreate(t *testing.T) {
	down := errors.New("database down")
	key := &write.Key{Value: "k-1", Fingerprint: "f-1"}

	t.Run("the package is stored and the hand-off is recorded in one transaction with its evidence", func(t *testing.T) {
		r := newPrRig(t)
		in := NewHandoff{BoQVersionID: r.boq, ResourceEstimateVersionID: &r.est}
		boq, est := r.createSetup(true)
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(nil, nil).Times(2)
		r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Not(gomock.Nil())).Return(nil, nil).Times(2)
		r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
		amount, cur := "1500.00", "AED"
		r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return([]commercial.VendorPrice{{PackageID: r.pkg, Amount: &amount, Currency: &cur}}, nil)
		r.opens(boq, "boq-bytes")
		r.opens(est, "estimate-bytes")
		r.stores()
		r.locked(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive})
		var inserted commercial.Handoff
		r.store.EXPECT().InsertHandoff(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, h commercial.Handoff) error {
			inserted = h
			return nil
		})
		r.keys.EXPECT().Complete(gomock.Any(), r.id.TenantID, "k-1", idempotency.Result{Status: 201, Type: "pricing_handoff", ID: r.handoff}).Return(nil)
		stored := r.sent()
		r.store.EXPECT().GetHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(stored, nil)

		got, replayed, err := r.svc.Create(context.Background(), r.id, key, r.tender, in)

		require.NoError(t, err)
		assert.False(t, replayed)
		assert.Equal(t, stored, got)
		bundle := r.uploads[commercial.BundleObjectKey(r.id.TenantID, r.handoff)]
		require.NotEmpty(t, bundle)
		sum := sha256.Sum256(bundle)
		assert.Equal(t, hex.EncodeToString(sum[:]), inserted.BundleHash, "the row records the SHA-256 of the stored package")
		assert.Equal(t, commercial.BundleObjectKey(r.id.TenantID, r.handoff), inserted.BundleObjectKey)
		assert.Equal(t, r.handoff, inserted.ID)
		assert.Equal(t, r.id.TenantID, inserted.TenantID)
		assert.Equal(t, r.tender, inserted.TenderID)
		assert.Equal(t, r.id.UserID, inserted.SentByID)
		assert.Equal(t, r.kti, inserted.KTIVersionID)
		assert.Equal(t, prNow, inserted.SentAt)
		assert.Equal(t, []commercial.VendorPrice{{PackageID: r.pkg, Amount: &amount, Currency: &cur}}, inserted.VendorPrices)

		entries, err := zip.NewReader(bytes.NewReader(bundle), int64(len(bundle)))
		require.NoError(t, err)
		for _, f := range entries.File {
			assert.True(t, prNow.Equal(f.Modified), "%s carries the send time, not the time of the run", f.Name)
		}
		files := unzip(t, bundle)
		assert.Equal(t, "boq-bytes", string(files["bill_of_quantities/boq.xlsx"]))
		assert.Equal(t, "estimate-bytes", string(files["resource_estimate/programme.mpp"]))
		var prices []map[string]any
		require.NoError(t, json.Unmarshal(files["vendor_prices.json"], &prices))
		assert.Equal(t, []map[string]any{{"package_id": r.pkg.String(), "amount": "1500.00", "currency": "AED"}}, prices, "amounts stay in their own currency")
		var manifest map[string]any
		require.NoError(t, json.Unmarshal(files["manifest.json"], &manifest))
		assert.Equal(t, r.handoff.String(), manifest["handoff_id"])
		assert.Equal(t, r.kti.String(), manifest["kti_version_id"])
		assert.NotContains(t, manifest, "commercial_terms", "the Domain Profile names no pricing fields, so no terms are sent")
		assert.Len(t, files, 4)

		require.Equal(t, []string{commercial.EntryPricingHandoffMoved}, r.entryTypes())
		assert.Equal(t, commercial.HandoffMovedFacts(r.handoff, "", commercial.HandoffSent), r.entries[0].Payload)
		assert.Equal(t, r.tender, r.entries[0].ChainKey)
		assert.Equal(t, r.id.UserID, r.entries[0].Actor.SubjectID)
	})

	t.Run("a package without a resource estimate holds three files", func(t *testing.T) {
		r := newPrRig(t)
		in := NewHandoff{BoQVersionID: r.boq}
		boq, _ := r.createSetup(false)
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(nil, nil).Times(2)
		r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(nil, nil).Times(2)
		r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
		r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil)
		r.opens(boq, "boq-bytes")
		r.stores()
		r.locked(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive})
		r.store.EXPECT().InsertHandoff(gomock.Any(), gomock.Any()).Return(nil)
		r.keys.EXPECT().Complete(gomock.Any(), r.id.TenantID, "k-1", gomock.Any()).Return(nil)
		r.store.EXPECT().GetHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(r.sent(), nil)
		_, _, err := r.svc.Create(context.Background(), r.id, key, r.tender, in)
		require.NoError(t, err)
		files := unzip(t, r.uploads[commercial.BundleObjectKey(r.id.TenantID, r.handoff)])
		assert.Len(t, files, 3)
		assert.JSONEq(t, `[]`, string(files["vendor_prices.json"]), "a Tender with no selection sends an empty list")
	})

	t.Run("a repeated key answers the first hand-off before any check", func(t *testing.T) {
		r := newPrRig(t)
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(&idempotency.Record{Fingerprint: "f-1",
			Result: &idempotency.Result{Status: 201, Type: "pricing_handoff", ID: r.handoff}}, nil)
		first := r.sent()
		r.store.EXPECT().GetHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(first, nil)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{ID: r.tender}, nil)
		got, replayed, err := r.svc.Create(context.Background(), r.id, key, r.tender, NewHandoff{BoQVersionID: r.boq})
		require.NoError(t, err)
		assert.True(t, replayed)
		assert.Equal(t, first, got)
		assert.Empty(t, r.entries)
	})

	t.Run("a repeated key whose first hand-off is no longer found answers not found", func(t *testing.T) {
		r := newPrRig(t)
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(&idempotency.Record{Fingerprint: "f-1",
			Result: &idempotency.Result{Status: 201, Type: "pricing_handoff", ID: r.handoff}}, nil)
		r.store.EXPECT().GetHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(commercial.Handoff{}, commercial.ErrNotFound)
		r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelView, false).Return(lifecycle.Tender{ID: r.tender}, nil)
		_, replayed, err := r.svc.Create(context.Background(), r.id, key, r.tender, NewHandoff{BoQVersionID: r.boq})
		assertCode(t, err, errcode.PricingHandoffNotFound)
		assert.True(t, replayed, "the answer is a replay")
		assert.Empty(t, r.entries)
	})

	t.Run("a key used with another body is refused", func(t *testing.T) {
		r := newPrRig(t)
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(&idempotency.Record{Fingerprint: "other"}, nil)
		_, _, err := r.svc.Create(context.Background(), r.id, key, r.tender, NewHandoff{BoQVersionID: r.boq})
		assertCode(t, err, errcode.IdempotencyKeyReused)
	})

	t.Run("a key whose lease is live answers in flight", func(t *testing.T) {
		r := newPrRig(t)
		live := time.Date(2999, 1, 1, 0, 0, 0, 0, time.UTC)
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(&idempotency.Record{Fingerprint: "f-1", LeaseUntil: &live,
			ActsOnType: "pricing_handoff", ActsOnID: r.handoff}, nil).Times(2)
		r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(&idempotency.Record{Fingerprint: "f-1", LeaseUntil: &live}, nil)
		r.createSetup(false)
		_, _, err := r.svc.Create(context.Background(), r.id, key, r.tender, NewHandoff{BoQVersionID: r.boq})
		assertCode(t, err, errcode.IdempotencyKeyInFlight)
		assert.Empty(t, r.uploads, "no object is stored for a request that is in flight")
	})

	t.Run("a request whose lease lapsed is taken over and keeps its hand-off id", func(t *testing.T) {
		r := newPrRig(t)
		r.svc.newID = func() uuid.UUID { return uuid.New() }
		lapsed := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		rec := &idempotency.Record{Fingerprint: "f-1", LeaseUntil: &lapsed, ActsOnType: "pricing_handoff", ActsOnID: r.handoff}
		r.createSetup(false)
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(rec, nil).Times(2)
		r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(rec, nil).Times(2)
		r.keys.EXPECT().TakeOver(gomock.Any(), r.id.TenantID, "k-1", gomock.Any()).Return(nil)
		r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil)
		r.opens(r.version(r.boq, "boq.xlsx"), "boq-bytes")
		r.stores()
		r.locked(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive})
		var inserted commercial.Handoff
		r.store.EXPECT().InsertHandoff(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, h commercial.Handoff) error {
			inserted = h
			return nil
		})
		r.keys.EXPECT().Complete(gomock.Any(), r.id.TenantID, "k-1", idempotency.Result{Status: 201, Type: "pricing_handoff", ID: r.handoff}).Return(nil)
		r.store.EXPECT().GetHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(r.sent(), nil)
		_, _, err := r.svc.Create(context.Background(), r.id, key, r.tender, NewHandoff{BoQVersionID: r.boq})
		require.NoError(t, err)
		assert.Equal(t, r.handoff, inserted.ID, "the retry overwrites the object of the lapsed attempt")
	})

	t.Run("a missing key is refused", func(t *testing.T) {
		r := newPrRig(t)
		_, _, err := r.svc.Create(context.Background(), r.id, nil, r.tender, NewHandoff{BoQVersionID: r.boq})
		assertCode(t, err, errcode.IdempotencyKeyRequired)
	})

	// keyed expects the claim that precedes the reads of a refusal after it.
	free := func(r *prRig) {
		r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(nil, nil).AnyTimes()
	}
	refusals := []struct {
		name  string
		setup func(r *prRig)
		want  errcode.Code
		raw   error
		// committed is a failure after the effect transaction, which the mocks do not roll back.
		committed bool
	}{
		{name: "a caller outside Tender/BD", want: errcode.RoleInsufficient, setup: func(r *prRig) {
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(lifecycle.Tender{State: lifecycle.StateActive}, nil)
			r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), r.id).Return(errcode.New(errcode.RoleInsufficient, ""))
		}},
		{name: "a caller without edit standing", want: errcode.GrantLevelInsufficient, setup: func(r *prRig) {
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))
		}},
		{name: "a Tender the caller has no standing on", want: errcode.TenderNotFound, setup: func(r *prRig) {
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
		}},
		{name: "a closed Tender", want: errcode.TenderClosed, setup: func(r *prRig) { r.writer(lifecycle.StateLost) }},
		{name: "a Tender with no Key Tender Information version", want: errcode.PricingInputMissing, setup: func(r *prRig) {
			r.writer(lifecycle.StateActive)
			r.ktis.EXPECT().LatestKeyVersion(gomock.Any(), r.id.TenantID, r.tender).Return(documents.KeyVersion{}, documents.ErrNotFound)
		}},
		{name: "the version read fails", raw: down, setup: func(r *prRig) {
			r.writer(lifecycle.StateActive)
			r.ktis.EXPECT().LatestKeyVersion(gomock.Any(), r.id.TenantID, r.tender).Return(documents.KeyVersion{}, down)
		}},
		{name: "a bill of quantities that is not a document version", want: errcode.DocumentReferenceInvalid, setup: func(r *prRig) {
			r.writer(lifecycle.StateActive)
			r.ktis.EXPECT().LatestKeyVersion(gomock.Any(), r.id.TenantID, r.tender).Return(documents.KeyVersion{ID: r.kti}, nil)
			r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.boq).Return(documents.Version{}, documents.ErrNotFound)
		}},
		{name: "a bill of quantities of another Tender", want: errcode.DocumentReferenceInvalid, setup: func(r *prRig) {
			r.writer(lifecycle.StateActive)
			r.ktis.EXPECT().LatestKeyVersion(gomock.Any(), r.id.TenantID, r.tender).Return(documents.KeyVersion{ID: r.kti}, nil)
			other := uuid.New()
			v := r.version(r.boq, "boq.xlsx")
			v.TenderID = &other
			r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.boq).Return(v, nil)
		}},
		{name: "a bill of quantities with no Tender", want: errcode.DocumentReferenceInvalid, setup: func(r *prRig) {
			r.writer(lifecycle.StateActive)
			r.ktis.EXPECT().LatestKeyVersion(gomock.Any(), r.id.TenantID, r.tender).Return(documents.KeyVersion{ID: r.kti}, nil)
			v := r.version(r.boq, "boq.xlsx")
			v.TenderID = nil
			r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.boq).Return(v, nil)
		}},
		{name: "a deleted bill of quantities", want: errcode.DocumentReferenceInvalid, setup: func(r *prRig) {
			r.writer(lifecycle.StateActive)
			r.ktis.EXPECT().LatestKeyVersion(gomock.Any(), r.id.TenantID, r.tender).Return(documents.KeyVersion{ID: r.kti}, nil)
			v := r.version(r.boq, "boq.xlsx")
			v.DeletedAt = &prNow
			r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.boq).Return(v, nil)
		}},
		{name: "a purged bill of quantities", want: errcode.DocumentReferenceInvalid, setup: func(r *prRig) {
			r.writer(lifecycle.StateActive)
			r.ktis.EXPECT().LatestKeyVersion(gomock.Any(), r.id.TenantID, r.tender).Return(documents.KeyVersion{ID: r.kti}, nil)
			v := r.version(r.boq, "boq.xlsx")
			v.PurgedAt = &prNow
			r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.boq).Return(v, nil)
		}},
		{name: "a bill of quantities the scan blocked", want: errcode.DocumentBlocked, setup: func(r *prRig) {
			r.writer(lifecycle.StateActive)
			r.ktis.EXPECT().LatestKeyVersion(gomock.Any(), r.id.TenantID, r.tender).Return(documents.KeyVersion{ID: r.kti}, nil)
			v := r.version(r.boq, "boq.xlsx")
			v.ScanState = documents.ScanInfected
			r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.boq).Return(v, nil)
		}},
		{name: "a clean bill of quantities not yet encrypted", want: errcode.DocumentScanPending, setup: func(r *prRig) {
			r.writer(lifecycle.StateActive)
			r.ktis.EXPECT().LatestKeyVersion(gomock.Any(), r.id.TenantID, r.tender).Return(documents.KeyVersion{ID: r.kti}, nil)
			v := r.version(r.boq, "boq.xlsx")
			v.WrappedDataKey = nil
			r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.boq).Return(v, nil)
		}},
		{name: "the document read fails", raw: down, setup: func(r *prRig) {
			r.writer(lifecycle.StateActive)
			r.ktis.EXPECT().LatestKeyVersion(gomock.Any(), r.id.TenantID, r.tender).Return(documents.KeyVersion{ID: r.kti}, nil)
			r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.boq).Return(documents.Version{}, down)
		}},
		{name: "a resource estimate that is not a document version", want: errcode.DocumentReferenceInvalid, setup: func(r *prRig) {
			r.writer(lifecycle.StateActive)
			r.ktis.EXPECT().LatestKeyVersion(gomock.Any(), r.id.TenantID, r.tender).Return(documents.KeyVersion{ID: r.kti}, nil)
			r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.boq).Return(r.version(r.boq, "boq.xlsx"), nil)
			r.docs.EXPECT().Get(gomock.Any(), r.id.TenantID, r.est).Return(documents.Version{}, documents.ErrNotFound)
		}},
		{name: "the selected prices cannot be read", raw: down, setup: func(r *prRig) {
			r.createSetup(true)
			free(r)
			r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(nil, nil)
			r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
			r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, down)
		}},
		{name: "the bill of quantities cannot be opened", raw: down, setup: func(r *prRig) {
			boq, _ := r.createSetup(true)
			free(r)
			r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(nil, nil)
			r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
			r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil)
			r.docs.EXPECT().Open(gomock.Any(), r.id.TenantID, boq).Return(nil, down)
		}},
		{name: "the bill of quantities breaks while it is read", raw: down, setup: func(r *prRig) {
			boq, _ := r.createSetup(true)
			free(r)
			r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(nil, nil)
			r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
			r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil)
			r.docs.EXPECT().Open(gomock.Any(), r.id.TenantID, boq).Return(io.NopCloser(iotest.ErrReader(down)), nil)
		}},
		{name: "the resource estimate cannot be opened", raw: down, setup: func(r *prRig) {
			boq, est := r.createSetup(true)
			free(r)
			r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(nil, nil)
			r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
			r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil)
			r.opens(boq, "b")
			r.docs.EXPECT().Open(gomock.Any(), r.id.TenantID, est).Return(nil, down)
		}},
		{name: "the data key cannot be unwrapped", want: errcode.EncryptionUnavailable, setup: func(r *prRig) {
			boq, _ := r.createSetup(true)
			free(r)
			r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(nil, nil)
			r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
			r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil)
			r.docs.EXPECT().Open(gomock.Any(), r.id.TenantID, boq).Return(nil, errcode.New(errcode.EncryptionUnavailable, ""))
		}},
		{name: "the object is gone from the bucket", want: errcode.DocumentVersionNotFound, setup: func(r *prRig) {
			boq, _ := r.createSetup(true)
			free(r)
			r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(nil, nil)
			r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
			r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil)
			r.docs.EXPECT().Open(gomock.Any(), r.id.TenantID, boq).Return(nil, errcode.New(errcode.DocumentVersionNotFound, ""))
		}},
		{name: "the object store is down", want: errcode.ObjectStoreUnavailable, setup: func(r *prRig) {
			boq, est := r.createSetup(true)
			free(r)
			r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(nil, nil)
			r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
			r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil)
			r.opens(boq, "b")
			r.opens(est, "e")
			r.uploadErr = down
			r.stores()
		}},
		{name: "a Tender closed by the time it is locked leaves the stored object and writes no row", want: errcode.TenderClosed, setup: func(r *prRig) {
			boq, est := r.createSetup(true)
			free(r)
			r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(nil, nil).Times(2)
			r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
			r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil)
			r.opens(boq, "b")
			r.opens(est, "e")
			r.stores()
			r.locked(lifecycle.Tender{ID: r.tender, State: lifecycle.StateLapsed})
		}},
		{name: "the Tender lock fails", raw: down, setup: func(r *prRig) {
			boq, est := r.createSetup(true)
			free(r)
			r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(nil, nil).Times(2)
			r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
			r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil)
			r.opens(boq, "b")
			r.opens(est, "e")
			r.stores()
			r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{}, down)
		}},
		{name: "the insert fails", raw: down, setup: func(r *prRig) {
			boq, est := r.createSetup(true)
			free(r)
			r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(nil, nil).Times(2)
			r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
			r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil)
			r.opens(boq, "b")
			r.opens(est, "e")
			r.stores()
			r.locked(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive})
			r.store.EXPECT().InsertHandoff(gomock.Any(), gomock.Any()).Return(down)
		}},
		{name: "the evidence entry fails", raw: down, setup: func(r *prRig) {
			boq, est := r.createSetup(true)
			free(r)
			r.entryErr = down
			r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(nil, nil).Times(2)
			r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
			r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil)
			r.opens(boq, "b")
			r.opens(est, "e")
			r.stores()
			r.locked(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive})
			r.store.EXPECT().InsertHandoff(gomock.Any(), gomock.Any()).Return(nil)
		}},
		{name: "the hand-off cannot be read back", raw: down, committed: true, setup: func(r *prRig) {
			boq, est := r.createSetup(true)
			free(r)
			r.keys.EXPECT().Claim(gomock.Any(), r.id.TenantID, "k-1", "f-1", gomock.Any()).Return(nil, nil).Times(2)
			r.keys.EXPECT().SetPending(gomock.Any(), r.id.TenantID, "k-1", "pricing_handoff", r.handoff).Return(nil)
			r.store.EXPECT().SelectedVendorPrices(gomock.Any(), r.id.TenantID, r.tender).Return(nil, nil)
			r.opens(boq, "b")
			r.opens(est, "e")
			r.stores()
			r.locked(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive})
			r.store.EXPECT().InsertHandoff(gomock.Any(), gomock.Any()).Return(nil)
			r.keys.EXPECT().Complete(gomock.Any(), r.id.TenantID, "k-1", gomock.Any()).Return(nil)
			r.store.EXPECT().GetHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(commercial.Handoff{}, down)
		}},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			r := newPrRig(t)
			free(r)
			tc.setup(r)
			_, _, err := r.svc.Create(context.Background(), r.id, key, r.tender, NewHandoff{BoQVersionID: r.boq, ResourceEstimateVersionID: &r.est})
			if tc.raw != nil {
				assert.ErrorIs(t, err, tc.raw)
			} else {
				assertCode(t, err, tc.want)
			}
			if !tc.committed {
				assert.Empty(t, r.entryTypes(), "a refusal writes no evidence")
			}
		})
	}
}

func TestPricingCreateFailsWhenTheLapsedKeyCannotBeRead(t *testing.T) {
	down := errors.New("database down")
	r := newPrRig(t)
	r.createSetup(false)
	r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(nil, nil)
	r.keys.EXPECT().Lookup(gomock.Any(), r.id.TenantID, "k-1").Return(nil, down)
	_, _, err := r.svc.Create(context.Background(), r.id, &write.Key{Value: "k-1", Fingerprint: "f-1"}, r.tender, NewHandoff{BoQVersionID: r.boq})
	assert.ErrorIs(t, err, down)
}

func TestFileName(t *testing.T) {
	id := uuid.New()
	for name, tc := range map[string]struct {
		name *string
		want string
	}{
		"a plain name":                  {prStr("boq.xlsx"), "boq.xlsx"},
		"a path keeps its base name":    {prStr("../../etc/boq.xlsx"), "boq.xlsx"},
		"a windows path":                {prStr(`C:\work\boq.xlsx`), "boq.xlsx"},
		"a name that is only a dot":     {prStr("."), id.String()},
		"a name that is the parent dir": {prStr(".."), id.String()},
		"a name that is a slash":        {prStr("/"), id.String()},
		"no name":                       {nil, id.String()},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, fileName(documents.Version{ID: id, Name: tc.name}))
		})
	}
}

func TestPricingReturn(t *testing.T) {
	down := errors.New("database down")
	deliverable := uuid.New()
	res := commercial.PricedResult{DeliverableID: deliverable, DirectCost: "100.00", IndirectCost: "20.00", RiskCost: "5.50", Currency: "AED"}
	cases := []struct {
		name    string
		setup   func(r *prRig)
		version int64
		want    errcode.Code
		raw     error
		// committed is a failure after the transaction, which the mocks do not roll back.
		committed bool
	}{
		{name: "a caller outside Tender/BD", want: errcode.RoleInsufficient, setup: func(r *prRig) {
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(lifecycle.Tender{State: lifecycle.StateActive}, nil)
			r.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), r.id).Return(errcode.New(errcode.RoleInsufficient, ""))
		}},
		{name: "a caller with no standing on the Tender", want: errcode.TenderNotFound, setup: func(r *prRig) {
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
		}},
		{name: "a caller without edit standing", want: errcode.GrantLevelInsufficient, setup: func(r *prRig) {
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))
		}},
		{name: "the Tender lock fails", raw: down, setup: func(r *prRig) {
			r.writer(lifecycle.StateActive)
			r.tenders.EXPECT().Lock(gomock.Any(), r.id.TenantID, r.tender).Return(lifecycle.Tender{}, down)
		}},
		{name: "a missing hand-off", want: errcode.PricingHandoffNotFound, setup: func(r *prRig) {
			r.locked(r.writer(lifecycle.StateActive))
			r.store.EXPECT().LockHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(commercial.Handoff{}, commercial.ErrNotFound)
		}},
		{name: "a hand-off of another Tender", want: errcode.PricingHandoffNotFound, setup: func(r *prRig) {
			r.locked(r.writer(lifecycle.StateActive))
			h := r.sent()
			h.TenderID = uuid.New()
			r.store.EXPECT().LockHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(h, nil)
		}},
		{name: "the lock read fails", raw: down, setup: func(r *prRig) {
			r.locked(r.writer(lifecycle.StateActive))
			r.store.EXPECT().LockHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(commercial.Handoff{}, down)
		}},
		{name: "a hand-off that has returned answers already returned even with a stale version", version: 1, want: errcode.PricingHandoffAlreadyReturned, setup: func(r *prRig) {
			r.locked(r.writer(lifecycle.StateActive))
			r.store.EXPECT().LockHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(r.returned(), nil)
		}},
		{name: "a stale record version", version: 7, want: errcode.OptimisticLockConflict, setup: func(r *prRig) {
			r.locked(r.writer(lifecycle.StateActive))
			r.store.EXPECT().LockHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(r.sent(), nil)
		}},
		{name: "a Deliverable that is not native-file", version: 1, want: errcode.PricedDeliverableInvalid, setup: func(r *prRig) {
			r.locked(r.writer(lifecycle.StateActive))
			r.store.EXPECT().LockHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(r.sent(), nil)
			r.store.EXPECT().IsNativeFileDeliverable(gomock.Any(), r.id.TenantID, r.tender, deliverable).Return(false, nil)
		}},
		{name: "the Deliverable check fails", version: 1, raw: down, setup: func(r *prRig) {
			r.locked(r.writer(lifecycle.StateActive))
			r.store.EXPECT().LockHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(r.sent(), nil)
			r.store.EXPECT().IsNativeFileDeliverable(gomock.Any(), r.id.TenantID, r.tender, deliverable).Return(false, down)
		}},
		{name: "the write finds the row moved", version: 1, want: errcode.OptimisticLockConflict, setup: func(r *prRig) {
			r.locked(r.writer(lifecycle.StateActive))
			r.store.EXPECT().LockHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(r.sent(), nil)
			r.store.EXPECT().IsNativeFileDeliverable(gomock.Any(), r.id.TenantID, r.tender, deliverable).Return(true, nil)
			r.store.EXPECT().ReturnHandoff(gomock.Any(), r.id.TenantID, r.handoff, int64(1), prNow, res).Return(commercial.ErrNotFound)
		}},
		{name: "the write fails", version: 1, raw: down, setup: func(r *prRig) {
			r.locked(r.writer(lifecycle.StateActive))
			r.store.EXPECT().LockHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(r.sent(), nil)
			r.store.EXPECT().IsNativeFileDeliverable(gomock.Any(), r.id.TenantID, r.tender, deliverable).Return(true, nil)
			r.store.EXPECT().ReturnHandoff(gomock.Any(), r.id.TenantID, r.handoff, int64(1), prNow, res).Return(down)
		}},
		{name: "the evidence entry fails", version: 1, raw: down, setup: func(r *prRig) {
			r.entryErr = down
			r.locked(r.writer(lifecycle.StateActive))
			r.store.EXPECT().LockHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(r.sent(), nil)
			r.store.EXPECT().IsNativeFileDeliverable(gomock.Any(), r.id.TenantID, r.tender, deliverable).Return(true, nil)
			r.store.EXPECT().ReturnHandoff(gomock.Any(), r.id.TenantID, r.handoff, int64(1), prNow, res).Return(nil)
		}},
		{name: "the hand-off cannot be read back", version: 1, raw: down, committed: true, setup: func(r *prRig) {
			r.locked(r.writer(lifecycle.StateActive))
			r.store.EXPECT().LockHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(r.sent(), nil)
			r.store.EXPECT().IsNativeFileDeliverable(gomock.Any(), r.id.TenantID, r.tender, deliverable).Return(true, nil)
			r.store.EXPECT().ReturnHandoff(gomock.Any(), r.id.TenantID, r.handoff, int64(1), prNow, res).Return(nil)
			r.store.EXPECT().GetHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(commercial.Handoff{}, down)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newPrRig(t)
			tc.setup(r)
			_, err := r.svc.Return(context.Background(), r.id, r.tender, r.handoff, tc.version, res)
			if tc.raw != nil {
				assert.ErrorIs(t, err, tc.raw)
			} else {
				assertCode(t, err, tc.want)
			}
			if !tc.committed {
				assert.Empty(t, r.entryTypes(), "a refusal writes no evidence")
			}
		})
	}

	for _, state := range []lifecycle.State{lifecycle.StateActive, lifecycle.StateLost} {
		t.Run("the result is recorded with its move from sent to returned on a Tender in state "+string(state), func(t *testing.T) {
			r := newPrRig(t)
			t0 := r.writer(state)
			r.locked(t0)
			r.store.EXPECT().LockHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(r.sent(), nil)
			r.store.EXPECT().IsNativeFileDeliverable(gomock.Any(), r.id.TenantID, r.tender, deliverable).Return(true, nil)
			r.store.EXPECT().ReturnHandoff(gomock.Any(), r.id.TenantID, r.handoff, int64(1), prNow, res).Return(nil)
			back := r.returned()
			r.store.EXPECT().GetHandoff(gomock.Any(), r.id.TenantID, r.handoff).Return(back, nil)
			got, err := r.svc.Return(context.Background(), r.id, r.tender, r.handoff, 1, res)
			require.NoError(t, err)
			assert.Equal(t, back, got)
			require.Equal(t, []string{commercial.EntryPricingHandoffMoved}, r.entryTypes())
			assert.Equal(t, commercial.HandoffMovedFacts(r.handoff, commercial.HandoffSent, commercial.HandoffReturned), r.entries[0].Payload)
			assert.Equal(t, r.tender, r.entries[0].ChainKey)
		})
	}
}
