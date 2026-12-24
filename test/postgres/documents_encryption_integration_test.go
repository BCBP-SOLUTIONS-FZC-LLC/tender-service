//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	libkeys "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/keys"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	domainenvelope "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

// keyBook is the key service of a test over a test transit server (LLD §7.2.19). It issues a new data key for every
// DataKey call, because one key seals one content per part number, and opens a wrapped key again for each reader. A
// rebound key is a token of its own that opens, for the new row only, the data key it was rebound from.
type keyBook struct {
	src         *datakey.Source
	mu          sync.Mutex
	rebound     map[string]reboundKey
	lastVersion int
	// issued holds every wrapped key this book handed out. The encryption job reads the pending rows of every tenant in
	// the shared database, so a row left by another test names a wrapped key of that test's source; it is refused, not
	// a failure of this test (LLD §7.2.19 step 2).
	issued map[string]bool
	// records holds the wrapped keys issued under the erasure key, which the document key does not open (LLD §3.10).
	records map[string]bool
}

var errNotDocumentKeyTable = errors.New("the table does not use the document key")

func documentKeyTable(table string) bool {
	return table == "document_version" || table == "content_version"
}

func (b *keyBook) RecordsDataKey(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID) (*libenv.DataKey, error) {
	key := b.src.Key(row)
	b.mu.Lock()
	b.records[string(key.Wrapped())] = true
	b.mu.Unlock()
	return key, nil
}

func (b *keyBook) UnwrapRecordsDataKey(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	b.mu.Lock()
	issued := b.records[wrapped]
	b.mu.Unlock()
	if !issued {
		return nil, errors.New("the wrapped key was not issued under the erasure key")
	}
	return b.src.Unwrap(row, libkeys.WrappedKey(wrapped)), nil
}

type reboundKey struct {
	row     uuid.UUID
	wrapped string
}

func newKeyBook(tb testing.TB) *keyBook {
	tb.Helper()
	return &keyBook{src: datakey.NewSource(tb), rebound: map[string]reboundKey{}, issued: map[string]bool{}, records: map[string]bool{}}
}

func (b *keyBook) DataKey(_ context.Context, _ uuid.UUID, table string, row uuid.UUID) (*libenv.DataKey, error) {
	if !documentKeyTable(table) {
		return nil, errNotDocumentKeyTable
	}
	key := b.src.Key(row)
	b.mu.Lock()
	b.lastVersion = key.Version()
	b.issued[string(key.Wrapped())] = true
	b.mu.Unlock()
	return key, nil
}

func (b *keyBook) UnwrapDataKey(_ context.Context, _ uuid.UUID, table string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	if !documentKeyTable(table) {
		return nil, errNotDocumentKeyTable
	}
	b.mu.Lock()
	from, ok := b.rebound[wrapped]
	issued := b.issued[wrapped]
	b.mu.Unlock()
	if !ok {
		if !issued {
			return nil, errors.New("the wrapped key was not issued by this key service")
		}
		return b.src.Unwrap(row, libkeys.WrappedKey(wrapped)), nil
	}
	if !strings.Contains(wrapped, row.String()) {
		return nil, errors.New("context mismatch")
	}
	return b.src.Unwrap(from.row, libkeys.WrappedKey(from.wrapped)), nil
}

func (b *keyBook) UnwrapDataKeyForResume(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID, wrapped string) (*libenv.DataKey, error) {
	b.mu.Lock()
	issued := b.issued[wrapped]
	b.mu.Unlock()
	if !issued {
		return nil, errors.New("the wrapped key was not issued by this key service")
	}
	return b.src.UnwrapForResume(row, libkeys.WrappedKey(wrapped)), nil
}

func (b *keyBook) Rebind(_ context.Context, _ uuid.UUID, _ string, fromRow uuid.UUID, _ string, toRow uuid.UUID, wrapped string) (string, int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	from := reboundKey{row: fromRow, wrapped: wrapped}
	if again, ok := b.rebound[wrapped]; ok {
		from = again
	}
	token := "vault:v1:rebound:" + toRow.String() + ":" + uuid.NewString()
	b.rebound[token] = from
	return token, 1, nil
}

// issue seals content under a new data key of the row and gives the sealed bytes, the wrapped key and its version.
func (b *keyBook) issue(t testing.TB, row uuid.UUID, content []byte) (sealed []byte, wrapped string, version int) {
	t.Helper()
	key := b.src.Key(row)
	sealed, err := domainenvelope.SealAll(key, content)
	require.NoError(t, err)
	b.mu.Lock()
	b.issued[string(key.Wrapped())] = true
	b.mu.Unlock()
	return sealed, string(key.Wrapped()), key.Version()
}

func TestDocumentEncryptionJob(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	keys := newKeyBook(t)
	svc.WithKeys(keys)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)

	good, tampered := []byte("bill of quantities"), []byte("drawings")
	slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("boq.pdf", good), upload("dwg.pdf", tampered)}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), good)
	objects.put(documents.StagingKey(id.TenantID, slots[1].UploadID), tampered)
	got, _, err := svc.Record(ctx, id, &write.Key{Value: "r", Fingerprint: "r"}, d.ID, []documents.Recording{
		{UploadID: slots[0].UploadID, Upload: upload("boq.pdf", good)}, {UploadID: slots[1].UploadID, Upload: upload("dwg.pdf", tampered)},
	})
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[1].UploadID), []byte("drawings, swapped after recording"))
	scanClean(t, id.TenantID)

	pool := tenantPool(t, postgres.RoleLoop)
	lcStore := pglc.NewStore(pool)
	logger := mocks.NewMockLogger(gomock.NewController(t))
	logger.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	job := svcdoc.NewEncryption(svcdoc.EncryptionConfig{Batch: 500, Lease: time.Minute,
		Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 24}},
		postgres.NewTransactor(pool), pgdoc.NewStore(pool), svclc.NewLockGate(lcStore), objects, keys,
		postgres.NewOutbox(), svclc.NewRecorder(lcStore, pgevidence.NewLog(), "document_encryption"), logger)
	_, err = job.RunOnce(context.Background())
	require.NoError(t, err)

	v, body, err := svc.Content(ctx, id, d.ID, got[0].DocumentID, got[0].ID)
	require.NoError(t, err)
	assert.True(t, v.Encrypted())
	require.NotNil(t, v.DataKeyVersion)
	assert.Equal(t, keys.lastVersion, *v.DataKeyVersion, "the row records the version of the key that sealed the object")
	plain, err := io.ReadAll(body)
	require.NoError(t, err)
	assert.Equal(t, good, plain, "the download decrypts the final object")
	stored := objects.objects[v.ObjectKey]
	assert.NotEqual(t, good, stored[:min(len(stored), len(good))], "the final object is encrypted")
	_, err = objects.Head(ctx, documents.StagingKey(id.TenantID, v.ID))
	assert.Error(t, err, "the staging object is deleted after the commit")

	var state, reason string
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT ingest_state::text, quarantine_reason FROM document_version WHERE id = $1`, got[1].ID).Scan(&state, &reason))
	assert.Equal(t, []string{"quarantined", "staging_hash_mismatch"}, []string{state, reason})

	events := map[string]int{}
	rows, err := admin(t).Query(context.Background(), `SELECT event_type FROM outbox_events WHERE ordering_key = $1`, d.ID.String())
	require.NoError(t, err)
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		events[s]++
	}
	assert.Equal(t, 1, events["TenderDocumentVersionReceived"], "announced once encrypted, for ingestion")
	assert.Equal(t, 1, events["TenderDocumentQuarantined"])
}

func TestEncryptionJobEncryptsTheFileRecordedAgainAfterAHashMismatch(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	keys := newKeyBook(t)
	svc.WithKeys(keys)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleLoop)
	lcStore := pglc.NewStore(pool)
	run := func(v documents.Version) {
		t.Helper()
		job := svcdoc.NewEncryption(svcdoc.EncryptionConfig{Batch: 500, Lease: time.Minute,
			Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 24}},
			postgres.NewTransactor(pool),
			ownedClaims{EncryptionStore: pgdoc.NewStore(pool), refs: []portdoc.VersionRef{{TenantID: id.TenantID, VersionID: v.ID}}},
			svclc.NewLockGate(lcStore), objects, keys, postgres.NewOutbox(),
			svclc.NewRecorder(lcStore, pgevidence.NewLog(), "document_encryption"), nopLog{})
		_, err := job.RunOnce(context.Background())
		require.NoError(t, err)
	}
	record := func(key string, swappedAfter []byte) documents.Version {
		t.Helper()
		body := []byte("bill of quantities")
		slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("boq.pdf", body)}, false)
		require.NoError(t, err)
		objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)
		got, _, err := svc.Record(ctx, id, &write.Key{Value: key, Fingerprint: key}, d.ID, []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("boq.pdf", body)}})
		require.NoError(t, err)
		if swappedAfter != nil {
			objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), swappedAfter)
		}
		scanClean(t, id.TenantID)
		return got[0]
	}

	bad := record("r1", []byte("swapped after recording"))
	run(bad)
	assert.Equal(t, "quarantined", ingestOf(t, bad.ID).State)
	assert.Equal(t, []string{"user:" + id.UserID.String()}, toldAbout(t, bad.ID),
		"§7.2.19 step 8: the recipients of a scan block, which the event schema requires")

	again := record("r2", nil)
	assert.Nil(t, again.DuplicateOfID, "a quarantined hash mismatch is no live original")
	run(again)
	v, body, err := svc.Content(ctx, id, d.ID, again.DocumentID, again.ID)
	require.NoError(t, err)
	assert.True(t, v.Encrypted())
	plain, err := io.ReadAll(body)
	require.NoError(t, err)
	assert.Equal(t, []byte("bill of quantities"), plain, "the file recorded again downloads its own bytes")
}

// emptyEntryBucket refuses to complete an upload that has no part, as S3 does.
type emptyEntryBucket struct {
	*memObjects
	mu    sync.Mutex
	parts map[string]int
}

func (b *emptyEntryBucket) UploadPart(ctx context.Context, key, uploadID string, part int32, body []byte) error {
	b.mu.Lock()
	b.parts[uploadID]++
	b.mu.Unlock()
	return b.memObjects.UploadPart(ctx, key, uploadID, part, body)
}

func (b *emptyEntryBucket) CompleteUpload(ctx context.Context, key, uploadID string) (string, error) {
	b.mu.Lock()
	n := b.parts[uploadID]
	b.mu.Unlock()
	if n == 0 {
		return "", errors.New("MalformedXML: the upload has no parts")
	}
	return b.memObjects.CompleteUpload(ctx, key, uploadID)
}

func TestEncryptionJobSealsAnEmptyFileAsOneEmptyPart(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	keys := newKeyBook(t)
	svc.WithKeys(keys)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("empty.txt", nil)}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), nil)
	got, _, err := svc.Record(ctx, id, &write.Key{Value: "r", Fingerprint: "r"}, d.ID, []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("empty.txt", nil)}})
	require.NoError(t, err)
	scanClean(t, id.TenantID)

	pool := tenantPool(t, postgres.RoleLoop)
	lcStore := pglc.NewStore(pool)
	job := svcdoc.NewEncryption(svcdoc.EncryptionConfig{Batch: 500, Lease: time.Minute,
		Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 24}},
		postgres.NewTransactor(pool),
		ownedClaims{EncryptionStore: pgdoc.NewStore(pool), refs: []portdoc.VersionRef{{TenantID: id.TenantID, VersionID: got[0].ID}}},
		svclc.NewLockGate(lcStore), &emptyEntryBucket{memObjects: objects, parts: map[string]int{}}, keys, postgres.NewOutbox(),
		svclc.NewRecorder(lcStore, pgevidence.NewLog(), "document_encryption"), nopLog{})
	_, err = job.RunOnce(context.Background())
	require.NoError(t, err)

	v, body, err := svc.Content(ctx, id, d.ID, got[0].DocumentID, got[0].ID)
	require.NoError(t, err)
	assert.True(t, v.Encrypted(), "an empty file is encrypted like any other")
	plain, err := io.ReadAll(body)
	require.NoError(t, err)
	assert.Empty(t, plain)
}

// recordedVersion records one document version of a new tenant, with its staging object, and gives its tenant and id.
func recordedVersion(t *testing.T) (tenantID, versionID uuid.UUID) {
	t.Helper()
	svc, tenders, objects := documentsService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Harbour works"})
	require.NoError(t, err)
	body := []byte("bid letter")
	slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("letter.pdf", body)}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)
	got, _, err := svc.Record(ctx, id, &write.Key{Value: "r", Fingerprint: "r"}, d.ID,
		[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("letter.pdf", body)}})
	require.NoError(t, err)
	scanClean(t, id.TenantID)
	return id.TenantID, got[0].ID
}

func TestEncryptionClaimLeavesTheVersionsOfADestroyedTenant(t *testing.T) {
	tenant, version := recordedVersion(t)
	bg := context.Background()
	claimed := func(state string) bool {
		tx, err := admin(t).Begin(bg)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(bg) }()
		// Inside this transaction, which rolls back, only this test's version is due.
		_, err = tx.Exec(bg, `UPDATE document_version SET encryption_next_attempt_at = 'infinity' WHERE tenant_id <> $1`, tenant)
		require.NoError(t, err)
		if state != "" {
			first := state
			if state == "destroyed" {
				first = "destroying"
			}
			_, err = tx.Exec(bg, `INSERT INTO tenant_departure (departing_tenant_id, state, destruction_started_at)
				VALUES ($1, $2::tenant_departure_state, CASE WHEN $2::text = 'destroying' THEN now() END)`, tenant, first)
			require.NoError(t, err)
			if state == "destroyed" {
				_, err = tx.Exec(bg, `UPDATE tenant_departure SET state = 'destroyed', destroyed_at = now() WHERE departing_tenant_id = $1`, tenant)
				require.NoError(t, err)
			}
		}
		rows, err := tx.Query(bg, `SELECT version_id FROM claim_document_encryptions(10,interval '1 minute')`)
		require.NoError(t, err)
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		require.NoError(t, err)
		return slices.Contains(ids, version)
	}

	assert.True(t, claimed(""), "a tenant with no departure")
	assert.True(t, claimed("window_open"), "a departure whose window is open")
	assert.False(t, claimed("destroying"), "a tenant whose keys are being destroyed")
	assert.False(t, claimed("destroyed"), "a tenant whose keys are destroyed")
}

func TestEncryptionStoreRecordsAndClearsTheStagingVersion(t *testing.T) {
	tenant, version := recordedVersion(t)
	pool := tenantPool(t, postgres.RoleLoop)
	store, tx, bg := pgdoc.NewStore(pool), postgres.NewTransactor(pool), context.Background()
	inTx := func(fn func(ctx context.Context) error) { require.NoError(t, tx.RunInTenantTx(bg, tenant, fn)) }
	read := func() (v documents.Version) {
		inTx(func(ctx context.Context) (err error) { v, err = store.Get(ctx, tenant, version); return err })
		return v
	}

	inTx(func(ctx context.Context) error {
		return store.StartEncryption(ctx, tenant, version, "up-1", "vault:v1:k", "staging-7")
	})
	v := read()
	require.NotNil(t, v.StagingVersion)
	assert.Equal(t, "staging-7", *v.StagingVersion)

	inTx(func(ctx context.Context) error { return store.ClearEncryption(ctx, tenant, version, "another-upload") })
	assert.NotNil(t, read().UploadID, "a clear names the upload it drops")

	inTx(func(ctx context.Context) error { return store.ClearEncryption(ctx, tenant, version, "up-1") })
	v = read()
	assert.Nil(t, v.UploadID)
	assert.Nil(t, v.PendingKey)
	assert.Nil(t, v.StagingVersion)
	assert.Nil(t, v.NextPart)
}

func TestEncryptionJobEncryptsAPurgedOriginalWhoseObjectADuplicateStillShares(t *testing.T) {
	e := newVersionsEnv(t)
	ctx := context.Background()
	pool := tenantPool(t, postgres.RolePurge)
	purge := svcdoc.NewPurge(postgres.NewTransactor(pool), ownedPurges{PurgeStore: pgdoc.NewStore(pool), tenant: e.id.TenantID}, e.objects,
		pgevidence.NewLog(), postgres.NewOutbox(), nopLog{}, 50)
	tid := e.tender(t)
	content := []byte("priced schedule")
	original := e.record(t, tid, "schedule.pdf", content)
	duplicate := e.record(t, tid, "schedule-copy.pdf", content)
	require.NotNil(t, duplicate.DuplicateOfID)
	_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tid, original.DocumentID, original.ID, "")
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `UPDATE document_version SET deleted_at = now() - interval '8 days',
		purge_due_at = now() - interval '1 day' WHERE id = $1`, original.ID)
	require.NoError(t, err)
	n, err := purge.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	require.Contains(t, versionsDueForEncryption(t, e.id.TenantID), original.ID,
		"the duplicate's bytes are only in the staging object of the purged original (§7.2.19 step 1)")
	e.versionsEncryptOnly(t, original.ID)

	assert.Equal(t, content, e.versionsContent(t, tid, duplicate))
	_, err = e.objects.Head(ctx, documents.StagingKey(e.id.TenantID, original.ID))
	assert.ErrorIs(t, err, port.ErrObjectMissing, "the staging object is deleted once the final object holds the bytes")
	rows, err := admin(t).Query(ctx, `SELECT payload::text FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDocumentVersionReceived'`, tid.String())
	require.NoError(t, err)
	events, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Len(t, events, 1, "the duplicate is announced and the purged original is not")
	assert.Contains(t, events[0], `"document_version_id": "`+duplicate.ID.String()+`"`)
}

func TestEncryptionClaimLeavesAPurgedVersionThatSharesItsObjectWithNoLiveRow(t *testing.T) {
	tenant, version := recordedVersion(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() WHERE id = $1`, version)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, version)
	require.NoError(t, err)

	assert.NotContains(t, versionsDueForEncryption(t, tenant), version)
}

// ownedClaims hands the job the versions of one test instead of claiming the due versions of every tenant, so that
// a pass touches no other test's rows.
type ownedClaims struct {
	portdoc.EncryptionStore
	refs []portdoc.VersionRef
}

func (o ownedClaims) ClaimEncryptions(context.Context, int, time.Duration) ([]portdoc.VersionRef, error) {
	return o.refs, nil
}

// recordLog keeps the error lines a job logs.
type recordLog struct {
	nopLog
	mu     sync.Mutex
	errors []string
}

func (l *recordLog) Error(msg string, _ map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, msg)
}

func (l *recordLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.errors)
}

type encryptionFixture struct {
	job *svcdoc.Encryption
	// restart builds the job again on the same database, bucket and key service, as a new process does.
	restart func() *svcdoc.Encryption
	log     *recordLog
	svc     *svcdoc.Documents
	objects *memObjects
	id      identity.Identity
	tender  uuid.UUID
	version documents.Version
	body    []byte
}

// newEncryptionFixture records one version and builds the encryption job on dependencies that fail at the armed call.
func newEncryptionFixture(t *testing.T, f *armedFaults, maxTries int, jobKeys port.KeyService) encryptionFixture {
	t.Helper()
	return newEncryptionFixtureWith(t, f, maxTries, jobKeys, nil)
}

// newEncryptionFixtureWith lets a test put its own bucket between the job and the in-memory one.
func newEncryptionFixtureWith(t *testing.T, f *armedFaults, maxTries int, jobKeys port.KeyService, bucket func(port.ObjectStore) port.ObjectStore) encryptionFixture {
	t.Helper()
	return newEncryptionFixtureOf(t, f, maxTries, jobKeys, bucket, []byte("bill of quantities"))
}

func newEncryptionFixtureOf(t *testing.T, f *armedFaults, maxTries int, jobKeys port.KeyService, bucket func(port.ObjectStore) port.ObjectStore, body []byte) encryptionFixture {
	t.Helper()
	svc, tenders, objects := documentsServiceUpTo(t, 1<<24)
	keys := newKeyBook(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("boq.pdf", body)}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)
	got, _, err := svc.Record(ctx, id, &write.Key{Value: "r", Fingerprint: "r"}, d.ID, []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("boq.pdf", body)}})
	require.NoError(t, err)
	scanClean(t, id.TenantID)
	got[0].ScanState = documents.ScanClean
	svc.WithKeys(keys)

	if jobKeys == nil {
		jobKeys = keys
	}
	pool := tenantPool(t, postgres.RoleLoop)
	lcStore := pglc.NewStore(pool)
	c := f.ctrl
	log := &recordLog{}
	var jobObjects port.ObjectStore = objects
	if bucket != nil {
		jobObjects = bucket(objects)
	}
	build := func() *svcdoc.Encryption {
		return svcdoc.NewEncryption(svcdoc.EncryptionConfig{Batch: 500, Lease: time.Minute,
			Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: maxTries}},
			postgres.NewTransactor(pool),
			faulty[portdoc.EncryptionStore](f, "Store", documentsmocks.NewMockEncryptionStore(c),
				portdoc.EncryptionStore(ownedClaims{EncryptionStore: pgdoc.NewStore(pool), refs: []portdoc.VersionRef{{TenantID: id.TenantID, VersionID: got[0].ID}}})),
			faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), svclc.NewLockGate(lcStore)),
			faulty[port.ObjectStore](f, "Objects", mocks.NewMockObjectStore(c), jobObjects),
			faulty[port.KeyService](f, "Keys", mocks.NewMockKeyService(c), jobKeys),
			faulty[port.Outbox](f, "Outbox", mocks.NewMockOutbox(c), postgres.NewOutbox()),
			faulty[portlc.FailureRecorder](f, "Failures", lifecyclemocks.NewMockFailureRecorder(c), svclc.NewRecorder(lcStore, pgevidence.NewLog(), "document_encryption")),
			log)
	}
	return encryptionFixture{job: build(), restart: build, log: log, svc: svc, objects: objects, id: id, tender: d.ID, version: got[0], body: body}
}

func (x encryptionFixture) announced(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDocumentVersionReceived'`, x.tender.String()).Scan(&n))
	return n
}

func (x encryptionFixture) encrypted(t *testing.T) bool {
	t.Helper()
	var yes bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT wrapped_data_key IS NOT NULL FROM document_version WHERE id = $1`, x.version.ID).Scan(&yes))
	return yes
}

func TestEncryptionJobRecoversFromAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	f.spare("Objects.Delete", "Objects.DeleteStaged")
	var failed []string
	eachCall(t, 60, func(t *testing.T, call int) bool {
		x := newEncryptionFixture(t, f, 1000, nil)
		f.arm(call)
		_, err := x.job.RunOnce(context.Background())
		name, fired := f.result()
		f.arm(0)
		if !fired {
			require.NoError(t, err)
			assert.Zero(t, x.log.count(), "a pass no failure reached logs nothing")
			assert.True(t, x.encrypted(t))
			return false
		}
		failed = append(failed, name)
		if name == "Store.ClaimEncryptions" {
			assert.ErrorIs(t, err, f.err, "a failed claim ends the pass")
			return true
		}
		require.NoError(t, err, "a version that fails does not fail the pass (%s)", name)
		assert.Equal(t, 1, x.log.count(), "the failure of %s is logged once", name)
		assert.False(t, x.encrypted(t), "a failed %s leaves the version unencrypted", name)
		assert.Zero(t, x.announced(t), "and unannounced")

		_, err = x.job.RunOnce(context.Background())
		require.NoError(t, err)
		assert.True(t, x.encrypted(t), "the next pass finishes the version after a failed %s", name)
		assert.Equal(t, 1, x.announced(t), "and announces it once")
		_, body, err := x.svc.Content(asTenant(x.id.TenantID), x.id, x.tender, x.version.DocumentID, x.version.ID)
		require.NoError(t, err)
		plain, err := io.ReadAll(body)
		require.NoError(t, err)
		assert.Equal(t, x.body, plain)
		return true
	})
	for _, call := range []string{"Store.ClaimEncryptions", "Store.Get", "Keys.DataKey", "Objects.StartUpload", "Store.StartEncryption", "Objects.Get",
		"Objects.UploadPart", "Store.AdvanceEncryption", "Objects.CompleteUpload", "Tenders.Lock", "Store.CompleteEncryption", "Outbox.Enqueue"} {
		assert.Contains(t, failed, call)
	}
}

// brokenKeys cannot issue a data key.
type brokenKeys struct{ *keyBook }

func (brokenKeys) DataKey(context.Context, uuid.UUID, string, uuid.UUID) (*libenv.DataKey, error) {
	return nil, errcode.New(errcode.EncryptionUnavailable, "")
}

func TestEncryptionJobRecordsTheTerminalFailureAtTheBound(t *testing.T) {
	f := newArmedFaults(t)
	x := newEncryptionFixture(t, f, 1, brokenKeys{})
	_, err := x.job.RunOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, x.log.count())
	var failures int
	var code string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*), coalesce(max(error_code), '') FROM terminal_failure
		WHERE tenant_id = $1 AND operation = 'document_encryption'`, x.id.TenantID).Scan(&failures, &code))
	assert.Equal(t, 1, failures, "the first failure of a one-try policy is terminal (§7.2.19 step 9)")
	assert.Equal(t, "ENCRYPTION_UNAVAILABLE", code, "the record names the error code of the cause")
	assert.False(t, x.encrypted(t))
}

func TestEncryptionJobLogsAFailureItCannotBackOff(t *testing.T) {
	f := newArmedFaults(t)
	x := newEncryptionFixture(t, f, 24, brokenKeys{})
	// The claim, the read of the version and the data key come first; the back-off is the next dependency call.
	f.arm(4)
	_, err := x.job.RunOnce(context.Background())
	require.NoError(t, err)
	name, fired := f.result()
	f.arm(0)
	require.True(t, fired)
	assert.Equal(t, "Store.FailEncryption", name)
	assert.Equal(t, 1, x.log.count(), "the pass logs the job's error and goes on")
	assert.False(t, x.encrypted(t))
}

// cancelingBucket cancels the pass while the job reads the staging object.
type cancelingBucket struct {
	port.ObjectStore
	cancel context.CancelFunc
	once   *sync.Once
}

func (b cancelingBucket) Get(ctx context.Context, key, version string) (io.ReadCloser, error) {
	canceled := false
	b.once.Do(func() {
		b.cancel()
		canceled = true
	})
	if canceled {
		return nil, ctx.Err()
	}
	return b.ObjectStore.Get(ctx, key, version)
}

// stoppingBucket stops the process, by its context, when the job sends the second part for the first time.
type stoppingBucket struct {
	port.ObjectStore
	stop     context.CancelFunc
	stopped  bool
	started  int
	uploaded []int32
}

func (b *stoppingBucket) StartUpload(ctx context.Context, key string, metadata map[string]string) (string, error) {
	b.started++
	return b.ObjectStore.StartUpload(ctx, key, metadata)
}

func (b *stoppingBucket) UploadPart(ctx context.Context, key, uploadID string, part int32, body []byte) error {
	if part == 2 && !b.stopped {
		b.stopped = true
		b.stop()
		return ctx.Err()
	}
	b.uploaded = append(b.uploaded, part)
	return b.ObjectStore.UploadPart(ctx, key, uploadID, part, body)
}

func TestEncryptionJobStoppedBetweenPartsIsFinishedByARestartedJobUnderTheSameDataKey(t *testing.T) {
	f := newArmedFaults(t)
	running, stop := context.WithCancel(context.Background())
	defer stop()
	bucket := &stoppingBucket{stop: stop}
	body := []byte(strings.Repeat("p", domainenvelope.PartSize) + "end")
	x := newEncryptionFixtureOf(t, f, 24, nil, func(o port.ObjectStore) port.ObjectStore {
		bucket.ObjectStore = o
		return bucket
	}, body)

	_, err := x.job.RunOnce(running)
	require.NoError(t, err)
	require.True(t, bucket.stopped)
	require.Equal(t, []int32{1}, bucket.uploaded, "the process stopped after the first part")
	require.False(t, x.encrypted(t))
	var pending string
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT encryption_wrapped_key_pending FROM document_version WHERE id = $1`, x.version.ID).Scan(&pending))

	_, err = x.restart().RunOnce(context.Background())
	require.NoError(t, err)
	assert.Zero(t, x.log.count())
	assert.Equal(t, []int32{1, 2}, bucket.uploaded, "the restarted job sends only the missing part")
	assert.Equal(t, 1, bucket.started, "in the upload that was under way")
	var wrapped string
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT coalesce(wrapped_data_key, '') FROM document_version WHERE id = $1`, x.version.ID).Scan(&wrapped))
	assert.Equal(t, pending, wrapped, "both parts are sealed under one data key (§7.2.19 step 4)")
	assert.Equal(t, 1, x.announced(t))

	_, content, err := x.svc.Content(asTenant(x.id.TenantID), x.id, x.tender, x.version.DocumentID, x.version.ID)
	require.NoError(t, err)
	plain, err := io.ReadAll(content)
	require.NoError(t, err)
	assert.True(t, string(body) == string(plain), "the finished object opens to the uploaded bytes")
}

// hookedBucket runs a hook once at one point of the job's upload: after "start", after the first "part", just before
// "complete" or after it ("completed").
type hookedBucket struct {
	port.ObjectStore
	at    string
	hook  func()
	fired bool
}

func (b *hookedBucket) fire(point string) {
	if b.at == point && !b.fired {
		b.fired = true
		b.hook()
	}
}

func (b *hookedBucket) StartUpload(ctx context.Context, key string, metadata map[string]string) (string, error) {
	id, err := b.ObjectStore.StartUpload(ctx, key, metadata)
	b.fire("start")
	return id, err
}

func (b *hookedBucket) UploadPart(ctx context.Context, key, uploadID string, part int32, body []byte) error {
	err := b.ObjectStore.UploadPart(ctx, key, uploadID, part, body)
	b.fire("part")
	return err
}

func (b *hookedBucket) CompleteUpload(ctx context.Context, key, uploadID string) (string, error) {
	b.fire("complete")
	version, err := b.ObjectStore.CompleteUpload(ctx, key, uploadID)
	b.fire("completed")
	return version, err
}

// blockInfected applies an infected answer to the fixture's version, as the scan does (§7.2.22 step 9).
func (x encryptionFixture) blockInfected(t *testing.T) {
	t.Helper()
	request := uuid.New()
	key := documents.StagingKey(x.id.TenantID, x.version.ID)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO scan_request (tenant_id, request_id, target_kind, target_id,
		object_key, object_version_id, content_hash, attempt, requested_at) VALUES ($1, $2, 'document_version', $3, $4, 'v1', $5, 1, now())`,
		x.id.TenantID, request, x.version.ID, key, x.version.ContentHash)
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleLoop)
	verdicts := svcdoc.NewScanVerdicts(postgres.NewTransactor(pool), pgdoc.NewStore(pool), svclc.NewLockGate(pglc.NewStore(pool)),
		pgevidence.NewLog(), postgres.NewOutbox(), port.NopMetrics{}, nopLog{}, 5)
	require.NoError(t, verdicts.Resolve(context.Background(), x.id.TenantID, documents.ScanVerdict{
		RequestID: request, ObjectKey: key, ObjectVersionID: "v1", State: documents.ScanInfected,
		Reason: documents.ReasonMalwareFound, Threats: []string{"Eicar-Test-Signature"},
	}))
}

// sweep runs the byte sweep over the version while the sweep claim would still take it.
func (x encryptionFixture) sweep(t *testing.T) {
	t.Helper()
	if schemaScalar(t, `SELECT (bytes_removed_at IS NULL)::text FROM document_version WHERE id = $1`, x.version.ID) != "true" {
		return
	}
	pool := tenantPool(t, postgres.RoleLoop)
	_, err := svcdoc.NewByteSweep(1, postgres.NewTransactor(pool), ownedSweep{SweepStore: pgdoc.NewStore(pool), refs: []portdoc.SweptRef{
		{TenantID: x.id.TenantID, Kind: documents.TargetDocumentVersion, VersionID: x.version.ID},
	}}, x.objects, nopLog{}).RunOnce(context.Background())
	require.NoError(t, err)
}

// §7.2.19 steps 2 and 5, §7.2.22 step 16: a block that lands while the job writes leaves no encrypted copy, whichever
// of the job's storage calls it falls between and whether or not the sweep runs before the job goes on.
func TestABlockDuringEncryptionLeavesNoEncryptedCopy(t *testing.T) {
	big := []byte(strings.Repeat("p", domainenvelope.PartSize) + "end")
	for name, c := range map[string]struct {
		at        string
		body      []byte
		sweepThen bool
		keptID    bool // the row keeps the upload id until a sweep
	}{
		"before the start is recorded":                  {at: "start"},
		"before the start is recorded, swept at once":   {at: "start", sweepThen: true},
		"between parts":                                 {at: "part", body: big, keptID: true},
		"between parts, swept at once":                  {at: "part", body: big, sweepThen: true},
		"just before the completion":                    {at: "complete", keptID: true},
		"just before the completion, swept at once":     {at: "complete", sweepThen: true},
		"after the completion, before the commit":       {at: "completed", keptID: true},
		"after the completion, swept before the commit": {at: "completed", sweepThen: true},
	} {
		t.Run(name, func(t *testing.T) {
			body := c.body
			if body == nil {
				body = []byte("bill of quantities")
			}
			bucket := &hookedBucket{at: c.at}
			x := newEncryptionFixtureOf(t, newArmedFaults(t), 24, nil, func(o port.ObjectStore) port.ObjectStore {
				bucket.ObjectStore = o
				return bucket
			}, body)
			bucket.hook = func() {
				x.blockInfected(t)
				if c.sweepThen {
					x.sweep(t)
				}
			}

			_, err := x.job.RunOnce(context.Background())

			require.NoError(t, err)
			require.True(t, bucket.fired, "the interleaving happened")
			assert.Zero(t, x.log.count(), "a blocked version is no failure of the job")
			assert.Zero(t, x.announced(t))
			assert.Equal(t, "infected:0:false", schemaScalar(t, `SELECT scan_state::text || ':' || encryption_attempts || ':' ||
				(wrapped_data_key IS NOT NULL)::text FROM document_version WHERE id = $1`, x.version.ID))
			assert.Equal(t, fmt.Sprint(c.keptID), schemaScalar(t,
				`SELECT (encryption_upload_id IS NOT NULL)::text FROM document_version WHERE id = $1`, x.version.ID))
			x.sweep(t)
			_, err = x.objects.Head(context.Background(), x.version.ObjectKey)
			assert.ErrorIs(t, err, port.ErrObjectMissing, "no encrypted copy stays")
			assert.Empty(t, x.objects.uploads, "no upload stays open")
			assert.Equal(t, "true:true", schemaScalar(t, `SELECT (bytes_removed_at IS NOT NULL)::text || ':' ||
				(num_nonnulls(encryption_upload_id, encryption_next_part, encryption_wrapped_key_pending, encryption_staging_version) = 0)::text
				FROM document_version WHERE id = $1`, x.version.ID))
		})
	}
}

// §7.2.19 step 5: only a clean row that shares the object takes its key.
func TestEncryptionGivesItsKeyToNoBlockedSharer(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	content := []byte("shared schedule")
	original := e.record(t, tid, "schedule.pdf", content)
	duplicate := e.record(t, tid, "schedule-copy.pdf", content)
	require.NotNil(t, duplicate.DuplicateOfID)
	// The state a spread infected answer leaves between two of its transactions.
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET scan_state = 'infected', ingest_state = 'quarantined',
		quarantine_reason = 'malware_found' WHERE id = $1`, duplicate.ID)
	require.NoError(t, err)

	e.versionsEncryptOnly(t, original.ID)

	assert.Equal(t, "true:false", schemaScalar(t, `SELECT (o.wrapped_data_key IS NOT NULL)::text || ':' || (d.wrapped_data_key IS NOT NULL)::text
		FROM document_version o, document_version d WHERE o.id = $1 AND d.id = $2`, original.ID, duplicate.ID))
}

// brokenReadBucket serves a staging object whose read fails.
type brokenReadBucket struct{ port.ObjectStore }

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }
func (brokenReader) Close() error             { return nil }

func (brokenReadBucket) Get(context.Context, string, string) (io.ReadCloser, error) {
	return brokenReader{}, nil
}

// closedKeys issues a data key that is already closed, so it cannot seal a part.
type closedKeys struct{ *keyBook }

func (k closedKeys) RecordsDataKey(ctx context.Context, tenant uuid.UUID, table string, row uuid.UUID) (*libenv.DataKey, error) {
	key, err := k.keyBook.RecordsDataKey(ctx, tenant, table, row)
	if err == nil {
		key.Close()
	}
	return key, err
}

func (k closedKeys) DataKey(ctx context.Context, tenant uuid.UUID, table string, row uuid.UUID) (*libenv.DataKey, error) {
	key, err := k.keyBook.DataKey(ctx, tenant, table, row)
	if err == nil {
		key.Close()
	}
	return key, err
}

type countedMetrics struct {
	port.NopMetrics
	mismatches, recorded int
	archives             []string
	retries              []string
}

func (m *countedMetrics) IngestionRetry(outcome string) { m.retries = append(m.retries, outcome) }

func (m *countedMetrics) ArchiveExpansion(result string) { m.archives = append(m.archives, result) }

func (m *countedMetrics) StagingHashMismatch()             { m.mismatches++ }
func (m *countedMetrics) DocumentRecorded(d time.Duration) { m.recorded++ }

func TestEncryptionJobPassesAndRefusals(t *testing.T) {
	f := newArmedFaults(t)
	ctx := context.Background()

	x := newEncryptionFixture(t, f, 24, nil)
	m := &countedMetrics{}
	x.job.WithMetrics(m)
	_, err := x.job.RunOnce(ctx)
	require.NoError(t, err)
	require.True(t, x.encrypted(t))
	assert.Equal(t, 1, m.recorded, "an announced version counts as recorded")
	_, err = x.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, x.announced(t), "a version that is already encrypted is left alone")
	assert.Equal(t, 1, m.recorded)

	x = newEncryptionFixture(t, f, 24, nil)
	_, err = admin(t).Exec(ctx, `DELETE FROM document_version WHERE id = $1`, x.version.ID)
	require.NoError(t, err)
	ticks := 0
	n, err := x.job.RunOnce(port.WithTick(ctx, func() { ticks++ }))
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 1, ticks, "a skipped version still ticks the loop (§15.4 rule 5)")
	assert.Zero(t, x.log.count(), "a claimed version that is gone is skipped")

	x = newEncryptionFixture(t, f, 24, nil)
	m = &countedMetrics{}
	x.job.WithMetrics(m)
	x.objects.put(documents.StagingKey(x.id.TenantID, x.version.ID), []byte("swapped after recording"))
	_, err = x.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, m.mismatches, "a staging object that differs from the recorded hash is counted")

	canceled, cancel := context.WithCancel(ctx)
	x = newEncryptionFixtureWith(t, f, 24, nil, func(o port.ObjectStore) port.ObjectStore {
		return cancelingBucket{ObjectStore: o, cancel: cancel, once: &sync.Once{}}
	})
	_, err = x.job.RunOnce(canceled)
	require.NoError(t, err)
	assert.Zero(t, x.log.count(), "a pass that ran out of budget logs nothing")
	var failures int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT ingest_failure_count FROM document_version WHERE id = $1`, x.version.ID).Scan(&failures))
	assert.Zero(t, failures, "and does not count the interrupted version as failed")
	assert.False(t, x.encrypted(t))
	_, err = x.job.RunOnce(ctx)
	require.NoError(t, err)
	assert.True(t, x.encrypted(t), "the next pass resumes it")

	for name, setup := range map[string]func() encryptionFixture{
		"a staging read that breaks": func() encryptionFixture {
			return newEncryptionFixtureWith(t, f, 24, nil, func(o port.ObjectStore) port.ObjectStore { return brokenReadBucket{o} })
		},
		"a data key that cannot seal": func() encryptionFixture { return newEncryptionFixture(t, f, 24, closedKeys{newKeyBook(t)}) },
	} {
		x = setup()
		_, err = x.job.RunOnce(ctx)
		require.NoError(t, err, name)
		assert.Equal(t, 1, x.log.count(), name)
		assert.False(t, x.encrypted(t), name)
		assert.Zero(t, x.announced(t), name)
	}
}

func TestQuarantineRecoversFromAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	f.spare("Objects.Delete", "Objects.DeleteStaged")
	ctx := context.Background()
	quarantined := func(x encryptionFixture) (state string, events int) {
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT ingest_state::text FROM document_version WHERE id = $1`, x.version.ID).Scan(&state))
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDocumentQuarantined'`,
			x.tender.String()).Scan(&events))
		return state, events
	}
	var failed []string
	eachCall(t, 60, func(t *testing.T, call int) bool {
		x := newEncryptionFixture(t, f, 1000, nil)
		x.objects.put(documents.StagingKey(x.id.TenantID, x.version.ID), []byte("swapped after recording"))
		f.arm(call)
		_, err := x.job.RunOnce(ctx)
		name, fired := f.result()
		f.arm(0)
		if !fired {
			require.NoError(t, err)
			state, events := quarantined(x)
			assert.Equal(t, "quarantined", state)
			assert.Equal(t, 1, events)
			return false
		}
		failed = append(failed, name)
		if name == "Store.ClaimEncryptions" {
			return true
		}
		state, events := quarantined(x)
		assert.NotEqual(t, "quarantined", state, "a failed %s leaves the version out of quarantine", name)
		assert.Zero(t, events, "and the Tender unannounced")
		_, err = x.job.RunOnce(ctx)
		require.NoError(t, err)
		state, events = quarantined(x)
		assert.Equal(t, "quarantined", state, "the next pass quarantines it after a failed %s", name)
		assert.Equal(t, 1, events)
		return true
	})
	for _, call := range []string{"Tenders.Lock", "Store.QuarantineMismatch", "Outbox.Enqueue"} {
		assert.Contains(t, failed, call)
	}
}
