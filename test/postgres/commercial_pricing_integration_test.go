//go:build integration

package postgres_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	sealedfile "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

var prcDay = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// prcDocs reads the real document version rows and serves fixed bytes for every version.
type prcDocs struct{ store *pgdoc.Store }

func (d prcDocs) Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	return d.store.Get(ctx, tenantID, versionID)
}

func (prcDocs) Open(_ context.Context, _ uuid.UUID, v documents.Version) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("bytes of " + v.ID.String())), nil
}

type prcKeys struct {
	version documents.KeyVersion
	err     error
}

func (k prcKeys) LatestKeyVersion(context.Context, uuid.UUID, uuid.UUID) (documents.KeyVersion, error) {
	return k.version, k.err
}

// prcRecords issues and opens real data keys.
type prcRecords struct{ src *datakey.Source }

func (k prcRecords) RecordsDataKey(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID) (*libenv.DataKey, error) {
	return k.src.Key(row), nil
}

func (k prcRecords) UnwrapRecordsDataKey(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	return k.src.Unwrap(row, keys.WrappedKey(wrapped)), nil
}

type prcEnv struct {
	svc            *svccomm.Pricing
	store          *pgcomm.Store
	tenant, tender uuid.UUID
	ctx            context.Context
	bd             identity.Identity
	kti            uuid.UUID
	keys           *prcKeys
	uploads        map[string][]byte
	metadata       map[string]map[string]string
	records        prcRecords
	uploadErr      error
	onUpload       func()
	n              int
}

func newPrcEnv(t *testing.T) *prcEnv { return newPrcEnvLeasing(t, time.Minute) }

// newPrcEnvLeasing holds a keyed create's lease for the given time; a negative one has already lapsed when it is claimed,
// so a retry with the key takes it over without waiting.
func newPrcEnvLeasing(t *testing.T, lease time.Duration) *prcEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	bdDept := uuid.New()
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: bdDept}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	log := pgevidence.NewLog()
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, log, postgres.NewOutbox(), writes, openCrypto{})
	e := &prcEnv{ctx: asTenant(tenant), tenant: tenant, tender: tender, store: pgcomm.NewStore(pool), uploads: map[string][]byte{}, kti: uuid.New(),
		metadata: map[string]map[string]string{}, records: prcRecords{src: datakey.NewSource(t)}}
	e.keys = &prcKeys{version: documents.KeyVersion{ID: e.kti, TenderID: tender}}
	_, err := admin(t).Exec(context.Background(), `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, profile_version, protected)
		VALUES ($1, $2, $3, 1, 'v7', 'vault:v1:e30=')`, e.kti, tenant, tender)
	require.NoError(t, err)

	objects := mocks.NewMockObjectStore(ctrl)
	objects.EXPECT().StartUpload(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, key string, meta map[string]string) (string, error) {
			e.metadata[key] = meta
			if f := e.onUpload; f != nil {
				e.onUpload = nil
				f()
			}
			return "up", e.uploadErr
		}).AnyTimes()
	objects.EXPECT().UploadPart(gomock.Any(), gomock.Any(), "up", int32(1), gomock.Any()).DoAndReturn(
		func(_ context.Context, key, _ string, _ int32, body []byte) error {
			e.uploads[key] = bytes.Clone(body)
			return nil
		}).AnyTimes()
	objects.EXPECT().CompleteUpload(gomock.Any(), gomock.Any(), "up").Return("v1", nil).AnyTimes()
	e.svc = svccomm.NewPricing(svccomm.PricingDeps{
		Tx: tx, Store: e.store, Documents: prcDocs{store: pgdoc.NewStore(pool)}, Cited: pgdoc.NewStore(pool), Keys: e.keys, RecordKeys: e.records, Objects: objects,
		Tenders: svclc.NewGate(tenders), Evidence: log, Writes: writes, Lease: lease,
	})
	e.bd = identity.Identity{TenantID: tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{bdDept: identity.LevelPreparator}}
	return e
}

func (e *prcEnv) key() *write.Key {
	e.n++
	k := "prc-key-" + strconv.Itoa(e.n)
	return &write.Key{Value: k, Fingerprint: k}
}

func (e *prcEnv) document(t *testing.T, tender uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key,
		content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, name, scan_state,
		scan_completed_at, wrapped_data_key, data_key_version, encrypted_at, object_version_id)
		VALUES ($1, $2, $3, $4, 1, $5, $6, 4, 'application/pdf', now(), 'other', 'claim', 0, 'boq.xlsx', 'clean',
		now(), 'vault:v1:k', 1, now(), 'v1')`,
		id, e.tenant, tender, uuid.New(), "k-"+id.String(), id.String())
	require.NoError(t, err)
	return id
}

// §7.6.7 step 3 and §7.2.22 step 18: a hand-off packs only a clean, encrypted document.
func TestPricingHandoffPacksOnlyCleanEncryptedDocuments(t *testing.T) {
	refused := func(t *testing.T, e *prcEnv, boq uuid.UUID, estimate *uuid.UUID, code string) {
		_, _, err := e.svc.Create(e.ctx, e.bd, e.key(), e.tender, svccomm.NewHandoff{BoQVersionID: boq, ResourceEstimateVersionID: estimate})

		assert.Equal(t, code, codeName(t, err))
		assert.Zero(t, e.rows(t))
		assert.Zero(t, e.entries(t))
	}
	for state, code := range uncleanStates {
		t.Run(state+" bill of quantities", func(t *testing.T) {
			e := newPrcEnv(t)
			boq := e.document(t, e.tender)
			_, err := unguarded(t).Exec(context.Background(), `UPDATE document_version SET wrapped_data_key = NULL, data_key_version = NULL,
				encrypted_at = NULL, object_version_id = NULL WHERE id = $1`, boq)
			require.NoError(t, err)
			setScan(t, boq, state)

			refused(t, e, boq, nil, code)
			assert.Empty(t, e.uploads, "no package is stored")
		})
		t.Run(state+" resource estimate", func(t *testing.T) {
			e := newPrcEnv(t)
			boq, estimate := e.document(t, e.tender), e.document(t, e.tender)
			_, err := unguarded(t).Exec(context.Background(), `UPDATE document_version SET wrapped_data_key = NULL, data_key_version = NULL,
				encrypted_at = NULL, object_version_id = NULL WHERE id = $1`, estimate)
			require.NoError(t, err)
			setScan(t, estimate, state)

			refused(t, e, boq, &estimate, code)
			assert.Empty(t, e.uploads)
		})
	}
	t.Run("clean and not yet encrypted", func(t *testing.T) {
		e := newPrcEnv(t)
		boq := e.document(t, e.tender)
		_, err := unguarded(t).Exec(context.Background(), `UPDATE document_version SET wrapped_data_key = NULL, data_key_version = NULL,
			encrypted_at = NULL, object_version_id = NULL WHERE id = $1`, boq)
		require.NoError(t, err)

		refused(t, e, boq, nil, "DOCUMENT_SCAN_PENDING")
		assert.Empty(t, e.uploads)
	})
	t.Run("blocked after the first check", func(t *testing.T) {
		e := newPrcEnv(t)
		boq := e.document(t, e.tender)
		e.onUpload = func() {
			_, err := unguarded(t).Exec(context.Background(), `UPDATE document_version SET scan_state = 'infected' WHERE id = $1`, boq)
			require.NoError(t, err)
		}

		refused(t, e, boq, nil, "DOCUMENT_BLOCKED")
		assert.Nil(t, e.onUpload, "the verdict landed while the package was stored")
	})
}

func (e *prcEnv) sibling(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Sibling', now())`, id, e.tenant)
	require.NoError(t, err)
	return id
}

// deliverable adds a Deliverable of the Tender; native says whether it holds a native file.
func (e *prcEnv) deliverable(t *testing.T, native bool) uuid.UUID {
	t.Helper()
	stage := insertStage(t, e.tenant, e.tender, "bid_preparation", false)
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, owning_department_id, native_file) VALUES ($1, $2, $3, $4, $5, 'Priced bill', 'v1', 'not_generatable', $6, $7)`,
		id, e.tenant, e.tender, stage, "bill_"+id.String(), uuid.New(), native)
	require.NoError(t, err)
	return id
}

// pkg adds a Package of the Tender with one invitation; the offer is selected when amount is set.
func (e *prcEnv) pkg(t *testing.T, amount string) (pkg, invitation uuid.UUID) {
	t.Helper()
	pkg, invitation, vendor := uuid.New(), uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
		VALUES ($1, $2, $3, (SELECT count(*) + 1 FROM package WHERE tender_id = $3), 'Civil', $4)`, pkg, e.tenant, e.tender, uuid.New())
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO vendor_copy (id, tenant_id, name, source_version, restore_epoch) VALUES ($1, $2, 'Vendor', 1, 0)`,
		vendor, e.tenant)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO invitation (id, tenant_id, package_id, vendor_id, round) VALUES ($1, $2, $3, $4, 1)`,
		invitation, e.tenant, pkg, vendor)
	require.NoError(t, err)
	if amount != "" {
		e.selectOffer(t, invitation, amount)
	}
	return pkg, invitation
}

func (e *prcEnv) selectOffer(t *testing.T, invitation uuid.UUID, amount string) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE invitation SET offer_amount = $2, offer_currency = 'AED', selected_at = $3 WHERE id = $1`,
		invitation, amount, prcDay)
	require.NoError(t, err)
}

func (e *prcEnv) create(t *testing.T) commercial.Handoff {
	t.Helper()
	h, replayed, err := e.svc.Create(e.ctx, e.bd, e.key(), e.tender, svccomm.NewHandoff{BoQVersionID: e.document(t, e.tender)})
	require.NoError(t, err)
	require.False(t, replayed)
	return h
}

func (e *prcEnv) entries(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PricingHandoffMoved'`, e.tender).Scan(&n))
	return n
}

func (e *prcEnv) rows(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM pricing_handoff WHERE tender_id = $1`, e.tender).Scan(&n))
	return n
}

func prcStr(s string) *string { return &s }

func TestPricingCreateStoresThePackageAndRecordsTheHandoff(t *testing.T) {
	e := newPrcEnv(t)
	pkg, _ := e.pkg(t, "450.00")
	boq, estimate := e.document(t, e.tender), e.document(t, e.tender)

	h, replayed, err := e.svc.Create(e.ctx, e.bd, e.key(), e.tender, svccomm.NewHandoff{BoQVersionID: boq, ResourceEstimateVersionID: &estimate})

	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, commercial.HandoffSent, h.State())
	assert.Equal(t, e.kti, h.KTIVersionID)
	assert.Equal(t, e.bd.UserID, h.SentByID)
	assert.EqualValues(t, 1, h.RecordVersion)
	assert.Equal(t, []commercial.VendorPrice{{PackageID: pkg, Amount: prcStr("450.00"), Currency: prcStr("AED")}}, h.VendorPrices)
	assert.Equal(t, commercial.BundleObjectKey(e.tenant, h.ID), h.BundleObjectKey)

	sealed, ok := e.uploads[h.BundleObjectKey]
	require.True(t, ok, "the package is stored before the transaction")
	key := e.records.src.Unwrap(h.ID, keys.WrappedKey(e.metadata[h.BundleObjectKey]["wrapped-data-key"]))
	body, err := io.ReadAll(sealedfile.NewDecryptReader(key, sealedfile.PlainSize(int64(len(sealed))), bytes.NewReader(sealed)))
	require.NoError(t, err)
	assert.NotContains(t, string(sealed), "vendor_prices.json", "no entry of the archive is readable in the stored object")
	sum := sha256.Sum256(body)
	assert.Equal(t, hex.EncodeToString(sum[:]), h.BundleHash, "the hash is of the package before encryption")
	assert.EqualValues(t, len(body), h.BundleSizeBytes, "so is the size")
	assert.Equal(t, []uuid.UUID{boq, estimate}, h.BundleVersionIDs, "the packed versions are kept with the row")
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	require.NoError(t, err)
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	assert.ElementsMatch(t, []string{"bill_of_quantities/boq.xlsx", "resource_estimate/boq.xlsx", "vendor_prices.json", "manifest.json"}, names)

	assert.Equal(t, 1, e.rows(t))
	assert.Equal(t, 1, e.entries(t), "the move is on the Tender's chain")
	var stored int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT jsonb_array_length(vendor_prices) FROM pricing_handoff WHERE id = $1`, h.ID).Scan(&stored))
	assert.Equal(t, 1, stored)
}

// §7.6.7 step 6: the packed versions are read again at every read of the hand-off and its package.
func TestPricingPackageClosesWhenAPackedVersionIsBlockedAndStaysWithItsTenant(t *testing.T) {
	e, other := newPrcEnv(t), newPrcEnv(t)
	boq := e.document(t, e.tender)
	h, _, err := e.svc.Create(e.ctx, e.bd, e.key(), e.tender, svccomm.NewHandoff{BoQVersionID: boq})
	require.NoError(t, err)

	_, _, err = other.svc.Content(other.ctx, other.bd, other.tender, h.ID)
	assert.Equal(t, "PRICING_HANDOFF_NOT_FOUND", codeName(t, err), "another tenant's package is not found")

	setScan(t, boq, "infected")
	_, err = e.svc.Get(e.ctx, e.bd, e.tender, h.ID)
	assert.Equal(t, "DOCUMENT_BLOCKED", codeName(t, err))
	_, _, err = e.svc.Content(e.ctx, e.bd, e.tender, h.ID)
	assert.Equal(t, "DOCUMENT_BLOCKED", codeName(t, err))
}

func TestPricingCreateWithTheSameKeyAnswersTheFirstHandoff(t *testing.T) {
	e := newPrcEnv(t)
	key, boq := e.key(), e.document(t, e.tender)
	first, replayed, err := e.svc.Create(e.ctx, e.bd, key, e.tender, svccomm.NewHandoff{BoQVersionID: boq})
	require.NoError(t, err)
	require.False(t, replayed)

	again, replayed, err := e.svc.Create(e.ctx, e.bd, key, e.tender, svccomm.NewHandoff{BoQVersionID: boq})

	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, first.ID, again.ID)
	assert.Equal(t, 1, e.rows(t), "a repeat makes no second hand-off")
	assert.Equal(t, 1, e.entries(t))
}

func TestPricingCreateRefusalsWriteNothing(t *testing.T) {
	e := newPrcEnv(t)
	other := e.sibling(t)
	outsider := identity.Identity{TenantID: e.tenant, UserID: uuid.New()}
	for _, tc := range []struct {
		name     string
		who      identity.Identity
		boq      func() uuid.UUID
		estimate func() *uuid.UUID
		kti      error
		want     string
	}{
		{name: "a bill of quantities of another Tender", who: e.bd, boq: func() uuid.UUID { return e.document(t, other) }, want: "DOCUMENT_REFERENCE_INVALID"},
		{name: "a bill of quantities that does not exist", who: e.bd, boq: uuid.New, want: "DOCUMENT_REFERENCE_INVALID"},
		{name: "a quarantined bill of quantities, which never leaves the platform", who: e.bd, boq: func() uuid.UUID {
			id := e.document(t, e.tender)
			_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'quarantined',
				quarantine_reason = 'malware' WHERE id = $1`, id)
			require.NoError(t, err)
			return id
		}, want: "DOCUMENT_REFERENCE_INVALID"},
		{name: "a Tender with no Key Tender Information", who: e.bd, boq: func() uuid.UUID { return e.document(t, e.tender) }, kti: documents.ErrNotFound,
			want: "PRICING_INPUT_MISSING"},
		{name: "a caller with no standing on the Tender", who: outsider, boq: func() uuid.UUID { return e.document(t, e.tender) }, want: "TENDER_NOT_FOUND"},
		{name: "a quarantined resource estimate", who: e.bd, boq: func() uuid.UUID { return e.document(t, e.tender) },
			estimate: func() *uuid.UUID {
				id := e.document(t, e.tender)
				_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'quarantined',
					quarantine_reason = 'malware' WHERE id = $1`, id)
				require.NoError(t, err)
				return &id
			}, want: "DOCUMENT_REFERENCE_INVALID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e.keys.err = tc.kti
			defer func() { e.keys.err = nil }()
			in := svccomm.NewHandoff{BoQVersionID: tc.boq()}
			if tc.estimate != nil {
				in.ResourceEstimateVersionID = tc.estimate()
			}
			_, _, err := e.svc.Create(e.ctx, tc.who, e.key(), e.tender, in)
			assert.Equal(t, tc.want, codeName(t, err))
			assert.Zero(t, e.rows(t))
			assert.Zero(t, e.entries(t))
		})
	}
}

func TestPricingReturnWritesTheResultOnce(t *testing.T) {
	e := newPrcEnv(t)
	h := e.create(t)
	native, plain := e.deliverable(t, true), e.deliverable(t, false)
	res := commercial.PricedResult{DeliverableID: native, DirectCost: "1000.00", IndirectCost: "200.50", RiskCost: "0.00", Currency: "AED"}

	_, err := e.svc.Return(e.ctx, e.bd, e.tender, h.ID, h.RecordVersion, commercial.PricedResult{DeliverableID: plain, DirectCost: "1.00", IndirectCost: "1.00", RiskCost: "1.00", Currency: "AED"})
	assert.Equal(t, "PRICED_DELIVERABLE_INVALID", codeName(t, err), "a Deliverable without a native file")
	_, err = e.svc.Return(e.ctx, e.bd, e.tender, h.ID, h.RecordVersion+7, res)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	_, err = e.svc.Return(e.ctx, e.bd, e.tender, uuid.New(), 1, res)
	assert.Equal(t, "PRICING_HANDOFF_NOT_FOUND", codeName(t, err))
	_, err = e.svc.Return(e.ctx, e.bd, e.sibling(t), h.ID, h.RecordVersion, res)
	assert.Contains(t, []string{"PRICING_HANDOFF_NOT_FOUND", "TENDER_NOT_FOUND"}, codeName(t, err), "a hand-off is read through its own Tender only")
	assert.Equal(t, 1, e.entries(t), "no refusal appended an entry")

	got, err := e.svc.Return(e.ctx, e.bd, e.tender, h.ID, h.RecordVersion, res)
	require.NoError(t, err)
	assert.Equal(t, commercial.HandoffReturned, got.State())
	assert.EqualValues(t, h.RecordVersion+1, got.RecordVersion)
	assert.Equal(t, prcStr("1000.00"), got.DirectCost)
	assert.Equal(t, prcStr("200.50"), got.IndirectCost)
	assert.Equal(t, prcStr("0.00"), got.RiskCost)
	assert.Equal(t, prcStr("AED"), got.Currency)
	assert.Equal(t, &native, got.PricedDeliverableID)
	require.NotNil(t, got.ReturnedAt)
	assert.Equal(t, 2, e.entries(t))

	_, err = e.svc.Return(e.ctx, e.bd, e.tender, h.ID, got.RecordVersion, res)
	assert.Equal(t, "PRICING_HANDOFF_ALREADY_RETURNED", codeName(t, err))
	_, err = e.svc.Return(e.ctx, e.bd, e.tender, h.ID, h.RecordVersion, res)
	assert.Equal(t, "PRICING_HANDOFF_ALREADY_RETURNED", codeName(t, err), "a repeat with the old version is a return already made")
	assert.Equal(t, 2, e.entries(t))

	err = e.store.ReturnHandoff(e.ctx, e.tenant, h.ID, got.RecordVersion, prcDay, res)
	assert.ErrorIs(t, err, commercial.ErrNotFound, "the result columns are written once: a returned hand-off matches no row")
	var direct string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT direct_cost::text FROM pricing_handoff WHERE id = $1`, h.ID).Scan(&direct))
	assert.Equal(t, "1000.00", direct)
}

func TestPricingReturnOfAClosedTenderIsAllowed(t *testing.T) {
	e := newPrcEnv(t)
	h := e.create(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, e.tender)
	require.NoError(t, err)

	got, err := e.svc.Return(e.ctx, e.bd, e.tender, h.ID, h.RecordVersion, commercial.PricedResult{
		DeliverableID: e.deliverable(t, true), DirectCost: "1.00", IndirectCost: "1.00", RiskCost: "1.00", Currency: "AED"})

	require.NoError(t, err)
	assert.Equal(t, commercial.HandoffReturned, got.State())
	_, _, err = e.svc.Create(e.ctx, e.bd, e.key(), e.tender, svccomm.NewHandoff{BoQVersionID: e.document(t, e.tender)})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed Tender sends no new hand-off")
}

func TestPricingListIsLatestFirstAndPagesByCursor(t *testing.T) {
	e := newPrcEnv(t)
	at := func(m int) time.Time { return prcDay.Add(time.Duration(m) * time.Minute) }
	ids := make([]uuid.UUID, 4)
	for i := range ids {
		ids[i] = uuid.New()
	}
	// The last two share a send time, so the id breaks the tie.
	sent := []time.Time{at(0), at(10), at(20), at(20)}
	for i, id := range ids {
		require.NoError(t, e.store.InsertHandoff(e.ctx, commercial.Handoff{ID: id, TenantID: e.tenant, TenderID: e.tender, SentAt: sent[i], SentByID: e.bd.UserID,
			KTIVersionID: e.kti, VendorPrices: []commercial.VendorPrice{}, BundleObjectKey: "k" + id.String(), BundleHash: strings.Repeat("a", 64)}))
	}
	tied := []uuid.UUID{ids[2], ids[3]}
	if tied[0].String() < tied[1].String() {
		tied[0], tied[1] = tied[1], tied[0]
	}
	want := []uuid.UUID{tied[0], tied[1], ids[1], ids[0]}

	var got []uuid.UUID
	var after *portcomm.HandoffCursor
	for pages := 0; pages < 10; pages++ {
		page, err := e.store.ListHandoffs(e.ctx, e.tenant, e.tender, after, 2)
		require.NoError(t, err)
		for _, h := range page {
			got = append(got, h.ID)
		}
		if len(page) < 2 {
			break
		}
		last := page[len(page)-1]
		after = &portcomm.HandoffCursor{SentAt: last.SentAt, ID: last.ID}
	}
	assert.Equal(t, want, got)

	page, more, err := e.svc.List(e.ctx, e.bd, e.tender, nil, 3)
	require.NoError(t, err)
	assert.True(t, more)
	assert.Len(t, page, 3)

	latest, err := e.store.LatestReturnedHandoff(e.ctx, e.tenant, e.tender)
	require.NoError(t, err)
	assert.Nil(t, latest, "none has returned")
}

func TestPricingListHoldsOnlyTheHandoffsOfThePathTenderAndTenant(t *testing.T) {
	e := newPrcEnv(t)
	other := newPrcEnv(t)
	sibling := e.sibling(t)
	insert := func(env *prcEnv, tender uuid.UUID) uuid.UUID {
		id := uuid.New()
		require.NoError(t, env.store.InsertHandoff(env.ctx, commercial.Handoff{ID: id, TenantID: env.tenant, TenderID: tender, SentAt: prcDay, SentByID: env.bd.UserID,
			KTIVersionID: env.kti, VendorPrices: []commercial.VendorPrice{}, BundleObjectKey: "k" + id.String(), BundleHash: strings.Repeat("c", 64)}))
		return id
	}
	mine, mineToo := insert(e, e.tender), insert(e, e.tender)
	onSibling := insert(e, sibling)
	foreign := insert(other, other.tender)

	got, more, err := e.svc.List(e.ctx, e.bd, e.tender, nil, 50)

	require.NoError(t, err)
	assert.False(t, more)
	var ids []uuid.UUID
	for _, h := range got {
		ids = append(ids, h.ID)
		assert.Equal(t, e.tender, h.TenderID, "every hand-off belongs to the path Tender")
		assert.Equal(t, e.tenant, h.TenantID)
	}
	assert.ElementsMatch(t, []uuid.UUID{mine, mineToo}, ids)
	assert.NotContains(t, ids, onSibling)
	assert.NotContains(t, ids, foreign, "another tenant's hand-off never appears")

	onOther, err := e.store.ListHandoffs(e.ctx, e.tenant, sibling, nil, 50)
	require.NoError(t, err)
	require.Len(t, onOther, 1, "the second Tender's list holds its own hand-off only")
	assert.Equal(t, onSibling, onOther[0].ID)
	crossed, err := e.store.ListHandoffs(e.ctx, other.tenant, other.tender, nil, 50)
	require.NoError(t, err)
	assert.Empty(t, crossed, "another tenant's Tender lists nothing under this tenant's session")
}

func TestPricingCreateOnATenderThatHasAHandoffMakesANewOneAndKeepsTheEarlier(t *testing.T) {
	e := newPrcEnv(t)
	first := e.create(t)

	second, replayed, err := e.svc.Create(e.ctx, e.bd, e.key(), e.tender, svccomm.NewHandoff{BoQVersionID: e.document(t, e.tender)})

	require.NoError(t, err)
	assert.False(t, replayed)
	assert.NotEqual(t, first.ID, second.ID, "a second hand-off is a new record")
	assert.False(t, second.SentAt.Before(first.SentAt), "the new hand-off is the later one")
	assert.Equal(t, 2, e.rows(t))
	assert.Equal(t, 2, e.entries(t))
	kept, err := e.store.GetHandoff(e.ctx, e.tenant, first.ID)
	require.NoError(t, err)
	assert.Equal(t, commercial.HandoffSent, kept.State(), "the earlier hand-off stays as it was")
	assert.Equal(t, first.BundleHash, kept.BundleHash)
	listed, _, err := e.svc.List(e.ctx, e.bd, e.tender, nil, 50)
	require.NoError(t, err)
	var ids []uuid.UUID
	for _, h := range listed {
		ids = append(ids, h.ID)
	}
	assert.ElementsMatch(t, []uuid.UUID{first.ID, second.ID}, ids)
}

func TestPricingLatestReturnedIsTheLatestHandoffThatReturned(t *testing.T) {
	e := newPrcEnv(t)
	deliverable := e.deliverable(t, true)
	insert := func(m int) uuid.UUID {
		id := uuid.New()
		require.NoError(t, e.store.InsertHandoff(e.ctx, commercial.Handoff{ID: id, TenantID: e.tenant, TenderID: e.tender, SentAt: prcDay.Add(time.Duration(m) * time.Minute),
			SentByID: e.bd.UserID, KTIVersionID: e.kti, VendorPrices: []commercial.VendorPrice{}, BundleObjectKey: "k" + id.String(), BundleHash: strings.Repeat("b", 64)}))
		return id
	}
	older, newer := insert(0), insert(10)
	res := commercial.PricedResult{DeliverableID: deliverable, DirectCost: "5.00", IndirectCost: "6.00", RiskCost: "7.00", Currency: "AED"}
	require.NoError(t, e.store.ReturnHandoff(e.ctx, e.tenant, older, 1, prcDay, res))

	got, err := e.store.LatestReturnedHandoff(e.ctx, e.tenant, e.tender)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, older, got.ID, "the newer hand-off has not returned")

	require.NoError(t, e.store.ReturnHandoff(e.ctx, e.tenant, newer, 1, prcDay, res))
	got, err = e.store.LatestReturnedHandoff(e.ctx, e.tenant, e.tender)
	require.NoError(t, err)
	assert.Equal(t, newer, got.ID)

	native, err := e.store.IsNativeFileDeliverable(e.ctx, e.tenant, e.tender, deliverable)
	require.NoError(t, err)
	assert.True(t, native)
	native, err = e.store.IsNativeFileDeliverable(e.ctx, e.tenant, e.tender, e.deliverable(t, false))
	require.NoError(t, err)
	assert.False(t, native)
	native, err = e.store.IsNativeFileDeliverable(e.ctx, e.tenant, e.sibling(t), deliverable)
	require.NoError(t, err)
	assert.False(t, native, "a Deliverable of another Tender is not native here")
	native, err = e.store.IsNativeFileDeliverable(e.ctx, e.tenant, e.tender, uuid.New())
	require.NoError(t, err)
	assert.False(t, native, "an unknown Deliverable is not native")
}

func TestPricingHandoffOfAnotherTenantIsNotFound(t *testing.T) {
	e := newPrcEnv(t)
	h := e.create(t)

	_, err := e.store.GetHandoff(asTenant(uuid.New()), e.tenant, h.ID)

	assert.ErrorIs(t, err, commercial.ErrNotFound, "row-level security hides it")
}

func TestPricingStatusReadsOnlyItsOwnTenderAndOrdersPackagesByID(t *testing.T) {
	e, other := newPrcEnv(t), newPrcEnv(t)
	other.pkg(t, "")
	_, foreign := other.pkg(t, "")
	other.create(t)
	other.selectOffer(t, foreign, "999.00")
	first, one := e.pkg(t, "")
	second, two := e.pkg(t, "")
	e.create(t)
	sibling := e.sibling(t)
	e.selectOffer(t, one, "10.00")
	e.selectOffer(t, two, "20.00")

	st, err := e.svc.Status(e.ctx, e.bd, e.tender)

	require.NoError(t, err)
	want := []string{first.String(), second.String()}
	slices.Sort(want)
	require.Len(t, st.Items, 2, "another tenant's selection is not listed")
	assert.Equal(t, want, []string{st.Items[0].PackageID.String(), st.Items[1].PackageID.String()})
	st, err = e.svc.Status(e.ctx, e.bd, sibling)
	require.NoError(t, err)
	assert.False(t, st.HasHandoff, "another Tender's hand-off is not read")
	assert.Empty(t, st.Items)
}

func TestPricingResultOfAnotherTenantsHandoffIsNotFound(t *testing.T) {
	e, other := newPrcEnv(t), newPrcEnv(t)
	h := e.create(t)

	_, err := other.svc.Return(other.ctx, other.bd, other.tender, h.ID, h.RecordVersion, commercial.PricedResult{
		DeliverableID: other.deliverable(t, true), DirectCost: "1.00", IndirectCost: "1.00", RiskCost: "1.00", Currency: "AED"})

	assert.Equal(t, "PRICING_HANDOFF_NOT_FOUND", codeName(t, err))
	got, err := e.store.GetHandoff(e.ctx, e.tenant, h.ID)
	require.NoError(t, err)
	assert.Equal(t, h.RecordVersion, got.RecordVersion)
}

func TestPricingTwoResultsAtOnceWriteOnce(t *testing.T) {
	e := newPrcEnv(t)
	h := e.create(t)
	res := commercial.PricedResult{DeliverableID: e.deliverable(t, true), DirectCost: "1.00", IndirectCost: "1.00", RiskCost: "1.00", Currency: "AED"}
	send := func() error {
		_, err := e.svc.Return(e.ctx, e.bd, e.tender, h.ID, h.RecordVersion, res)
		return err
	}

	errs := holdRow(t, `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE`, e.tender, "", send, send)

	if errs[0] == nil {
		errs[0], errs[1] = errs[1], errs[0]
	}
	assert.Equal(t, "PRICING_HANDOFF_ALREADY_RETURNED", codeName(t, errs[0]))
	require.NoError(t, errs[1])
	assert.Equal(t, 2, e.entries(t), "the hand-off and one result")
}

func TestPricingStatusComparesTheLatestHandoffWithTheSelectedPrices(t *testing.T) {
	e := newPrcEnv(t)

	st, err := e.svc.Status(e.ctx, e.bd, e.tender)
	require.NoError(t, err)
	assert.False(t, st.HasHandoff)
	assert.False(t, st.Stale)
	assert.Equal(t, []portcomm.StalePrice{}, st.Items, "a Tender never priced has no differing price")
	assert.Nil(t, st.LatestChangeAt, "a Tender with no selection has no price change")
	assert.Nil(t, st.DecisionID)

	pkg, invitation := e.pkg(t, "")
	e.create(t)
	st, err = e.svc.Status(e.ctx, e.bd, e.tender)
	require.NoError(t, err)
	assert.True(t, st.HasHandoff)
	assert.False(t, st.Stale, "nothing selected and nothing sent")

	e.selectOffer(t, invitation, "450.00")
	st, err = e.svc.Status(e.ctx, e.bd, e.tender)
	require.NoError(t, err)
	assert.True(t, st.Stale, "a price selected after the hand-off")
	assert.Equal(t, []portcomm.StalePrice{{PackageID: pkg, PriceSelected: prcStr("450.00"), CurrencySelected: prcStr("AED")}}, st.Items)
	require.NotNil(t, st.LatestChangeAt)
	assert.True(t, st.LatestChangeAt.Equal(prcDay))

	second := e.create(t)
	assert.Equal(t, []commercial.VendorPrice{{PackageID: pkg, Amount: prcStr("450.00"), Currency: prcStr("AED")}}, second.VendorPrices)
	st, err = e.svc.Status(e.ctx, e.bd, e.tender)
	require.NoError(t, err)
	assert.False(t, st.Stale, "the latest hand-off holds the selected price")
	require.NotNil(t, st.LatestHandoffID)
	assert.Equal(t, second.ID, *st.LatestHandoffID)

	e.selectOffer(t, invitation, "460.00")
	st, err = e.svc.Status(e.ctx, e.bd, e.tender)
	require.NoError(t, err)
	require.Len(t, st.Items, 1)
	assert.Equal(t, prcStr("450.00"), st.Items[0].PriceSent)
	assert.Equal(t, prcStr("460.00"), st.Items[0].PriceSelected)

	_, err = admin(t).Exec(context.Background(), `UPDATE invitation SET status = 'withdrawn', withdrawn_reason = 'company_withdrew' WHERE id = $1`, invitation)
	require.NoError(t, err)
	st, err = e.svc.Status(e.ctx, e.bd, e.tender)
	require.NoError(t, err)
	assert.True(t, st.Stale, "a withdrawn selection leaves the sent price without a selection")
	require.Len(t, st.Items, 1)
	assert.Equal(t, prcStr("450.00"), st.Items[0].PriceSent)
	assert.Nil(t, st.Items[0].PriceSelected)
	require.NotNil(t, st.LatestChangeAt)
	assert.False(t, st.LatestChangeAt.Before(prcDay), "the withdrawal is a later change than the selection")
}

func TestPricingStatusClearsWhenAPriceDecisionSealedAfterTheLatestChange(t *testing.T) {
	e := newPrcEnv(t)
	_, invitation := e.pkg(t, "")
	e.create(t)
	e.selectOffer(t, invitation, "450.00")
	deliverable := e.deliverable(t, false)
	e.priceDecision(t, deliverable, 1, prcDay.Add(-time.Hour))

	st, err := e.svc.Status(e.ctx, e.bd, e.tender)
	require.NoError(t, err)
	assert.True(t, st.Stale)
	assert.True(t, st.Superseded, "the decision was sealed before the latest price change")
	require.NotNil(t, st.DecisionID)

	e.priceDecision(t, e.deliverable(t, false), 1, prcDay.Add(time.Hour))
	st, err = e.svc.Status(e.ctx, e.bd, e.tender)
	require.NoError(t, err)
	assert.False(t, st.Stale, "a decision sealed after the change clears the flag")
	assert.False(t, st.Superseded)
}

func TestPricingCurrentPriceDecisionIsOfTheCurrentOfferRound(t *testing.T) {
	e := newPrcEnv(t)
	id, sealed, err := e.store.CurrentPriceDecision(e.ctx, e.tenant, e.tender)
	require.NoError(t, err)
	assert.Nil(t, id)
	assert.Nil(t, sealed)

	roundOne := e.priceDecision(t, e.deliverable(t, false), 1, prcDay)
	id, sealed, err = e.store.CurrentPriceDecision(e.ctx, e.tenant, e.tender)
	require.NoError(t, err)
	require.NotNil(t, id)
	assert.Equal(t, roundOne, *id)
	assert.True(t, sealed.Equal(prcDay))

	e.revisedOffer(t, "make")
	id, _, err = e.store.CurrentPriceDecision(e.ctx, e.tenant, e.tender)
	require.NoError(t, err)
	assert.Nil(t, id, "after a revised offer is made the round-one decision is no longer the current one")

	roundTwo := e.priceDecision(t, e.deliverable(t, false), 2, prcDay.Add(time.Hour))
	id, _, err = e.store.CurrentPriceDecision(e.ctx, e.tenant, e.tender)
	require.NoError(t, err)
	require.NotNil(t, id)
	assert.Equal(t, roundTwo, *id)
}

func (e *prcEnv) priceDecision(t *testing.T, deliverable uuid.UUID, round int, sealedAt time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO decision_record (id, tenant_id, tender_id, kind, outcome, state, deliverable_id, offer_round,
		accountable_subject_id, taken_at, auth_time, inputs, rationale_hash, canonical_hash, seal, seal_key_version, sealed_at, protected)
		VALUES ($1, $2, $3, 'price', 'approved', 'sealed', $4, $5, $6, $7, $7, '{}', 'h', 'c', '\x01', 1, $7, 'p')`,
		id, e.tenant, e.tender, deliverable, round, e.bd.UserID, sealedAt)
	require.NoError(t, err)
	return id
}

func (e *prcEnv) revisedOffer(t *testing.T, outcome string) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO decision_record (id, tenant_id, tender_id, kind, outcome, state,
		accountable_subject_id, taken_at, auth_time, inputs, rationale_hash, canonical_hash, seal, seal_key_version, sealed_at, protected)
		VALUES ($1, $2, $3, 'revised_offer', $4, 'sealed', $5, $6, $6, '{}', 'h', 'c', '\x01', 1, $6, 'p')`,
		uuid.New(), e.tenant, e.tender, outcome, e.bd.UserID, prcDay)
	require.NoError(t, err)
}

func TestPricingCreateWhenTheObjectStoreFailsLeavesNoRowAndTheLapsedKeyRetries(t *testing.T) {
	e := newPrcEnvLeasing(t, -time.Minute)
	boq := e.document(t, e.tender)
	key := e.key()
	e.uploadErr = errors.New("object store down")

	_, _, err := e.svc.Create(e.ctx, e.bd, key, e.tender, svccomm.NewHandoff{BoQVersionID: boq})

	assert.Equal(t, "OBJECT_STORE_UNAVAILABLE", codeName(t, err))
	assert.Zero(t, e.rows(t), "the row is written only after the package is stored")
	assert.Zero(t, e.entries(t))

	e.uploadErr = nil
	h, _, err := e.svc.Create(e.ctx, e.bd, key, e.tender, svccomm.NewHandoff{BoQVersionID: boq})
	require.NoError(t, err, "a retry takes over the lapsed key")
	assert.Equal(t, 1, e.rows(t))
	assert.Equal(t, 1, e.entries(t))
	assert.Contains(t, e.uploads, h.BundleObjectKey)
}

// stxRawHandoff inserts a hand-off whose vendor prices are the given JSON, as an older writer may have left them.
func stxRawHandoff(t *testing.T, e *prcEnv, tender uuid.UUID, prices string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO pricing_handoff (id, tenant_id, tender_id, sent_at, sent_by_subject_id, kti_version_id,
		vendor_prices, bundle_object_key, bundle_hash, bundle_size_bytes, bundle_version_ids)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, 'bundle-key', 'bundle-hash', 1, '{}')`,
		id, e.tenant, tender, prcDay, uuid.New(), e.kti, prices)
	require.NoError(t, err)
	return id
}

func TestPricingStoreRefusesACostThatIsNotANumber(t *testing.T) {
	store := stxStore(t)
	tenant := uuid.New()
	ctx := asTenant(tenant)
	good, bad := "10.00", stxNotANumber
	results := []commercial.PricedResult{
		{DirectCost: bad, IndirectCost: good, RiskCost: good},
		{DirectCost: good, IndirectCost: bad, RiskCost: good},
		{DirectCost: good, IndirectCost: good, RiskCost: bad},
	}

	for _, r := range results {
		stxAssertNotANumber(t, store.ReturnHandoff(ctx, tenant, uuid.New(), 1, prcDay, r))
	}
}

func TestPricingStoreReadsReportADatabaseFailure(t *testing.T) {
	store := stxStore(t)
	tenant := uuid.New()
	ctx := stxCanceled(tenant)

	list, err := store.ListHandoffs(ctx, tenant, uuid.New(), nil, 10)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, list)
	latest, err := store.LatestReturnedHandoff(ctx, tenant, uuid.New())
	assert.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, latest)
	_, err = store.ReadPricingFlags(ctx, tenant, uuid.New())
	assert.ErrorIs(t, err, context.Canceled)
}

func TestPricingStoreRefusesStoredVendorPricesItCannotRead(t *testing.T) {
	e := newPrcEnv(t)
	broken := stxRawHandoff(t, e, e.tender, `{}`)
	var typeErr *json.UnmarshalTypeError

	_, err := e.store.GetHandoff(e.ctx, e.tenant, broken)
	assert.ErrorAs(t, err, &typeErr)
	_, err = e.store.ListHandoffs(e.ctx, e.tenant, e.tender, nil, 10)
	assert.ErrorAs(t, err, &typeErr)
}

func TestPricingStoreReadsStoredNullVendorPricesAsEmpty(t *testing.T) {
	e := newPrcEnv(t)
	id := stxRawHandoff(t, e, e.sibling(t), `null`)

	h, err := e.store.GetHandoff(e.ctx, e.tenant, id)

	require.NoError(t, err)
	assert.NotNil(t, h.VendorPrices)
	assert.Empty(t, h.VendorPrices)
}

func TestPricingStoreFlagsReportAFailedHandoffRead(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	store := pgcomm.NewStore(pool)
	tenant := uuid.New()

	err := postgres.NewTransactor(pool).RunInTenantTx(context.Background(), tenant, func(ctx context.Context) error {
		tx, ok := postgres.TxFrom(ctx)
		require.True(t, ok)
		_, failed := tx.Exec(ctx, `SELECT 1 / 0`)
		require.Error(t, failed)
		_, err := store.ReadPricingFlags(ctx, tenant, uuid.New())
		return err
	})

	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "25P02", pgErr.Code, "the read ran in a transaction that had already failed")
}

func TestPricingStoreFlagsReportAStoredPriceItCannotCompare(t *testing.T) {
	e := newPrcEnv(t)
	stxRawHandoff(t, e, e.tender, `[{"package_id":"`+uuid.NewString()+`","amount":"`+stxNotANumber+`","currency":"AED"}]`)

	_, err := e.store.ReadPricingFlags(e.ctx, e.tenant, e.tender)

	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "22P02", pgErr.Code, "the stored amount is not a number")
}
