//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

// copiesEnv is the copy service over the real stores, under the worker's loop role, as the inbox transaction runs it.
type copiesEnv struct {
	tenant uuid.UUID
	store  *pgcomm.Store
	docs   *pgdoc.Store
	tx     *postgres.Transactor
	svc    *svccomm.Copies
}

func newCopiesEnv(t *testing.T) *copiesEnv {
	t.Helper()
	pool := tenantPool(t, postgres.RoleLoop)
	e := &copiesEnv{tenant: uuid.New(), store: pgcomm.NewStore(pool), docs: pgdoc.NewStore(pool), tx: postgres.NewTransactor(pool)}
	e.svc = svccomm.NewCopies(e.store, e.docs)
	return e
}

func (e *copiesEnv) apply(t *testing.T, epoch int, r commercial.CopyRecord) {
	t.Helper()
	require.NoError(t, e.tx.RunInTenantTx(context.Background(), e.tenant, func(ctx context.Context) error {
		return e.svc.Apply(ctx, e.tenant, epoch, r)
	}))
}

func copiesVendor(id uuid.UUID, version int64, name string, docs ...uuid.UUID) commercial.CopyRecord {
	return commercial.CopyRecord{Vendor: &commercial.VendorCopy{ID: id, Name: name, RecordVersion: version,
		ClientApprovals: map[string]string{"c1": "approved"}, PrequalificationDocumentIDs: docs}}
}

func copiesClient(id uuid.UUID, version int64, name string) commercial.CopyRecord {
	return commercial.CopyRecord{Client: &commercial.ClientCopy{ID: id, Name: name, Kind: "owner", RecordVersion: version}}
}

func copiesLibrary(id uuid.UUID, retired bool) commercial.CopyRecord {
	return commercial.CopyRecord{Library: &commercial.LibraryVersionCopy{ID: id, ItemID: uuid.New(), VersionNo: 1, Kind: "cv",
		DocumentVersionIDs: []uuid.UUID{}, Retired: retired}}
}

type copiesVendorRow struct {
	Name          string
	SourceVersion int64
	Epoch         int
	Archived      bool
}

func copiesVendorOf(t *testing.T, id uuid.UUID) copiesVendorRow {
	t.Helper()
	var r copiesVendorRow
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT name, source_version, restore_epoch, archived_at IS NOT NULL FROM vendor_copy WHERE id = $1`, id).
		Scan(&r.Name, &r.SourceVersion, &r.Epoch, &r.Archived))
	return r
}

type copiesStateRow struct {
	Restore, Wanted int
	Due             bool
	Leased          bool
}

func copiesStateOf(t *testing.T, tenant uuid.UUID) copiesStateRow {
	t.Helper()
	var r copiesStateRow
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT restore_epoch, wanted_epoch, resync_next_attempt_at IS NOT NULL, job_lease_until IS NOT NULL
		 FROM company_copy_state WHERE tenant_id = $1`, tenant).Scan(&r.Restore, &r.Wanted, &r.Due, &r.Leased))
	return r
}

// copiesTenantDocument inserts a tenant-level document version and returns its id.
func copiesTenantDocument(t *testing.T, tenant uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(),
		`INSERT INTO document_version (id, tenant_id, tenant_level, tenant_purpose, document_id, version_no, object_key, content_hash,
		 size_bytes, media_type, received_at, document_role, role_source, role_confidence, name)
		 VALUES ($1, $2, true, 'library_item', $3, 1, $4, $5, 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'prequal.pdf')`,
		id, tenant, uuid.New(), "k-"+id.String(), id.String())
	require.NoError(t, err)
	return id
}

func copiesCited(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	var cited bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT cited FROM document_version WHERE id = $1`, id).Scan(&cited))
	return cited
}

func TestCopiesFirstVendorEventWritesTheCopyAndCitesItsDocuments(t *testing.T) {
	e := newCopiesEnv(t)
	vendor, doc := uuid.New(), copiesTenantDocument(t, e.tenant)

	e.apply(t, 1, copiesVendor(vendor, 1, "Gulf Steel", doc))

	assert.Equal(t, copiesVendorRow{Name: "Gulf Steel", SourceVersion: 1, Epoch: 1}, copiesVendorOf(t, vendor))
	assert.Equal(t, copiesStateRow{Restore: 1, Wanted: 1}, copiesStateOf(t, e.tenant), "the first event sets both epochs")
	assert.True(t, copiesCited(t, doc), "a cited version is never purged (§6.3.3 Writes)")
}

func TestCopiesClientEventKeepsAndClearsItsSectorAndRegion(t *testing.T) {
	e := newCopiesEnv(t)
	client := uuid.New()
	details := func() (sector, region *string) {
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT sector, region FROM client_copy WHERE id = $1`, client).Scan(&sector, &region))
		return sector, region
	}

	first := copiesClient(client, 1, "Port Authority")
	first.Client.Sector, first.Client.Region = new("marine"), new("AE-DU")
	e.apply(t, 1, first)
	sector, region := details()
	assert.Equal(t, new("marine"), sector)
	assert.Equal(t, new("AE-DU"), region)

	e.apply(t, 1, copiesClient(client, 2, "Port Authority"))
	sector, region = details()
	assert.Nil(t, sector, "a client that drops its sector drops it in the copy")
	assert.Nil(t, region)
}

func TestCopiesOlderVersionWithinTheEpochChangesNothing(t *testing.T) {
	e := newCopiesEnv(t)
	vendor := uuid.New()
	e.apply(t, 1, copiesVendor(vendor, 2, "Gulf Steel LLC"))

	e.apply(t, 1, copiesVendor(vendor, 1, "Gulf Steel"))

	assert.Equal(t, "Gulf Steel LLC", copiesVendorOf(t, vendor).Name, "redelivery and reordering keep the highest version")
}

func TestCopiesHigherEpochRequestsAResyncAndWritesTheRow(t *testing.T) {
	e := newCopiesEnv(t)
	vendor := uuid.New()
	e.apply(t, 1, copiesVendor(vendor, 5, "Before restore"))

	e.apply(t, 2, copiesVendor(vendor, 1, "After restore"))

	assert.Equal(t, copiesVendorRow{Name: "After restore", SourceVersion: 1, Epoch: 2}, copiesVendorOf(t, vendor),
		"a version can repeat across epochs, and the higher epoch wins")
	assert.Equal(t, copiesStateRow{Restore: 1, Wanted: 2, Due: true}, copiesStateOf(t, e.tenant))
}

func TestCopiesLowerEpochEventChangesNothing(t *testing.T) {
	e := newCopiesEnv(t)
	vendor := uuid.New()
	e.apply(t, 2, copiesVendor(vendor, 1, "Current"))

	e.apply(t, 1, copiesVendor(vendor, 9, "Stale"))

	assert.Equal(t, "Current", copiesVendorOf(t, vendor).Name)
}

func TestCopiesLibraryVersionIsWrittenOncePerEpoch(t *testing.T) {
	e := newCopiesEnv(t)
	version := uuid.New()
	e.apply(t, 1, copiesLibrary(version, false))

	e.apply(t, 1, copiesLibrary(version, true))

	var retired bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT retired FROM library_item_copy WHERE id = $1`, version).Scan(&retired))
	assert.False(t, retired, "a published version never changes")
}

func TestCopiesMarkTenantLevelCitedSetsCitedAndSkipsUnknownVersions(t *testing.T) {
	e := newCopiesEnv(t)
	tenantLevel := copiesTenantDocument(t, e.tenant)

	require.NoError(t, e.tx.RunInTenantTx(context.Background(), e.tenant, func(ctx context.Context) error {
		return e.docs.MarkTenantLevelCited(ctx, e.tenant, []uuid.UUID{tenantLevel, uuid.New()})
	}))

	assert.True(t, copiesCited(t, tenantLevel))
}

// copiesRecords is a records read that serves one tenant's records in pages.
type copiesRecords struct {
	tenant uuid.UUID
	pages  [][]commercial.CopyRecord
}

func (s copiesRecords) RecordsPage(_ context.Context, tenantID uuid.UUID, cursor string) (portcomm.RecordsPage, error) {
	if tenantID != s.tenant {
		return portcomm.RecordsPage{}, nil
	}
	i := 0
	if cursor != "" {
		i = 1
	}
	page := portcomm.RecordsPage{Records: s.pages[i]}
	if i+1 < len(s.pages) {
		page.NextCursor = "next"
	}
	return page, nil
}

// copiesOneClaim claims one tenant at a time, so the run leases no other test's row.
type copiesOneClaim struct{ *pgcomm.Store }

func (s copiesOneClaim) ClaimResyncs(ctx context.Context, _ int, lease time.Duration) ([]portcomm.ResyncClaim, error) {
	return s.Store.ClaimResyncs(ctx, 1, lease)
}

type copiesNoFailures struct{ t *testing.T }

func (f copiesNoFailures) Record(context.Context, portlc.TerminalFailure) error {
	f.t.Error("no terminal failure expected")
	return nil
}

func TestCopiesResyncReplacesTheCopyFromTheRecordsRead(t *testing.T) {
	e := newCopiesEnv(t)
	client, kept, gone, version := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	e.apply(t, 1, copiesClient(client, 3, "Port Authority"))
	e.apply(t, 1, copiesVendor(kept, 1, "Kept"))
	e.apply(t, 1, copiesVendor(gone, 1, "Gone"))
	e.apply(t, 2, copiesClient(client, 1, "Port Authority (restored)"))
	_, err := admin(t).Exec(context.Background(),
		`UPDATE company_copy_state SET resync_next_attempt_at = '2000-01-01' WHERE tenant_id = $1`, e.tenant)
	require.NoError(t, err, "the oldest due row is claimed first")
	records := copiesRecords{tenant: e.tenant, pages: [][]commercial.CopyRecord{
		{copiesClient(client, 1, "Port Authority (restored)"), copiesVendor(kept, 1, "Kept")},
		{copiesLibrary(version, false)},
	}}
	job := svccomm.NewResync(svccomm.ResyncDeps{Tx: e.tx, Store: copiesOneClaim{e.store}, Cited: e.docs, Records: records,
		Failures: copiesNoFailures{t}, Log: nopLog{}})

	n, err := job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, copiesVendorRow{Name: "Kept", SourceVersion: 1, Epoch: 2}, copiesVendorOf(t, kept))
	assert.Equal(t, copiesVendorRow{Name: "Gone", SourceVersion: 1, Epoch: 2, Archived: true}, copiesVendorOf(t, gone),
		"a vendor the read no longer returns is archived, and its row stays for the invitations that name it")
	var withdrawn bool
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT withdrawn_at IS NOT NULL FROM library_item_copy WHERE id = $1`, version).Scan(&withdrawn))
	assert.False(t, withdrawn)
	assert.Equal(t, copiesStateRow{Restore: 2, Wanted: 2}, copiesStateOf(t, e.tenant), "the copy is complete for the epoch and no longer due")
}

func TestCopiesResyncLeaseExtendsUnderTheLoopRole(t *testing.T) {
	e := newCopiesEnv(t)
	e.apply(t, 1, copiesClient(uuid.New(), 1, "Port Authority"))
	_, err := admin(t).Exec(context.Background(), `UPDATE company_copy_state SET job_lease_until = clock_timestamp() WHERE tenant_id = $1`, e.tenant)
	require.NoError(t, err)

	require.NoError(t, e.store.ExtendResyncLease(context.Background(), e.tenant, time.Hour))

	var extended bool
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT job_lease_until > clock_timestamp() + interval '30 minutes' FROM company_copy_state WHERE tenant_id = $1`, e.tenant).Scan(&extended))
	assert.True(t, extended, "the lease of a claimed tenant is extended after each page of the records read (LLD §6.3.3)")
}

func TestCopiesResyncFailureDefersWithBackoff(t *testing.T) {
	e := newCopiesEnv(t)
	e.apply(t, 1, copiesClient(uuid.New(), 1, "A"))
	e.apply(t, 2, copiesClient(uuid.New(), 1, "B"))
	_, err := admin(t).Exec(context.Background(),
		`UPDATE company_copy_state SET resync_next_attempt_at = '2000-01-01' WHERE tenant_id = $1`, e.tenant)
	require.NoError(t, err)
	job := svccomm.NewResync(svccomm.ResyncDeps{Tx: e.tx, Store: copiesOneClaim{e.store}, Cited: e.docs,
		Records: copiesFailingRecords{}, Failures: copiesNoFailures{t}, Log: nopLog{}})
	before := dbNow(t)

	n, err := job.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Zero(t, n)
	var attempts int
	var next time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT resync_attempts, resync_next_attempt_at FROM company_copy_state WHERE tenant_id = $1`, e.tenant).Scan(&attempts, &next))
	assert.Equal(t, 1, attempts)
	assert.True(t, next.After(before), "the next attempt waits (15 s times 2 to the power of the attempts made)")
	assert.Equal(t, copiesStateRow{Restore: 1, Wanted: 2, Due: true}, copiesStateOf(t, e.tenant), "the copy stays as it was")
}

type copiesFailingRecords struct{}

func (copiesFailingRecords) RecordsPage(context.Context, uuid.UUID, string) (portcomm.RecordsPage, error) {
	return portcomm.RecordsPage{}, errCopiesReadDown
}

func TestCopiesStoreUpsertRefusesARecordThatNamesNothing(t *testing.T) {
	e := newCopiesEnv(t)

	err := e.store.Upsert(asTenant(e.tenant), e.tenant, 1, commercial.CopyRecord{})

	assert.ErrorContains(t, err, "names no client, vendor or library version")
}

func TestCopiesStoreUpsertKeepsAVendorPrequalificationDateAndEmptyApprovals(t *testing.T) {
	e := newCopiesEnv(t)
	id := uuid.New()
	until := time.Date(2027, 3, 31, 0, 0, 0, 0, time.UTC)
	rec := commercial.CopyRecord{Vendor: &commercial.VendorCopy{ID: id, Name: "Vendor", RecordVersion: 1, PrequalifiedUntil: &until}}

	require.NoError(t, e.store.Upsert(asTenant(e.tenant), e.tenant, 1, rec))

	var prequalified, approvals string
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT prequalified_until::text, client_approvals::text FROM vendor_copy WHERE id = $1`, id).Scan(&prequalified, &approvals))
	assert.Equal(t, "2027-03-31", prequalified)
	assert.JSONEq(t, `{}`, approvals, "a vendor with no approvals is stored as an empty object")
}

// copiesBlockedCall runs call while a second connection holds the row lock, waits until the call's statement waits on
// that lock, then cancels the call's context and returns its error.
func copiesBlockedCall(t *testing.T, tenant uuid.UUID, lockSQL string, id uuid.UUID, call func(ctx context.Context) error) error {
	t.Helper()
	bg := context.Background()
	tx, err := admin(t).Begin(bg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(bg) })
	var holder int
	require.NoError(t, tx.QueryRow(bg, `SELECT pg_backend_pid()`).Scan(&holder))
	_, err = tx.Exec(bg, lockSQL, id)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(asTenant(tenant))
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- call(ctx) }()
	observer := admin(t)
	require.Eventually(t, func() bool {
		var n int
		return observer.QueryRow(bg, `SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, holder).Scan(&n) == nil && n > 0
	}, 30*time.Second, 20*time.Millisecond, "the store's statement never waited on the lock")
	cancel()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("the store's call did not return after its context was canceled")
		return nil
	}
}

func TestCopiesStoreRetireBeforeStopsAtTheCopyItCannotArchive(t *testing.T) {
	cases := []struct{ name, table, insert string }{
		{"a client", "client_copy", `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch) VALUES ($1, $2, 'Client', 'owner', 1, 0)`},
		{"a vendor", "vendor_copy", `INSERT INTO vendor_copy (id, tenant_id, name, source_version, restore_epoch) VALUES ($1, $2, 'Vendor', 1, 0)`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newCopiesEnv(t)
			id := uuid.New()
			_, err := admin(t).Exec(context.Background(), c.insert, id, e.tenant)
			require.NoError(t, err)

			err = copiesBlockedCall(t, e.tenant, `SELECT 1 FROM `+c.table+` WHERE id = $1 FOR UPDATE`, id, func(ctx context.Context) error {
				return e.store.RetireBefore(ctx, e.tenant, 5)
			})

			assert.ErrorIs(t, err, context.Canceled)
		})
	}
}

var errCopiesReadDown = errorString("records read unavailable")

type errorString string

func (e errorString) Error() string { return string(e) }
