//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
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
}

func newVersionsEnv(t *testing.T) *versionsEnv {
	t.Helper()
	docs, tenders, objects := documentsService(t)
	pool := tenantPool(t, postgres.RoleApp)
	bucket := &copyObjects{memObjects: objects}
	store := pgdoc.NewStore(pool)
	crypto := mocks.NewMockEncrypter(gomock.NewController(t))
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:test", nil).AnyTimes()
	vers := svcdoc.NewVersions(svclc.NewGate(tenders), store, store, bucket, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), crypto, time.Minute)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	return &versionsEnv{docs: docs, vers: vers, tenders: tenders, objects: bucket, id: id, ctx: asTenant(id.TenantID)}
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

func (e *versionsEnv) record(t *testing.T, tender uuid.UUID, name string, content []byte) documents.Version {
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
	del, replayed, err := e.vers.Delete(e.ctx, e.id, key, tid, v.DocumentID, v.ID, "filed in error")
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, documents.ReasonPerson, *del.DeletedReason)
	assert.WithinDuration(t, time.Now().AddDate(0, 0, 7), *del.PurgeDueAt, time.Minute, "the purge time follows the tenant setting")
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
	_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tid, first.DocumentID, first.ID, "")
	require.NoError(t, err)
	second := e.record(t, tid, "boq-again.pdf", bytes)
	assert.Nil(t, second.DuplicateOfID, "the deleted version is no original")

	restored, _, err := e.vers.Restore(e.ctx, e.id, e.key(), tid, first.DocumentID, first.ID)
	require.NoError(t, err)
	require.NotNil(t, restored.DuplicateOfID)
	assert.Equal(t, second.ID, *restored.DuplicateOfID)
	assert.Equal(t, "boq.pdf", *restored.Name, "the restored version keeps its own name")
	var dup string
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT payload->>'duplicate_of_id' FROM evidence_log WHERE chain_key = $1 AND entry_type = 'DocumentVersionRestored'`, tid).Scan(&dup))
	assert.Equal(t, second.ID.String(), dup)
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

	key := e.key()
	moved, replayed, err := e.vers.Move(e.ctx, e.id, key, src, v.DocumentID, v.ID, dst, "wrong tender")
	require.NoError(t, err)
	assert.False(t, replayed)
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
}

func TestVersionMoveOfEncryptedAndDuplicateBytes(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	objectKey := documents.ObjectKey(e.id.TenantID, src, v.ID)
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET object_key = $2, object_version_id = 'ov1',
		wrapped_data_key = 'vault:v1:k', data_key_version = 1, encrypted_at = now() WHERE id = $1`, v.ID, objectKey)
	require.NoError(t, err)
	e.objects.put(objectKey, []byte("sealed"))

	moved, _, err := e.vers.Move(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID, dst, "")
	require.NoError(t, err)
	assert.Equal(t, "vault:v1:k", *moved.Target.WrappedDataKey, "the copy keeps the wrapped data key")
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

func TestVersionImmediatePurge(t *testing.T) {
	e := newVersionsEnv(t)
	admin1 := e.id
	admin1.Roles = []string{identity.RoleTenantAdmin}
	ctx := context.Background()
	handover := uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected)
		VALUES ($1, $2, 'm1', now(), now() + interval '14 days', 'vault:v1:x')`, handover, e.id.TenantID)
	require.NoError(t, err)
	insert := func(name, objectKey string) uuid.UUID {
		id := uuid.New()
		_, err := admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key, content_hash,
			size_bytes, media_type, received_at, document_role, role_source, role_confidence, name)
			VALUES ($1, $2, $3, $4, 1, $5, 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0, $6)`,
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

	_, _, err = e.vers.Purge(e.ctx, e.id, e.key(), docOf(a), a)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a Tender Admin is not a Tenant Admin")
	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), uuid.New(), a)
	assert.Equal(t, "DOCUMENT_VERSION_NOT_FOUND", codeName(t, err))
	tid := e.tender(t)
	tv := e.record(t, tid, "site.pdf", []byte("site drawing"))
	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), tv.DocumentID, tv.ID)
	assert.Equal(t, "PURGE_NOT_ALLOWED", codeName(t, err), "a version with a Tender")

	purged, _, err := e.vers.Purge(e.ctx, admin1, e.key(), docOf(a), a)
	require.NoError(t, err)
	assert.NotNil(t, purged.PurgedAt)
	assert.Nil(t, purged.Name)
	assert.Equal(t, documents.ReasonForeignPurge, *purged.DeletedReason)
	assert.Equal(t, purged.DeletedAt.UnixMicro(), purged.PurgeDueAt.UnixMicro(), "the purge time equals the deletion time")
	_, err = e.objects.Head(e.ctx, documents.StagingKey(e.id.TenantID, a))
	assert.NoError(t, err, "a sharing row keeps the stored object")
	assert.Equal(t, []string{documents.EntryDeleted, documents.EntryPurged}, entryTypes(t, e.id.TenantID))
	assert.Empty(t, outboxTypes(t, e.id.TenantID.String()), "ingestion never saw the version")
	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), docOf(a), a)
	assert.Equal(t, "DOCUMENT_PURGED", codeName(t, err))

	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), docOf(b), b)
	require.NoError(t, err)
	_, err = e.objects.Head(e.ctx, documents.StagingKey(e.id.TenantID, b))
	assert.ErrorIs(t, err, port.ErrObjectMissing, "the last row that shares an object deletes it")
}
