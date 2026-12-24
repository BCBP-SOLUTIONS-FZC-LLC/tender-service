//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	documentshttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/entitlements"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// copyObjects makes the in-memory bucket copy objects and remember each copy.
type copyObjects struct {
	*memObjects
	copies []string
}

func (c *copyObjects) Copy(_ context.Context, src, _, dst string) (port.ObjectInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.objects[src]
	if !ok {
		return port.ObjectInfo{}, port.ErrObjectMissing
	}
	c.objects[dst] = b
	c.copies = append(c.copies, dst)
	return port.ObjectInfo{VersionID: "v-" + dst}, nil
}

type versionsEnv struct {
	docs    *svcdoc.Documents
	vers    *svcdoc.Versions
	tenders *svclc.Tenders
	objects *copyObjects
	id      identity.Identity
	ctx     context.Context
	keys    int
	dataKey *keyBook
}

func newVersionsEnv(t *testing.T) *versionsEnv {
	t.Helper()
	docs, tenders, objects := documentsService(t)
	pool := tenantPool(t, postgres.RoleApp)
	bucket := &copyObjects{memObjects: objects}
	store := pgdoc.NewStore(pool)
	crypto := mocks.NewMockEncrypter(gomock.NewController(t))
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:test", nil).AnyTimes()
	dk := newKeyBook(t)
	vers := svcdoc.NewVersions(svclc.NewGate(tenders), store, store, bucket, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), crypto, time.Minute).WithKeys(dk)
	docs.WithKeys(dk)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	return &versionsEnv{docs: docs, vers: vers, tenders: tenders, objects: bucket, id: id, ctx: asTenant(id.TenantID), dataKey: dk}
}

func (e *versionsEnv) key() *write.Key {
	e.keys++
	k := fmt.Sprintf("k%d", e.keys)
	return &write.Key{Value: k, Fingerprint: k}
}

func (e *versionsEnv) tender(t *testing.T) uuid.UUID {
	t.Helper()
	d, _, err := e.tenders.Create(e.ctx, e.id, e.key(), lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	return d.ID
}

// record records a file whose scan answered clean.
func (e *versionsEnv) record(t *testing.T, tender uuid.UUID, name string, content []byte) documents.Version {
	t.Helper()
	v := e.recordPending(t, tender, name, content)
	scanClean(t, e.id.TenantID)
	v.ScanState = documents.ScanClean
	return v
}

// recordPending records a file that still waits for its scan.
func (e *versionsEnv) recordPending(t *testing.T, tender uuid.UUID, name string, content []byte) documents.Version {
	t.Helper()
	slots, err := e.docs.UploadURLs(e.ctx, e.id, tender, []documents.Upload{upload(name, content)}, false)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, slots[0].UploadID), content)
	role := "drawings"
	got, _, err := e.docs.Record(e.ctx, e.id, e.key(), tender, []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload(name, content), Role: &role}})
	require.NoError(t, err)
	return got[0]
}

func closeTender(t *testing.T, tender uuid.UUID) {
	t.Helper()
	for _, s := range []string{"assessing", "declined"} {
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, tender, s)
		require.NoError(t, err)
	}
}

func entryTypes(t *testing.T, chain uuid.UUID) []string {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT entry_type FROM evidence_log WHERE chain_key = $1 ORDER BY seq`, chain)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	return out
}

func outboxTypes(t *testing.T, ordering string) []string {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT event_type FROM outbox_events WHERE ordering_key = $1 ORDER BY ordering_seq`, ordering)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	return out
}

func TestVersionDeleteAndRestore(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	v := e.record(t, tid, "site.pdf", []byte("site drawing"))
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, deleted_document_retention_days) VALUES ($1, 7)`, e.id.TenantID)
	require.NoError(t, err)

	viewer := e.id
	viewer.Roles = nil
	_, _, err = e.vers.Delete(e.ctx, viewer, e.key(), tid, v.DocumentID, v.ID, "")
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))
	_, _, err = e.vers.Delete(e.ctx, e.id, e.key(), tid, uuid.New(), v.ID, "")
	assert.Equal(t, "DOCUMENT_VERSION_NOT_FOUND", codeName(t, err), "the version must belong to the Document")
	_, _, err = e.vers.Restore(e.ctx, e.id, e.key(), tid, v.DocumentID, v.ID)
	assert.Equal(t, "DOCUMENT_NOT_DELETED", codeName(t, err))

	key := e.key()
	before := time.Now().Truncate(time.Microsecond)
	del, replayed, err := e.vers.Delete(e.ctx, e.id, key, tid, v.DocumentID, v.ID, "filed in error")
	after := time.Now()
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, documents.ReasonPerson, *del.DeletedReason)
	assert.False(t, del.PurgeDueAt.Before(before.AddDate(0, 0, 7)), "the purge time is the service clock plus the tenant's 7 days")
	assert.False(t, del.PurgeDueAt.After(after.AddDate(0, 0, 7)), "the purge time is the service clock plus the tenant's 7 days")
	again, replayed, err := e.vers.Delete(e.ctx, e.id, key, tid, v.DocumentID, v.ID, "filed in error")
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, del.ID, again.ID)
	var texts int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_entry_text x JOIN evidence_log l ON l.id = x.entry_id
		WHERE l.chain_key = $1 AND l.entry_type = $2`, tid, documents.EntryDeleted).Scan(&texts))
	assert.Equal(t, 1, texts, "the reason is kept once, in the entry text")
	_, _, err = e.vers.Delete(e.ctx, e.id, e.key(), tid, v.DocumentID, v.ID, "")
	assert.Equal(t, "DOCUMENT_ALREADY_DELETED", codeName(t, err))
	assert.Equal(t, []string{"TenderReceived", "TenderDocumentDeleted"}, outboxTypes(t, tid.String())[:2])

	restored, _, err := e.vers.Restore(e.ctx, e.id, e.key(), tid, v.DocumentID, v.ID)
	require.NoError(t, err)
	assert.Nil(t, restored.DeletedAt)
	assert.Nil(t, restored.PurgeDueAt)
	assert.Equal(t, []string{"TenderReceived", "TenderDocumentDeleted", "TenderDocumentRestored"}, outboxTypes(t, tid.String())[:3])
	chain := entryTypes(t, tid)
	assert.Equal(t, []string{documents.EntryDeleted, documents.EntryRestored}, chain[len(chain)-2:])
}

func TestVersionRestoreRefusals(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	v := e.record(t, tid, "site.pdf", []byte("site drawing"))
	_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tid, v.DocumentID, v.ID, "")
	require.NoError(t, err)
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := admin(t).Exec(context.Background(), q, args...)
		require.NoError(t, err)
	}
	for _, reason := range []string{"moved", "foreign_purge", "unnamed", "handover_rejected", "handover_expired"} {
		exec(`UPDATE document_version SET deleted_reason = $2::document_deleted_reason WHERE id = $1`, v.ID, reason)
		_, _, err = e.vers.Restore(e.ctx, e.id, e.key(), tid, v.DocumentID, v.ID)
		assert.Equal(t, "RESTORE_REFUSED", codeName(t, err), reason)
	}
	exec(`UPDATE document_version SET deleted_reason = 'person', deleted_at = now() - interval '2 days', purge_due_at = now() - interval '1 day' WHERE id = $1`, v.ID)
	_, _, err = e.vers.Restore(e.ctx, e.id, e.key(), tid, v.DocumentID, v.ID)
	assert.Equal(t, "RESTORE_REFUSED", codeName(t, err), "the purge time has passed")

	exec(`UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, v.ID)
	_, _, err = e.vers.Restore(e.ctx, e.id, e.key(), tid, v.DocumentID, v.ID)
	assert.Equal(t, "DOCUMENT_PURGED", codeName(t, err))
	_, _, err = e.vers.Delete(e.ctx, e.id, e.key(), tid, v.DocumentID, v.ID, "")
	assert.Equal(t, "DOCUMENT_PURGED", codeName(t, err))

	live := e.record(t, tid, "other.pdf", []byte("other drawing"))
	closeTender(t, tid)
	_, _, err = e.vers.Delete(e.ctx, e.id, e.key(), tid, live.DocumentID, live.ID, "")
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
}

func TestVersionRestoreAsDuplicate(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	bytes := []byte("bill of quantities")
	first := e.record(t, tid, "boq.pdf", bytes)
	e.encrypt(t, tid, first, bytes)
	_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tid, first.DocumentID, first.ID, "")
	require.NoError(t, err)
	second := e.record(t, tid, "boq-again.pdf", bytes)
	assert.Nil(t, second.DuplicateOfID, "the deleted version is no original")
	e.encrypt(t, tid, second, bytes)

	restored, _, err := e.vers.Restore(e.ctx, e.id, e.key(), tid, first.DocumentID, first.ID)
	require.NoError(t, err)
	require.NotNil(t, restored.DuplicateOfID)
	assert.Equal(t, second.ID, *restored.DuplicateOfID)
	assert.Equal(t, "boq.pdf", *restored.Name, "the restored version keeps its own name")
	var dup string
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT payload->>'duplicate_of_id' FROM evidence_log WHERE chain_key = $1 AND entry_type = 'DocumentVersionRestored'`, tid).Scan(&dup))
	assert.Equal(t, second.ID.String(), dup)

	read := func(tender uuid.UUID, v documents.Version) []byte {
		t.Helper()
		_, body, err := e.docs.Content(e.ctx, e.id, tender, v.DocumentID, v.ID)
		require.NoError(t, err, "a restored duplicate keeps its own object and key, wrapped for its own row")
		defer func() { _ = body.Close() }()
		plain, err := io.ReadAll(body)
		require.NoError(t, err)
		return plain
	}
	assert.Equal(t, bytes, read(tid, restored))

	other := e.tender(t)
	moved, _, err := e.vers.Move(e.ctx, e.id, e.key(), tid, restored.DocumentID, restored.ID, other, "")
	require.NoError(t, err)
	assert.Equal(t, bytes, read(other, moved.Target), "a restored duplicate moves with its own key")
}

// versionsContent reads a version's bytes through the download path.
func (e *versionsEnv) versionsContent(t *testing.T, tender uuid.UUID, v documents.Version) []byte {
	t.Helper()
	_, body, err := e.docs.Content(e.ctx, e.id, tender, v.DocumentID, v.ID)
	require.NoError(t, err)
	defer func() { _ = body.Close() }()
	plain, err := io.ReadAll(body)
	require.NoError(t, err)
	return plain
}

func TestVersionRestoredAsDuplicateOfALaterOriginalIsReadWithTheKeyOfItsObject(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	content := []byte("bill of quantities")
	first := e.record(t, tid, "boq.pdf", content)
	e.encrypt(t, tid, first, content)
	twin := e.record(t, tid, "boq-twin.pdf", content)
	require.NotNil(t, twin.DuplicateOfID)
	for _, v := range []documents.Version{twin, first} {
		_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tid, v.DocumentID, v.ID, "")
		require.NoError(t, err)
	}
	later := e.record(t, tid, "boq-again.pdf", content)
	e.encrypt(t, tid, later, content)

	restored, _, err := e.vers.Restore(e.ctx, e.id, e.key(), tid, twin.DocumentID, twin.ID)

	require.NoError(t, err)
	require.NotNil(t, restored.DuplicateOfID)
	require.Equal(t, first.ID, *restored.DuplicateOfID, "a link that is set does not move (§3.4)")
	assert.Equal(t, content, e.versionsContent(t, tid, restored), "the object and its key are still the first original's (§7.2.19 step 10)")
	other := e.tender(t)
	moved, _, err := e.vers.Move(e.ctx, e.id, e.key(), tid, restored.DocumentID, restored.ID, other, "")
	require.NoError(t, err)
	assert.Equal(t, content, e.versionsContent(t, other, moved.Target))
}

func TestVersionNotYetEncryptedAndRestoredAsDuplicateIsEncryptedUnderItsOwnObject(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	content := []byte("site drawing")
	first := e.record(t, tid, "site.pdf", content)
	_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tid, first.DocumentID, first.ID, "")
	require.NoError(t, err)
	later := e.record(t, tid, "site-again.pdf", content)
	restored, _, err := e.vers.Restore(e.ctx, e.id, e.key(), tid, first.DocumentID, first.ID)
	require.NoError(t, err)
	require.NotNil(t, restored.DuplicateOfID)
	require.Equal(t, later.ID, *restored.DuplicateOfID)

	assert.ElementsMatch(t, []uuid.UUID{first.ID, later.ID}, versionsDueForEncryption(t, e.id.TenantID),
		"each version with an object of its own is claimed (§7.2.19 step 2)")
	e.versionsEncryptOnly(t, later.ID, first.ID)

	assert.Equal(t, content, e.versionsContent(t, tid, later))
	assert.Equal(t, content, e.versionsContent(t, tid, restored))
}

// versionsDueForEncryption is what the claim function hands the encryption job of one tenant, in a transaction that
// rolls back and in which no other tenant's version is due.
func versionsDueForEncryption(t *testing.T, tenant uuid.UUID) []uuid.UUID {
	t.Helper()
	ctx := context.Background()
	tx, err := admin(t).Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `UPDATE document_version SET encryption_next_attempt_at = 'infinity' WHERE tenant_id <> $1`, tenant)
	require.NoError(t, err)
	rows, err := tx.Query(ctx, `SELECT version_id FROM claim_document_encryptions(100,interval '1 minute')`)
	require.NoError(t, err)
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		require.NoError(t, rows.Scan(&id))
		out = append(out, id)
	}
	require.NoError(t, rows.Err())
	return out
}

// versionsEncryptOnly runs the encryption job over the given versions only.
func (e *versionsEnv) versionsEncryptOnly(t *testing.T, ids ...uuid.UUID) {
	t.Helper()
	pool := tenantPool(t, postgres.RoleLoop)
	lcStore := pglc.NewStore(pool)
	refs := make([]portdoc.VersionRef, len(ids))
	for i, id := range ids {
		refs[i] = portdoc.VersionRef{TenantID: e.id.TenantID, VersionID: id}
	}
	job := svcdoc.NewEncryption(svcdoc.EncryptionConfig{Batch: 500, Lease: time.Minute,
		Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 24}},
		postgres.NewTransactor(pool), ownedClaims{EncryptionStore: pgdoc.NewStore(pool), refs: refs},
		svclc.NewLockGate(lcStore), e.objects, e.dataKey, postgres.NewOutbox(),
		svclc.NewRecorder(lcStore, pgevidence.NewLog(), "document_encryption"), nopLog{})
	_, err := job.RunOnce(context.Background())
	require.NoError(t, err)
}

func TestVersionRestoreAnnouncesAVersionTheEncryptionJobFinishedWhileDeleted(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	received := func() int {
		n := 0
		for _, ev := range outboxTypes(t, tid.String()) {
			if ev == "TenderDocumentVersionReceived" {
				n++
			}
		}
		return n
	}

	early := e.record(t, tid, "early.pdf", []byte("deleted before encryption"))
	_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tid, early.DocumentID, early.ID, "")
	require.NoError(t, err)
	e.versionsEncryptOnly(t, early.ID)
	assert.Zero(t, received(), "a deleted version is encrypted and not announced (§7.2.19 step 6)")
	_, _, err = e.vers.Restore(e.ctx, e.id, e.key(), tid, early.DocumentID, early.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, received(), "the restore announces the version ingestion never received")

	late := e.record(t, tid, "late.pdf", []byte("deleted after encryption"))
	e.versionsEncryptOnly(t, late.ID)
	assert.Equal(t, 2, received())
	_, _, err = e.vers.Delete(e.ctx, e.id, e.key(), tid, late.DocumentID, late.ID, "")
	require.NoError(t, err)
	_, _, err = e.vers.Restore(e.ctx, e.id, e.key(), tid, late.DocumentID, late.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, received(), "a version announced before its deletion is not announced again")

	waiting := e.record(t, tid, "waiting.pdf", []byte("deleted and restored before encryption"))
	_, _, err = e.vers.Delete(e.ctx, e.id, e.key(), tid, waiting.DocumentID, waiting.ID, "")
	require.NoError(t, err)
	_, _, err = e.vers.Restore(e.ctx, e.id, e.key(), tid, waiting.DocumentID, waiting.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, received(), "an unencrypted version is announced by the job")
	e.versionsEncryptOnly(t, waiting.ID)
	assert.Equal(t, 3, received())
}

func documentsRestoreAPI(t *testing.T, vers *svcdoc.Versions) *httpAPI {
	t.Helper()
	return newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Versions: vers}))
}

func documentsRestoreCall(api *httpAPI, id identity.Identity, key string, tender, document, version uuid.UUID) *apiResponse {
	path := "/api/v1/tenders/" + tender.String() + "/documents/" + document.String() + "/versions/" + version.String() + "/restore"
	return api.do(id, http.MethodPost, path, nil, "Idempotency-Key", key)
}

// documentsRestorable records a version in the Tender and deletes it as a person, so that it can be restored.
func (e *versionsEnv) documentsRestorable(t *testing.T, tender uuid.UUID, name string) documents.Version {
	t.Helper()
	v := e.record(t, tender, name+".pdf", []byte("drawing "+name))
	_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tender, v.DocumentID, v.ID, "")
	require.NoError(t, err)
	return v
}

func documentsRestoreDeleted(t *testing.T, version uuid.UUID) bool {
	t.Helper()
	var deleted bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT deleted_at IS NOT NULL FROM document_version WHERE id = $1`, version).Scan(&deleted))
	return deleted
}

// documentsRestoreEffects counts the restore entries on the Tender's chain and the restore events of the Tender.
func documentsRestoreEffects(t *testing.T, tenant, tender uuid.UUID) (entries, events int) {
	t.Helper()
	entries = documentsCount(t, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND chain_key = $2 AND entry_type = $3`,
		tenant, tender, documents.EntryRestored)
	events = documentsCount(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = $2`, tender.String(), documents.EventDocumentRestored)
	return entries, events
}

// documentsRestoreHooks records what the required-documents check sees when a restore calls it, and can fail it.
type documentsRestoreHooks struct {
	permissiveHooks
	t             *testing.T
	fail          error
	tenders       []uuid.UUID
	inTx          bool
	preparedInTx  []bool
	queuedInTx    int
	queuedOutside int
}

func (h *documentsRestoreHooks) PrepareRequiredDocuments(ctx context.Context, _ uuid.UUID, _ *string) (profile.RequiredDocumentsInput, error) {
	_, inTx := postgres.TxFrom(ctx)
	h.preparedInTx = append(h.preparedInTx, inTx)
	return profile.RequiredDocumentsInput{}, nil
}

func (h *documentsRestoreHooks) CheckRequiredDocuments(ctx context.Context, _ identity.Identity, tenderID uuid.UUID, _ profile.RequiredDocumentsInput) error {
	const queued = `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDocumentRestored'`
	h.tenders = append(h.tenders, tenderID)
	tx, ok := postgres.TxFrom(ctx)
	h.inTx = ok
	if ok {
		assert.NoError(h.t, tx.QueryRow(ctx, queued, tenderID.String()).Scan(&h.queuedInTx))
	}
	assert.NoError(h.t, admin(h.t).QueryRow(context.Background(), queued, tenderID.String()).Scan(&h.queuedOutside))
	return h.fail
}

// documentsRestoreGate fails the Tender lock of a restore the way the database does, or makes it wait only 100ms for a
// row another connection holds.
type documentsRestoreGate struct {
	portlc.TenderAccess
	lockTimeout bool
	fail        error
}

func (g documentsRestoreGate) Lock(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	if g.lockTimeout {
		tx, ok := postgres.TxFrom(ctx)
		if !ok {
			return lifecycle.Tender{}, errors.New("the lock runs outside a transaction")
		}
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '100ms'`); err != nil {
			return lifecycle.Tender{}, err
		}
	}
	if g.fail != nil {
		return lifecycle.Tender{}, g.fail
	}
	return g.TenderAccess.Lock(ctx, tenantID, tenderID)
}

func TestDocumentRestore_RestrictedTenderGrant_NeedsEdit(t *testing.T) {
	cases := []struct {
		name   string
		level  access.Level
		status int
		code   string
	}{
		{name: "a view grant", level: access.LevelView, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "an edit grant", level: access.LevelEdit, status: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			tid := e.tender(t)
			v := e.documentsRestorable(t, tid, "site")
			documentsRestrict(t, tid)
			gate := documentsGate(t, documentsGrants{levels: map[uuid.UUID]access.Level{tid: tc.level}})
			api := documentsRestoreAPI(t, e.documentsVersions(t, documentsMoveParts{gate: gate}))
			before := tenantRows(t, e.id.TenantID)
			key := uuid.NewString()

			got := documentsRestoreCall(api, e.id, key, tid, v.DocumentID, v.ID)

			if tc.status == http.StatusOK {
				got.ok(t, http.StatusOK)
				assert.False(t, documentsRestoreDeleted(t, v.ID))
				return
			}
			got.refused(t, tc.status, tc.code)
			assert.True(t, documentsRestoreDeleted(t, v.ID))
			assert.Equal(t, before, tenantRows(t, e.id.TenantID))
			rows, _, _ := documentsKeyState(t, e.id.TenantID, key)
			assert.Zero(t, rows, "the refusal stores no key")
		})
	}
}

func TestDocumentRestore_TenderGoneAtTheLock_Answers404(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	v := e.documentsRestorable(t, tid, "site")
	var removed int
	hook := &lockHook{TenderAccess: svclc.NewGate(e.tenders), before: func() {
		conn := admin(t)
		_, err := conn.Exec(context.Background(), `SET session_replication_role = replica`)
		require.NoError(t, err)
		tag, err := conn.Exec(context.Background(), `DELETE FROM tender WHERE id = $1`, tid)
		require.NoError(t, err)
		removed = int(tag.RowsAffected())
	}}
	api := documentsRestoreAPI(t, e.documentsVersions(t, documentsMoveParts{gate: hook}))
	key := uuid.NewString()

	documentsRestoreCall(api, e.id, key, tid, v.DocumentID, v.ID).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	assert.Equal(t, 1, removed, "the Tender was removed after the access check and before the lock")
	assert.Equal(t, 1, hook.locks)
	assert.True(t, documentsRestoreDeleted(t, v.ID))
	entries, events := documentsRestoreEffects(t, e.id.TenantID, tid)
	assert.Zero(t, entries)
	assert.Zero(t, events)
	rows, _, _ := documentsKeyState(t, e.id.TenantID, key)
	assert.Zero(t, rows)
}

func TestDocumentRestore_StoreFindsNothingToRestore_Answers409AndWritesNothing(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	v := e.documentsRestorable(t, tid, "site")
	// The version row is locked by the restore, so the store's refusal is injected: nothing else can change the row.
	refusing := e.versionsOn(t, svclc.NewGate(e.tenders), func(w portdoc.VersionWriter) portdoc.VersionWriter { return restoreRefusedWriter{w} })
	api := documentsRestoreAPI(t, refusing)
	before := tenantRows(t, e.id.TenantID)
	key := uuid.NewString()

	documentsRestoreCall(api, e.id, key, tid, v.DocumentID, v.ID).refused(t, http.StatusConflict, "RESTORE_REFUSED")

	assert.True(t, documentsRestoreDeleted(t, v.ID))
	assert.Equal(t, before, tenantRows(t, e.id.TenantID))
	rows, _, _ := documentsKeyState(t, e.id.TenantID, key)
	assert.Zero(t, rows, "the refusal stores no key")
}

func TestDocumentRestore_SameKeyAgain_ReplaysTheAnswerAndRestoresOnce(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	v := e.documentsRestorable(t, tid, "site")
	api := documentsRestoreAPI(t, e.vers)
	key := uuid.NewString()

	first := documentsRestoreCall(api, e.id, key, tid, v.DocumentID, v.ID).ok(t, http.StatusOK).JSON(t)
	again := documentsRestoreCall(api, e.id, key, tid, v.DocumentID, v.ID).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, first, again)
	assert.False(t, documentsRestoreDeleted(t, v.ID))
	entries, events := documentsRestoreEffects(t, e.id.TenantID, tid)
	assert.Equal(t, 1, entries, "one restore entry")
	assert.Equal(t, 1, events, "one restore event")
	rows, results, _ := documentsKeyState(t, e.id.TenantID, key)
	assert.Equal(t, []int{1, 1}, []int{rows, results})
}

func TestDocumentRestore_KeyReusedForAnotherPath_Answers422(t *testing.T) {
	cases := []struct {
		name string
		path func(tender, document, version, otherTender uuid.UUID) (uuid.UUID, uuid.UUID, uuid.UUID)
	}{
		{name: "another version", path: func(tender, document, _, _ uuid.UUID) (uuid.UUID, uuid.UUID, uuid.UUID) {
			return tender, document, uuid.New()
		}},
		{name: "another document", path: func(tender, _, version, _ uuid.UUID) (uuid.UUID, uuid.UUID, uuid.UUID) {
			return tender, uuid.New(), version
		}},
		{name: "another Tender", path: func(_, document, version, other uuid.UUID) (uuid.UUID, uuid.UUID, uuid.UUID) {
			return other, document, version
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			tid, other := e.tender(t), e.tender(t)
			v := e.documentsRestorable(t, tid, "site")
			api := documentsRestoreAPI(t, e.vers)
			key := uuid.NewString()
			documentsRestoreCall(api, e.id, key, tid, v.DocumentID, v.ID).ok(t, http.StatusOK)
			before := tenantRows(t, e.id.TenantID)

			tender, document, version := tc.path(tid, v.DocumentID, v.ID, other)
			documentsRestoreCall(api, e.id, key, tender, document, version).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")

			assert.Equal(t, before, tenantRows(t, e.id.TenantID))
		})
	}
}

func TestDocumentRestore_RefusedUnderTheLock_RollsTheKeyBack(t *testing.T) {
	exec := func(t *testing.T, query string, args ...any) {
		t.Helper()
		_, err := admin(t).Exec(context.Background(), query, args...)
		require.NoError(t, err)
	}
	cases := []struct {
		name    string
		arrange func(t *testing.T, e *versionsEnv, tender uuid.UUID, v documents.Version)
		// fix removes the cause of the refusal; a case without one is refused again by the retry.
		fix    func(t *testing.T, e *versionsEnv, tender uuid.UUID, v documents.Version)
		status int
		code   string
	}{
		{name: "a purged version", status: http.StatusGone, code: "DOCUMENT_PURGED",
			arrange: func(t *testing.T, _ *versionsEnv, _ uuid.UUID, v documents.Version) {
				exec(t, `UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, v.ID)
			}},
		{name: "a version that is not deleted", status: http.StatusConflict, code: "DOCUMENT_NOT_DELETED",
			arrange: func(t *testing.T, e *versionsEnv, tender uuid.UUID, v documents.Version) {
				_, _, err := e.vers.Restore(e.ctx, e.id, e.key(), tender, v.DocumentID, v.ID)
				require.NoError(t, err)
			},
			fix: func(t *testing.T, e *versionsEnv, tender uuid.UUID, v documents.Version) {
				_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tender, v.DocumentID, v.ID, "")
				require.NoError(t, err)
			}},
		{name: "a version deleted for another reason", status: http.StatusConflict, code: "RESTORE_REFUSED",
			arrange: func(t *testing.T, _ *versionsEnv, _ uuid.UUID, v documents.Version) {
				exec(t, `UPDATE document_version SET deleted_reason = 'moved' WHERE id = $1`, v.ID)
			},
			fix: func(t *testing.T, _ *versionsEnv, _ uuid.UUID, v documents.Version) {
				exec(t, `UPDATE document_version SET deleted_reason = 'person' WHERE id = $1`, v.ID)
			}},
		{name: "a closed Tender", status: http.StatusConflict, code: "TENDER_CLOSED",
			arrange: func(t *testing.T, _ *versionsEnv, tender uuid.UUID, _ documents.Version) { closeTender(t, tender) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			tid := e.tender(t)
			v := e.documentsRestorable(t, tid, "site")
			tc.arrange(t, e, tid, v)
			api := documentsRestoreAPI(t, e.vers)
			key := uuid.NewString()

			documentsRestoreCall(api, e.id, key, tid, v.DocumentID, v.ID).refused(t, tc.status, tc.code)
			rows, _, _ := documentsKeyState(t, e.id.TenantID, key)
			assert.Zero(t, rows, "the refusal rolls the key back with the transaction")

			if tc.fix == nil {
				documentsRestoreCall(api, e.id, key, tid, v.DocumentID, v.ID).refused(t, tc.status, tc.code)
				return
			}
			tc.fix(t, e, tid, v)
			documentsRestoreCall(api, e.id, key, tid, v.DocumentID, v.ID).ok(t, http.StatusOK)
			rows, results, _ := documentsKeyState(t, e.id.TenantID, key)
			assert.Equal(t, []int{1, 1}, []int{rows, results}, "the retry ran the checks again and stored the key with its result")
		})
	}
}

func TestDocumentRestore_EvidenceOrOutboxFailsAfterTheUpdate_Answers500AndRestoresNothing(t *testing.T) {
	calls := []string{"Tenders.Load", "Hooks.PrepareRequiredDocuments", "Tenders.Lock", "Writer.GetForUpdate", "Store.LiveOriginal", "Writer.Restore",
		"Evidence.Append", "Outbox.Enqueue", "Hooks.CheckRequiredDocuments", "Store.Get"}
	for _, failing := range []string{"Evidence.Append", "Outbox.Enqueue"} {
		t.Run(failing, func(t *testing.T) {
			f := newArmedFaults(t)
			e := newVersionsEnv(t)
			vers := e.failing(t, f)
			tid := e.tender(t)
			v := e.documentsRestorable(t, tid, "site")
			for _, c := range calls {
				if c != failing {
					f.spare(c)
				}
			}
			api := documentsRestoreAPI(t, vers)
			before := tenantRows(t, e.id.TenantID)
			key := uuid.NewString()

			f.arm(1)
			got := documentsRestoreCall(api, e.id, key, tid, v.DocumentID, v.ID)
			name, fired := f.result()
			f.arm(0)

			require.True(t, fired)
			assert.Equal(t, failing, name)
			got.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
			assert.True(t, documentsRestoreDeleted(t, v.ID), "the update ran before the failure and was rolled back")
			assert.Equal(t, before, tenantRows(t, e.id.TenantID))
			rows, _, _ := documentsKeyState(t, e.id.TenantID, key)
			assert.Zero(t, rows)
		})
	}
}

func TestDocumentRestore_RequiredDocumentsHook_RunsInTheRestoreTransaction(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	v := e.documentsRestorable(t, tid, "site")
	hooks := &documentsRestoreHooks{t: t}
	api := documentsRestoreAPI(t, e.documentsVersions(t, documentsMoveParts{hooks: hooks}))

	documentsRestoreCall(api, e.id, uuid.NewString(), tid, v.DocumentID, v.ID).ok(t, http.StatusOK)

	assert.Equal(t, []uuid.UUID{tid}, hooks.tenders, "the check runs once, for the Tender of the version")
	assert.True(t, hooks.inTx, "the check runs in the restore's transaction")
	assert.Equal(t, []bool{false}, hooks.preparedInTx, "the input of the check is prepared once, before the transaction opens")
	assert.Equal(t, 1, hooks.queuedInTx, "the check runs after the restore event is queued")
	assert.Zero(t, hooks.queuedOutside, "the queued event is not yet committed when the check runs")
	_, events := documentsRestoreEffects(t, e.id.TenantID, tid)
	assert.Equal(t, 1, events)
}

func TestDocumentRestore_RequiredDocumentsHookFails_AnswersItsErrorAndRestoresNothing(t *testing.T) {
	cases := []struct {
		name   string
		fail   error
		status int
		code   string
	}{
		{name: "a plain error", fail: errors.New("the required-documents check failed"), status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
		{name: "a coded error", fail: errcode.Wrap(errcode.ObjectStoreUnavailable, "", errors.New("the bucket is unreachable")),
			status: http.StatusServiceUnavailable, code: "OBJECT_STORE_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			tid := e.tender(t)
			v := e.documentsRestorable(t, tid, "site")
			hooks := &documentsRestoreHooks{t: t, fail: tc.fail}
			api := documentsRestoreAPI(t, e.documentsVersions(t, documentsMoveParts{hooks: hooks}))
			before := tenantRows(t, e.id.TenantID)
			key := uuid.NewString()

			documentsRestoreCall(api, e.id, key, tid, v.DocumentID, v.ID).refused(t, tc.status, tc.code)

			assert.Equal(t, 1, hooks.queuedInTx, "the event was queued before the check failed")
			assert.True(t, documentsRestoreDeleted(t, v.ID))
			assert.Equal(t, before, tenantRows(t, e.id.TenantID), "the queued event and the entry are rolled back")
			rows, _, _ := documentsKeyState(t, e.id.TenantID, key)
			assert.Zero(t, rows)
		})
	}
}

func TestDocumentRestore_TransactionFails_AnswersTheMappedStatusAndKeepsNoKey(t *testing.T) {
	cases := []struct {
		name   string
		gate   documentsRestoreGate
		hold   bool
		status int
		code   string
	}{
		{name: "a lock timeout on a Tender row another connection holds", gate: documentsRestoreGate{lockTimeout: true}, hold: true,
			status: http.StatusServiceUnavailable, code: "TENDER_UNAVAILABLE"},
		{name: "a serialization failure", gate: documentsRestoreGate{fail: &pgconn.PgError{Code: "40001"}},
			status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
		{name: "a deadlock", gate: documentsRestoreGate{fail: &pgconn.PgError{Code: "40P01"}},
			status: http.StatusServiceUnavailable, code: "TENDER_UNAVAILABLE"},
		{name: "a lost connection", gate: documentsRestoreGate{fail: &pgconn.PgError{Code: "08006"}},
			status: http.StatusServiceUnavailable, code: "TENDER_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			tid := e.tender(t)
			v := e.documentsRestorable(t, tid, "site")
			gate := tc.gate
			gate.TenderAccess = svclc.NewGate(e.tenders)
			api := documentsRestoreAPI(t, e.documentsVersions(t, documentsMoveParts{gate: gate}))
			if tc.hold {
				holder, err := admin(t).Begin(context.Background())
				require.NoError(t, err)
				t.Cleanup(func() { _ = holder.Rollback(context.Background()) })
				_, err = holder.Exec(context.Background(), `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE`, tid)
				require.NoError(t, err)
			}
			before := tenantRows(t, e.id.TenantID)
			key := uuid.NewString()

			documentsRestoreCall(api, e.id, key, tid, v.DocumentID, v.ID).refused(t, tc.status, tc.code)

			assert.True(t, documentsRestoreDeleted(t, v.ID))
			assert.Equal(t, before, tenantRows(t, e.id.TenantID))
			rows, _, _ := documentsKeyState(t, e.id.TenantID, key)
			assert.Zero(t, rows, "nothing was committed, so no key is kept")
		})
	}
}

func TestDocumentRestore_TwoKeysAtOnce_RestoresOnce(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	v := e.documentsRestorable(t, tid, "site")
	barrier := newDocumentsBarrier(2)
	gate := &documentsLockGate{TenderAccess: svclc.NewGate(e.tenders), barrier: barrier}
	api := documentsRestoreAPI(t, e.documentsVersions(t, documentsMoveParts{gate: gate}))

	// Both requests pass the access check and wait for each other before either takes the Tender lock.
	responses := make([]*apiResponse, 2)
	var wg sync.WaitGroup
	for i := range responses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			responses[i] = documentsRestoreCall(api, e.id, uuid.NewString(), tid, v.DocumentID, v.ID)
		}()
	}
	wg.Wait()

	require.True(t, barrier.released(), "both requests reached the lock before either took it")
	assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, []int{responses[0].Status, responses[1].Status})
	for _, r := range responses {
		if r.Status == http.StatusConflict {
			assert.Equal(t, "DOCUMENT_NOT_DELETED", r.Code())
		}
	}
	assert.False(t, documentsRestoreDeleted(t, v.ID))
	entries, events := documentsRestoreEffects(t, e.id.TenantID, tid)
	assert.Equal(t, 1, entries, "one restore entry")
	assert.Equal(t, 1, events, "one restore event")
}

// documentsRecordedHooks records the Authoring calls of a removing write.
type documentsRecordedHooks struct {
	calls []string
}

func (*documentsRecordedHooks) PrepareRequiredDocuments(context.Context, uuid.UUID, *string) (profile.RequiredDocumentsInput, error) {
	return profile.RequiredDocumentsInput{}, nil
}

func (*documentsRecordedHooks) RemovalNotice(context.Context, identity.Identity, uuid.UUID, bool, uuid.UUID) (portdoc.SourceRecipients, error) {
	return nil, nil
}

func (h *documentsRecordedHooks) SourceRemoved(_ context.Context, _ identity.Identity, tender, _ uuid.UUID, cause string, _ portdoc.SourceRecipients) error {
	h.calls = append(h.calls, "removed "+cause+" "+tender.String())
	return nil
}

func (h *documentsRecordedHooks) CheckRequiredDocuments(_ context.Context, _ identity.Identity, tender uuid.UUID, _ profile.RequiredDocumentsInput) error {
	h.calls = append(h.calls, "checked "+tender.String())
	return nil
}

// onFirstLock runs before once, ahead of the first Tender lock of a move's transaction, so what it commits lands
// between the move's reads and its lock.
type onFirstLock struct {
	portlc.TenderAccess
	before func()
}

func (g *onFirstLock) Lock(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	if f := g.before; f != nil {
		g.before = nil
		f()
	}
	return g.TenderAccess.Lock(ctx, tenantID, tenderID)
}

func TestVersionMoveOntoAnOriginalEncryptedDuringTheMoveTakesItsKey(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	bytes := []byte("the same drawing")
	v := e.record(t, src, "site.pdf", bytes)
	orig := e.record(t, dst, "plan.pdf", bytes)
	pool := tenantPool(t, postgres.RoleApp)
	store := pgdoc.NewStore(pool)
	gate := &onFirstLock{TenderAccess: svclc.NewGate(e.tenders), before: func() { e.versionsEncryptOnly(t, orig.ID) }}
	vers := svcdoc.NewVersions(gate, store, store, e.objects, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), openCrypto{}, time.Minute).WithKeys(e.dataKey)

	moved, _, err := vers.Move(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID, dst, "")

	require.NoError(t, err)
	encrypted, err := store.Get(e.ctx, e.id.TenantID, orig.ID)
	require.NoError(t, err)
	require.NotNil(t, encrypted.WrappedDataKey, "the original was encrypted during the move")
	target, err := store.Get(e.ctx, e.id.TenantID, moved.Target.ID)
	require.NoError(t, err)
	assert.Equal(t, orig.ID, *target.DuplicateOfID)
	assert.Equal(t, []any{encrypted.ObjectVersionID, encrypted.WrappedDataKey, encrypted.DataKeyVersion, encrypted.EncryptedAt},
		[]any{target.ObjectVersionID, target.WrappedDataKey, target.DataKeyVersion, target.EncryptedAt},
		"the duplicate inherits what the original holds at the commit (§7.2.19 step 5)")
}

func TestVersionMove(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))

	viewer := e.id
	viewer.Roles = nil
	_, _, err := e.vers.Move(e.ctx, viewer, e.key(), src, v.DocumentID, v.ID, dst, "")
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))
	_, _, err = e.vers.Move(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID, src, "")
	assert.Equal(t, "MOVE_TARGET_INVALID", codeName(t, err), "the target differs from the source")
	_, _, err = e.vers.Move(e.ctx, e.id, nil, src, v.DocumentID, v.ID, dst, "")
	assert.Equal(t, "IDEMPOTENCY_KEY_REQUIRED", codeName(t, err))
	closed := e.tender(t)
	closeTender(t, closed)
	_, _, err = e.vers.Move(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID, closed, "")
	assert.Equal(t, "MOVE_TARGET_INVALID", codeName(t, err), "a terminal target")

	hooks := &documentsRecordedHooks{}
	e.vers.WithAuthoring(hooks)
	key := e.key()
	moved, replayed, err := e.vers.Move(e.ctx, e.id, key, src, v.DocumentID, v.ID, dst, "wrong tender")
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, []string{"removed moved " + src.String(), "checked " + src.String(), "checked " + dst.String()}, hooks.calls,
		"the citations hear of the move and both Tenders are checked again")
	var retention float64
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT extract(epoch FROM purge_due_at - deleted_at) FROM document_version WHERE id = $1`, v.ID).Scan(&retention))
	assert.InDelta(t, (30 * 24 * time.Hour).Seconds(), retention, 60, "a tenant with no setting keeps a deleted version for 30 days (§7.2.7)")
	assert.Equal(t, documents.ReasonMoved, *moved.Source.DeletedReason)
	assert.Equal(t, dst, *moved.Target.TenderID)
	assert.Equal(t, 1, moved.Target.VersionNo)
	assert.NotEqual(t, v.DocumentID, moved.Target.DocumentID, "the target version is a new Document")
	assert.Equal(t, "drawings", moved.Target.Role)
	assert.Equal(t, documents.RolePerson, moved.Target.RoleSource)
	assert.Equal(t, "site.pdf", *moved.Target.Name)
	assert.Contains(t, e.objects.copies, documents.StagingKey(e.id.TenantID, moved.Target.ID), "an unencrypted object is copied to the target's staging key")

	again, replayed, err := e.vers.Move(e.ctx, e.id, key, src, v.DocumentID, v.ID, dst, "wrong tender")
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, moved.Target.ID, again.Target.ID)
	_, _, err = e.vers.Move(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID, dst, "")
	assert.Equal(t, "DOCUMENT_ALREADY_DELETED", codeName(t, err))

	assert.Equal(t, []string{documents.EntryReceived, documents.EntryMoved}, entryTypes(t, src)[1:])
	assert.Equal(t, []string{documents.EntryMoved}, entryTypes(t, dst)[1:], "the target chain records the move, not a receipt")
	assert.Equal(t, []string{"TenderReceived", "TenderDocumentDeleted"}, outboxTypes(t, src.String()))
	assert.Equal(t, []string{"TenderReceived"}, outboxTypes(t, dst.String()), "the encryption job announces an unencrypted version")

	closeTender(t, src)
	afterClose, replayed, err := e.vers.Move(e.ctx, e.id, key, src, v.DocumentID, v.ID, dst, "wrong tender")
	require.NoError(t, err, "a repeated key replays its first answer before the closed checks (§10.3 rule 4)")
	assert.True(t, replayed)
	assert.Equal(t, moved.Target.ID, afterClose.Target.ID)
	assert.Equal(t, v.ID, afterClose.Source.ID)
}

func TestVersionMoveOfAnArchiveIsExpandedInTheTarget(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	body := zipOf(t, map[string]string{"boq.xlsx": "quantities"})
	recordArchive := func(tender uuid.UUID, name string) documents.Version {
		t.Helper()
		u := upload(name, body)
		u.MediaType = "application/zip"
		slots, err := e.docs.UploadURLs(e.ctx, e.id, tender, []documents.Upload{u}, true)
		require.NoError(t, err)
		e.objects.put(documents.StagingKey(e.id.TenantID, slots[0].UploadID), body)
		got, _, err := e.docs.Record(e.ctx, e.id, e.key(), tender, []documents.Recording{{UploadID: slots[0].UploadID, Upload: u, Archive: true}})
		require.NoError(t, err)
		return got[0]
	}
	archive := recordArchive(src, "bundle.zip")
	e.encrypt(t, src, archive, body)

	moved, _, err := e.vers.Move(e.ctx, e.id, e.key(), src, archive.DocumentID, archive.ID, dst, "")
	require.NoError(t, err)
	require.NotNil(t, moved.Target.ArchiveExpansion, "the copy of an archive is an archive")
	assert.Equal(t, "pending", *moved.Target.ArchiveExpansion, "the copy is expanded in the target")
	assert.Equal(t, []string{"TenderReceived"}, outboxTypes(t, dst.String()), "an archive is not handed to ingestion")

	twin := recordArchive(src, "twin.zip")
	e.encrypt(t, src, twin, body)
	dup, _, err := e.vers.Move(e.ctx, e.id, e.key(), src, twin.DocumentID, twin.ID, dst, "")
	require.NoError(t, err)
	require.NotNil(t, dup.Target.DuplicateOfID, "the target holds a live original of the same bytes")
	require.NotNil(t, dup.Target.ArchiveExpansion)
	assert.Equal(t, "done", *dup.Target.ArchiveExpansion, "an archive original's expansion records the files")
	assert.Equal(t, []string{"TenderReceived"}, outboxTypes(t, dst.String()))
}

func TestVersionMoveOfEncryptedAndDuplicateBytes(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	e.encrypt(t, src, v, []byte("site drawing"))

	moved, _, err := e.vers.Move(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID, dst, "")
	require.NoError(t, err)
	assert.Contains(t, *moved.Target.WrappedDataKey, moved.Target.ID.String(), "the copy's data key is wrapped for its own row")
	assert.Equal(t, documents.ObjectKey(e.id.TenantID, dst, moved.Target.ID), moved.Target.ObjectKey)
	assert.Equal(t, []string{"TenderReceived", "TenderDocumentVersionReceived"}, outboxTypes(t, dst.String()))

	other := e.tender(t)
	orig := e.record(t, other, "same.pdf", []byte("same bytes"))
	twin := e.record(t, src, "twin.pdf", []byte("same bytes"))
	before := len(e.objects.copies)
	dup, _, err := e.vers.Move(e.ctx, e.id, e.key(), src, twin.DocumentID, twin.ID, other, "")
	require.NoError(t, err)
	require.NotNil(t, dup.Target.DuplicateOfID)
	assert.Equal(t, orig.ID, *dup.Target.DuplicateOfID)
	assert.Len(t, e.objects.copies, before, "no copy when the target holds a live original of the same bytes")
}

// encrypt makes a recorded version an encrypted one: its object sealed under a new data key, the key wrapped for its row.
func (e *versionsEnv) encrypt(t *testing.T, tender uuid.UUID, v documents.Version, content []byte) {
	t.Helper()
	objectKey := documents.ObjectKey(e.id.TenantID, tender, v.ID)
	sealed, wrapped, keyVersion := e.dataKey.issue(t, v.ID, content)
	e.objects.put(objectKey, sealed)
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET object_key = $2, object_version_id = 'ov1',
		scan_state = 'clean', scan_completed_at = now(), wrapped_data_key = $3, data_key_version = $4, encrypted_at = now() WHERE id = $1`, v.ID, objectKey, wrapped, keyVersion)
	require.NoError(t, err)
}

func TestVersionMoveWrapsTheDataKeyForTheNewRow(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	content := []byte("site drawing")
	original := e.record(t, src, "site.pdf", content)
	e.encrypt(t, src, original, content)
	twin := e.record(t, src, "twin.pdf", content)
	require.NotNil(t, twin.DuplicateOfID, "the twin shares the original's object and wrapped key")

	read := func(version uuid.UUID, document uuid.UUID) []byte {
		t.Helper()
		_, body, err := e.docs.Content(e.ctx, e.id, dst, document, version)
		require.NoError(t, err)
		defer func() { _ = body.Close() }()
		plain, err := io.ReadAll(body)
		require.NoError(t, err)
		return plain
	}
	moved, _, err := e.vers.Move(e.ctx, e.id, e.key(), src, original.DocumentID, original.ID, dst, "")
	require.NoError(t, err)
	assert.Equal(t, content, read(moved.Target.ID, moved.Target.DocumentID), "a moved copy opens under its own row (§16.16 rule 2)")

	other := e.tender(t)
	again, _, err := e.vers.Move(e.ctx, e.id, e.key(), src, twin.DocumentID, twin.ID, other, "")
	require.NoError(t, err)
	_, body, err := e.docs.Content(e.ctx, e.id, other, again.Target.DocumentID, again.Target.ID)
	require.NoError(t, err, "a duplicate's key is the original's, so the move unwraps with the original's row")
	plain, err := io.ReadAll(body)
	require.NoError(t, err)
	assert.Equal(t, content, plain)
}

func TestVersionImmediatePurge(t *testing.T) {
	e := newVersionsEnv(t)
	admin1 := e.id
	admin1.Roles = []string{identity.RoleTenantAdmin}
	ctx := context.Background()
	handover := uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected,
		sender_check, mail_kind, mail_kind_source, unreadable)
		VALUES ($1, $2, 'm1', now(), now() + interval '14 days', 'vault:v1:x', 'passed', 'unsure', 'none', false)`, handover, e.id.TenantID)
	require.NoError(t, err)
	insert := func(name, objectKey string) uuid.UUID {
		id := uuid.New()
		_, err := admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key, content_hash,
			size_bytes, media_type, received_at, document_role, role_source, role_confidence, name, source)
			VALUES ($1, $2, $3, $4, 1, $5, 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0, $6, 'mail_attachment')`,
			id, e.id.TenantID, handover, uuid.New(), objectKey, name)
		require.NoError(t, err)
		e.objects.put(documents.StagingKey(e.id.TenantID, id), []byte("foreign"))
		return id
	}
	docOf := func(id uuid.UUID) uuid.UUID {
		var d uuid.UUID
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT document_id FROM document_version WHERE id = $1`, id).Scan(&d))
		return d
	}
	a, b := insert("a.pdf", "shared"), insert("b.pdf", "shared")

	_, _, err = e.vers.Purge(e.ctx, e.id, e.key(), docOf(a), a, "")
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a Tender Admin is not a Tenant Admin")
	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), uuid.New(), a, "")
	assert.Equal(t, "DOCUMENT_VERSION_NOT_FOUND", codeName(t, err))
	tid := e.tender(t)
	tv := e.record(t, tid, "site.pdf", []byte("site drawing"))
	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), tv.DocumentID, tv.ID, "")
	assert.Equal(t, "PURGE_NOT_ALLOWED", codeName(t, err), "a version with a Tender")

	purgeKey := e.key()
	purged, replayed, err := e.vers.Purge(e.ctx, admin1, purgeKey, docOf(a), a, "uploaded to the wrong tenant")
	require.NoError(t, err)
	assert.False(t, replayed)
	again, replayed, err := e.vers.Purge(e.ctx, admin1, purgeKey, docOf(a), a, "uploaded to the wrong tenant")
	require.NoError(t, err, "a repeated key replays its first answer before the purged check (§10.3 rule 4)")
	assert.True(t, replayed)
	assert.Equal(t, purged.ID, again.ID)
	assert.NotNil(t, purged.PurgedAt)
	assert.Nil(t, purged.Name)
	assert.Equal(t, documents.ReasonForeignPurge, *purged.DeletedReason)
	assert.Equal(t, purged.DeletedAt.UnixMicro(), purged.PurgeDueAt.UnixMicro(), "the purge time equals the deletion time")
	_, err = e.objects.Head(e.ctx, documents.StagingKey(e.id.TenantID, a))
	assert.NoError(t, err, "a sharing row keeps the stored object")
	assert.Equal(t, []string{documents.EntryDeleted, documents.EntryPurged}, entryTypes(t, e.id.TenantID))
	var texts int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM evidence_entry_text x JOIN evidence_log l ON l.id = x.entry_id
		WHERE l.chain_key = $1 AND l.entry_type = $2`, e.id.TenantID, documents.EntryPurged).Scan(&texts))
	assert.Equal(t, 1, texts, "the purge reason is kept once, in the entry text of the purge entry")
	assert.Empty(t, outboxTypes(t, e.id.TenantID.String()), "ingestion never saw the version")
	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), docOf(a), a, "")
	assert.Equal(t, "DOCUMENT_PURGED", codeName(t, err))

	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), docOf(b), b, "")
	require.NoError(t, err)
	_, err = e.objects.Head(e.ctx, documents.StagingKey(e.id.TenantID, b))
	assert.ErrorIs(t, err, port.ErrObjectMissing, "the last row that shares an object deletes it")
}

func TestVersionImmediatePurgeOfAnAlreadyDeletedVersion(t *testing.T) {
	e := newVersionsEnv(t)
	tenantAdmin := e.id
	tenantAdmin.Roles = []string{identity.RoleTenantAdmin}
	ctx := context.Background()
	handover, id, document := uuid.New(), uuid.New(), uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected,
		sender_check, mail_kind, mail_kind_source, unreadable)
		VALUES ($1, $2, 'm1', now(), now() + interval '14 days', 'vault:v1:x', 'passed', 'unsure', 'none', false)`, handover, e.id.TenantID)
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key, content_hash,
		size_bytes, media_type, received_at, document_role, role_source, role_confidence, name, source)
		VALUES ($1, $2, $3, $4, 1, 'k', 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'a.pdf', 'mail_attachment')`,
		id, e.id.TenantID, handover, document)
	require.NoError(t, err)
	scanClean(t, e.id.TenantID)
	_, err = admin(t).Exec(ctx, `UPDATE document_version SET deleted_at = now(), deleted_reason = 'unnamed', purge_due_at = now() + interval '30 days' WHERE id = $1`, id)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, id), []byte("foreign"))

	purged, _, err := e.vers.Purge(e.ctx, tenantAdmin, e.key(), document, id, "")
	require.NoError(t, err, "a version a job already deleted is purged at once")
	assert.NotNil(t, purged.PurgedAt)
	assert.Nil(t, purged.Name)
	assert.Equal(t, documents.ReasonUnnamed, *purged.DeletedReason, "the deletion that happened keeps its reason")
	assert.Equal(t, []string{documents.EntryPurged}, entryTypes(t, e.id.TenantID), "its deletion was recorded when it happened")
	_, err = e.objects.Head(e.ctx, documents.StagingKey(e.id.TenantID, id))
	assert.ErrorIs(t, err, port.ErrObjectMissing)
}

// foreignVersion stores a live version that belongs to a handover and no Tender, with its staged object.
func (e *versionsEnv) foreignVersion(t *testing.T) (document, version uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	handover := uuid.New()
	document, version = uuid.New(), uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected,
		sender_check, mail_kind, mail_kind_source, unreadable)
		VALUES ($1, $2, 'm1', now(), now() + interval '14 days', 'vault:v1:x', 'passed', 'unsure', 'none', false)`, handover, e.id.TenantID)
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key, content_hash,
		size_bytes, media_type, received_at, document_role, role_source, role_confidence, name, source)
		VALUES ($1, $2, $3, $4, 1, 'k', 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'a.pdf', 'mail_attachment')`,
		version, e.id.TenantID, handover, document)
	require.NoError(t, err)
	scanClean(t, e.id.TenantID)
	e.objects.put(documents.StagingKey(e.id.TenantID, version), []byte("foreign"))
	return document, version
}

// stoppingObjects stops the request at its first object delete, as a process that dies there does.
type stoppingObjects struct{ port.ObjectStore }

func (stoppingObjects) DeleteStaged(context.Context, string) error {
	panic("stopped before the delete")
}

func TestVersionPurgeRetriedAfterItsFirstAttemptStoppedTakesTheKeyOver(t *testing.T) {
	e := newVersionsEnv(t)
	tenantAdmin := e.id
	tenantAdmin.Roles = []string{identity.RoleTenantAdmin}
	document, version := e.foreignVersion(t)
	key := e.key()
	stopping := e.documentsVersions(t, documentsMoveParts{objects: stoppingObjects{ObjectStore: e.objects}})

	require.Panics(t, func() { _, _, _ = stopping.Purge(e.ctx, tenantAdmin, key, document, version, "") })
	purged, _ := documentsPurgeState(t, version)
	require.False(t, purged)
	rows, results, leases := documentsKeyState(t, e.id.TenantID, key.Value)
	require.Equal(t, []int{1, 0, 1}, []int{rows, results, leases}, "the key stays leased with no result")
	require.Equal(t, []string{documents.EntryDeleted}, entryTypes(t, e.id.TenantID))

	documentsExpireLease(t, e.id.TenantID, key.Value)
	got, _, err := e.vers.Purge(e.ctx, tenantAdmin, key, document, version, "")

	require.NoError(t, err)
	assert.NotNil(t, got.PurgedAt)
	assert.Equal(t, []string{documents.EntryDeleted, documents.EntryPurged}, entryTypes(t, e.id.TenantID), "the soft delete is not run again")
	_, err = e.objects.Head(e.ctx, documents.StagingKey(e.id.TenantID, version))
	assert.ErrorIs(t, err, port.ErrObjectMissing)
	rows, results, _ = documentsKeyState(t, e.id.TenantID, key.Value)
	assert.Equal(t, []int{1, 1}, []int{rows, results})
}

func TestVersionPurgeWhoseReasonCannotBeEncryptedDeletesNothing(t *testing.T) {
	e := newVersionsEnv(t)
	tenantAdmin := e.id
	tenantAdmin.Roles = []string{identity.RoleTenantAdmin}
	document, version := e.foreignVersion(t)
	down := errcode.New(errcode.EncryptionUnavailable, "")
	crypto := mocks.NewMockEncrypter(gomock.NewController(t))
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", down)
	objects := &documentsMoveObjects{ObjectStore: e.objects}
	vers := e.documentsVersions(t, documentsMoveParts{objects: objects, crypto: crypto})
	key := e.key()
	before := tenantRows(t, e.id.TenantID)

	_, _, err := vers.Purge(e.ctx, tenantAdmin, key, document, version, "uploaded to the wrong tenant")

	assert.Equal(t, "ENCRYPTION_UNAVAILABLE", codeName(t, err))
	assert.Equal(t, before, tenantRows(t, e.id.TenantID))
	assert.Empty(t, objects.deleted())
	rows, _, _ := documentsKeyState(t, e.id.TenantID, key.Value)
	assert.Zero(t, rows, "no key is claimed")
}

// permissiveHooks accept every call, so that a sweep reaches the Authoring hooks of a write.
type permissiveHooks struct{}

func (permissiveHooks) PrepareRequiredDocuments(context.Context, uuid.UUID, *string) (profile.RequiredDocumentsInput, error) {
	return profile.RequiredDocumentsInput{}, nil
}

func (permissiveHooks) CheckRequiredDocuments(context.Context, identity.Identity, uuid.UUID, profile.RequiredDocumentsInput) error {
	return nil
}

func (permissiveHooks) RemovalNotice(context.Context, identity.Identity, uuid.UUID, bool, uuid.UUID) (portdoc.SourceRecipients, error) {
	return nil, nil
}

func (permissiveHooks) SourceRemoved(context.Context, identity.Identity, uuid.UUID, uuid.UUID, string, portdoc.SourceRecipients) error {
	return nil
}

// allowingExtractions allows every extraction request and accepts every ask.
type allowingExtractions struct{}

func (allowingExtractions) Allowed(context.Context, uuid.UUID) bool         { return true }
func (allowingExtractions) Ask(context.Context, uuid.UUID, uuid.UUID) error { return nil }

// failing rebuilds the Versions service of the environment on dependencies that fail at the armed call, with the
// Authoring hooks and the extraction trigger in place.
func (e *versionsEnv) failing(t *testing.T, f *armedFaults) *svcdoc.Versions {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	store := pgdoc.NewStore(pool)
	c := f.ctrl
	vers := svcdoc.NewVersions(
		faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), svclc.NewGate(e.tenders)),
		faulty[portdoc.Store](f, "Store", documentsmocks.NewMockStore(c), store),
		faulty[portdoc.VersionWriter](f, "Writer", documentsmocks.NewMockVersionWriter(c), store),
		faulty[port.ObjectStore](f, "Objects", mocks.NewMockObjectStore(c), port.ObjectStore(e.objects)),
		faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(c), pgevidence.NewLog()),
		faulty[port.Outbox](f, "Outbox", mocks.NewMockOutbox(c), postgres.NewOutbox()),
		write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()),
		faulty[port.Encrypter](f, "Crypto", mocks.NewMockEncrypter(c), port.Encrypter(openCrypto{})), time.Minute)
	vers.WithKeys(faulty[port.KeyService](f, "Keys", mocks.NewMockKeyService(c), port.KeyService(e.dataKey)))
	vers.WithAuthoring(faulty[portdoc.AuthoringHooks](f, "Hooks", documentsmocks.NewMockAuthoringHooks(c), portdoc.AuthoringHooks(permissiveHooks{})))
	vers.WithExtractions(faulty[portlc.ExtractionTrigger](f, "Extractions", lifecyclemocks.NewMockExtractionTrigger(c), portlc.ExtractionTrigger(allowingExtractions{})))
	return vers
}

func (e *versionsEnv) keyOf(attempt int, name string) *write.Key {
	k := fmt.Sprintf("%s-%d", name, attempt)
	return &write.Key{Value: k, Fingerprint: name}
}

// failCall runs the operation of a fresh fixture with the armed call failing: the call counted from the start when
// back is 0, else the back-th call from the end, found by running the operation of another fixture to count its calls.
func failCall(t *testing.T, f *armedFaults, call, back int, fixture func(t *testing.T) func() error) (string, error) {
	t.Helper()
	if back > 0 {
		counted := fixture(t)
		f.arm(0)
		require.NoError(t, counted())
		call = f.calls - back + 1
	}
	op := fixture(t)
	f.arm(call)
	err := op()
	name, fired := f.result()
	f.arm(0)
	require.True(t, fired)
	return name, err
}

type versionFixture struct {
	e        *versionsEnv
	vers     *svcdoc.Versions
	src, dst uuid.UUID
	v        documents.Version
}

func newVersionFixture(t *testing.T, f *armedFaults) versionFixture {
	t.Helper()
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	return versionFixture{e: e, vers: e.failing(t, f), src: src, dst: dst, v: e.record(t, src, "site.pdf", []byte("site drawing"))}
}

func TestVersionWritesFailWholeOnAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	x := newVersionFixture(t, f)
	e, vers, src, dst, v := x.e, x.vers, x.src, x.dst, x.v
	// The read of the stored version after the commit is covered by its own runs below.
	f.spare("Store.Get")

	failed := failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		_, _, err := vers.Delete(e.ctx, e.id, e.keyOf(attempt, "del"), src, v.DocumentID, v.ID, "filed in error")
		return err
	})
	for _, call := range []string{"Crypto.Encrypt", "Writer.GetForUpdate", "Writer.RetentionDays", "Writer.SoftDelete", "Evidence.Append",
		"Outbox.Enqueue", "Extractions.Ask", "Hooks.RemovalNotice", "Hooks.SourceRemoved", "Hooks.CheckRequiredDocuments"} {
		assert.Contains(t, failed, call)
	}
	failed = failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		_, _, err := vers.Restore(e.ctx, e.id, e.keyOf(attempt, "res"), src, v.DocumentID, v.ID)
		return err
	})
	for _, call := range []string{"Store.LiveOriginal", "Writer.Restore", "Evidence.Append", "Outbox.Enqueue", "Hooks.CheckRequiredDocuments"} {
		assert.Contains(t, failed, call)
	}

	failed = failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		_, _, err := vers.Move(e.ctx, e.id, e.keyOf(attempt, "mov"), src, v.DocumentID, v.ID, dst, "wrong tender")
		return err
	})
	for _, call := range []string{"Tenders.Load", "Store.LiveOriginal", "Objects.Copy", "Tenders.Lock", "Writer.GetForUpdate", "Store.Insert",
		"Writer.SoftDelete", "Evidence.Append", "Outbox.Enqueue", "Extractions.Ask", "Hooks.SourceRemoved", "Hooks.CheckRequiredDocuments"} {
		assert.Contains(t, failed, call)
	}
	var moved int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM document_version WHERE tender_id = $1`, dst).Scan(&moved))
	assert.Equal(t, 1, moved, "the run no failure reached stored the version in the target Tender")
}

func TestVersionReadBackFailureAfterTheCommit(t *testing.T) {
	f := newArmedFaults(t)
	deleted := func(t *testing.T) func() error {
		x := newVersionFixture(t, f)
		return func() error {
			_, _, err := x.vers.Delete(x.e.ctx, x.e.id, x.e.keyOf(1, "del"), x.src, x.v.DocumentID, x.v.ID, "")
			return err
		}
	}
	name, err := failCall(t, f, 0, 1, deleted)
	assert.Equal(t, "Store.Get", name, "the read of the stored version is the last call of a delete")
	assert.ErrorIs(t, err, f.err)

	restored := func(t *testing.T) func() error {
		x := newVersionFixture(t, f)
		_, _, err := x.vers.Delete(x.e.ctx, x.e.id, x.e.keyOf(1, "del"), x.src, x.v.DocumentID, x.v.ID, "")
		require.NoError(t, err)
		return func() error {
			_, _, err := x.vers.Restore(x.e.ctx, x.e.id, x.e.keyOf(1, "res"), x.src, x.v.DocumentID, x.v.ID)
			return err
		}
	}
	name, err = failCall(t, f, 0, 1, restored)
	assert.Equal(t, "Store.Get", name)
	assert.ErrorIs(t, err, f.err)

	moved := func(t *testing.T) func() error {
		x := newVersionFixture(t, f)
		return func() error {
			_, _, err := x.vers.Move(x.e.ctx, x.e.id, x.e.keyOf(1, "mov"), x.src, x.v.DocumentID, x.v.ID, x.dst, "")
			return err
		}
	}
	for back := 1; back <= 2; back++ {
		name, err = failCall(t, f, 0, back, moved)
		assert.Equal(t, "Store.Get", name, "a move reads the source and then the target version after the commit")
		assert.ErrorIs(t, err, f.err)
	}
	name, err = failCall(t, f, 3, 0, moved)
	assert.Equal(t, "Store.Get", name, "the third call of a move is the read of the live source version (§7.2.7 step 3)")
	assert.ErrorIs(t, err, f.err)
}

func TestEncryptedVersionMoveFailsWholeOnAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	e := newVersionsEnv(t)
	vers := e.failing(t, f)
	f.spare("Store.Get")
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	e.encrypt(t, src, v, []byte("site drawing"))

	failed := failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		_, _, err := vers.Move(e.ctx, e.id, e.keyOf(attempt, "mov"), src, v.DocumentID, v.ID, dst, "")
		return err
	})
	assert.Contains(t, failed, "Keys.Rebind")
	assert.Contains(t, failed, "Objects.Copy")
	assert.Contains(t, failed, "Outbox.Enqueue")
	assert.Equal(t, []string{"TenderReceived", "TenderDocumentVersionReceived"}, outboxTypes(t, dst.String()),
		"the run no failure announced the encrypted copy for ingestion")
}

func TestVersionPurgeFailsWholeOnAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	e := newVersionsEnv(t)
	vers := e.failing(t, f)
	ctx := context.Background()
	handover := uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected,
		sender_check, mail_kind, mail_kind_source, unreadable)
		VALUES ($1, $2, 'm1', now(), now() + interval '14 days', 'vault:v1:x', 'passed', 'unsure', 'none', false)`, handover, e.id.TenantID)
	require.NoError(t, err)
	version, document := uuid.New(), uuid.New()
	_, err = admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key, content_hash,
		size_bytes, media_type, received_at, document_role, role_source, role_confidence, name, source)
		VALUES ($1, $2, $3, $4, 1, 'shared', 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'a.pdf', 'mail_attachment')`,
		version, e.id.TenantID, handover, document)
	require.NoError(t, err)
	scanClean(t, e.id.TenantID)
	e.objects.put(documents.StagingKey(e.id.TenantID, version), []byte("foreign"))
	admin1 := e.id
	admin1.Roles = []string{identity.RoleTenantAdmin}

	f.arm(1)
	_, _, err = vers.Purge(e.ctx, admin1, e.keyOf(0, "purge"), document, version, "")
	name, fired := f.result()
	assert.True(t, fired)
	assert.Equal(t, "Store.Get", name, "the first read is of the version to purge")
	assert.ErrorIs(t, err, f.err)
	f.spare("Store.Get")
	// A failure after the first transaction leaves the version deleted, so it is made live again for each attempt and
	// every attempt makes the same calls in the same order.
	var failed []string
	for call := 1; ; call++ {
		require.Less(t, call, 100, "the purge made too many dependency calls")
		_, err := admin(t).Exec(ctx, `UPDATE document_version SET deleted_at = NULL, deleted_reason = NULL, purge_due_at = NULL
			WHERE id = $1`, version)
		require.NoError(t, err)
		f.arm(call)
		_, _, err = vers.Purge(e.ctx, admin1, e.keyOf(call, "purge"), document, version, "")
		name, fired := f.result()
		f.arm(0)
		if !fired {
			require.NoError(t, err, "no call was failed, so the purge completes")
			break
		}
		failed = append(failed, name)
		assert.ErrorIs(t, err, f.err, "a failed %s is the refusal's cause", name)
		purged, _ := documentsPurgeState(t, version)
		assert.False(t, purged, "a failed %s purges nothing", name)
	}
	for _, call := range []string{"Objects.DeleteStaged", "Writer.ObjectSharers", "Writer.GetForUpdate", "Writer.SoftDeleteAtOnce", "Writer.MarkPurged", "Evidence.Append"} {
		assert.Contains(t, failed, call)
	}
	purged, _ := documentsPurgeState(t, version)
	assert.True(t, purged, "the run no failure purged the version")
}

// restoreRefusedWriter answers the restore of a version that another request restored first.
type restoreRefusedWriter struct{ portdoc.VersionWriter }

func (restoreRefusedWriter) Restore(context.Context, uuid.UUID, uuid.UUID, *uuid.UUID, bool) (documents.Version, error) {
	return documents.Version{}, documents.ErrNotFound
}

// purgedAtLockWriter shows a version as purged by another request once it is locked.
type purgedAtLockWriter struct{ portdoc.VersionWriter }

func (w purgedAtLockWriter) GetForUpdate(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	v, err := w.VersionWriter.GetForUpdate(ctx, tenantID, versionID)
	now := time.Now()
	v.PurgedAt = &now
	return v, err
}

// versionsOn builds the Versions service of the environment on the given Tender gate and version writer.
func (e *versionsEnv) versionsOn(t *testing.T, gate portlc.TenderAccess, wrap func(portdoc.VersionWriter) portdoc.VersionWriter) *svcdoc.Versions {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	store := pgdoc.NewStore(pool)
	var writer portdoc.VersionWriter = store
	if wrap != nil {
		writer = wrap(store)
	}
	return svcdoc.NewVersions(gate, store, writer, e.objects, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), openCrypto{}, time.Minute).WithKeys(e.dataKey)
}

func TestVersionWritesRefusedAfterAnotherRequestChangedTheRows(t *testing.T) {
	e := newVersionsEnv(t)
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := admin(t).Exec(context.Background(), q, args...)
		require.NoError(t, err)
	}
	snapshot := func() map[string]string { return tenantRows(t, e.id.TenantID) }

	// A tender closed between the check and the lock refuses a restore.
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID, "")
	require.NoError(t, err)
	hook := &lockHook{TenderAccess: svclc.NewGate(e.tenders), before: func() { closeTender(t, src) }}
	before := snapshot()
	_, _, err = e.versionsOn(t, hook, nil).Restore(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a Tender that closed after the check refuses the restore (§7.2.6)")
	assert.Equal(t, 1, hook.locks)
	assert.NotEqual(t, before["tender"], snapshot()["tender"], "only the closing of the Tender changed")
	delete(before, "tender")
	delete(before, "stage")
	after := snapshot()
	for table, digest := range before {
		assert.Equal(t, digest, after[table], table)
	}
	_, _, err = e.vers.Move(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID, dst, "")
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed source Tender refuses a move")

	// A version restored by another request first leaves nothing to restore.
	src, dst = e.tender(t), e.tender(t)
	v = e.record(t, src, "site.pdf", []byte("site drawing 2"))
	_, _, err = e.vers.Delete(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID, "")
	require.NoError(t, err)
	before = snapshot()
	refused := e.versionsOn(t, svclc.NewGate(e.tenders), func(w portdoc.VersionWriter) portdoc.VersionWriter { return restoreRefusedWriter{w} })
	_, _, err = refused.Restore(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID)
	assert.Equal(t, "RESTORE_REFUSED", codeName(t, err))
	assert.Equal(t, before, snapshot(), "a refused restore writes nothing")

	// A purged source refuses a move before anything is copied.
	purged := e.record(t, src, "purged.pdf", []byte("purged drawing"))
	exec(`UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() WHERE id = $1`, purged.ID)
	exec(`UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, purged.ID)
	_, _, err = e.vers.Move(e.ctx, e.id, e.key(), src, purged.DocumentID, purged.ID, dst, "")
	assert.Equal(t, "DOCUMENT_PURGED", codeName(t, err))

	// A source deleted, or a Tender closed, between the copy and the effect refuses the move.
	for name, change := range map[string]func(src, dst, version uuid.UUID){
		"DOCUMENT_ALREADY_DELETED": func(_, _, version uuid.UUID) {
			exec(`UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() + interval '1 day' WHERE id = $1`, version)
		},
		"TENDER_CLOSED":       func(src, _, _ uuid.UUID) { closeTender(t, src) },
		"MOVE_TARGET_INVALID": func(_, dst, _ uuid.UUID) { closeTender(t, dst) },
	} {
		s, d := e.tender(t), e.tender(t)
		doc := e.record(t, s, "late.pdf", []byte("late drawing "+name))
		hook := &lockHook{TenderAccess: svclc.NewGate(e.tenders)}
		hook.before = func() {
			change(s, d, doc.ID)
			before = snapshot()
		}
		_, _, err = e.versionsOn(t, hook, nil).Move(e.ctx, e.id, e.key(), s, doc.DocumentID, doc.ID, d, "")
		assert.Equal(t, name, codeName(t, err), "the effect rechecks the locked rows (§7.2.7 step 5)")
		assert.Equal(t, 2, hook.locks, "a move locks both Tenders")
		after := snapshot()
		for _, table := range []string{"document_version", "evidence_log", "outbox_events"} {
			assert.Equal(t, before[table], after[table], "a refused move writes no %s", table)
		}
	}

	// A move of a duplicate copies the object its original stages.
	s, d := e.tender(t), e.tender(t)
	orig := e.record(t, s, "a.pdf", []byte("same bytes"))
	twin := e.record(t, s, "b.pdf", []byte("same bytes"))
	require.NotNil(t, twin.DuplicateOfID)
	moved, _, err := e.vers.Move(e.ctx, e.id, e.key(), s, twin.DocumentID, twin.ID, d, "")
	require.NoError(t, err)
	assert.Contains(t, e.objects.copies, documents.StagingKey(e.id.TenantID, moved.Target.ID))
	assert.Equal(t, orig.ID, *twin.DuplicateOfID)
	assert.Equal(t, e.objects.objects[documents.StagingKey(e.id.TenantID, orig.ID)], e.objects.objects[documents.StagingKey(e.id.TenantID, moved.Target.ID)],
		"the copy holds the original's bytes")
}

// documentsMoveCopy is one object copy that a move asked of the bucket.
type documentsMoveCopy struct{ src, srcVersion, dst string }

// documentsMoveDelete is one object delete that a move asked of the bucket.
type documentsMoveDelete struct{ key, version string }

// documentsMoveObjects records the copies and deletes a move asks of the bucket and fails the copies, or the deletes,
// while a failure is set.
type documentsMoveObjects struct {
	port.ObjectStore
	mu         sync.Mutex
	copies     []documentsMoveCopy
	deletes    []documentsMoveDelete
	failWith   error
	deleteFail error
}

func (o *documentsMoveObjects) Delete(ctx context.Context, key, version string) error {
	o.mu.Lock()
	o.deletes = append(o.deletes, documentsMoveDelete{key: key, version: version})
	failure := o.deleteFail
	o.mu.Unlock()
	if failure != nil {
		return failure
	}
	return o.ObjectStore.Delete(ctx, key, version)
}

// DeleteStaged is recorded with the version "*", for every version of the key.
func (o *documentsMoveObjects) DeleteStaged(ctx context.Context, key string) error {
	o.mu.Lock()
	o.deletes = append(o.deletes, documentsMoveDelete{key: key, version: "*"})
	failure := o.deleteFail
	o.mu.Unlock()
	if failure != nil {
		return failure
	}
	return o.ObjectStore.DeleteStaged(ctx, key)
}

func (o *documentsMoveObjects) deleted() []documentsMoveDelete {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]documentsMoveDelete(nil), o.deletes...)
}

func (o *documentsMoveObjects) failDeletes(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.deleteFail = err
}

func (o *documentsMoveObjects) Copy(ctx context.Context, src, srcVersion, dst string) (port.ObjectInfo, error) {
	o.mu.Lock()
	o.copies = append(o.copies, documentsMoveCopy{src: src, srcVersion: srcVersion, dst: dst})
	failure := o.failWith
	o.mu.Unlock()
	if failure != nil {
		return port.ObjectInfo{}, failure
	}
	return o.ObjectStore.Copy(ctx, src, srcVersion, dst)
}

func (o *documentsMoveObjects) copied() []documentsMoveCopy {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]documentsMoveCopy(nil), o.copies...)
}

func (o *documentsMoveObjects) failCopies(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failWith = err
}

// documentsMoveParts names the dependencies of a Versions service that a test replaces; the rest are the environment's.
type documentsMoveParts struct {
	gate       portlc.TenderAccess
	objects    port.ObjectStore
	store      portdoc.Store
	crypto     port.Encrypter
	keys       port.KeyService
	hooks      portdoc.AuthoringHooks
	extraction portlc.ExtractionTrigger
	metrics    port.Metrics
	log        port.Logger
}

func (e *versionsEnv) documentsVersions(t *testing.T, p documentsMoveParts) *svcdoc.Versions {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	pgstore := pgdoc.NewStore(pool)
	if p.gate == nil {
		p.gate = svclc.NewGate(e.tenders)
	}
	if p.objects == nil {
		p.objects = e.objects
	}
	var store portdoc.Store = pgstore
	if p.store != nil {
		store = p.store
	}
	if p.crypto == nil {
		p.crypto = openCrypto{}
	}
	if p.keys == nil {
		p.keys = e.dataKey
	}
	vers := svcdoc.NewVersions(p.gate, store, pgstore, p.objects, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), p.crypto, time.Minute).WithKeys(p.keys)
	if p.hooks != nil {
		vers.WithAuthoring(p.hooks)
	}
	if p.extraction != nil {
		vers.WithExtractions(p.extraction)
	}
	if p.metrics != nil {
		vers.WithMetrics(p.metrics)
	}
	if p.log != nil {
		vers.WithLogger(p.log)
	}
	return vers
}

// documentsCleanupMetrics counts the move copies that could not be deleted.
type documentsCleanupMetrics struct {
	port.NopMetrics
	failures atomic.Int32
}

func (m *documentsCleanupMetrics) MoveCopyDeleteFailure() { m.failures.Add(1) }

// documentsGrants answers the grant level a test gives each Tender.
type documentsGrants struct{ levels map[uuid.UUID]access.Level }

func (g documentsGrants) Check(_ context.Context, _, tenderID, _ uuid.UUID, _ bool) (access.Grant, error) {
	return access.Grant{Level: g.levels[tenderID]}, nil
}

func (g documentsGrants) BatchCheck(context.Context, uuid.UUID, []port.GrantPair) ([]access.Grant, error) {
	return nil, errors.New("a move reads no batch of grants")
}

// documentsGate is the Tender gate of a service that reads its grants from the given source.
func documentsGate(t *testing.T, grants port.Grants) portlc.TenderAccess {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	tenders := svclc.NewTenders(svclc.NewAccess(nil, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), openCrypto{})
	return svclc.NewGate(tenders)
}

func documentsRestrict(t *testing.T, tenders ...uuid.UUID) {
	t.Helper()
	for _, id := range tenders {
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, id)
		require.NoError(t, err)
	}
}

// documentsMoveRequest is the path and body of one move call.
type documentsMoveRequest struct {
	tender, document, version, target uuid.UUID
	reason                            string
}

func documentsMoveOf(tender uuid.UUID, v documents.Version, target uuid.UUID, reason string) documentsMoveRequest {
	return documentsMoveRequest{tender: tender, document: v.DocumentID, version: v.ID, target: target, reason: reason}
}

func documentsMoveAPI(t *testing.T, vers *svcdoc.Versions) *httpAPI {
	t.Helper()
	return newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Versions: vers}))
}

func documentsMoveCall(api *httpAPI, id identity.Identity, key string, r documentsMoveRequest) *apiResponse {
	body := map[string]any{"target_tender_id": r.target}
	if r.reason != "" {
		body["reason"] = r.reason
	}
	path := "/api/v1/tenders/" + r.tender.String() + "/documents/" + r.document.String() + "/versions/" + r.version.String() + "/move"
	return api.do(id, http.MethodPost, path, body, "Idempotency-Key", key)
}

func documentsCount(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

// documentsKeyState counts the idempotency rows of a key, those holding a result and those holding a lease.
func documentsKeyState(t *testing.T, tenant uuid.UUID, key string) (rows, results, leases int) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*), count(result_type), count(lease_until)
		FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key).Scan(&rows, &results, &leases))
	return rows, results, leases
}

func documentsExpireLease(t *testing.T, tenant uuid.UUID, key string) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE idempotency_key SET lease_until = now() - interval '1 hour'
		WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key)
	require.NoError(t, err)
}

// documentsBarrier holds the first callers until all parties have arrived, so that requests meet at a chosen point.
type documentsBarrier struct {
	mu       sync.Mutex
	parties  int
	arrivals int
	open     chan struct{}
}

func newDocumentsBarrier(parties int) *documentsBarrier {
	return &documentsBarrier{parties: parties, open: make(chan struct{})}
}

// wait returns false when the other parties never arrived. Arrivals after the first parties pass at once.
func (b *documentsBarrier) wait() bool {
	b.mu.Lock()
	b.arrivals++
	late := b.arrivals > b.parties
	if b.arrivals == b.parties {
		close(b.open)
	}
	b.mu.Unlock()
	if late {
		return true
	}
	select {
	case <-b.open:
		return true
	case <-time.After(30 * time.Second):
		return false
	}
}

func (b *documentsBarrier) released() bool {
	select {
	case <-b.open:
		return true
	default:
		return false
	}
}

// documentsLockGate makes a request wait at the barrier before its first Tender lock and records the order of its locks.
type documentsLockGate struct {
	portlc.TenderAccess
	barrier *documentsBarrier
	mu      sync.Mutex
	order   []uuid.UUID
}

func (g *documentsLockGate) Lock(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	if !g.barrier.wait() {
		return lifecycle.Tender{}, errors.New("the other request never reached its lock")
	}
	g.mu.Lock()
	g.order = append(g.order, tenderID)
	g.mu.Unlock()
	return g.TenderAccess.Lock(ctx, tenantID, tenderID)
}

func (g *documentsLockGate) locked() []uuid.UUID {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]uuid.UUID(nil), g.order...)
}

// documentsNoticeHooks fails the removal notice of a move while fail is set, a call a move makes after its copy.
type documentsNoticeHooks struct {
	permissiveHooks
	fail bool
}

func (h *documentsNoticeHooks) RemovalNotice(ctx context.Context, id identity.Identity, tenderID uuid.UUID, restricted bool, versionID uuid.UUID) (portdoc.SourceRecipients, error) {
	if h.fail {
		return nil, errors.New("the notice peer is down")
	}
	return h.permissiveHooks.RemovalNotice(ctx, id, tenderID, restricted, versionID)
}

// documentsReadFailStore fails every read of a version from the failFrom-th on.
type documentsReadFailStore struct {
	portdoc.Store
	mu       sync.Mutex
	reads    int
	failFrom int
}

func (s *documentsReadFailStore) Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	s.mu.Lock()
	s.reads++
	fail := s.failFrom > 0 && s.reads >= s.failFrom
	s.mu.Unlock()
	if fail {
		return documents.Version{}, errors.New("the read of the version failed")
	}
	return s.Store.Get(ctx, tenantID, versionID)
}

// documentsFailingKeys answers the failure of the key service for the rebind of a data key.
type documentsFailingKeys struct {
	port.KeyService
	rebind error
}

func (k documentsFailingKeys) Rebind(ctx context.Context, tenantID uuid.UUID, fromTable string, fromRow uuid.UUID, toTable string, toRow uuid.UUID,
	wrapped string,
) (string, int, error) {
	if k.rebind != nil {
		return "", 0, k.rebind
	}
	return k.KeyService.Rebind(ctx, tenantID, fromTable, fromRow, toTable, toRow, wrapped)
}

// documentsFailingCrypto fails the encryption of the entry text.
type documentsFailingCrypto struct{ openCrypto }

func (documentsFailingCrypto) Encrypt(context.Context, uuid.UUID, string, uuid.UUID, []byte) (string, error) {
	return "", errcode.Wrap(errcode.EncryptionUnavailable, "", errors.New("the key service is down"))
}

// documentsFailedEntitlements is an entitlement source that cannot answer.
type documentsFailedEntitlements struct{}

func (documentsFailedEntitlements) Get(context.Context, uuid.UUID) (port.Entitlements, error) {
	return port.Entitlements{}, errors.New("the entitlement lookup failed")
}

func (documentsFailedEntitlements) Invalidate(context.Context, uuid.UUID) {}

func TestDocumentMoveCopiesTheStagingObjectOfTheOriginalBytes(t *testing.T) {
	cases := []struct {
		name      string
		duplicate bool
	}{
		{name: "an original copies its own staging object", duplicate: false},
		{name: "a duplicate copies the staging object of its original", duplicate: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			src, dst := e.tender(t), e.tender(t)
			content := []byte("same bytes for " + tc.name)
			source := e.record(t, src, "a.pdf", content)
			wantSrc := documents.StagingKey(e.id.TenantID, source.ID)
			if tc.duplicate {
				twin := e.record(t, src, "b.pdf", content)
				require.NotNil(t, twin.DuplicateOfID)
				require.Equal(t, source.ID, *twin.DuplicateOfID)
				source = twin
			}
			objects := &documentsMoveObjects{ObjectStore: e.objects}
			moved, _, err := e.documentsVersions(t, documentsMoveParts{objects: objects}).
				Move(e.ctx, e.id, e.key(), src, source.DocumentID, source.ID, dst, "")
			require.NoError(t, err)
			assert.Equal(t, []documentsMoveCopy{{src: wantSrc, srcVersion: "v1", dst: documents.StagingKey(e.id.TenantID, moved.Target.ID)}}, objects.copied(),
				"the move copies the storage version the scan read")
		})
	}
}

func TestDocumentMoveStoresTheReasonAsEntryTextAndHashesItOnBothEntries(t *testing.T) {
	cases := []struct {
		name   string
		reason string
	}{
		{name: "a reason is stored as entry text", reason: "filed on the wrong Tender"},
		{name: "no reason writes no text row", reason: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			src, dst := e.tender(t), e.tender(t)
			v := e.record(t, src, "site.pdf", []byte("site drawing "+tc.name))
			_, _, err := e.documentsVersions(t, documentsMoveParts{}).Move(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID, dst, tc.reason)
			require.NoError(t, err)

			hashOn := func(chain uuid.UUID) string {
				var h string
				require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT coalesce(payload->>'text_sha256', '') FROM evidence_log
					WHERE tenant_id = $1 AND chain_key = $2 AND entry_type = $3`, e.id.TenantID, chain, documents.EntryMoved).Scan(&h))
				return h
			}
			textRows := func(chain uuid.UUID) int {
				return documentsCount(t, `SELECT count(*) FROM evidence_entry_text WHERE tenant_id = $1 AND chain_key = $2`, e.id.TenantID, chain)
			}
			if tc.reason == "" {
				assert.Empty(t, hashOn(src))
				assert.Empty(t, hashOn(dst))
				assert.Zero(t, documentsCount(t, `SELECT count(*) FROM evidence_entry_text WHERE tenant_id = $1`, e.id.TenantID))
				return
			}
			var stored string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT text_sha256 FROM evidence_entry_text WHERE tenant_id = $1 AND chain_key = $2`,
				e.id.TenantID, src).Scan(&stored))
			assert.Equal(t, 1, textRows(src), "the reason sits in one text row, on the source's entry")
			assert.Zero(t, textRows(dst))
			assert.NotEmpty(t, stored)
			assert.Equal(t, stored, hashOn(src))
			assert.Equal(t, stored, hashOn(dst), "the target's entry carries the same hash of the reason")
		})
	}
}

func TestDocumentMoveAfterALeaseTakeoverCopiesToTheSameObjectKey(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	objects := &documentsMoveObjects{ObjectStore: e.objects}
	hooks := &documentsNoticeHooks{fail: true}
	api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{objects: objects, hooks: hooks}))
	request := documentsMoveOf(src, v, dst, "")
	retried, other := uuid.NewString(), uuid.NewString()

	// The notice fails after the copy, so each request leaves its key leased with no result.
	documentsMoveCall(api, e.id, retried, request).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	documentsMoveCall(api, e.id, other, request).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	copies := objects.copied()
	require.Len(t, copies, 2)
	assert.NotEqual(t, copies[0].dst, copies[1].dst, "another key copies to another object key")
	assert.Zero(t, documentsCount(t, `SELECT count(*) FROM document_version WHERE tender_id = $1`, dst))
	assert.Equal(t, []documentsMoveDelete{{key: copies[0].dst, version: "*"}, {key: copies[1].dst, version: "*"}}, objects.deleted(), "a failure after the copy deletes the copy too (LLD §7.2.7 step 3)")

	documentsExpireLease(t, e.id.TenantID, retried)
	hooks.fail = false
	moved := documentsMoveCall(api, e.id, retried, request).ok(t, http.StatusOK).JSON(t)
	copies = objects.copied()
	require.Len(t, copies, 3, "the takeover runs the copy again")
	assert.Equal(t, copies[0].dst, copies[2].dst, "to the object key the first attempt used")
	target := moved["target"].(map[string]any)
	assert.Equal(t, documents.StagingKey(e.id.TenantID, uuid.MustParse(target["version_id"].(string))), copies[2].dst)
	rows, results, _ := documentsKeyState(t, e.id.TenantID, retried)
	assert.Equal(t, 1, rows)
	assert.Equal(t, 1, results, "the takeover completed the key")
	assert.Equal(t, 1, documentsCount(t, `SELECT count(*) FROM document_version WHERE tender_id = $1`, dst))
	assert.Len(t, objects.deleted(), 2, "the takeover that committed deletes nothing")
}

func TestDocumentMoveWhenTheObjectStoreCopyFailsKeepsTheKeyLeased(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	objects := &documentsMoveObjects{ObjectStore: e.objects}
	objects.failCopies(errcode.Wrap(errcode.ObjectStoreUnavailable, "", errors.New("the bucket is unreachable")))
	api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{objects: objects}))
	key := uuid.NewString()
	before := tenantRows(t, e.id.TenantID)

	documentsMoveCall(api, e.id, key, documentsMoveOf(src, v, dst, "")).refused(t, http.StatusServiceUnavailable, "OBJECT_STORE_UNAVAILABLE")

	assert.Len(t, objects.copied(), 1)
	assert.Equal(t, before, tenantRows(t, e.id.TenantID), "no target row, entry or event is written")
	assert.Zero(t, documentsCount(t, `SELECT count(*) FROM document_version WHERE tender_id = $1`, dst))
	rows, results, leases := documentsKeyState(t, e.id.TenantID, key)
	assert.Equal(t, []int{1, 0, 1}, []int{rows, results, leases}, "the key row stays, leased, with no result")
}

func TestDocumentMoveWithAKeyWhoseLeaseIsLiveIsInFlight(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	objects := &documentsMoveObjects{ObjectStore: e.objects}
	objects.failCopies(errcode.Wrap(errcode.ObjectStoreUnavailable, "", errors.New("the bucket is unreachable")))
	api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{objects: objects}))
	key := uuid.NewString()
	request := documentsMoveOf(src, v, dst, "")
	documentsMoveCall(api, e.id, key, request).refused(t, http.StatusServiceUnavailable, "OBJECT_STORE_UNAVAILABLE")
	objects.failCopies(nil)
	before := tenantRows(t, e.id.TenantID)

	documentsMoveCall(api, e.id, key, request).refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")

	assert.Len(t, objects.copied(), 1, "the request that finds the lease live runs no copy")
	assert.Equal(t, before, tenantRows(t, e.id.TenantID))
}

func TestDocumentMoveRefusedUnderTheLocksKeepsItsKeyInFlight(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	hook := &lockHook{TenderAccess: svclc.NewGate(e.tenders), before: func() {
		_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person',
			purge_due_at = now() + interval '1 day' WHERE id = $1`, v.ID)
		require.NoError(t, err)
	}}
	objects := &documentsMoveObjects{ObjectStore: e.objects}
	api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{gate: hook, objects: objects}))
	key := uuid.NewString()
	request := documentsMoveOf(src, v, dst, "")

	documentsMoveCall(api, e.id, key, request).refused(t, http.StatusConflict, "DOCUMENT_ALREADY_DELETED")
	rows, results, leases := documentsKeyState(t, e.id.TenantID, key)
	assert.Equal(t, []int{1, 0, 1}, []int{rows, results, leases}, "the refusal under the locks keeps the leased key")
	documentsMoveCall(api, e.id, key, request).refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")
	assert.Len(t, objects.copied(), 1, "the retry copies nothing")
}

func TestDocumentMoveWhenTheTransactionFailsAfterTheCopyDeletesTheCopyAndAnswersTheOriginalError(t *testing.T) {
	cases := []struct {
		name      string
		encrypted bool
	}{
		{name: "an unencrypted version's staging copy", encrypted: false},
		{name: "an encrypted version's object copy", encrypted: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			src, dst := e.tender(t), e.tender(t)
			content := []byte("site drawing for " + tc.name)
			v := e.record(t, src, "site.pdf", content)
			sourceKey := documents.StagingKey(e.id.TenantID, v.ID)
			if tc.encrypted {
				e.encrypt(t, src, v, content)
				sourceKey = documents.ObjectKey(e.id.TenantID, src, v.ID)
			}
			objects := &documentsMoveObjects{ObjectStore: e.objects}
			lockFails := errors.New("the Tender lock failed")
			failing := e.documentsVersions(t, documentsMoveParts{objects: objects, gate: documentsRestoreGate{TenderAccess: svclc.NewGate(e.tenders), fail: lockFails}})
			key := e.key()

			_, _, err := failing.Move(e.ctx, e.id, key, src, v.DocumentID, v.ID, dst, "")

			require.ErrorIs(t, err, lockFails, "the move answers the error of the transaction")
			copies := objects.copied()
			require.Len(t, copies, 1)
			wantVersion := "*"
			if tc.encrypted {
				wantVersion = "v-" + copies[0].dst
			}
			assert.Equal(t, []documentsMoveDelete{{key: copies[0].dst, version: wantVersion}}, objects.deleted(), "only the object this attempt created is deleted (LLD §7.2.7 step 3)")
			_, err = e.objects.Head(e.ctx, copies[0].dst)
			assert.ErrorIs(t, err, port.ErrObjectMissing, "no orphan object is left under the target key")
			_, err = e.objects.Head(e.ctx, sourceKey)
			assert.NoError(t, err, "the source object stays")
			assert.Zero(t, documentsCount(t, `SELECT count(*) FROM document_version WHERE tender_id = $1`, dst))

			documentsExpireLease(t, e.id.TenantID, key.Value)
			moved, _, err := e.documentsVersions(t, documentsMoveParts{objects: objects}).Move(e.ctx, e.id, key, src, v.DocumentID, v.ID, dst, "")
			require.NoError(t, err, "a retry with the same key after the lease passed makes the copy again")
			require.Len(t, objects.copied(), 2)
			assert.Equal(t, copies[0].dst, objects.copied()[1].dst)
			_, err = e.objects.Head(e.ctx, copies[0].dst)
			assert.NoError(t, err, "a committed move keeps its copy")
			assert.Equal(t, dst, *moved.Target.TenderID)
			assert.Len(t, objects.deleted(), 1, "the retry deletes nothing")
		})
	}
}

func TestDocumentMoveWhenTheCopyCannotBeDeletedLogsAndCountsItAndAnswersTheOriginalError(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	objects := &documentsMoveObjects{ObjectStore: e.objects}
	objects.failDeletes(errors.New("the bucket refused the delete"))
	metrics, log := &documentsCleanupMetrics{}, &recordLog{}
	lockFails := errors.New("the Tender lock failed")
	failing := e.documentsVersions(t, documentsMoveParts{objects: objects, metrics: metrics, log: log,
		gate: documentsRestoreGate{TenderAccess: svclc.NewGate(e.tenders), fail: lockFails}})

	_, _, err := failing.Move(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID, dst, "")

	require.ErrorIs(t, err, lockFails)
	assert.NotErrorIs(t, err, objects.deleteFail, "the failed delete does not replace the move's error")
	assert.Len(t, objects.deleted(), 1)
	assert.EqualValues(t, 1, metrics.failures.Load(), "the orphan is counted")
	assert.Equal(t, 1, log.count(), "the orphan is logged")
}

func TestDocumentMoveOfADuplicateWhoseTransactionFailsDeletesNothing(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	content := []byte("same bytes")
	original := e.record(t, dst, "same.pdf", content)
	v := e.record(t, src, "twin.pdf", content)
	objects := &documentsMoveObjects{ObjectStore: e.objects}
	failing := e.documentsVersions(t, documentsMoveParts{objects: objects,
		gate: documentsRestoreGate{TenderAccess: svclc.NewGate(e.tenders), fail: errors.New("the Tender lock failed")}})

	_, _, err := failing.Move(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID, dst, "")

	require.Error(t, err)
	assert.Empty(t, objects.copied(), "the target's live original is reused, so nothing is copied")
	assert.Empty(t, objects.deleted(), "the original's object is shared and is never deleted")
	_, err = e.objects.Head(e.ctx, documents.StagingKey(e.id.TenantID, original.ID))
	assert.NoError(t, err)
}

func TestDocumentMoveReplaySkipsTheRoleCheckAndNeedsViewAccess(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	objects := &documentsMoveObjects{ObjectStore: e.objects}
	api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{objects: objects}))
	key := uuid.NewString()
	request := documentsMoveOf(src, v, dst, "wrong tender")
	first := documentsMoveCall(api, e.id, key, request).ok(t, http.StatusOK).JSON(t)

	viewer := e.id
	viewer.Roles = []string{identity.RoleTenantAdmin}
	documentsMoveCall(api, viewer, uuid.NewString(), request).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	asViewer := documentsMoveCall(api, viewer, key, request).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, first, asViewer, "a caller who is no longer a Tender Admin gets the recorded source and target")
	stranger := e.id
	stranger.Roles = nil
	documentsMoveCall(api, stranger, key, request).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	documentsRestrict(t, src, dst)
	noGrants := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{objects: objects, gate: documentsGate(t, documentsGrants{})}))
	documentsMoveCall(noGrants, e.id, uuid.NewString(), request).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	documentsMoveCall(noGrants, e.id, key, request).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	viewGrants := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{objects: objects,
		gate: documentsGate(t, documentsGrants{levels: map[uuid.UUID]access.Level{src: access.LevelView, dst: access.LevelView}})}))
	assert.Equal(t, first, documentsMoveCall(viewGrants, e.id, key, request).ok(t, http.StatusOK).JSON(t),
		"view access to both Tenders is enough for the recorded answer (§10.3 rule 8)")
	assert.Len(t, objects.copied(), 1, "no replay copies again")
}

func TestDocumentMoveNeedsEditGrantOnBothRestrictedTenders(t *testing.T) {
	cases := []struct {
		name                           string
		restrictSource, restrictTarget bool
		sourceLevel, targetLevel       access.Level
		status                         int
		code                           string
	}{
		{name: "a restricted source with a view grant", restrictSource: true, sourceLevel: access.LevelView, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "a restricted source with no grant", restrictSource: true, status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "a restricted target with a view grant", restrictTarget: true, targetLevel: access.LevelView, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "a restricted target with no grant", restrictTarget: true, status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "edit grants on both restricted Tenders", restrictSource: true, restrictTarget: true, sourceLevel: access.LevelEdit, targetLevel: access.LevelEdit, status: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			src, dst := e.tender(t), e.tender(t)
			v := e.record(t, src, "site.pdf", []byte("site drawing "+tc.name))
			if tc.restrictSource {
				documentsRestrict(t, src)
			}
			if tc.restrictTarget {
				documentsRestrict(t, dst)
			}
			objects := &documentsMoveObjects{ObjectStore: e.objects}
			gate := documentsGate(t, documentsGrants{levels: map[uuid.UUID]access.Level{src: tc.sourceLevel, dst: tc.targetLevel}})
			api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{gate: gate, objects: objects}))
			before := tenantRows(t, e.id.TenantID)

			got := documentsMoveCall(api, e.id, uuid.NewString(), documentsMoveOf(src, v, dst, ""))
			if tc.status == http.StatusOK {
				got.ok(t, http.StatusOK)
				return
			}
			got.refused(t, tc.status, tc.code)
			assert.Empty(t, objects.copied())
			assert.Equal(t, before, tenantRows(t, e.id.TenantID))
		})
	}
}

func TestDocumentMoveOfUnknownOrForeignTenders(t *testing.T) {
	type world struct {
		src, dst, foreign uuid.UUID
		version, theirs   documents.Version
	}
	cases := []struct {
		name    string
		request func(w world) documentsMoveRequest
		code    string
	}{
		{name: "an unknown source Tender", code: "TENDER_NOT_FOUND",
			request: func(w world) documentsMoveRequest { return documentsMoveOf(uuid.New(), w.version, w.dst, "") }},
		{name: "a source Tender of another tenant", code: "TENDER_NOT_FOUND",
			request: func(w world) documentsMoveRequest { return documentsMoveOf(w.foreign, w.version, w.dst, "") }},
		{name: "an unknown target Tender", code: "TENDER_NOT_FOUND",
			request: func(w world) documentsMoveRequest { return documentsMoveOf(w.src, w.version, uuid.New(), "") }},
		{name: "a target Tender of another tenant", code: "TENDER_NOT_FOUND",
			request: func(w world) documentsMoveRequest { return documentsMoveOf(w.src, w.version, w.foreign, "") }},
		{name: "a version of another tenant", code: "DOCUMENT_VERSION_NOT_FOUND",
			request: func(w world) documentsMoveRequest { return documentsMoveOf(w.src, w.theirs, w.dst, "") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, other := newVersionsEnv(t), newVersionsEnv(t)
			w := world{src: e.tender(t), dst: e.tender(t), foreign: other.tender(t)}
			w.version = e.record(t, w.src, "site.pdf", []byte("site drawing "+tc.name))
			w.theirs = other.record(t, w.foreign, "theirs.pdf", []byte("their drawing "+tc.name))
			objects := &documentsMoveObjects{ObjectStore: e.objects}
			api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{objects: objects}))
			mine, theirs := tenantRows(t, e.id.TenantID), tenantRows(t, other.id.TenantID)

			documentsMoveCall(api, e.id, uuid.NewString(), tc.request(w)).refused(t, http.StatusNotFound, tc.code)

			assert.Empty(t, objects.copied(), "nothing is copied")
			assert.Equal(t, mine, tenantRows(t, e.id.TenantID))
			assert.Equal(t, theirs, tenantRows(t, other.id.TenantID), "nothing of the other tenant is written")
		})
	}
}

func TestDocumentMoveRefusals(t *testing.T) {
	cases := []struct {
		name    string
		arrange func(t *testing.T, e *versionsEnv, src, dst uuid.UUID, v documents.Version) documentsMoveRequest
		status  int
		code    string
	}{
		{name: "a version that does not exist", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			arrange: func(_ *testing.T, _ *versionsEnv, src, dst uuid.UUID, v documents.Version) documentsMoveRequest {
				r := documentsMoveOf(src, v, dst, "")
				r.version = uuid.New()
				return r
			}},
		{name: "a version of another Document", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			arrange: func(_ *testing.T, _ *versionsEnv, src, dst uuid.UUID, v documents.Version) documentsMoveRequest {
				r := documentsMoveOf(src, v, dst, "")
				r.document = uuid.New()
				return r
			}},
		{name: "a version of another Tender", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			arrange: func(t *testing.T, e *versionsEnv, src, dst uuid.UUID, _ documents.Version) documentsMoveRequest {
				return documentsMoveOf(src, e.record(t, dst, "elsewhere.pdf", []byte("elsewhere")), dst, "")
			}},
		{name: "a version that belongs to no Tender", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			arrange: func(t *testing.T, e *versionsEnv, src, dst uuid.UUID, _ documents.Version) documentsMoveRequest {
				handover, version, document := uuid.New(), uuid.New(), uuid.New()
				_, err := admin(t).Exec(context.Background(), `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected,
					sender_check, mail_kind, mail_kind_source, unreadable)
					VALUES ($1, $2, 'm1', now(), now() + interval '14 days', 'vault:v1:x', 'passed', 'unsure', 'none', false)`, handover, e.id.TenantID)
				require.NoError(t, err)
				_, err = admin(t).Exec(context.Background(), `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key,
					content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, name, source)
					VALUES ($1, $2, $3, $4, 1, $5, 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'foreign.pdf', 'mail_attachment')`,
					version, e.id.TenantID, handover, document, "foreign-"+version.String())
				require.NoError(t, err)
				return documentsMoveRequest{tender: src, document: document, version: version, target: dst}
			}},
		{name: "a source Tender that is closed", status: http.StatusConflict, code: "TENDER_CLOSED",
			arrange: func(t *testing.T, _ *versionsEnv, src, dst uuid.UUID, v documents.Version) documentsMoveRequest {
				closeTender(t, src)
				return documentsMoveOf(src, v, dst, "")
			}},
		{name: "a version that is already purged", status: http.StatusGone, code: "DOCUMENT_PURGED",
			arrange: func(t *testing.T, _ *versionsEnv, src, dst uuid.UUID, v documents.Version) documentsMoveRequest {
				_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() WHERE id = $1`, v.ID)
				require.NoError(t, err)
				_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, v.ID)
				require.NoError(t, err)
				return documentsMoveOf(src, v, dst, "")
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			src, dst := e.tender(t), e.tender(t)
			v := e.record(t, src, "site.pdf", []byte("site drawing "+tc.name))
			request := tc.arrange(t, e, src, dst, v)
			objects := &documentsMoveObjects{ObjectStore: e.objects}
			api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{objects: objects}))
			before := tenantRows(t, e.id.TenantID)

			documentsMoveCall(api, e.id, uuid.NewString(), request).refused(t, tc.status, tc.code)

			assert.Empty(t, objects.copied())
			assert.Equal(t, before, tenantRows(t, e.id.TenantID))
		})
	}
}

func TestDocumentMoveOfTheSameVersionByTwoKeysAtOnceMovesItOnce(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	barrier := newDocumentsBarrier(2)
	objects := &documentsMoveObjects{ObjectStore: e.objects}
	api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{
		objects: objects, gate: &documentsLockGate{TenderAccess: svclc.NewGate(e.tenders), barrier: barrier},
	}))
	request := documentsMoveOf(src, v, dst, "")

	// Both requests copy before either takes a Tender lock, so the second finds the version deleted under the lock.
	responses := make([]*apiResponse, 2)
	var wg sync.WaitGroup
	for i := range responses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			responses[i] = documentsMoveCall(api, e.id, uuid.NewString(), request)
		}()
	}
	wg.Wait()

	require.True(t, barrier.released(), "both requests reached the lock before either took it")
	assert.Len(t, objects.copied(), 2, "both requests copied the object")
	statuses := []int{responses[0].Status, responses[1].Status}
	assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, statuses)
	for _, r := range responses {
		if r.Status == http.StatusConflict {
			assert.Equal(t, "DOCUMENT_ALREADY_DELETED", r.Code())
		}
	}
	assert.Equal(t, 1, documentsCount(t, `SELECT count(*) FROM document_version WHERE tender_id = $1`, dst), "one target version")
	assert.Equal(t, 1, documentsCount(t, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND chain_key = $2 AND entry_type = $3`,
		e.id.TenantID, src, documents.EntryMoved), "one move entry")
}

func TestDocumentMovesInOppositeDirectionsLockTheTendersInAscendingOrder(t *testing.T) {
	e := newVersionsEnv(t)
	first, second := e.tender(t), e.tender(t)
	ascending := []uuid.UUID{first, second}
	if strings.Compare(first.String(), second.String()) > 0 {
		ascending = []uuid.UUID{second, first}
	}
	v1 := e.record(t, first, "one.pdf", []byte("one drawing"))
	v2 := e.record(t, second, "two.pdf", []byte("two drawing"))
	barrier := newDocumentsBarrier(2)
	gates := []*documentsLockGate{
		{TenderAccess: svclc.NewGate(e.tenders), barrier: barrier},
		{TenderAccess: svclc.NewGate(e.tenders), barrier: barrier},
	}
	apis := []*httpAPI{
		documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{gate: gates[0]})),
		documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{gate: gates[1]})),
	}
	requests := []documentsMoveRequest{documentsMoveOf(first, v1, second, ""), documentsMoveOf(second, v2, first, "")}

	responses := make([]*apiResponse, 2)
	var wg sync.WaitGroup
	for i := range responses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			responses[i] = documentsMoveCall(apis[i], e.id, uuid.NewString(), requests[i])
		}()
	}
	wg.Wait()

	require.True(t, barrier.released(), "both requests held their first lock call until the other arrived")
	for i, r := range responses {
		r.ok(t, http.StatusOK)
		assert.Equal(t, ascending, gates[i].locked(), "request %d locks the lower Tender id first", i)
	}
}

func TestDocumentMoveWhenTheTargetGainsALiveOriginalAfterTheCopyMovesAsADuplicateOfIt(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	content := []byte("site drawing")
	v := e.record(t, src, "site.pdf", content)
	var late documents.Version
	hook := &lockHook{TenderAccess: svclc.NewGate(e.tenders), before: func() { late = e.record(t, dst, "late.pdf", content) }}
	objects := &documentsMoveObjects{ObjectStore: e.objects}
	api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{gate: hook, objects: objects}))
	key := uuid.NewString()

	got := documentsMoveCall(api, e.id, key, documentsMoveOf(src, v, dst, "")).ok(t, http.StatusOK).JSON(t)

	require.NotEqual(t, uuid.Nil, late.ID, "the live original was recorded after the copy and before the effect")
	assert.Equal(t, 4, hook.locks, "the effect ran twice, locking both Tenders each time")
	assert.Equal(t, late.ID.String(), got["target"].(map[string]any)["duplicate_of_version_id"], "the moved version is a duplicate of the live original")
	assert.Len(t, objects.copied(), 1, "the second run copies no object")
	assert.Equal(t, []documentsMoveDelete{{key: objects.copied()[0].dst, version: "*"}}, objects.deleted(), "the first run's copy is deleted, because the duplicate shares its original's object")
	assert.Equal(t, 1, documentsCount(t, `SELECT count(*) FROM document_version WHERE id = $1 AND deleted_reason = 'moved'`, v.ID))
	rows, results, _ := documentsKeyState(t, e.id.TenantID, key)
	assert.Equal(t, []int{1, 1}, []int{rows, results}, "the key is completed once")
	assert.Equal(t, 1, count(outboxTypes(t, src.String()), "TenderDocumentDeleted"), "one deletion event")
}

func TestDocumentMoveWhenTheReadAfterTheCommitFailsStaysCommitted(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	// The first read is the live source of the copy step; the next two are the answer's.
	store := &documentsReadFailStore{Store: pgdoc.NewStore(tenantPool(t, postgres.RoleApp)), failFrom: 2}
	failing := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{store: store}))
	key := uuid.NewString()
	request := documentsMoveOf(src, v, dst, "")

	documentsMoveCall(failing, e.id, key, request).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")

	assert.Equal(t, 1, documentsCount(t, `SELECT count(*) FROM document_version WHERE tender_id = $1`, dst), "the move stays committed")
	assert.Equal(t, 1, documentsCount(t, `SELECT count(*) FROM document_version WHERE id = $1 AND deleted_reason = 'moved'`, v.ID))
	rows, results, _ := documentsKeyState(t, e.id.TenantID, key)
	assert.Equal(t, []int{1, 1}, []int{rows, results}, "the key is completed")
	healthy := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{}))
	documentsMoveCall(healthy, e.id, key, request).ok(t, http.StatusOK)
}

func TestDocumentMoveOfAnEncryptedVersionWhenTheKeyServiceFailsAnswersEncryptionUnavailable(t *testing.T) {
	down := errcode.Wrap(errcode.EncryptionUnavailable, "", errors.New("the key service is down"))
	cases := []struct {
		name string
		keys func(port.KeyService) port.KeyService
	}{
		{name: "the rebind of the data key fails", keys: func(k port.KeyService) port.KeyService { return documentsFailingKeys{KeyService: k, rebind: down} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			src, dst := e.tender(t), e.tender(t)
			content := []byte("site drawing")
			v := e.record(t, src, "site.pdf", content)
			e.encrypt(t, src, v, content)
			objects := &documentsMoveObjects{ObjectStore: e.objects}
			api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{objects: objects, keys: tc.keys(e.dataKey)}))
			before := tenantRows(t, e.id.TenantID)

			documentsMoveCall(api, e.id, uuid.NewString(), documentsMoveOf(src, v, dst, "")).refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")

			assert.Empty(t, objects.copied(), "no object is copied without the wrapped key")
			assert.Equal(t, before, tenantRows(t, e.id.TenantID))
		})
	}
}

func TestDocumentMoveWithAReasonWhenTheTextEncryptionFailsClaimsNoKey(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	objects := &documentsMoveObjects{ObjectStore: e.objects}
	api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{objects: objects, crypto: documentsFailingCrypto{}}))
	key := uuid.NewString()

	documentsMoveCall(api, e.id, key, documentsMoveOf(src, v, dst, "filed on the wrong Tender")).refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")

	rows, _, _ := documentsKeyState(t, e.id.TenantID, key)
	assert.Zero(t, rows, "the key is not claimed")
	assert.Empty(t, objects.copied())
}

func TestDocumentMoveWhenTheEntitlementLookupFailsStillRequestsExtraction(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	trigger := svclc.NewExtractionTrigger(pglc.NewStore(tenantPool(t, postgres.RoleApp)), documentsFailedEntitlements{}, 5*time.Minute)
	api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{extraction: trigger}))
	requested := func() int {
		return documentsCount(t, `SELECT count(*) FROM tender WHERE id = $1 AND kti_extraction_due_at IS NOT NULL`, src)
	}
	require.Zero(t, requested())

	documentsMoveCall(api, e.id, uuid.NewString(), documentsMoveOf(src, v, dst, "")).ok(t, http.StatusOK)

	assert.Equal(t, 1, requested(), "the move succeeded and extraction is requested for the open source Tender")
}

func TestDocumentMoveWhenTheSourceObjectIsMissingAnswersVersionNotFound(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	objects := &documentsMoveObjects{ObjectStore: e.objects}
	objects.failCopies(port.ErrObjectMissing)
	log := &errorLog{}
	api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{objects: objects}).WithLogger(log))
	key := uuid.NewString()
	before := tenantRows(t, e.id.TenantID)

	documentsMoveCall(api, e.id, key, documentsMoveOf(src, v, dst, "")).refused(t, http.StatusNotFound, "DOCUMENT_VERSION_NOT_FOUND")

	require.Len(t, log.loggedFor(src), 1, "the lost object is logged once")
	assert.Equal(t, v.ID.String(), log.loggedFor(src)[0]["version_id"])

	assert.Equal(t, before, tenantRows(t, e.id.TenantID), "nothing is written for a version whose bytes are gone")
	rows, results, _ := documentsKeyState(t, e.id.TenantID, key)
	assert.Equal(t, []int{1, 0}, []int{rows, results}, "the key stays unanswered until its lease ends")
}

// documentsMemCache is a cache held in memory.
type documentsMemCache struct {
	mu    sync.Mutex
	items map[string][]byte
}

func (c *documentsMemCache) Get(_ context.Context, key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.items[key]
	return v, ok
}

func (c *documentsMemCache) Set(_ context.Context, key string, value []byte, _ time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[key] = value
}

func (c *documentsMemCache) Delete(_ context.Context, keys ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range keys {
		delete(c.items, k)
	}
}

func (c *documentsMemCache) GetMany(context.Context, []string) map[string][]byte { return nil }

func (c *documentsMemCache) HashGet(context.Context, string, []string) map[string][]byte { return nil }

func (c *documentsMemCache) HashSet(context.Context, string, map[string][]byte, time.Duration) {}

func (c *documentsMemCache) Lock(context.Context, string, time.Duration) bool { return true }

func TestDocumentMoveReadsTheEntitlementsOfEachMoveFromTheFreshCacheEntry(t *testing.T) {
	var asked atomic.Int32
	peerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(`{"version":"4","plan":"pro","state":"active","feature_flags":[],"limits":{"concurrent_tender_limit":{"value":12}}}`))
	}))
	t.Cleanup(peerServer.Close)
	source := entitlements.New(peer.New("entitlements", peerServer.URL, nil), &documentsMemCache{items: map[string][]byte{}}, 10*time.Second)
	trigger := svclc.NewExtractionTrigger(pglc.NewStore(tenantPool(t, postgres.RoleApp)), source, 5*time.Minute)

	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{extraction: trigger}))
	for i, name := range []string{"one.pdf", "two.pdf"} {
		v := e.record(t, src, name, []byte("drawing "+name))
		documentsMoveCall(api, e.id, uuid.NewString(), documentsMoveOf(src, v, dst, "")).ok(t, http.StatusOK)
		assert.EqualValues(t, 1, asked.Load(), "move %d: the entitlements are read once and then served from the cache", i+1)
	}
	assert.Equal(t, 1, documentsCount(t, `SELECT count(*) FROM tender WHERE id = $1 AND kti_extraction_due_at IS NOT NULL`, src),
		"the check allowed the extraction request")
}

func documentsDeleteCall(api *httpAPI, id identity.Identity, key string, tender uuid.UUID, v documents.Version, body any) *apiResponse {
	path := "/api/v1/tenders/" + tender.String() + "/documents/" + v.DocumentID.String() + "/versions/" + v.ID.String()
	return api.do(id, http.MethodDelete, path, body, "Idempotency-Key", key)
}

func TestDocumentDelete_PurgedVersionOrClosedTender_RefusesAndWritesNothing(t *testing.T) {
	cases := []struct {
		name    string
		arrange func(t *testing.T, tender uuid.UUID, v documents.Version)
		status  int
		code    string
	}{
		{name: "a version that is already purged", status: http.StatusGone, code: "DOCUMENT_PURGED",
			arrange: func(t *testing.T, _ uuid.UUID, v documents.Version) {
				_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() WHERE id = $1`, v.ID)
				require.NoError(t, err)
				_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, v.ID)
				require.NoError(t, err)
			}},
		{name: "a live version of a closed Tender", status: http.StatusConflict, code: "TENDER_CLOSED",
			arrange: func(t *testing.T, tender uuid.UUID, _ documents.Version) { closeTender(t, tender) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			tender := e.tender(t)
			v := e.record(t, tender, "site.pdf", []byte("site drawing "+tc.name))
			tc.arrange(t, tender, v)
			api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{}))
			before := tenantRows(t, e.id.TenantID)

			documentsDeleteCall(api, e.id, uuid.NewString(), tender, v, nil).refused(t, tc.status, tc.code)

			assert.Equal(t, before, tenantRows(t, e.id.TenantID))
		})
	}
}

func TestDocumentDelete_RestrictedTenderBelowEditGrant_Answers403AndWritesNothing(t *testing.T) {
	cases := []struct {
		name   string
		level  access.Level
		status int
		code   string
	}{
		{name: "a view grant", level: access.LevelView, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "an edit grant", level: access.LevelEdit, status: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			tender := e.tender(t)
			v := e.record(t, tender, "site.pdf", []byte("site drawing "+tc.name))
			documentsRestrict(t, tender)
			gate := documentsGate(t, documentsGrants{levels: map[uuid.UUID]access.Level{tender: tc.level}})
			api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{gate: gate}))
			before := tenantRows(t, e.id.TenantID)

			got := documentsDeleteCall(api, e.id, uuid.NewString(), tender, v, nil)

			if tc.status == http.StatusOK {
				got.ok(t, http.StatusOK)
				return
			}
			got.refused(t, tc.status, tc.code)
			assert.Equal(t, before, tenantRows(t, e.id.TenantID))
		})
	}
}

func TestDocumentDelete_TwoKeysAtOnce_DeletesOnceAndAnswersTheOther409(t *testing.T) {
	e := newVersionsEnv(t)
	tender := e.tender(t)
	v := e.record(t, tender, "site.pdf", []byte("site drawing"))
	barrier := newDocumentsBarrier(2)
	api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{
		gate: &documentsLockGate{TenderAccess: svclc.NewGate(e.tenders), barrier: barrier},
	}))

	// Both requests reach the Tender lock before either takes it, so the second finds the version deleted under the lock.
	responses := make([]*apiResponse, 2)
	var wg sync.WaitGroup
	for i := range responses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			responses[i] = documentsDeleteCall(api, e.id, uuid.NewString(), tender, v, nil)
		}()
	}
	wg.Wait()

	require.True(t, barrier.released(), "both requests reached the lock before either took it")
	assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, []int{responses[0].Status, responses[1].Status})
	for _, r := range responses {
		if r.Status == http.StatusConflict {
			assert.Equal(t, "DOCUMENT_ALREADY_DELETED", r.Code())
		}
	}
	assert.Equal(t, 1, count(outboxTypes(t, tender.String()), "TenderDocumentDeleted"), "one deletion event")
	assert.Equal(t, 1, documentsCount(t, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND chain_key = $2 AND entry_type = $3`,
		e.id.TenantID, tender, documents.EntryDeleted), "one deletion entry")
}

var errDocumentsDeleteStore = errors.New("the store failed")

// documentsDeleteFailingGate fails the Tender load or the Tender lock of a request.
type documentsDeleteFailingGate struct {
	portlc.TenderAccess
	load, lock error
}

func (g documentsDeleteFailingGate) Load(ctx context.Context, id identity.Identity, tenderID uuid.UUID, need access.Level, strong bool) (lifecycle.Tender, error) {
	if g.load != nil {
		return lifecycle.Tender{}, g.load
	}
	return g.TenderAccess.Load(ctx, id, tenderID, need, strong)
}

func (g documentsDeleteFailingGate) Lock(ctx context.Context, tenantID, tenderID uuid.UUID) (lifecycle.Tender, error) {
	if g.lock != nil {
		return lifecycle.Tender{}, g.lock
	}
	return g.TenderAccess.Lock(ctx, tenantID, tenderID)
}

// documentsDeleteFailingWriter fails the read of a version under its lock.
type documentsDeleteFailingWriter struct{ portdoc.VersionWriter }

func (documentsDeleteFailingWriter) GetForUpdate(context.Context, uuid.UUID, uuid.UUID) (documents.Version, error) {
	return documents.Version{}, errDocumentsDeleteStore
}

func TestDocumentDelete_StoreErrorOnTenderOrVersionRead_Answers500AndWritesNothing(t *testing.T) {
	cases := []struct {
		name string
		gate func(portlc.TenderAccess) portlc.TenderAccess
		wrap func(portdoc.VersionWriter) portdoc.VersionWriter
	}{
		{name: "the Tender load fails", gate: func(g portlc.TenderAccess) portlc.TenderAccess {
			return documentsDeleteFailingGate{TenderAccess: g, load: errDocumentsDeleteStore}
		}},
		{name: "the Tender lock fails", gate: func(g portlc.TenderAccess) portlc.TenderAccess {
			return documentsDeleteFailingGate{TenderAccess: g, lock: errDocumentsDeleteStore}
		}},
		{name: "the version read under the lock fails", wrap: func(w portdoc.VersionWriter) portdoc.VersionWriter { return documentsDeleteFailingWriter{w} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			tender := e.tender(t)
			v := e.record(t, tender, "site.pdf", []byte("site drawing "+tc.name))
			var gate portlc.TenderAccess = svclc.NewGate(e.tenders)
			if tc.gate != nil {
				gate = tc.gate(gate)
			}
			api := documentsMoveAPI(t, e.versionsOn(t, gate, tc.wrap))
			before := tenantRows(t, e.id.TenantID)

			documentsDeleteCall(api, e.id, uuid.NewString(), tender, v, nil).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")

			assert.Equal(t, before, tenantRows(t, e.id.TenantID))
		})
	}
}

// documentsDeleteCache counts the refresh locks a stale entitlements entry takes.
type documentsDeleteCache struct {
	*documentsMemCache
	locks atomic.Int32
}

func (c *documentsDeleteCache) Lock(ctx context.Context, key string, ttl time.Duration) bool {
	c.locks.Add(1)
	return c.documentsMemCache.Lock(ctx, key, ttl)
}

const documentsDeleteEntitlement = `"version":"4","plan":"pro","feature_flags":[],"limits":{"concurrent_tender_limit":{"value":12}}`

// documentsDeleteTrigger is the extraction trigger over the real entitlements client, reading the given peer and cache.
func documentsDeleteTrigger(t *testing.T, peerHandler http.HandlerFunc, cache *documentsDeleteCache) *svclc.ExtractionTrigger {
	t.Helper()
	server := httptest.NewServer(peerHandler)
	t.Cleanup(server.Close)
	source := entitlements.New(peer.New("entitlements", server.URL, nil), cache, 10*time.Second)
	return svclc.NewExtractionTrigger(pglc.NewStore(tenantPool(t, postgres.RoleApp)), source, 5*time.Minute)
}

func documentsDeleteExtractionRequested(t *testing.T, tender uuid.UUID) bool {
	t.Helper()
	return documentsCount(t, `SELECT count(*) FROM tender WHERE id = $1 AND kti_extraction_due_at IS NOT NULL`, tender) == 1
}

func TestDocumentDelete_EntitlementsFailOrAreUnknown_StillRequestsExtraction(t *testing.T) {
	cases := []struct {
		name   string
		status int
	}{
		{name: "the peer is down", status: http.StatusServiceUnavailable},
		{name: "the peer knows no entitlements of the tenant", status: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			tender := e.tender(t)
			v := e.record(t, tender, "site.pdf", []byte("site drawing "+tc.name))
			var asked atomic.Int32
			trigger := documentsDeleteTrigger(t, func(w http.ResponseWriter, _ *http.Request) {
				asked.Add(1)
				w.WriteHeader(tc.status)
			}, &documentsDeleteCache{documentsMemCache: &documentsMemCache{items: map[string][]byte{}}})
			api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{extraction: trigger}))
			require.False(t, documentsDeleteExtractionRequested(t, tender))

			documentsDeleteCall(api, e.id, uuid.NewString(), tender, v, nil).ok(t, http.StatusOK)

			assert.Positive(t, asked.Load(), "the delete asked the peer")
			assert.True(t, documentsDeleteExtractionRequested(t, tender), "the delete went through and extraction is requested")
		})
	}
}

func TestDocumentDelete_EntitlementsCache_ServesFreshStaleAndLastGoodEntries(t *testing.T) {
	cases := []struct {
		name string
		// held is how long ago the cached "suspended" answer was fetched; the peer answers "active" or is down.
		held        time.Duration
		peerDown    bool
		wantAsked   int32
		refreshes   bool
		wantRequest bool
	}{
		{name: "a fresh entry answers without a peer call", held: time.Second, wantAsked: 0},
		{name: "a stale entry answers and is refreshed once under a lock", held: 90 * time.Second, wantAsked: 1, refreshes: true},
		{name: "a peer outage within the last-good window serves the stale entry", held: 5 * time.Minute, peerDown: true},
		{name: "a peer outage past the last-good window fails open", held: 11 * time.Minute, peerDown: true, wantRequest: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			tender := e.tender(t)
			v := e.record(t, tender, "site.pdf", []byte("site drawing "+tc.name))
			cache := &documentsDeleteCache{documentsMemCache: &documentsMemCache{items: map[string][]byte{}}}
			key := entitlements.Key(e.id.TenantID)
			cache.Set(context.Background(), key, []byte(fmt.Sprintf(`{"answer":{%s,"state":"suspended"},"fetched_at":%q}`,
				documentsDeleteEntitlement, time.Now().Add(-tc.held).UTC().Format(time.RFC3339Nano))), time.Hour)
			var asked atomic.Int32
			peerAsked := make(chan struct{}, 8)
			trigger := documentsDeleteTrigger(t, func(w http.ResponseWriter, _ *http.Request) {
				asked.Add(1)
				peerAsked <- struct{}{}
				if tc.peerDown {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(`{` + documentsDeleteEntitlement + `,"state":"active"}`))
			}, cache)
			api := documentsMoveAPI(t, e.documentsVersions(t, documentsMoveParts{extraction: trigger}))

			documentsDeleteCall(api, e.id, uuid.NewString(), tender, v, nil).ok(t, http.StatusOK)

			if tc.refreshes {
				select {
				case <-peerAsked:
				case <-time.After(30 * time.Second):
					require.Fail(t, "the stale entry was never refreshed")
				}
				require.Eventually(t, func() bool {
					raw, _ := cache.Get(context.Background(), key)
					return strings.Contains(string(raw), `"state":"active"`)
				}, 30*time.Second, 10*time.Millisecond, "the refresh stores the peer's answer")
				assert.EqualValues(t, 1, cache.locks.Load(), "one refresh lock")
			}
			if tc.peerDown {
				assert.Positive(t, asked.Load(), "the peer was asked and failed")
			} else {
				assert.Equal(t, tc.wantAsked, asked.Load())
			}
			assert.Equal(t, tc.wantRequest, documentsDeleteExtractionRequested(t, tender),
				"the suspended entry served from the cache asks for no extraction; an unreadable one fails open")
		})
	}
}

func TestDocumentDelete_OnlyLiveVersionOfAnExpectedRole_RaisesTheRequiredDocumentGap(t *testing.T) {
	cases := []struct {
		name      string
		regime    bool
		wantGaps  int
		wantDrawn int
	}{
		{name: "a Tender with a Regime that expects the role", regime: true, wantGaps: 2, wantDrawn: 1},
		{name: "a Tender with no Regime is not checked"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAddendaEnv(t)
			if tc.regime {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET regime = 'public' WHERE id = $1`, e.tender)
				require.NoError(t, err)
			}
			v := e.record(t, e.tender, "drawings.pdf", []byte("%PDF-1.7 drawings "+tc.name))
			require.Zero(t, e.openGaps(t, "drawings"), "the recorded version meets its role")

			_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), e.tender, v.DocumentID, v.ID, "")

			require.NoError(t, err)
			assert.Equal(t, tc.wantDrawn, e.openGaps(t, "drawings"), "the role has no live version, so its gap is raised")
			assert.Equal(t, tc.wantGaps, documentsCount(t, `SELECT count(*) FROM gap WHERE tender_id = $1 AND source = 'required_document' AND state <> 'closed'`, e.tender),
				"the gap of the other expected role is still raised once")
		})
	}
}

func TestVersionPurgeOfEncryptedAndSharedVersions(t *testing.T) {
	e := newVersionsEnv(t)
	ctx := context.Background()
	admin1 := e.id
	admin1.Roles = []string{identity.RoleTenantAdmin}
	handover := uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected,
		sender_check, mail_kind, mail_kind_source, unreadable)
		VALUES ($1, $2, 'm1', now(), now() + interval '14 days', 'vault:v1:x', 'passed', 'unsure', 'none', false)`, handover, e.id.TenantID)
	require.NoError(t, err)
	insert := func(objectKey, extra string) (version, document uuid.UUID) {
		version, document = uuid.New(), uuid.New()
		_, err := admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key, content_hash,
			size_bytes, media_type, received_at, document_role, role_source, role_confidence, name, source)
			VALUES ($1, $2, $3, $4, 1, $5, 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'a.pdf', 'mail_attachment')`,
			version, e.id.TenantID, handover, document, objectKey)
		require.NoError(t, err)
		scanClean(t, e.id.TenantID)
		if extra != "" {
			_, err = admin(t).Exec(ctx, extra, version)
			require.NoError(t, err)
		}
		return version, document
	}

	sealed, sealedDoc := insert("sealed-"+uuid.NewString(), `UPDATE document_version SET scan_state = 'clean', scan_completed_at = now(), object_version_id = 'ov1', wrapped_data_key = 'vault:v1:k',
		data_key_version = 1, encrypted_at = now() WHERE id = $1`)
	var objectKey string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT object_key FROM document_version WHERE id = $1`, sealed).Scan(&objectKey))
	e.objects.put(objectKey, []byte("sealed"))
	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), sealedDoc, sealed, "")
	require.NoError(t, err)
	_, err = e.objects.Head(ctx, objectKey)
	assert.ErrorIs(t, err, port.ErrObjectMissing, "an encrypted version's stored object is deleted by key and version")

	tenantLevel := func(objectKey string) (version, document uuid.UUID) {
		version, document = uuid.New(), uuid.New()
		_, err := admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, tenant_level, tenant_purpose, document_id, version_no, object_key,
			content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, name)
			VALUES ($1, $2, true, 'library_item', $3, 1, $4, $5, 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'lib.pdf')`,
			version, e.id.TenantID, document, objectKey, version.String())
		require.NoError(t, err)
		scanClean(t, e.id.TenantID)
		return version, document
	}
	sharedKey := "original-" + uuid.NewString()
	original, _ := tenantLevel(sharedKey)
	twin, twinDoc := tenantLevel(sharedKey)
	_, err = unguarded(t).Exec(ctx, `UPDATE document_version SET duplicate_of_id = $2 WHERE id = $1`, twin, original)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, original), []byte("foreign"))
	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), twinDoc, twin, "")
	require.NoError(t, err)
	_, err = e.objects.Head(ctx, documents.StagingKey(e.id.TenantID, original))
	assert.NoError(t, err, "a duplicate owns no object, so purging it keeps its original's")

	late, lateDoc := insert("late-"+uuid.NewString(), "")
	before := tenantRows(t, e.id.TenantID)
	racing := e.versionsOn(t, svclc.NewGate(e.tenders), func(w portdoc.VersionWriter) portdoc.VersionWriter { return purgedAtLockWriter{w} })
	_, _, err = racing.Purge(e.ctx, admin1, e.key(), lateDoc, late, "")
	assert.Equal(t, "DOCUMENT_PURGED", codeName(t, err), "a version purged by another request after the first read (§7.2.8 step 4)")
	assert.Equal(t, before, tenantRows(t, e.id.TenantID))
}

type documentsPurgeDelete struct{ key, versionID string }

// documentsPurgeObjects records each object a purge deletes, and can fail the delete.
type documentsPurgeObjects struct {
	port.ObjectStore
	mu      sync.Mutex
	deleted []documentsPurgeDelete
	fail    error
	during  func()
}

func (o *documentsPurgeObjects) Delete(ctx context.Context, key, versionID string) error {
	if o.during != nil {
		o.during()
	}
	o.mu.Lock()
	o.deleted = append(o.deleted, documentsPurgeDelete{key: key, versionID: versionID})
	fail := o.fail
	o.mu.Unlock()
	if fail != nil {
		return fail
	}
	return o.ObjectStore.Delete(ctx, key, versionID)
}

// DeleteStaged is recorded with the version "*", for every version of the key.
func (o *documentsPurgeObjects) DeleteStaged(ctx context.Context, key string) error {
	if o.during != nil {
		o.during()
	}
	o.mu.Lock()
	o.deleted = append(o.deleted, documentsPurgeDelete{key: key, versionID: "*"})
	fail := o.fail
	o.mu.Unlock()
	if fail != nil {
		return fail
	}
	return o.ObjectStore.DeleteStaged(ctx, key)
}

func (o *documentsPurgeObjects) calls() []documentsPurgeDelete {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]documentsPurgeDelete(nil), o.deleted...)
}

// documentsPurgeWriter fails or pauses the version writer calls a purge makes.
type documentsPurgeWriter struct {
	portdoc.VersionWriter
	sharersFail error
	beforeLock  func()
}

func (w documentsPurgeWriter) ObjectSharers(ctx context.Context, tenantID, versionID uuid.UUID, objectKey string) (int, error) {
	if w.sharersFail != nil {
		return 0, w.sharersFail
	}
	return w.VersionWriter.ObjectSharers(ctx, tenantID, versionID, objectKey)
}

func (w documentsPurgeWriter) GetForUpdate(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	if w.beforeLock != nil {
		w.beforeLock()
	}
	return w.VersionWriter.GetForUpdate(ctx, tenantID, versionID)
}

type documentsPurgeKeys struct {
	port.IdempotencyStore
	lookupFail error
}

func (k documentsPurgeKeys) Lookup(ctx context.Context, tenantID uuid.UUID, key string) (*idempotency.Record, error) {
	if k.lookupFail != nil {
		return nil, k.lookupFail
	}
	return k.IdempotencyStore.Lookup(ctx, tenantID, key)
}

type documentsPurgeParts struct {
	objects    port.ObjectStore
	writer     func(portdoc.VersionWriter) portdoc.VersionWriter
	lookupFail error
}

// documentsPurgeVersions builds the Versions service of the environment on the dependencies the parts replace.
func (e *versionsEnv) documentsPurgeVersions(t *testing.T, p documentsPurgeParts) *svcdoc.Versions {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	store := pgdoc.NewStore(pool)
	var writer portdoc.VersionWriter = store
	if p.writer != nil {
		writer = p.writer(store)
	}
	var objects port.ObjectStore = e.objects
	if p.objects != nil {
		objects = p.objects
	}
	var keys port.IdempotencyStore = pgidem.NewStore()
	if p.lookupFail != nil {
		keys = documentsPurgeKeys{IdempotencyStore: keys, lookupFail: p.lookupFail}
	}
	return svcdoc.NewVersions(svclc.NewGate(e.tenders), store, writer, objects, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(postgres.NewTransactor(pool), keys), openCrypto{}, time.Minute).WithKeys(e.dataKey)
}

type documentsPurgeEnv struct {
	*versionsEnv
	caller identity.Identity
}

func newDocumentsPurgeEnv(t *testing.T) *documentsPurgeEnv {
	t.Helper()
	e := newVersionsEnv(t)
	caller := e.id
	caller.Roles = []string{identity.RoleTenantAdmin}
	return &documentsPurgeEnv{versionsEnv: e, caller: caller}
}

type documentsPurgeRow struct {
	id        uuid.UUID
	objectKey string
	sealed    bool
	deleted   bool
	purged    bool
	duplicate *uuid.UUID
}

// insert adds a tenant-level version, which belongs to no Tender.
func (e *documentsPurgeEnv) insert(t *testing.T, r documentsPurgeRow) (version, document uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	version, document = uuid.New(), uuid.New()
	if r.id != uuid.Nil {
		version = r.id
	}
	if r.objectKey == "" {
		r.objectKey = "obj-" + version.String()
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := admin(t).Exec(ctx, query, args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO document_version (id, tenant_id, tenant_level, tenant_purpose, document_id, version_no, object_key,
		content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, name)
		VALUES ($1, $2, true, 'library_item', $3, 1, $4, $5, 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'lib.pdf')`,
		version, e.id.TenantID, document, r.objectKey, version.String())
	scanClean(t, e.id.TenantID)
	if r.duplicate != nil {
		_, err := unguarded(t).Exec(ctx, `UPDATE document_version SET duplicate_of_id = $2 WHERE id = $1`, version, *r.duplicate)
		require.NoError(t, err)
	}
	if r.sealed {
		exec(`UPDATE document_version SET scan_state = 'clean', scan_completed_at = now(), object_version_id = 'ov-1', wrapped_data_key = 'vault:v1:k', data_key_version = 1,
			encrypted_at = now() WHERE id = $1`, version)
	}
	if r.deleted {
		exec(`UPDATE document_version SET deleted_at = now(), deleted_reason = 'unnamed', purge_due_at = now() + interval '30 days'
			WHERE id = $1`, version)
	}
	if r.purged {
		exec(`UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() WHERE id = $1`, version)
		exec(`UPDATE document_version SET purged_at = now(), name = NULL WHERE id = $1`, version)
	}
	return version, document
}

func documentsPurgeAPI(t *testing.T, vers *svcdoc.Versions) *httpAPI {
	t.Helper()
	return newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Versions: vers}))
}

func documentsPurgeCall(api *httpAPI, id identity.Identity, document, version uuid.UUID, key string) *apiResponse {
	path := "/api/v1/documents/" + document.String() + "/versions/" + version.String() + "/purge"
	return api.do(id, http.MethodPost, path, nil, "Idempotency-Key", key)
}

func documentsPurgeState(t *testing.T, version uuid.UUID) (purged, deleted bool) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT purged_at IS NOT NULL, deleted_at IS NOT NULL FROM document_version WHERE id = $1`, version).Scan(&purged, &deleted))
	return purged, deleted
}

func documentsPurgeKeyRows(t *testing.T, tenant uuid.UUID, key string) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key).Scan(&n))
	return n
}

// documentsCountingWriter runs afterCount once a purge has counted the sharers of its object, or fails the mark.
type documentsCountingWriter struct {
	portdoc.VersionWriter
	afterCount func()
	markFail   error
}

func (w *documentsCountingWriter) ObjectSharers(ctx context.Context, tenantID, versionID uuid.UUID, objectKey string) (int, error) {
	n, err := w.VersionWriter.ObjectSharers(ctx, tenantID, versionID, objectKey)
	if hook := w.afterCount; hook != nil {
		w.afterCount = nil
		hook()
	}
	return n, err
}

func (w *documentsCountingWriter) MarkPurged(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	if w.markFail != nil {
		return documents.Version{}, w.markFail
	}
	return w.VersionWriter.MarkPurged(ctx, tenantID, versionID)
}

// From the first commit no upload of the same bytes can become a duplicate of the version (§7.2.8 step 3).
func TestDocumentPurge_TheVersionIsDeletedBeforeItsObjectIs(t *testing.T) {
	e := newDocumentsPurgeEnv(t)
	version, document := e.insert(t, documentsPurgeRow{})
	e.objects.put(documents.StagingKey(e.id.TenantID, version), []byte("staged"))
	var deletedFirst []bool
	objects := &documentsPurgeObjects{ObjectStore: e.objects, during: func() {
		_, deleted := documentsPurgeState(t, version)
		deletedFirst = append(deletedFirst, deleted)
	}}
	api := documentsPurgeAPI(t, e.documentsPurgeVersions(t, documentsPurgeParts{objects: objects}))

	documentsPurgeCall(api, e.caller, document, version, uuid.NewString()).ok(t, http.StatusOK)

	assert.Equal(t, []bool{true}, deletedFirst)
}

// The object is deleted between the two transactions and its sharers are counted outside them (§7.2.8 step 4).
func TestDocumentPurge_FailureAfterTheDeleteAndTwoPurgesAtOnce(t *testing.T) {
	e := newDocumentsPurgeEnv(t)
	objects := &documentsPurgeObjects{ObjectStore: e.objects}
	writer := &documentsCountingWriter{markFail: errors.New("database gone")}
	api := documentsPurgeAPI(t, e.documentsPurgeVersions(t, documentsPurgeParts{objects: objects, writer: func(w portdoc.VersionWriter) portdoc.VersionWriter {
		writer.VersionWriter = w
		return writer
	}}))
	version, document := e.insert(t, documentsPurgeRow{objectKey: "obj-" + uuid.NewString()})
	e.objects.put(documents.StagingKey(e.id.TenantID, version), []byte("staged"))
	key := uuid.NewString()

	documentsPurgeCall(api, e.caller, document, version, key).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	require.Len(t, objects.calls(), 1, "the object is gone")
	purged, deleted := documentsPurgeState(t, version)
	assert.False(t, purged)
	assert.True(t, deleted, "no live version is left without its file")
	writer.markFail = nil
	documentsPurgeCall(api, e.caller, document, version, key).ok(t, http.StatusOK)

	shared := "obj-" + uuid.NewString()
	first, firstDoc := e.insert(t, documentsPurgeRow{objectKey: shared})
	second, secondDoc := e.insert(t, documentsPurgeRow{objectKey: shared})
	before := len(objects.calls())
	writer.afterCount = func() { documentsPurgeCall(api, e.caller, secondDoc, second, uuid.NewString()).ok(t, http.StatusOK) }
	documentsPurgeCall(api, e.caller, firstDoc, first, uuid.NewString()).ok(t, http.StatusOK)

	assert.Nil(t, writer.afterCount, "the second purge ran between the count and the transaction of the first")
	assert.Len(t, objects.calls(), before, "each counted the other, so neither deleted the object")
	for _, v := range []uuid.UUID{first, second} {
		purged, _ := documentsPurgeState(t, v)
		assert.True(t, purged)
	}
}

func TestDocumentPurge_ObjectOwnership_DeletesTheObjectOnlyWhenNoOtherRowShares(t *testing.T) {
	deleted := []string{documents.EntryDeleted, documents.EntryPurged}
	cases := []struct {
		name        string
		row         documentsPurgeRow
		sharer      bool
		duplicate   bool
		missing     bool
		wantObject  string
		wantEntries []string
		wantReason  string
	}{
		{name: "a plain version deletes its staging object", wantObject: "staging", wantEntries: deleted, wantReason: documents.ReasonForeignPurge},
		{name: "an encrypted version deletes its object by key and object version", row: documentsPurgeRow{sealed: true}, wantObject: "sealed",
			wantEntries: deleted, wantReason: documents.ReasonForeignPurge},
		{name: "an object another version shares is kept", sharer: true, wantEntries: deleted, wantReason: documents.ReasonForeignPurge},
		{name: "a missing object counts as deleted", missing: true, wantObject: "staging", wantEntries: deleted, wantReason: documents.ReasonForeignPurge},
		{name: "a version a job already deleted keeps its deletion and writes only the purged entry", row: documentsPurgeRow{deleted: true},
			wantObject: "staging", wantEntries: []string{documents.EntryPurged}, wantReason: documents.ReasonUnnamed},
		{name: "the last duplicate of an unencrypted original deletes the original's staging object", duplicate: true,
			wantObject: "original", wantEntries: deleted, wantReason: documents.ReasonForeignPurge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocumentsPurgeEnv(t)
			tenant := e.id.TenantID
			key := "obj-" + uuid.NewString()
			row := tc.row
			row.objectKey = key
			var original uuid.UUID
			if tc.duplicate {
				// The shared object key ends in the original's row, which names its staging object.
				original = uuid.New()
				key = documents.TenantObjectKey(tenant, original)
				row.objectKey = key
				e.insert(t, documentsPurgeRow{id: original, objectKey: key, purged: true})
				row.duplicate = &original
			}
			version, document := e.insert(t, row)
			var sharer uuid.UUID
			if tc.sharer {
				sharer, _ = e.insert(t, documentsPurgeRow{objectKey: key})
			}
			e.objects.put(documents.StagingKey(tenant, version), []byte("staged"))
			objects := &documentsPurgeObjects{ObjectStore: e.objects}
			if tc.missing {
				objects.fail = port.ErrObjectMissing
			}
			api := documentsPurgeAPI(t, e.documentsPurgeVersions(t, documentsPurgeParts{objects: objects}))

			got := documentsPurgeCall(api, e.caller, document, version, uuid.NewString()).ok(t, http.StatusOK).JSON(t)

			assert.Equal(t, true, got["purged"])
			assert.Nil(t, got["name"], "a purged version keeps no name")
			assert.Equal(t, tc.wantReason, got["deleted_reason"])
			var want []documentsPurgeDelete
			switch tc.wantObject {
			case "staging":
				want = []documentsPurgeDelete{{key: documents.StagingKey(tenant, version), versionID: "*"}}
			case "original":
				want = []documentsPurgeDelete{{key: documents.StagingKey(tenant, original), versionID: "*"}}
			case "sealed":
				want = []documentsPurgeDelete{{key: key, versionID: "ov-1"}}
			}
			assert.Equal(t, want, objects.calls())
			purged, _ := documentsPurgeState(t, version)
			assert.True(t, purged, "the row is purged whether or not the object was deleted")
			assert.Equal(t, tc.wantEntries, entryTypes(t, tenant))
			if tc.sharer {
				sharerPurged, _ := documentsPurgeState(t, sharer)
				assert.False(t, sharerPurged, "the version that shares the object is untouched")
			}
		})
	}
}

func TestDocumentPurge_Refusals_ChangeNothingAndDeleteNoObject(t *testing.T) {
	cases := []struct {
		name   string
		target func(t *testing.T, e *documentsPurgeEnv) (document, version uuid.UUID)
		status int
		code   string
	}{
		{name: "an unknown version is not found", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			target: func(*testing.T, *documentsPurgeEnv) (uuid.UUID, uuid.UUID) { return uuid.New(), uuid.New() }},
		{name: "a version of another tenant is not found", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			target: func(t *testing.T, _ *documentsPurgeEnv) (uuid.UUID, uuid.UUID) {
				version, document := newDocumentsPurgeEnv(t).insert(t, documentsPurgeRow{})
				return document, version
			}},
		{name: "a version under another document is not found", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			target: func(t *testing.T, e *documentsPurgeEnv) (uuid.UUID, uuid.UUID) {
				version, _ := e.insert(t, documentsPurgeRow{})
				return uuid.New(), version
			}},
		{name: "a version already purged is gone", status: http.StatusGone, code: "DOCUMENT_PURGED",
			target: func(t *testing.T, e *documentsPurgeEnv) (uuid.UUID, uuid.UUID) {
				version, document := e.insert(t, documentsPurgeRow{purged: true})
				return document, version
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocumentsPurgeEnv(t)
			document, version := tc.target(t, e)
			objects := &documentsPurgeObjects{ObjectStore: e.objects}
			api := documentsPurgeAPI(t, e.documentsPurgeVersions(t, documentsPurgeParts{objects: objects}))
			before := tenantRows(t, e.id.TenantID)
			key := uuid.NewString()

			documentsPurgeCall(api, e.caller, document, version, key).refused(t, tc.status, tc.code)

			assert.Empty(t, objects.calls())
			assert.Equal(t, before, tenantRows(t, e.id.TenantID))
			assert.Zero(t, documentsPurgeKeyRows(t, e.id.TenantID, key), "a refused purge stores no key")
		})
	}
}

func TestDocumentPurge_DependencyFails_AnswersTheErrorAndPurgesNothing(t *testing.T) {
	failure := errors.New("the dependency is down")
	cases := []struct {
		name       string
		parts      documentsPurgeParts
		objectFail error
		status     int
		code       string
		wantCalls  int
		// wantDeleted is for a failure after the first transaction, which leaves the version deleted and not purged.
		wantDeleted bool
	}{
		{name: "the object store delete fails", objectFail: errcode.Wrap(errcode.ObjectStoreUnavailable, "", failure),
			status: http.StatusServiceUnavailable, code: "OBJECT_STORE_UNAVAILABLE", wantCalls: 1, wantDeleted: true},
		{name: "the idempotency lookup fails", status: http.StatusInternalServerError, code: "INTERNAL_ERROR",
			parts: documentsPurgeParts{lookupFail: failure}},
		{name: "the object sharer count fails", status: http.StatusInternalServerError, code: "INTERNAL_ERROR", wantDeleted: true,
			parts: documentsPurgeParts{writer: func(w portdoc.VersionWriter) portdoc.VersionWriter {
				return documentsPurgeWriter{VersionWriter: w, sharersFail: failure}
			}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocumentsPurgeEnv(t)
			version, document := e.insert(t, documentsPurgeRow{})
			staging := documents.StagingKey(e.id.TenantID, version)
			e.objects.put(staging, []byte("staged"))
			objects := &documentsPurgeObjects{ObjectStore: e.objects, fail: tc.objectFail}
			parts := tc.parts
			parts.objects = objects
			api := documentsPurgeAPI(t, e.documentsPurgeVersions(t, parts))
			before := tenantRows(t, e.id.TenantID)
			key := uuid.NewString()

			documentsPurgeCall(api, e.caller, document, version, key).refused(t, tc.status, tc.code)

			assert.Len(t, objects.calls(), tc.wantCalls)
			_, err := e.objects.Head(context.Background(), staging)
			assert.NoError(t, err, "the object is still stored")
			purged, deleted := documentsPurgeState(t, version)
			assert.False(t, purged)
			assert.Equal(t, tc.wantDeleted, deleted)
			if tc.wantDeleted {
				assert.Equal(t, []string{documents.EntryDeleted}, entryTypes(t, e.id.TenantID))
			} else {
				assert.Equal(t, before, tenantRows(t, e.id.TenantID), "the failed purge wrote no entry")
			}
			assert.Zero(t, documentsPurgeKeyRows(t, e.id.TenantID, key), "a failed purge stores no key")
		})
	}
}

func TestDocumentPurge_KeyWhoseFirstRequestIsInFlight_Answers409(t *testing.T) {
	e := newDocumentsPurgeEnv(t)
	version, document := e.insert(t, documentsPurgeRow{})
	api := documentsPurgeAPI(t, e.documentsPurgeVersions(t, documentsPurgeParts{}))
	key := uuid.NewString()
	route := web.UserPrefix + "/documents/:document_id/versions/:version_id/purge|document_id=" + document.String() + "|version_id=" + version.String()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, expires_at)
		VALUES ($1, $2, $3, now() + interval '10 years', now() + interval '11 years')`,
		e.id.TenantID, key, idempotency.Fingerprint(http.MethodPost, route, e.caller.UserID.String(), nil))
	require.NoError(t, err)
	before := tenantRows(t, e.id.TenantID)

	documentsPurgeCall(api, e.caller, document, version, key).refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")

	purged, _ := documentsPurgeState(t, version)
	assert.False(t, purged)
	assert.Equal(t, before, tenantRows(t, e.id.TenantID))
	var results int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(result_type) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`,
		e.id.TenantID, key).Scan(&results))
	assert.Zero(t, results, "the first request's claim is left as it was")
}

func TestDocumentPurge_AnotherPurgeCommitsBeforeTheLock_AnswersPurgedAndStoresNoKey(t *testing.T) {
	e := newDocumentsPurgeEnv(t)
	version, document := e.insert(t, documentsPurgeRow{})
	e.objects.put(documents.StagingKey(e.id.TenantID, version), []byte("staged"))
	rival := e.versionsOn(t, svclc.NewGate(e.tenders), nil)
	var rivalRuns int
	var rivalErr error
	api := documentsPurgeAPI(t, e.documentsPurgeVersions(t, documentsPurgeParts{writer: func(w portdoc.VersionWriter) portdoc.VersionWriter {
		return documentsPurgeWriter{VersionWriter: w, beforeLock: func() {
			rivalRuns++
			_, _, rivalErr = rival.Purge(e.ctx, e.caller, e.key(), document, version, "")
		}}
	}}))
	key := uuid.NewString()

	documentsPurgeCall(api, e.caller, document, version, key).refused(t, http.StatusGone, "DOCUMENT_PURGED")

	assert.Equal(t, 1, rivalRuns, "the rival purge committed between the first read and the lock")
	require.NoError(t, rivalErr)
	assert.Zero(t, documentsPurgeKeyRows(t, e.id.TenantID, key), "the refused request's key is not stored")
	assert.Equal(t, []string{documents.EntryDeleted, documents.EntryPurged}, entryTypes(t, e.id.TenantID), "only the rival's purge wrote entries")
}

func TestDocumentPurge_EncryptionCommitsBeforeTheLock_DeletesTheFinalObjectToo(t *testing.T) {
	e := newDocumentsPurgeEnv(t)
	version, document := e.insert(t, documentsPurgeRow{})
	e.objects.put(documents.StagingKey(e.id.TenantID, version), []byte("staged"))
	objects := &documentsPurgeObjects{ObjectStore: e.objects}
	var locks int
	api := documentsPurgeAPI(t, e.documentsPurgeVersions(t, documentsPurgeParts{objects: objects, writer: func(w portdoc.VersionWriter) portdoc.VersionWriter {
		return documentsPurgeWriter{VersionWriter: w, beforeLock: func() {
			// The second lock is the one after the object is deleted.
			if locks++; locks != 2 {
				return
			}
			_, err := admin(t).Exec(e.ctx, `UPDATE document_version SET scan_state = 'clean', scan_completed_at = now(), object_version_id = 'ov-1', wrapped_data_key = 'vault:v1:k',
				data_key_version = 1, encrypted_at = now() WHERE id = $1`, version)
			require.NoError(t, err)
		}}
	}}))

	got := documentsPurgeCall(api, e.caller, document, version, uuid.NewString()).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, true, got["purged"])
	assert.Equal(t, 4, locks, "the purge starts again from the encrypted row")
	assert.Equal(t, []documentsPurgeDelete{
		{key: documents.StagingKey(e.id.TenantID, version), versionID: "*"}, {key: "obj-" + version.String(), versionID: "ov-1"},
	}, objects.calls())
	assert.Equal(t, []string{documents.EntryDeleted, documents.EntryPurged}, entryTypes(t, e.id.TenantID), "the purge is recorded once")
}

// documentsReplayCrypto encrypts like openCrypto until fail is set.
type documentsReplayCrypto struct {
	openCrypto
	fail bool
}

func (c *documentsReplayCrypto) Encrypt(ctx context.Context, tenant uuid.UUID, purpose string, row uuid.UUID, plain []byte) (string, error) {
	if c.fail {
		return "", errcode.New(errcode.EncryptionUnavailable, "")
	}
	return c.openCrypto.Encrypt(ctx, tenant, purpose, row, plain)
}

func TestVersionDelete_ReplayOfACommittedDeletion_AnswersWithoutTheNoticeReadOrTheReasonEncryption(t *testing.T) {
	e := newVersionsEnv(t)
	tender := e.tender(t)
	v := e.record(t, tender, "site.pdf", []byte("site drawing"))
	crypto := &documentsReplayCrypto{}
	hooks := &documentsNoticeHooks{}
	vers := e.documentsVersions(t, documentsMoveParts{crypto: crypto, hooks: hooks})
	key := e.key()
	first, replayed, err := vers.Delete(e.ctx, e.id, key, tender, v.DocumentID, v.ID, "filed on the wrong Tender")
	require.NoError(t, err)
	require.False(t, replayed)
	crypto.fail, hooks.fail = true, true

	again, replayed, err := vers.Delete(e.ctx, e.id, key, tender, v.DocumentID, v.ID, "filed on the wrong Tender")

	require.NoError(t, err, "the stored answer does not depend on the peers the first request read")
	assert.True(t, replayed)
	assert.Equal(t, first.ID, again.ID)
	assert.Equal(t, 1, count(outboxTypes(t, tender.String()), "TenderDocumentDeleted"), "the replay writes no second event")
}

func documentsPurgeCite(t *testing.T, version uuid.UUID) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET cited = true WHERE id = $1`, version)
	require.NoError(t, err)
}

func TestDocumentPurge_CitedVersion_Answers409PurgeNotAllowedAndChangesNothing(t *testing.T) {
	e := newDocumentsPurgeEnv(t)
	version, document := e.insert(t, documentsPurgeRow{})
	documentsPurgeCite(t, version)
	e.objects.put(documents.StagingKey(e.id.TenantID, version), []byte("staged"))
	objects := &documentsPurgeObjects{ObjectStore: e.objects}
	api := documentsPurgeAPI(t, e.documentsPurgeVersions(t, documentsPurgeParts{objects: objects}))
	before := tenantRows(t, e.id.TenantID)
	key := uuid.NewString()

	documentsPurgeCall(api, e.caller, document, version, key).refused(t, http.StatusConflict, "PURGE_NOT_ALLOWED")

	assert.Empty(t, objects.calls(), "the cited version's object is kept")
	purged, deleted := documentsPurgeState(t, version)
	assert.False(t, purged)
	assert.False(t, deleted)
	assert.Equal(t, before, tenantRows(t, e.id.TenantID))
	assert.Zero(t, documentsPurgeKeyRows(t, e.id.TenantID, key), "a refused purge stores no key")
}

func TestDocumentPurge_VersionCitedAfterTheFirstRead_Answers409AndPurgesNothing(t *testing.T) {
	e := newDocumentsPurgeEnv(t)
	version, document := e.insert(t, documentsPurgeRow{})
	var citations int
	api := documentsPurgeAPI(t, e.documentsPurgeVersions(t, documentsPurgeParts{writer: func(w portdoc.VersionWriter) portdoc.VersionWriter {
		return documentsPurgeWriter{VersionWriter: w, beforeLock: func() {
			citations++
			documentsPurgeCite(t, version)
		}}
	}}))
	key := uuid.NewString()

	documentsPurgeCall(api, e.caller, document, version, key).refused(t, http.StatusConflict, "PURGE_NOT_ALLOWED")

	assert.Equal(t, 1, citations, "the citation committed between the first read and the lock")
	purged, deleted := documentsPurgeState(t, version)
	assert.False(t, purged)
	assert.False(t, deleted)
	assert.Empty(t, entryTypes(t, e.id.TenantID), "the refused purge wrote no entry")
	assert.Zero(t, documentsPurgeKeyRows(t, e.id.TenantID, key), "a refused purge stores no key")
}

func TestDocumentPurge_ReplayByACallerWhoIsNoLongerTenantAdmin_Answers403(t *testing.T) {
	e := newDocumentsPurgeEnv(t)
	version, document := e.insert(t, documentsPurgeRow{})
	api := documentsPurgeAPI(t, e.documentsPurgeVersions(t, documentsPurgeParts{}))
	key := uuid.NewString()
	documentsPurgeCall(api, e.caller, document, version, key).ok(t, http.StatusOK)
	demoted := e.caller
	demoted.Roles = []string{identity.RoleTenderAdmin}

	got := documentsPurgeCall(api, demoted, document, version, key)

	got.refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	assert.NotContains(t, string(got.Body), "purged_at", "the stored answer is not shown to a caller who may not purge")
}
