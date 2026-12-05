//go:build integration

package postgres_test

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"io"
	"strings"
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
	sealenv "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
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
	dataKey rowKeys
}

func newVersionsEnv(t *testing.T) *versionsEnv {
	t.Helper()
	docs, tenders, objects := documentsService(t)
	pool := tenantPool(t, postgres.RoleApp)
	bucket := &copyObjects{memObjects: objects}
	store := pgdoc.NewStore(pool)
	crypto := mocks.NewMockEncrypter(gomock.NewController(t))
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:test", nil).AnyTimes()
	dk := rowKeys{key: []byte("0123456789abcdef0123456789abcdef")}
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

	closeTender(t, src)
	afterClose, replayed, err := e.vers.Move(e.ctx, e.id, key, src, v.DocumentID, v.ID, dst, "wrong tender")
	require.NoError(t, err, "a repeated key replays its first answer before the closed checks (§10.3 rule 4)")
	assert.True(t, replayed)
	assert.Equal(t, moved.Target.ID, afterClose.Target.ID)
	assert.Equal(t, v.ID, afterClose.Source.ID)
}

func TestVersionMoveOfEncryptedAndDuplicateBytes(t *testing.T) {
	e := newVersionsEnv(t)
	src, dst := e.tender(t), e.tender(t)
	v := e.record(t, src, "site.pdf", []byte("site drawing"))
	e.encrypt(t, src, v, []byte("site drawing"))

	moved, _, err := e.vers.Move(e.ctx, e.id, e.key(), src, v.DocumentID, v.ID, dst, "")
	require.NoError(t, err)
	assert.Equal(t, e.dataKey.wrap(moved.Target.ID, e.dataKey.key), *moved.Target.WrappedDataKey, "the copy's data key is wrapped for its own row")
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

// rowKeys wraps a data key for the row it is issued to and unwraps it for that row only, as transit's derived
// context does.
type rowKeys struct{ key []byte }

func (rowKeys) wrap(row uuid.UUID, plain []byte) string {
	return "vault:v1:" + row.String() + ":" + hex.EncodeToString(plain)
}

func (k rowKeys) DataKey(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID) ([]byte, string, int, error) {
	return k.key, k.wrap(row, k.key), 1, nil
}

func (k rowKeys) WrapDataKey(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID, plain []byte) (string, int, error) {
	return k.wrap(row, plain), 1, nil
}

func (k rowKeys) UnwrapDataKey(_ context.Context, _ uuid.UUID, _ string, row uuid.UUID, wrapped string) ([]byte, error) {
	rest, ok := strings.CutPrefix(wrapped, "vault:v1:"+row.String()+":")
	if !ok {
		return nil, errors.New("context mismatch")
	}
	return hex.DecodeString(rest)
}

// encrypt makes a recorded version an encrypted one: its object sealed under the key, the key wrapped for its row.
func (e *versionsEnv) encrypt(t *testing.T, tender uuid.UUID, v documents.Version, content []byte) {
	t.Helper()
	objectKey := documents.ObjectKey(e.id.TenantID, tender, v.ID)
	sealed, err := sealenv.SealAll(e.dataKey.key, content)
	require.NoError(t, err)
	e.objects.put(objectKey, sealed)
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET object_key = $2, object_version_id = 'ov1',
		wrapped_data_key = $3, data_key_version = 1, encrypted_at = now() WHERE id = $1`, v.ID, objectKey, e.dataKey.wrap(v.ID, e.dataKey.key))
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

	purgeKey := e.key()
	purged, replayed, err := e.vers.Purge(e.ctx, admin1, purgeKey, docOf(a), a)
	require.NoError(t, err)
	assert.False(t, replayed)
	again, replayed, err := e.vers.Purge(e.ctx, admin1, purgeKey, docOf(a), a)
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
	assert.Empty(t, outboxTypes(t, e.id.TenantID.String()), "ingestion never saw the version")
	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), docOf(a), a)
	assert.Equal(t, "DOCUMENT_PURGED", codeName(t, err))

	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), docOf(b), b)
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
	_, err := admin(t).Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected)
		VALUES ($1, $2, 'm1', now(), now() + interval '14 days', 'vault:v1:x')`, handover, e.id.TenantID)
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key, content_hash,
		size_bytes, media_type, received_at, document_role, role_source, role_confidence, name, deleted_at, deleted_reason, purge_due_at)
		VALUES ($1, $2, $3, $4, 1, 'k', 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'a.pdf', now(), 'unnamed', now() + interval '30 days')`,
		id, e.id.TenantID, handover, document)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, id), []byte("foreign"))

	purged, _, err := e.vers.Purge(e.ctx, tenantAdmin, e.key(), document, id)
	require.NoError(t, err, "a version a job already deleted is purged at once")
	assert.NotNil(t, purged.PurgedAt)
	assert.Nil(t, purged.Name)
	assert.Equal(t, documents.ReasonUnnamed, *purged.DeletedReason, "the deletion that happened keeps its reason")
	assert.Equal(t, []string{documents.EntryPurged}, entryTypes(t, e.id.TenantID), "its deletion was recorded when it happened")
	_, err = e.objects.Head(e.ctx, documents.StagingKey(e.id.TenantID, id))
	assert.ErrorIs(t, err, port.ErrObjectMissing)
}

// permissiveHooks accept every call, so that a sweep reaches the Authoring hooks of a write.
type permissiveHooks struct{}

func (permissiveHooks) CheckRequiredDocuments(context.Context, identity.Identity, uuid.UUID) error {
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
		"Outbox.Enqueue", "Extractions.Ask", "Hooks.SourceRemoved", "Hooks.CheckRequiredDocuments"} {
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
	assert.Contains(t, failed, "Keys.UnwrapDataKey")
	assert.Contains(t, failed, "Keys.WrapDataKey")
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
	_, err := admin(t).Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected)
		VALUES ($1, $2, 'm1', now(), now() + interval '14 days', 'vault:v1:x')`, handover, e.id.TenantID)
	require.NoError(t, err)
	version, document := uuid.New(), uuid.New()
	_, err = admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key, content_hash,
		size_bytes, media_type, received_at, document_role, role_source, role_confidence, name)
		VALUES ($1, $2, $3, $4, 1, 'shared', 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'a.pdf')`,
		version, e.id.TenantID, handover, document)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, version), []byte("foreign"))
	admin1 := e.id
	admin1.Roles = []string{identity.RoleTenantAdmin}

	f.arm(1)
	_, _, err = vers.Purge(e.ctx, admin1, e.keyOf(0, "purge"), document, version)
	name, fired := f.result()
	assert.True(t, fired)
	assert.Equal(t, "Store.Get", name, "the first read is of the version to purge")
	assert.ErrorIs(t, err, f.err)
	f.spare("Store.Get")
	failed := failEveryDependency(t, f, e.id.TenantID, func(attempt int) error {
		_, _, err := vers.Purge(e.ctx, admin1, e.keyOf(attempt, "purge"), document, version)
		return err
	})
	for _, call := range []string{"Objects.Delete", "Writer.ObjectSharers", "Writer.GetForUpdate", "Writer.SoftDeleteAtOnce", "Writer.MarkPurged", "Evidence.Append"} {
		assert.Contains(t, failed, call)
	}
	var purged bool
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT purged_at IS NOT NULL FROM document_version WHERE id = $1`, version).Scan(&purged))
	assert.True(t, purged, "the run no failure purged the version")
}

// restoreRefusedWriter answers the restore of a version that another request restored first.
type restoreRefusedWriter struct{ portdoc.VersionWriter }

func (restoreRefusedWriter) Restore(context.Context, uuid.UUID, uuid.UUID, *uuid.UUID) (documents.Version, error) {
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
	exec(`UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now(), purged_at = now(), name = NULL,
		folder_path = NULL WHERE id = $1`, purged.ID)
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

func TestVersionPurgeOfEncryptedAndSharedVersions(t *testing.T) {
	e := newVersionsEnv(t)
	ctx := context.Background()
	admin1 := e.id
	admin1.Roles = []string{identity.RoleTenantAdmin}
	handover := uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected)
		VALUES ($1, $2, 'm1', now(), now() + interval '14 days', 'vault:v1:x')`, handover, e.id.TenantID)
	require.NoError(t, err)
	insert := func(objectKey, extra string) (version, document uuid.UUID) {
		version, document = uuid.New(), uuid.New()
		_, err := admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key, content_hash,
			size_bytes, media_type, received_at, document_role, role_source, role_confidence, name)
			VALUES ($1, $2, $3, $4, 1, $5, 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'a.pdf')`,
			version, e.id.TenantID, handover, document, objectKey)
		require.NoError(t, err)
		if extra != "" {
			_, err = admin(t).Exec(ctx, extra, version)
			require.NoError(t, err)
		}
		return version, document
	}

	sealed, sealedDoc := insert("sealed-"+uuid.NewString(), `UPDATE document_version SET object_version_id = 'ov1', wrapped_data_key = 'vault:v1:k',
		data_key_version = 1, encrypted_at = now() WHERE id = $1`)
	var objectKey string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT object_key FROM document_version WHERE id = $1`, sealed).Scan(&objectKey))
	e.objects.put(objectKey, []byte("sealed"))
	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), sealedDoc, sealed)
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
		return version, document
	}
	sharedKey := "original-" + uuid.NewString()
	original, _ := tenantLevel(sharedKey)
	twin, twinDoc := tenantLevel(sharedKey)
	_, err = admin(t).Exec(ctx, `UPDATE document_version SET duplicate_of_id = $2 WHERE id = $1`, twin, original)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, original), []byte("foreign"))
	_, _, err = e.vers.Purge(e.ctx, admin1, e.key(), twinDoc, twin)
	require.NoError(t, err)
	_, err = e.objects.Head(ctx, documents.StagingKey(e.id.TenantID, original))
	assert.NoError(t, err, "a duplicate owns no object, so purging it keeps its original's")

	late, lateDoc := insert("late-"+uuid.NewString(), "")
	before := tenantRows(t, e.id.TenantID)
	racing := e.versionsOn(t, svclc.NewGate(e.tenders), func(w portdoc.VersionWriter) portdoc.VersionWriter { return purgedAtLockWriter{w} })
	_, _, err = racing.Purge(e.ctx, admin1, e.key(), lateDoc, late)
	assert.Equal(t, "DOCUMENT_PURGED", codeName(t, err), "a version purged by another request after the first read (§7.2.8 step 4)")
	assert.Equal(t, before, tenantRows(t, e.id.TenantID))
}
