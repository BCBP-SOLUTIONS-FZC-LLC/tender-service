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
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// tenantDocsRecord stages and records one tenant-level file under its own key.
func tenantDocsRecord(t *testing.T, svc *svcdoc.Documents, objects *memObjects, id identity.Identity, key, purpose string, body []byte) documents.Version {
	t.Helper()
	ctx := asTenant(id.TenantID)
	slots, err := svc.TenantUploadURLs(ctx, id, []documents.Upload{upload("answer.pdf", body)})
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)
	got, _, err := svc.TenantRecord(ctx, id, &write.Key{Value: key, Fingerprint: key},
		[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("answer.pdf", body), Purpose: purpose}})
	require.NoError(t, err)
	require.Len(t, got, 1)
	scanClean(t, id.TenantID)
	got[0].ScanState = documents.ScanClean
	return got[0]
}

func TestTenantDocumentsAreRecordedEncryptedAndAnnounced(t *testing.T) {
	svc, _, objects := documentsService(t)
	keys := newKeyBook(t)
	svc.WithKeys(keys)
	pool := tenantPool(t, postgres.RoleApp)
	svc.WithTenantDocuments(pgdoc.NewStore(pool), nil)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}}
	ctx := asTenant(id.TenantID)

	library := tenantDocsRecord(t, svc, objects, id, "k-lib", documents.PurposeLibraryItem, []byte("approved answer"))
	prequal := tenantDocsRecord(t, svc, objects, id, "k-pre", documents.PurposeVendorPrequalification, []byte("vendor form"))
	assert.True(t, library.TenantLevel)
	assert.Nil(t, library.TenderID)
	assert.Nil(t, library.AnnouncedAt, "a version is announced after its encryption")

	// Recorded again before the encryption: these duplicates take the original's key when it is encrypted.
	earlyLibrary := tenantDocsRecord(t, svc, objects, id, "k-lib-early", documents.PurposeLibraryItem, []byte("approved answer"))
	earlyPrequal := tenantDocsRecord(t, svc, objects, id, "k-pre-early", documents.PurposeVendorPrequalification, []byte("vendor form"))
	require.NotNil(t, earlyLibrary.DuplicateOfID)
	require.Nil(t, earlyLibrary.AnnouncedAt)

	loop := tenantPool(t, postgres.RoleLoop)
	lcStore := pglc.NewStore(loop)
	logger := mocks.NewMockLogger(gomock.NewController(t))
	logger.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	job := svcdoc.NewEncryption(svcdoc.EncryptionConfig{Batch: 500, Lease: time.Minute,
		Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 24}},
		postgres.NewTransactor(loop), pgdoc.NewStore(loop), svclc.NewLockGate(lcStore), objects, keys,
		postgres.NewOutbox(), svclc.NewRecorder(lcStore, pgevidence.NewLog(), "document_encryption"), logger)
	_, err := job.RunOnce(context.Background())
	require.NoError(t, err)

	announced := func(versionID uuid.UUID) *time.Time {
		var at *time.Time
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT announced_at FROM document_version WHERE id = $1`, versionID).Scan(&at))
		return at
	}
	assert.NotNil(t, announced(library.ID), "a library item is announced with no Tender")
	assert.Nil(t, announced(prequal.ID), "a vendor prequalification document is not handed to ingestion")
	assert.NotNil(t, announced(earlyLibrary.ID), "the duplicate copy announces a library item")
	assert.Nil(t, announced(earlyPrequal.ID), "and not a vendor prequalification duplicate")
	store := pgdoc.NewStore(pool)
	stored := func(versionID uuid.UUID) documents.Version {
		v, err := store.Get(ctx, id.TenantID, versionID)
		require.NoError(t, err)
		return v
	}
	encrypted := func(v documents.Version) []any {
		return []any{v.ObjectVersionID, v.WrappedDataKey, v.DataKeyVersion, v.EncryptedAt}
	}
	require.NotNil(t, stored(library.ID).WrappedDataKey)
	assert.Equal(t, encrypted(stored(library.ID)), encrypted(stored(earlyLibrary.ID)))
	var events int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDocumentVersionReceived'
		   AND payload->'data'->>'document_version_id' = $2 AND NOT (payload->'data' ? 'tender_id')`,
		id.TenantID.String(), library.ID.String()).Scan(&events))
	assert.Equal(t, 1, events)

	// The same bytes recorded again are a duplicate of the live original and are announced at once.
	dup := tenantDocsRecord(t, svc, objects, id, "k-dup", documents.PurposeLibraryItem, []byte("approved answer"))
	require.NotNil(t, dup.DuplicateOfID)
	assert.Equal(t, library.ID, *dup.DuplicateOfID)
	assert.NotNil(t, announced(dup.ID))
	assert.Equal(t, encrypted(stored(library.ID)), encrypted(stored(dup.ID)), "a later duplicate inherits at once")
	assert.Equal(t, stored(library.ID).ObjectKey, stored(dup.ID).ObjectKey)
	_, inserted, err := store.InsertTenant(ctx, stored(library.ID))
	require.NoError(t, err)
	assert.False(t, inserted, "a repeated upload id inserts nothing")
	rival := stored(library.ID)
	rival.ID, rival.DocumentID, rival.ObjectKey = uuid.New(), uuid.New(), rival.ObjectKey+"-rival"
	_, _, err = store.InsertTenant(ctx, rival)
	require.ErrorIs(t, err, documents.ErrOriginalExists, "a second live original of the same bytes")

	view, err := svc.TenantVersion(ctx, id.TenantID, library.ID)
	require.NoError(t, err)
	assert.Equal(t, documents.PurposeLibraryItem, view.Purpose)
	assert.False(t, view.Deleted)

	_, err = svc.TenantVersion(ctx, id.TenantID, uuid.New())
	require.Error(t, err)
	_, err = svc.TenantVersion(ctx, uuid.New(), library.ID)
	require.Error(t, err, "another tenant's version is not found")
	_, err = admin(t).Exec(context.Background(),
		`UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() WHERE id = $1`, prequal.ID)
	require.NoError(t, err)
	gone, err := svc.TenantVersion(ctx, id.TenantID, prequal.ID)
	require.NoError(t, err, "a deleted version that is not purged is still found")
	assert.True(t, gone.Deleted)
	_, err = admin(t).Exec(context.Background(),
		`UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, prequal.ID)
	require.NoError(t, err)
	_, err = store.TenantView(ctx, id.TenantID, prequal.ID)
	require.ErrorIs(t, err, documents.ErrNotFound, "a purged version is not found")
}

func TestTenantDocumentRecordingBounds_DuplicatesBatchAndTheCallersStanding(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	pool := tenantPool(t, postgres.RoleApp)
	svc.WithTenantDocuments(pgdoc.NewStore(pool), nil)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin, identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	duplicateOf := func(who identity.Identity, content []byte) *uuid.UUID {
		slots, err := svc.TenantUploadURLs(asTenant(who.TenantID), who, []documents.Upload{upload("answer.pdf", content)})
		require.NoError(t, err)
		return slots[0].DuplicateOfID
	}
	exec := func(sql string, args ...any) {
		_, err := admin(t).Exec(context.Background(), sql, args...)
		require.NoError(t, err)
	}
	events := func() int {
		var n int
		require.NoError(t, admin(t).QueryRow(context.Background(),
			`SELECT count(*) FROM outbox_events WHERE ordering_key = $1`, id.TenantID.String()).Scan(&n))
		return n
	}

	// An original not yet encrypted, and one kept for a vendor's prequalification, announce nothing when recorded again.
	for i, purpose := range []string{documents.PurposeLibraryItem, documents.PurposeVendorPrequalification} {
		content := []byte("bytes of " + purpose)
		first := tenantDocsRecord(t, svc, objects, id, fmt.Sprintf("first-%d", i), purpose, content)
		again := tenantDocsRecord(t, svc, objects, id, fmt.Sprintf("again-%d", i), purpose, content)
		require.NotNil(t, again.DuplicateOfID, purpose)
		assert.Equal(t, first.ID, *again.DuplicateOfID, purpose)
		assert.Nil(t, again.AnnouncedAt, purpose)
	}
	assert.Zero(t, events())

	// Only a live tenant original of the caller's tenant is named as a duplicate.
	content := []byte("kept answer")
	original := tenantDocsRecord(t, svc, objects, id, "kept", documents.PurposeLibraryItem, content)
	require.NotNil(t, duplicateOf(id, content))
	other := id
	other.TenantID = uuid.New()
	assert.Nil(t, duplicateOf(other, content), "another tenant's bytes")
	exec(`UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = 'staging_hash_mismatch' WHERE id = $1`, original.ID)
	assert.Nil(t, duplicateOf(id, content), "a version whose staged bytes did not match")
	exec(`UPDATE document_version SET ingest_state = 'received', quarantine_reason = NULL, deleted_at = now(), deleted_reason = 'person',
		purge_due_at = now() + interval '1 day' WHERE id = $1`, original.ID)
	assert.Nil(t, duplicateOf(id, content), "a deleted version")
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	filed := []byte("filed on a Tender")
	slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("a.pdf", filed)}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), filed)
	_, _, err = svc.Record(ctx, id, &write.Key{Value: "t", Fingerprint: "t"}, d.ID,
		[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("a.pdf", filed)}})
	require.NoError(t, err)
	assert.Nil(t, duplicateOf(id, filed), "a Tender's document is not a tenant document")
	assert.NotEqual(t, slots[0].UploadID, func() uuid.UUID {
		again, err := svc.TenantUploadURLs(ctx, id, []documents.Upload{upload("a.pdf", filed)})
		require.NoError(t, err)
		return again[0].UploadID
	}(), "each call mints a new upload id")

	// An upload id of another tenant is not staged for this one.
	stolen := []byte("their bytes")
	theirs, err := svc.TenantUploadURLs(asTenant(other.TenantID), other, []documents.Upload{upload("a.pdf", stolen)})
	require.NoError(t, err)
	objects.put(documents.StagingKey(other.TenantID, theirs[0].UploadID), stolen)
	_, _, err = svc.TenantRecord(ctx, id, &write.Key{Value: "x", Fingerprint: "x"},
		[]documents.Recording{{UploadID: theirs[0].UploadID, Upload: upload("a.pdf", stolen), Purpose: documents.PurposeLibraryItem}})
	assert.Equal(t, "UPLOAD_OBJECT_MISSING", codeName(t, err))

	// Twenty items are recorded together, in the order given, and a caller who lost standing does not get them again.
	var items []documents.Recording
	for i := range documents.MaxBatch {
		name := fmt.Sprintf("part-%02d.pdf", i)
		s, err := svc.TenantUploadURLs(ctx, id, []documents.Upload{upload(name, []byte(name))})
		require.NoError(t, err)
		objects.put(documents.StagingKey(id.TenantID, s[0].UploadID), []byte(name))
		items = append(items, documents.Recording{UploadID: s[0].UploadID, Upload: upload(name, []byte(name)), Purpose: documents.PurposeLibraryItem})
	}
	key := &write.Key{Value: "batch", Fingerprint: "batch"}
	got, _, err := svc.TenantRecord(ctx, id, key, items)
	require.NoError(t, err)
	require.Len(t, got, documents.MaxBatch)
	for i, v := range got {
		assert.Equal(t, items[i].Upload.Name, *v.Name)
	}
	lost := id
	lost.Roles = nil
	again, _, err := svc.TenantRecord(ctx, lost, key, items)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))
	assert.Empty(t, again)
}

// encryptedUnderRecording runs afterRead once, after a recording's transaction has read the original, and checks at
// its insert that the original's row is held.
type encryptedUnderRecording struct {
	*pgdoc.Store
	t         *testing.T
	afterRead func()
	original  uuid.UUID
	held      bool
}

func (s *encryptedUnderRecording) LiveTenantOriginal(ctx context.Context, tenantID uuid.UUID, hash string) (documents.Version, error) {
	v, err := s.Store.LiveTenantOriginal(ctx, tenantID, hash)
	if _, inTx := postgres.TxFrom(ctx); inTx && s.afterRead != nil {
		f := s.afterRead
		s.afterRead = nil
		f()
	}
	return v, err
}

func (s *encryptedUnderRecording) InsertTenant(ctx context.Context, v documents.Version) (documents.Version, bool, error) {
	if s.original != uuid.Nil {
		_, err := admin(s.t).Exec(context.Background(), `SELECT id FROM document_version WHERE id = $1 FOR UPDATE NOWAIT`, s.original)
		s.held = err != nil
	}
	return s.Store.InsertTenant(ctx, v)
}

func TestTenantDuplicateTakesTheKeyOfAnOriginalEncryptedDuringItsRecording(t *testing.T) {
	e := newVersionsEnv(t)
	e.id.Roles = []string{identity.RoleTenantAdmin}
	pool := tenantPool(t, postgres.RoleApp)
	store := &encryptedUnderRecording{Store: pgdoc.NewStore(pool), t: t}
	e.docs.WithTenantDocuments(store, nil)
	body := []byte("approved answer of " + e.id.TenantID.String())
	first := tenantDocsRecord(t, e.docs, e.objects.memObjects, e.id, "k-first", documents.PurposeLibraryItem, body)
	store.original, store.afterRead = first.ID, func() { e.versionsEncryptOnly(t, first.ID) }

	dup := tenantDocsRecord(t, e.docs, e.objects.memObjects, e.id, "k-again", documents.PurposeLibraryItem, body)

	assert.True(t, store.held, "the original is locked while it is inherited from")
	encrypted, err := store.Get(e.ctx, e.id.TenantID, first.ID)
	require.NoError(t, err)
	require.NotNil(t, encrypted.WrappedDataKey)
	got, err := store.Get(e.ctx, e.id.TenantID, dup.ID)
	require.NoError(t, err)
	assert.Equal(t, encrypted.WrappedDataKey, got.WrappedDataKey, "the duplicate inherits what the original holds (§7.2.19 step 5)")
	assert.NotNil(t, got.AnnouncedAt)
}

func TestTenantDocumentsHideTenderVersions(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	pool := tenantPool(t, postgres.RoleApp)
	svc.WithTenantDocuments(pgdoc.NewStore(pool), nil)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin, identity.RoleTenantAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	body := []byte("bill of quantities")
	slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("boq.pdf", body)}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)
	got, _, err := svc.Record(ctx, id, &write.Key{Value: "r", Fingerprint: "r"}, d.ID,
		[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("boq.pdf", body)}})
	require.NoError(t, err)

	_, err = svc.TenantVersion(ctx, id.TenantID, got[0].ID)
	require.Error(t, err, "a version of a Tender is not a tenant-level version")
}
