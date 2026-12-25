//go:build integration

package postgres_test

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range files {
		f, err := w.Create(name)
		require.NoError(t, err)
		_, err = f.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

type expandedRow struct {
	Name, Role, Source string
	Folder             *string
}

func expanded(t *testing.T, archive uuid.UUID) map[string]expandedRow {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT name, document_role, role_source::text, folder_path
		FROM document_version WHERE archive_version_id = $1`, archive)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]expandedRow{}
	for rows.Next() {
		var r expandedRow
		require.NoError(t, rows.Scan(&r.Name, &r.Role, &r.Source, &r.Folder))
		out[r.Name] = r
	}
	return out
}

func TestArchiveExpansionJob(t *testing.T) {
	e := newVersionsEnv(t)
	keys := newKeyBook(t)
	e.docs.WithKeys(keys)
	tid := e.tender(t)
	// The jobs claim across tenants, so the documents other tests left waiting to be encrypted or expanded are leased
	// away from them for the hour.
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET
		archive_claimed_until = CASE WHEN archive_expansion = 'pending' THEN now() + interval '1 hour' ELSE archive_claimed_until END,
		encryption_next_attempt_at = CASE WHEN wrapped_data_key IS NULL THEN now() + interval '1 hour' ELSE encryption_next_attempt_at END
		WHERE tenant_id <> $1`, e.id.TenantID)
	require.NoError(t, err)
	recordArchive := func(name string, body []byte) documents.Version {
		u := upload(name, body)
		u.MediaType = "application/zip"
		slots, err := e.docs.UploadURLs(e.ctx, e.id, tid, []documents.Upload{u}, true)
		require.NoError(t, err)
		e.objects.put(documents.StagingKey(e.id.TenantID, slots[0].UploadID), body)
		got, _, err := e.docs.Record(e.ctx, e.id, e.key(), tid, []documents.Recording{{UploadID: slots[0].UploadID, Upload: u, Archive: true}})
		require.NoError(t, err)
		return got[0]
	}
	bundle := recordArchive("bundle.zip", zipOf(t, map[string]string{
		"boq.xlsx": "quantities", "drawings/": "", "drawings/site.pdf": "site plan", "inner.zip": "PK not expanded",
	}))
	unsafe := recordArchive("unsafe.zip", zipOf(t, map[string]string{"../escape.pdf": "x"}))

	pool := tenantPool(t, postgres.RoleLoop)
	lcStore, store, tx := pglc.NewStore(pool), pgdoc.NewStore(pool), postgres.NewTransactor(pool)
	encrypt := svcdoc.NewEncryption(svcdoc.EncryptionConfig{Batch: 50, Lease: time.Minute,
		Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 24}},
		tx, store, svclc.NewLockGate(lcStore), e.objects, keys, postgres.NewOutbox(),
		svclc.NewRecorder(lcStore, pgevidence.NewLog(), "document_encryption"), nopLog{})
	docs := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, svclc.NewLockGate(lcStore), store,
		e.objects, fixedProfile{testProfile(t)}, pgevidence.NewLog(), postgres.NewOutbox(), nil).WithKeys(keys)
	job := svcdoc.NewArchives(svcdoc.ArchiveConfig{
		MaxEntries: 10, MaxExpandedBytes: 1 << 20, MaxRatio: 100, Lease: time.Minute,
	}, tx, store, docs, svclc.NewRecorder(lcStore, pgevidence.NewLog(), "archive_expansion"), nopLog{})
	ctx := context.Background()

	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "an archive is expanded only once encrypted")
	scanClean(t, e.id.TenantID)
	_, err = encrypt.RunOnce(ctx)
	require.NoError(t, err)
	for range 2 {
		n, err = job.RunOnce(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1, n, "one archive per run")
	}

	rows := expanded(t, bundle.ID)
	require.Len(t, rows, 3, "the folder entry is not a file")
	assert.Equal(t, expandedRow{Name: "boq.xlsx", Role: "bill_of_quantities", Source: "claim"}, rows["boq.xlsx"], "the role is claimed from the file name")
	require.NotNil(t, rows["site.pdf"].Folder)
	assert.Equal(t, "drawings", *rows["site.pdf"].Folder)
	assert.Contains(t, rows, "inner.zip", "an archive inside the archive is an ordinary file")

	var state string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT archive_expansion::text FROM document_version WHERE id = $1`, bundle.ID).Scan(&state))
	assert.Equal(t, "done", state)
	var ingest, reason string
	var failures int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT ingest_state::text, quarantine_reason, ingest_failure_count FROM document_version WHERE id = $1`, unsafe.ID).Scan(&ingest, &reason, &failures))
	assert.Equal(t, []string{"quarantined", documents.ArchiveUnsafePath}, []string{ingest, reason})
	assert.Zero(t, failures, "ingestion never saw the archive, so it reported no failure")
	assert.Empty(t, expanded(t, unsafe.ID), "nothing is extracted from a refused archive")

	_, err = admin(t).Exec(ctx, `UPDATE document_version SET archive_expansion = 'pending', archive_claimed_until = NULL WHERE id = $1`, bundle.ID)
	require.NoError(t, err)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	var count int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM document_version WHERE archive_version_id = $1`, bundle.ID).Scan(&count))
	assert.Equal(t, 3, count, "a repeated expansion skips the entries already recorded")
	var pending int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM document_version WHERE archive_version_id = $1 AND scan_state = 'pending'`,
		bundle.ID).Scan(&pending))
	assert.Equal(t, 3, pending, "each unpacked file waits for its own scan (§7.2.22)")
	scanClean(t, e.id.TenantID)

	_, err = encrypt.RunOnce(ctx)
	require.NoError(t, err)
	received := 0
	for _, ev := range outboxTypes(t, tid.String()) {
		if ev == "TenderDocumentVersionReceived" {
			received++
		}
	}
	assert.Equal(t, 3, received, "each expanded file is encrypted and handed to ingestion; the archives are not")
}

type zipEntry struct{ name, body string }

// orderedZip writes the entries in the given order, which a map does not keep.
func orderedZip(t *testing.T, entries ...zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, e := range entries {
		f, err := w.CreateHeader(&zip.FileHeader{Name: e.name, Method: zip.Deflate})
		require.NoError(t, err)
		_, err = f.Write([]byte(e.body))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

// ownedArchives hands the job the archive of one test instead of claiming one of any tenant.
type ownedArchives struct {
	portdoc.ArchiveStore
	ref *portdoc.VersionRef
}

func (o ownedArchives) ClaimArchives(context.Context, int, time.Duration) ([]portdoc.VersionRef, error) {
	if o.ref == nil {
		return nil, nil
	}
	return []portdoc.VersionRef{*o.ref}, nil
}

type archiveEnv struct {
	*versionsEnv
	job     *svcdoc.Archives
	jobDocs *svcdoc.Documents
	log     *recordLog
	metrics *countedMetrics
	keys    *keyBook
	tender  uuid.UUID
	ref     *portdoc.VersionRef
	store   *pgdoc.Store
	lc      *pglc.Store
	tx      port.Transactor
}

func newArchiveEnv(t *testing.T, f *armedFaults, cfg svcdoc.ArchiveConfig) *archiveEnv {
	t.Helper()
	e := newVersionsEnv(t)
	keys := newKeyBook(t)
	pool := tenantPool(t, postgres.RoleLoop)
	lc, store, tx := pglc.NewStore(pool), pgdoc.NewStore(pool), postgres.NewTransactor(pool)
	c := f.ctrl
	docs := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22},
		faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), svclc.NewLockGate(lc)),
		faulty[portdoc.Store](f, "Store", documentsmocks.NewMockStore(c), store),
		faulty[port.ObjectStore](f, "Objects", mocks.NewMockObjectStore(c), port.ObjectStore(e.objects)),
		faulty[port.ProfileSource](f, "Profiles", mocks.NewMockProfileSource(c), port.ProfileSource(fixedProfile{testProfile(t)})),
		faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(c), pgevidence.NewLog()),
		faulty[port.Outbox](f, "Outbox", mocks.NewMockOutbox(c), postgres.NewOutbox()), nil)
	docs.WithKeys(faulty[port.KeyService](f, "Keys", mocks.NewMockKeyService(c), port.KeyService(keys)))
	x := &archiveEnv{versionsEnv: e, jobDocs: docs, log: &recordLog{}, metrics: &countedMetrics{}, keys: keys, tender: e.tender(t), ref: &portdoc.VersionRef{},
		store: store, lc: lc, tx: tx}
	x.job = svcdoc.NewArchives(cfg, faulty[port.Transactor](f, "Tx", mocks.NewMockTransactor(c), port.Transactor(tx)),
		faulty[portdoc.ArchiveStore](f, "Archives", documentsmocks.NewMockArchiveStore(c), portdoc.ArchiveStore(ownedArchives{ArchiveStore: store, ref: x.ref})),
		docs, faulty[portlc.FailureRecorder](f, "Failures", lifecyclemocks.NewMockFailureRecorder(c), svclc.NewRecorder(lc, pgevidence.NewLog(), "archive_expansion")),
		x.log).WithMetrics(x.metrics)
	return x
}

var archiveLimits = svcdoc.ArchiveConfig{MaxEntries: 100, MaxExpandedBytes: 1 << 22, MaxRatio: 100, Lease: time.Minute}

// record stores the bytes as an archive of the Tender, has the encryption job encrypt it, and points the job at it.
func (x *archiveEnv) record(t *testing.T, name string, body []byte) documents.Version {
	t.Helper()
	u := upload(name, body)
	u.MediaType = "application/zip"
	slots, err := x.docs.UploadURLs(x.ctx, x.id, x.tender, []documents.Upload{u}, true)
	require.NoError(t, err)
	x.objects.put(documents.StagingKey(x.id.TenantID, slots[0].UploadID), body)
	got, _, err := x.docs.Record(x.ctx, x.id, x.key(), x.tender, []documents.Recording{{UploadID: slots[0].UploadID, Upload: u, Archive: true}})
	require.NoError(t, err)
	ref := portdoc.VersionRef{TenantID: x.id.TenantID, VersionID: got[0].ID}
	scanClean(t, x.id.TenantID)
	encrypt := svcdoc.NewEncryption(svcdoc.EncryptionConfig{Batch: 50, Lease: time.Minute,
		Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 24}},
		x.tx, ownedClaims{EncryptionStore: x.store, refs: []portdoc.VersionRef{ref}}, svclc.NewLockGate(x.lc), x.objects, x.keys, postgres.NewOutbox(),
		svclc.NewRecorder(x.lc, pgevidence.NewLog(), "document_encryption"), nopLog{})
	_, err = encrypt.RunOnce(context.Background())
	require.NoError(t, err)
	*x.ref = ref
	return got[0]
}

func (x *archiveEnv) state(t *testing.T, id uuid.UUID) (expansion, ingest string, reason *string) {
	t.Helper()
	var exp *string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT archive_expansion::text, ingest_state::text, quarantine_reason FROM document_version WHERE id = $1`,
		id).Scan(&exp, &ingest, &reason))
	if exp != nil {
		expansion = *exp
	}
	return expansion, ingest, reason
}

func TestArchiveExpansionRecoversFromAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	f.spare("Objects.Delete", "Objects.DeleteStaged")
	ctx := context.Background()
	body := func(t *testing.T) []byte {
		return orderedZip(t, zipEntry{"boq.xlsx", "quantities"}, zipEntry{"drawings/", ""}, zipEntry{"drawings/site.pdf", "site plan"}, zipEntry{"inner.zip", "PK not expanded"})
	}
	var failed []string
	eachCall(t, 120, func(t *testing.T, call int) bool {
		x := newArchiveEnv(t, f, archiveLimits)
		archive := x.record(t, "bundle.zip", body(t))
		f.arm(call)
		_, err := x.job.RunOnce(ctx)
		name, fired := f.result()
		f.arm(0)
		if !fired {
			require.NoError(t, err)
			expansion, _, _ := x.state(t, archive.ID)
			assert.Equal(t, "done", expansion)
			assert.Equal(t, []string{"done"}, x.metrics.archives)
			return false
		}
		failed = append(failed, name)
		if name == "Archives.ClaimArchives" {
			assert.ErrorIs(t, err, f.err, "a failed claim ends the pass")
			return true
		}
		require.NoError(t, err, "an archive that fails does not fail the pass (%s)", name)
		assert.Equal(t, 1, x.log.count(), "the failure of %s is logged once", name)
		expansion, _, _ := x.state(t, archive.ID)
		assert.Equal(t, "pending", expansion, "a failed %s leaves the archive pending", name)

		_, err = x.job.RunOnce(ctx)
		require.NoError(t, err)
		expansion, _, _ = x.state(t, archive.ID)
		assert.Equal(t, "done", expansion, "the next pass finishes the archive after a failed %s", name)
		rows := expanded(t, archive.ID)
		assert.Len(t, rows, 3, "each file is recorded once, whatever the failed pass had recorded (%s)", name)
		return true
	})
	for _, call := range []string{"Archives.ClaimArchives", "Tx.RunInTenantTx", "Archives.Get", "Keys.UnwrapDataKey", "Objects.GetRange", "Profiles.Latest",
		"Archives.EntryRecorded", "Objects.StartUpload", "Objects.UploadPart", "Objects.CompleteUpload", "Tenders.Lock", "Store.Insert", "Evidence.Append",
		"Archives.FinishArchive"} {
		assert.Contains(t, failed, call)
	}
}

func TestArchiveExpansionLeavesADuplicateArchiveAlone(t *testing.T) {
	x := newArchiveEnv(t, newArmedFaults(t), archiveLimits)
	ctx := context.Background()
	body := orderedZip(t, zipEntry{"boq.xlsx", "quantities"})
	original := x.record(t, "bundle.zip", body)
	duplicate := x.record(t, "copy.zip", body)
	require.NotNil(t, duplicate.DuplicateOfID)
	require.Equal(t, original.ID, *duplicate.DuplicateOfID)

	// record points the job at the archive it recorded last; the duplicate is claimable once its original is encrypted.
	_, err := x.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Empty(t, expanded(t, duplicate.ID), "the files of a duplicate archive are the original's")
	expansion, _, _ := x.state(t, duplicate.ID)
	assert.Equal(t, "done", expansion)

	*x.ref = portdoc.VersionRef{TenantID: x.id.TenantID, VersionID: original.ID}
	_, err = x.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Len(t, expanded(t, original.ID), 1, "the original is expanded once")
	assert.Empty(t, expanded(t, duplicate.ID))
}

func TestArchiveExpansionCarriesTheArchivesPackageVendorAndPartner(t *testing.T) {
	x := newArchiveEnv(t, newArmedFaults(t), archiveLimits)
	ctx := context.Background()
	pkg, vendor, partner := uuid.New(), uuid.New(), uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
		VALUES ($1, $2, $3, 1, 'Steelwork', $4)`, pkg, x.id.TenantID, x.tender, engDept)
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `INSERT INTO vendor_copy (id, tenant_id, name, source_version, restore_epoch)
		VALUES ($1, $2, 'Acme Steel', 1, 1)`, vendor, x.id.TenantID)
	require.NoError(t, err)
	offer := x.record(t, "offer.zip", orderedZip(t, zipEntry{"price.xlsx", "prices"}))
	_, err = admin(t).Exec(ctx, `UPDATE document_version SET package_id = $2, vendor_id = $3 WHERE id = $1`, offer.ID, pkg, vendor)
	require.NoError(t, err)
	_, err = x.job.RunOnce(ctx)
	require.NoError(t, err)
	contribution := x.record(t, "contribution.zip", orderedZip(t, zipEntry{"method.pdf", "method statement"}))
	_, err = admin(t).Exec(ctx, `UPDATE document_version SET partner_id = $2 WHERE id = $1`, contribution.ID, partner)
	require.NoError(t, err)
	_, err = x.job.RunOnce(ctx)
	require.NoError(t, err)

	owners := func(archive uuid.UUID) (pk, vd, pt *uuid.UUID, n int) {
		rows, err := admin(t).Query(ctx, `SELECT package_id, vendor_id, partner_id FROM document_version WHERE archive_version_id = $1`, archive)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			require.NoError(t, rows.Scan(&pk, &vd, &pt))
			n++
		}
		require.NoError(t, rows.Err())
		return pk, vd, pt, n
	}
	pk, vd, pt, n := owners(offer.ID)
	require.Equal(t, 1, n)
	assert.Equal(t, []*uuid.UUID{&pkg, &vendor, nil}, []*uuid.UUID{pk, vd, pt}, "a vendor's zipped offer keeps its Package and vendor")
	pk, vd, pt, n = owners(contribution.ID)
	require.Equal(t, 1, n)
	assert.Equal(t, []*uuid.UUID{nil, nil, &partner}, []*uuid.UUID{pk, vd, pt}, "a partner's zipped contribution keeps its partner")
}

func TestArchiveWithTheBytesOfAPlainDocumentIsExpandedThroughItsOriginalsKey(t *testing.T) {
	e := newVersionsEnv(t)
	ctx := context.Background()
	tid := e.tender(t)
	body := orderedZip(t, zipEntry{"boq.xlsx", "quantities"}, zipEntry{"drawings/site.pdf", "site plan"})
	plain := e.record(t, tid, "bundle.zip", body)
	e.encrypt(t, tid, plain, body)

	u := upload("bundle again.zip", body)
	u.MediaType = "application/zip"
	slots, err := e.docs.UploadURLs(e.ctx, e.id, tid, []documents.Upload{u}, true)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, slots[0].UploadID), body)
	got, _, err := e.docs.Record(e.ctx, e.id, e.key(), tid, []documents.Recording{{UploadID: slots[0].UploadID, Upload: u, Archive: true}})
	require.NoError(t, err)
	archive := got[0]
	require.NotNil(t, archive.DuplicateOfID)
	require.Equal(t, plain.ID, *archive.DuplicateOfID)
	require.NotNil(t, archive.ArchiveExpansion)
	assert.Equal(t, "pending", *archive.ArchiveExpansion, "an original that is no archive has recorded no files, so the duplicate is expanded")

	pool := tenantPool(t, postgres.RoleLoop)
	lcStore, store, tx := pglc.NewStore(pool), pgdoc.NewStore(pool), postgres.NewTransactor(pool)
	docs := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, svclc.NewLockGate(lcStore), store,
		e.objects, fixedProfile{testProfile(t)}, pgevidence.NewLog(), postgres.NewOutbox(), nil).WithKeys(e.dataKey)
	ref := portdoc.VersionRef{TenantID: e.id.TenantID, VersionID: archive.ID}
	job := svcdoc.NewArchives(svcdoc.ArchiveConfig{MaxEntries: 10, MaxExpandedBytes: 1 << 20, MaxRatio: 100, Lease: time.Minute},
		tx, ownedArchives{ArchiveStore: store, ref: &ref}, docs, svclc.NewRecorder(lcStore, pgevidence.NewLog(), "archive_expansion"), nopLog{})
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)

	rows := expanded(t, archive.ID)
	assert.Len(t, rows, 2, "the duplicate's key is unwrapped for its original's row")
	var state string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT archive_expansion::text FROM document_version WHERE id = $1`, archive.ID).Scan(&state))
	assert.Equal(t, "done", state)
}

func TestArchiveExpansionBacksOffAndFailsForGood(t *testing.T) {
	f := newArmedFaults(t)
	cfg := archiveLimits
	cfg.Policy = lifecycle.RetryPolicy{Base: time.Hour, Cap: 48 * time.Hour, MaxTries: 3}
	x := newArchiveEnv(t, f, cfg)
	ctx := context.Background()
	archive := x.record(t, "bundle.zip", orderedZip(t, zipEntry{"boq.xlsx", "quantities"}))
	require.NoError(t, x.objects.Delete(ctx, archive.ObjectKey, ""), "the archive's object is gone, so every pass fails")
	claim := func() (attempts int, until time.Time) {
		var held *time.Time
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT archive_attempts, archive_claimed_until FROM document_version WHERE id = $1`,
			archive.ID).Scan(&attempts, &held))
		if held != nil {
			until = *held
		}
		return attempts, until
	}

	for pass, wait := range []time.Duration{time.Hour, 2 * time.Hour} {
		before := time.Now()
		_, err := x.job.RunOnce(ctx)
		require.NoError(t, err)
		attempts, until := claim()
		assert.Equal(t, pass+1, attempts)
		assert.GreaterOrEqual(t, until.Sub(before), wait, "the next attempt waits the backoff of §7.1.20 step 14")
		assert.Less(t, until.Sub(before), wait+10*time.Minute)
		expansion, ingest, _ := x.state(t, archive.ID)
		assert.Equal(t, []string{"pending", "received"}, []string{expansion, ingest})
	}

	_, err := x.job.RunOnce(ctx)
	require.NoError(t, err)
	expansion, ingest, reason := x.state(t, archive.ID)
	require.NotNil(t, reason)
	assert.Equal(t, []string{"failed", "quarantined", documents.ArchiveFailed}, []string{expansion, ingest, *reason})
	assert.Equal(t, 3, x.log.count(), "each failed pass is logged")
	assert.Equal(t, []string{documents.ArchiveFailed}, x.metrics.archives)
	var operation, errorCode string
	var subject, tender uuid.UUID
	var attempts int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT operation, subject_id, tender_id, attempts, error_code FROM terminal_failure WHERE tenant_id = $1`,
		x.id.TenantID).Scan(&operation, &subject, &tender, &attempts, &errorCode))
	assert.Equal(t, []any{"archive_expansion", archive.ID, x.tender, 3, "UNAVAILABLE"}, []any{operation, subject, tender, attempts, errorCode})

	require.NoError(t, svcdoc.NewArchiveReplay(x.store).Replay(x.ctx, x.id.TenantID, archive.ID))
	expansion, ingest, reason = x.state(t, archive.ID)
	assert.Equal(t, []string{"pending", "received"}, []string{expansion, ingest})
	assert.Nil(t, reason)
	count, until := claim()
	assert.Zero(t, count, "a replay starts the count again")
	assert.True(t, until.IsZero(), "and releases the claim")
}

func TestArchiveExpansionRunsTheRequiredDocumentCheck(t *testing.T) {
	f := newArmedFaults(t)
	x := newArchiveEnv(t, f, archiveLimits)
	prof, err := profile.Parse([]byte(`{"version":"7","taxonomy":{"document_roles":["bill_of_quantities","drawings","unknown"]},
		"classification_rules":{"regimes":[{"key":"public","expected_roles":["bill_of_quantities","drawings"]}]}}`))
	require.NoError(t, err)
	authStore := pgauth.NewStore(tenantPool(t, postgres.RoleLoop))
	auth := svcauth.New(svcauth.Deps{Tx: x.tx, Store: authStore, Reads: authStore, Tenders: svclc.NewLockGate(x.lc), Profiles: fixedProfile{prof},
		Crypto: openCrypto{}, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox()})
	x.jobDocs.WithAuthoring(auth)
	ctx := context.Background()
	_, err = admin(t).Exec(ctx, `UPDATE tender SET regime = 'public' WHERE id = $1`, x.tender)
	require.NoError(t, err)
	system := identity.Identity{TenantID: x.id.TenantID, System: true, RequestID: "test"}
	regime := "public"
	in, err := auth.PrepareRequiredDocuments(ctx, x.id.TenantID, &regime)
	require.NoError(t, err)
	require.NoError(t, x.tx.RunInTenantTx(ctx, x.id.TenantID, func(ctx context.Context) error {
		return auth.CheckRequiredDocuments(ctx, system, x.tender, in)
	}))
	open := func(role string) int {
		var n int
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM gap WHERE tender_id = $1 AND source = 'required_document'
			AND subject_key = $2 AND state <> 'closed'`, x.tender, role).Scan(&n))
		return n
	}
	require.Equal(t, 1, open("bill_of_quantities"))
	require.Equal(t, 1, open("drawings"))

	x.record(t, "bundle.zip", orderedZip(t, zipEntry{"boq.xlsx", "quantities"}))
	_, err = x.job.RunOnce(ctx)
	require.NoError(t, err)

	assert.Zero(t, open("bill_of_quantities"), "an expanded file whose role the Regime expects closes its gap (§7.2.20 step 2)")
	assert.Equal(t, 1, open("drawings"), "a role no file holds stays open")
}

func TestArchiveExpansionRefusals(t *testing.T) {
	f := newArmedFaults(t)
	ctx := context.Background()
	x := newArchiveEnv(t, f, archiveLimits)
	quarantineOf := func(id uuid.UUID) string {
		expansion, ingest, reason := x.state(t, id)
		require.NotNil(t, reason, "expansion %s, ingest %s", expansion, ingest)
		assert.Equal(t, "quarantined", ingest)
		return *reason
	}

	junk := x.record(t, "junk.zip", []byte("this is not a zip archive"))
	_, err := x.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, documents.ArchiveUnreadable, quarantineOf(junk.ID), "bytes that are no archive quarantine it")
	assert.Zero(t, x.log.count())

	tampered := x.record(t, "tampered.zip", orderedZip(t, zipEntry{"a.pdf", "a"}))
	object := x.objects.objects[tampered.ObjectKey]
	object[len(object)-1] ^= 0xff
	x.objects.put(tampered.ObjectKey, object)
	_, err = x.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, documents.ArchiveUnreadable, quarantineOf(tampered.ID), "an object that fails its authentication quarantines the archive")

	var raw bytes.Buffer
	w := zip.NewWriter(&raw)
	fw, err := w.CreateRaw(&zip.FileHeader{Name: "bad.pdf", Method: zip.Store, CRC32: 12345, CompressedSize64: 4, UncompressedSize64: 4})
	require.NoError(t, err)
	_, err = fw.Write([]byte("data"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	badSum := x.record(t, "badsum.zip", raw.Bytes())
	_, err = x.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, documents.ArchiveUnreadable, quarantineOf(badSum.ID), "an entry that fails its checksum quarantines the archive")

	var odd bytes.Buffer
	w = zip.NewWriter(&odd)
	fw, err = w.CreateRaw(&zip.FileHeader{Name: "odd.pdf", Method: 99, CompressedSize64: 4, UncompressedSize64: 4})
	require.NoError(t, err)
	_, err = fw.Write([]byte("data"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	oddMethod := x.record(t, "odd.zip", odd.Bytes())
	_, err = x.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, documents.ArchiveUnreadable, quarantineOf(oddMethod.ID), "an entry that cannot be opened quarantines the archive")

	// A file that inflates past the ratio quarantines the archive after the files before it are recorded.
	bomb := x.record(t, "bomb.zip", orderedZip(t, zipEntry{"ok.pdf", "fine"}, zipEntry{"zeros.bin", string(make([]byte, 1<<20))}))
	_, err = x.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, documents.ArchiveRatioExceeded, quarantineOf(bomb.ID))
	assert.Contains(t, expanded(t, bomb.ID), "ok.pdf", "the files before the bomb stay recorded")
	assert.NotContains(t, expanded(t, bomb.ID), "zeros.bin")
	assert.Contains(t, x.metrics.archives, documents.ArchiveRatioExceeded)

	// A file whose bytes the Tender already holds is recorded as a duplicate and its staged copy goes.
	original := x.versionsEnv.record(t, x.tender, "original.pdf", []byte("same bytes"))
	dup := x.record(t, "dup.zip", orderedZip(t, zipEntry{"copy.pdf", "same bytes"}, zipEntry{"README", "no extension"}))
	_, err = x.job.RunOnce(ctx)
	require.NoError(t, err)
	rows := expanded(t, dup.ID)
	require.Len(t, rows, 2)
	var dupOf *uuid.UUID
	var mediaType string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT duplicate_of_id FROM document_version WHERE archive_version_id = $1 AND name = 'copy.pdf'`, dup.ID).Scan(&dupOf))
	require.NotNil(t, dupOf)
	assert.Equal(t, original.ID, *dupOf)
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT media_type FROM document_version WHERE archive_version_id = $1 AND name = 'README'`, dup.ID).Scan(&mediaType))
	assert.Equal(t, "application/octet-stream", mediaType, "a name with no known extension has the generic type")
	assert.Equal(t, []string{"done"}, x.metrics.archives[len(x.metrics.archives)-1:])

	// A full batch of files is recorded as it fills.
	entries := make([]zipEntry, 51)
	for i := range entries {
		entries[i] = zipEntry{fmt.Sprintf("f%02d.pdf", i), fmt.Sprintf("file %d", i)}
	}
	many := x.record(t, "many.zip", orderedZip(t, entries...))
	_, err = x.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Len(t, expanded(t, many.ID), 51)
	expansion, _, _ := x.state(t, many.ID)
	assert.Equal(t, "done", expansion)
}
