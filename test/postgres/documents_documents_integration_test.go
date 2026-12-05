//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	domainenvelope "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// memObjects is an in-memory document bucket keyed by object key.
type memObjects struct {
	mu      sync.Mutex
	objects map[string][]byte
	uploads map[string]map[int32][]byte
}

func (m *memObjects) put(key string, b []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = b
}

func (m *memObjects) PresignPut(_ context.Context, key, _ string, _ int64, _ time.Duration) (port.PresignedPut, error) {
	return port.PresignedPut{URL: "https://objects.test/" + key, Headers: map[string]string{"x-amz-checksum-sha256": "x"}}, nil
}

func (m *memObjects) PresignGet(_ context.Context, key, _ string, _ time.Duration) (string, error) {
	return "https://objects.test/" + key + "?signed", nil
}

func (m *memObjects) Head(_ context.Context, key string) (port.ObjectInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return port.ObjectInfo{}, port.ErrObjectMissing
	}
	sum := sha256.Sum256(b)
	return port.ObjectInfo{Size: int64(len(b)), SHA256: base64.StdEncoding.EncodeToString(sum[:])}, nil
}

func (m *memObjects) Get(_ context.Context, key, _ string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return nil, port.ErrObjectMissing
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memObjects) GetRange(_ context.Context, key, _ string, offset, length int64) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return nil, port.ErrObjectMissing
	}
	return append([]byte(nil), b[offset:min(offset+length, int64(len(b)))]...), nil
}

func (m *memObjects) Delete(_ context.Context, key, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

func (m *memObjects) CopyFromIntake(context.Context, string, string) (port.ObjectInfo, error) {
	return port.ObjectInfo{}, nil
}
func (m *memObjects) Copy(context.Context, string, string, string) (port.ObjectInfo, error) {
	return port.ObjectInfo{}, nil
}

type fixedProfile struct{ p profile.Profile }

func (f fixedProfile) Latest(context.Context, uuid.UUID) (profile.Profile, error) { return f.p, nil }
func (f fixedProfile) Pinned(context.Context, uuid.UUID, string) (profile.Profile, error) {
	return f.p, nil
}
func (f fixedProfile) Invalidate(context.Context, *uuid.UUID) {}

func testProfile(t *testing.T) profile.Profile {
	t.Helper()
	prof, err := profile.Parse([]byte(`{"version":"7","taxonomy":{"document_roles":["bill_of_quantities","addendum","drawings","unknown"]},
		"classification_rules":{"file_rules":[{"pattern":"*boq*","role":"bill_of_quantities"}]}}`))
	require.NoError(t, err)
	return prof
}

func documentsService(t *testing.T) (*svcdoc.Documents, *svclc.Tenders, *memObjects) {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	tenders := tenderService(t)
	objects := &memObjects{objects: map[string][]byte{}}
	tx := postgres.NewTransactor(pool)
	svc := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, svclc.NewGate(tenders),
		pgdoc.NewStore(pool), objects, fixedProfile{testProfile(t)}, pgevidence.NewLog(), postgres.NewOutbox(), write.NewRunner(tx, pgidem.NewStore()))
	return svc, tenders, objects
}

func upload(name string, b []byte) documents.Upload {
	sum := sha256.Sum256(b)
	return documents.Upload{ClientFileID: name, Name: name, SizeBytes: int64(len(b)), MediaType: "application/pdf", SHA256: hex.EncodeToString(sum[:])}
}

func TestDocumentStoreListsEachViewOfATenderWithNoDocuments(t *testing.T) {
	store := pgdoc.NewStore(tenantPool(t, postgres.RoleApp))
	tenant, tender := uuid.New(), uuid.New()
	ctx := asTenant(tenant)
	state := documents.IngestState("quarantined")
	role, name := "drawings", "plan"
	after, afterID := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), uuid.New()
	for label, f := range map[string]portdoc.ListFilter{
		"live":            {Limit: 10},
		"deleted":         {View: documents.ViewDeleted, Limit: 10, AfterAt: &after, AfterID: &afterID},
		"quarantined":     {View: documents.ViewQuarantined, Limit: 10, AfterAt: &after, AfterID: &afterID},
		"by ingest state": {IngestState: &state, Role: &role, Limit: 10},
		"addendum":        {AddendumPending: true, Limit: 10},
		"by name":         {NameContains: &name, Limit: 10},
	} {
		got, err := store.List(ctx, tenant, tender, f)
		require.NoError(t, err, label)
		assert.Empty(t, got, label)
	}
	afterNo := 3
	versions, err := store.Versions(ctx, tenant, tender, uuid.New(), &afterNo, 10)
	require.NoError(t, err)
	assert.Empty(t, versions)
}

func TestDocumentUploadAndRecording(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	tid := d.ID

	boq, drawing := []byte("bill of quantities"), []byte("drawing sheet")
	slots, err := svc.UploadURLs(ctx, id, tid, []documents.Upload{upload("boq.pdf", boq), upload("site.pdf", drawing)}, false)
	require.NoError(t, err)
	require.Len(t, slots, 2)
	assert.Nil(t, slots[0].DuplicateOfID)

	_, _, err = svc.Record(ctx, id, &write.Key{Value: "r0", Fingerprint: "r0"}, tid,
		[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("boq.pdf", boq)}})
	assert.Equal(t, "UPLOAD_OBJECT_MISSING", codeName(t, err), "the staging object must exist (§7.2.2 step 3)")
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), []byte("other bytes"))
	_, _, err = svc.Record(ctx, id, &write.Key{Value: "r1", Fingerprint: "r1"}, tid,
		[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("boq.pdf", boq)}})
	assert.Equal(t, "UPLOAD_HASH_MISMATCH", codeName(t, err))

	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), boq)
	objects.put(documents.StagingKey(id.TenantID, slots[1].UploadID), drawing)
	bad := "not_a_role"
	_, _, err = svc.Record(ctx, id, &write.Key{Value: "r2", Fingerprint: "r2"}, tid,
		[]documents.Recording{{UploadID: slots[1].UploadID, Upload: upload("site.pdf", drawing), Role: &bad}})
	assert.Equal(t, "ROLE_NOT_IN_TAXONOMY", codeName(t, err))

	drawings := "drawings"
	got, replayed, err := svc.Record(ctx, id, &write.Key{Value: "r3", Fingerprint: "r3"}, tid, []documents.Recording{
		{UploadID: slots[0].UploadID, Upload: upload("boq.pdf", boq)},
		{UploadID: slots[1].UploadID, Upload: upload("site.pdf", drawing), Role: &drawings},
	})
	require.NoError(t, err)
	assert.False(t, replayed)
	require.Len(t, got, 2)
	assert.Equal(t, "bill_of_quantities", got[0].Role, "the file rule gives a claim")
	assert.Equal(t, documents.RoleClaim, got[0].RoleSource)
	assert.Equal(t, documents.RolePerson, got[1].RoleSource, "a chosen role is the person's")
	assert.Equal(t, 1, got[0].VersionNo)

	again, replayed, err := svc.Record(ctx, id, &write.Key{Value: "r3", Fingerprint: "r3"}, tid, []documents.Recording{
		{UploadID: slots[0].UploadID, Upload: upload("boq.pdf", boq)},
		{UploadID: slots[1].UploadID, Upload: upload("site.pdf", drawing), Role: &drawings},
	})
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, got[0].ID, again[0].ID)

	_, _, err = tenders.Accept(ctx, id, &write.Key{Value: "a", Fingerprint: "a"}, tid, nil)
	require.NoError(t, err)
	revised := []byte("bill of quantities, revised")
	dupSlot, err := svc.UploadURLs(ctx, id, tid, []documents.Upload{upload("boq-v2.pdf", revised), upload("copy.pdf", boq)}, false)
	require.NoError(t, err)
	require.NotNil(t, dupSlot[1].DuplicateOfID, "the upload URL names a live original of the same bytes")
	assert.Equal(t, got[0].ID, *dupSlot[1].DuplicateOfID)
	objects.put(documents.StagingKey(id.TenantID, dupSlot[0].UploadID), revised)
	objects.put(documents.StagingKey(id.TenantID, dupSlot[1].UploadID), boq)
	second, _, err := svc.Record(ctx, id, &write.Key{Value: "r4", Fingerprint: "r4"}, tid, []documents.Recording{
		{UploadID: dupSlot[0].UploadID, Upload: upload("boq-v2.pdf", revised), ReplacesDocumentID: &got[0].DocumentID},
		{UploadID: dupSlot[1].UploadID, Upload: upload("copy.pdf", boq)},
	})
	require.NoError(t, err)
	assert.Equal(t, 2, second[0].VersionNo, "a replacement is the next version of the Document")
	assert.Equal(t, got[0].DocumentID, second[0].DocumentID)
	require.NotNil(t, second[1].DuplicateOfID)
	assert.Equal(t, "copy.pdf", *second[1].Name, "a duplicate keeps its own name")
	_, err = objects.Head(ctx, documents.StagingKey(id.TenantID, dupSlot[1].UploadID))
	assert.ErrorIs(t, err, port.ErrObjectMissing, "the duplicate's staging object is deleted after the commit")

	types := map[string]int{}
	rows, err := admin(t).Query(context.Background(), `SELECT entry_type FROM evidence_log WHERE chain_key = $1`, tid)
	require.NoError(t, err)
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		types[s]++
	}
	assert.Equal(t, 3, types["DocumentVersionReceived"])
	assert.Equal(t, 1, types["DuplicateArrivalRecorded"])
	var addenda int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM outbox_events WHERE event_type = 'TenderAddendumReceived' AND ordering_key = $1`, tid.String()).Scan(&addenda))
	assert.Equal(t, 1, addenda, "a replacement after Received announces a possible addendum")

	page, err := svc.List(ctx, id, tid, portdoc.ListFilter{View: documents.ViewCurrent, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, page.Items, 3, "the latest live version of each Document")
	name := "BOQ"
	found, err := svc.List(ctx, id, tid, portdoc.ListFilter{NameContains: &name, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, found.Items, 2, "the name search ignores case")
	versions, err := svc.Versions(ctx, id, tid, got[0].DocumentID, nil, 10)
	require.NoError(t, err)
	assert.Len(t, versions.Items, 2)

	v, body, err := svc.Content(ctx, id, tid, second[1].DocumentID, second[1].ID)
	require.NoError(t, err)
	b, _ := io.ReadAll(body)
	assert.Equal(t, boq, b, "an unencrypted duplicate streams its original's staging object")
	assert.Equal(t, "copy.pdf", *v.Name)
}

// recordingEntries is the evidence of the Tender that document recording writes, in order.
func recordingEntries(t *testing.T, tender uuid.UUID) []string {
	t.Helper()
	var out []string
	for _, e := range entryTypes(t, tender) {
		if e == documents.EntryReceived || e == documents.EntryDuplicate {
			out = append(out, e)
		}
	}
	return out
}

func recordArchive(t *testing.T, svc *svcdoc.Documents, objects *memObjects, id identity.Identity, tid uuid.UUID, key, name string, body []byte) documents.Version {
	t.Helper()
	u := upload(name, body)
	u.MediaType = "application/zip"
	slots, err := svc.UploadURLs(asTenant(id.TenantID), id, tid, []documents.Upload{u}, true)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)
	got, _, err := svc.Record(asTenant(id.TenantID), id, &write.Key{Value: key, Fingerprint: key}, tid,
		[]documents.Recording{{UploadID: slots[0].UploadID, Upload: u, Archive: true}})
	require.NoError(t, err)
	return got[0]
}

func TestDocumentRecordingOfAnArchiveWithTheBytesOfALiveOriginal(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	body := []byte("PK bundle of drawings")

	first := recordArchive(t, svc, objects, id, d.ID, "r1", "bundle.zip", body)
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET wrapped_data_key = 'vault:v3:wrapped', data_key_version = 3,
		encrypted_at = now(), object_version_id = 'v1' WHERE id = $1`, first.ID)
	require.NoError(t, err)
	second := recordArchive(t, svc, objects, id, d.ID, "r2", "copy of bundle.zip", body)

	require.NotNil(t, second.DuplicateOfID, "the same bytes as a live original make a duplicate, archive or not")
	assert.Equal(t, first.ID, *second.DuplicateOfID)
	assert.Equal(t, first.ObjectKey, second.ObjectKey)
	require.NotNil(t, second.ArchiveExpansion)
	assert.Equal(t, "done", *second.ArchiveExpansion, "a duplicate archive is never expanded; its files are the original's")
	assert.Equal(t, "copy of bundle.zip", *second.Name)
	_, err = objects.Head(ctx, documents.StagingKey(id.TenantID, second.ID))
	assert.ErrorIs(t, err, port.ErrObjectMissing, "the duplicate's staging object is deleted after the commit")
	assert.Equal(t, []string{documents.EntryReceived, documents.EntryDuplicate}, recordingEntries(t, d.ID))
	assert.NotContains(t, outboxTypes(t, d.ID.String()), "TenderDocumentVersionReceived", "an archive is never handed to ingestion, duplicate or not")
}

// racingStore runs hook once, right after the duplicate lookup answered, so a competing recording can commit before the insert.
type racingStore struct {
	portdoc.Store
	hook    func()
	lookups int
}

func (r *racingStore) LiveOriginal(ctx context.Context, tenantID, tenderID uuid.UUID, hash string) (documents.Version, error) {
	v, err := r.Store.LiveOriginal(ctx, tenantID, tenderID, hash)
	r.lookups++
	if h := r.hook; h != nil {
		r.hook = nil
		h()
	}
	return v, err
}

// unlockedTenders reads the Tender where the real gate would lock it, as a writer outside the Tender lock does.
type unlockedTenders struct {
	portlc.TenderAccess
	id identity.Identity
}

func (u unlockedTenders) Lock(ctx context.Context, _, tenderID uuid.UUID) (lifecycle.Tender, error) {
	return u.Load(ctx, u.id, tenderID, access.LevelEdit, false)
}

func TestDocumentRecordingRerunsWhenAConcurrentRecordingTookTheLiveOriginal(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tenders := tenderService(t)
	objects := &memObjects{objects: map[string][]byte{}}
	tx := postgres.NewTransactor(pool)
	store := pgdoc.NewStore(pool)
	racer := &racingStore{Store: store}
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	svc := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, unlockedTenders{svclc.NewGate(tenders), id}, racer,
		objects, fixedProfile{testProfile(t)}, pgevidence.NewLog(), postgres.NewOutbox(), write.NewRunner(tx, pgidem.NewStore()))
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	body := []byte("site drawing")
	slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("site.pdf", body)}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)

	competitor := uuid.New()
	fired := 0
	racer.lookups = 0
	racer.hook = func() {
		fired++
		name := "site-from-mail.pdf"
		require.NoError(t, tx.RunInTenantTx(context.Background(), id.TenantID, func(ctx context.Context) error {
			_, _, err := store.Insert(ctx, documents.Version{
				ID: competitor, TenantID: id.TenantID, TenderID: &d.ID, ObjectKey: documents.ObjectKey(id.TenantID, d.ID, competitor),
				ContentHash: upload("site.pdf", body).SHA256, SizeBytes: int64(len(body)), MediaType: "application/pdf", Role: "drawings",
				RoleSource: documents.RoleClaim, RoleConfidence: 0.5, Name: &name, DocumentID: uuid.New(), VersionNo: 1, ReceivedAt: time.Now(),
			})
			return err
		}))
	}
	got, replayed, err := svc.Record(ctx, id, &write.Key{Value: "r1", Fingerprint: "r1"}, d.ID,
		[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("site.pdf", body)}})

	require.NoError(t, err, "a lost race for the live original is not an error")
	assert.False(t, replayed)
	assert.Equal(t, 1, fired, "the competing recording committed between the lookup and the insert")
	assert.Equal(t, 2, racer.lookups, "the transaction ran again once")
	require.Len(t, got, 1)
	require.NotNil(t, got[0].DuplicateOfID, "the second version becomes a duplicate of the first")
	assert.Equal(t, competitor, *got[0].DuplicateOfID)
	assert.Equal(t, "site.pdf", *got[0].Name)
	var originals int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM document_version WHERE tenant_id = $1 AND tender_id = $2 AND duplicate_of_id IS NULL`, id.TenantID, d.ID).Scan(&originals))
	assert.Equal(t, 1, originals)
	assert.Equal(t, []string{documents.EntryDuplicate}, recordingEntries(t, d.ID))
}

func TestDocumentStoreInsertNamesALiveOriginalOfTheSameBytes(t *testing.T) {
	tenders := tenderService(t)
	store := pgdoc.NewStore(tenantPool(t, postgres.RoleApp))
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	version := func(hash string) documents.Version {
		vid, name := uuid.New(), "file.pdf"
		return documents.Version{
			ID: vid, TenantID: id.TenantID, TenderID: &d.ID, ObjectKey: documents.ObjectKey(id.TenantID, d.ID, vid), ContentHash: hash, SizeBytes: 1,
			MediaType: "application/pdf", Role: "drawings", RoleSource: documents.RoleClaim, RoleConfidence: 0.5, Name: &name,
			DocumentID: uuid.New(), VersionNo: 1, ReceivedAt: time.Now(),
		}
	}
	original := version("aa")
	_, inserted, err := store.Insert(ctx, original)
	require.NoError(t, err)
	require.True(t, inserted)

	_, _, err = store.Insert(ctx, version("aa"))
	assert.ErrorIs(t, err, documents.ErrOriginalExists, "a second live original of the same bytes in the Tender")

	dup := version("aa")
	dup.DuplicateOfID = &original.ID
	_, inserted, err = store.Insert(ctx, dup)
	require.NoError(t, err)
	assert.True(t, inserted, "a duplicate names its original and does not meet the index")

	clash := version("bb")
	clash.DocumentID, clash.VersionNo = original.DocumentID, original.VersionNo
	_, _, err = store.Insert(ctx, clash)
	require.Error(t, err)
	assert.NotErrorIs(t, err, documents.ErrOriginalExists, "another unique index is not a lost race for the live original")
	assert.True(t, pgcommon.IsUniqueViolation(err))
}

func (m *memObjects) StartUpload(context.Context, string, map[string]string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := uuid.NewString()
	if m.uploads == nil {
		m.uploads = map[string]map[int32][]byte{}
	}
	m.uploads[id] = map[int32][]byte{}
	return id, nil
}

func (m *memObjects) UploadPart(_ context.Context, _, uploadID string, part int32, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.uploads[uploadID][part] = append([]byte(nil), body...)
	return nil
}

func (m *memObjects) CompleteUpload(_ context.Context, key, uploadID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []byte
	for i := int32(1); i <= int32(len(m.uploads[uploadID])); i++ {
		all = append(all, m.uploads[uploadID][i]...)
	}
	m.objects[key] = all
	return "v1", nil
}

// faultyDocuments builds the Documents service on dependencies that fail at the armed call.
func faultyDocuments(t *testing.T, f *armedFaults) (*svcdoc.Documents, *svclc.Tenders, *memObjects) {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	tenders := tenderService(t)
	objects := &memObjects{objects: map[string][]byte{}}
	tx := postgres.NewTransactor(pool)
	c := f.ctrl
	svc := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22},
		faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), svclc.NewGate(tenders)),
		faulty[portdoc.Store](f, "Store", documentsmocks.NewMockStore(c), pgdoc.NewStore(pool)),
		faulty[port.ObjectStore](f, "Objects", mocks.NewMockObjectStore(c), port.ObjectStore(objects)),
		faulty[port.ProfileSource](f, "Profiles", mocks.NewMockProfileSource(c), port.ProfileSource(fixedProfile{testProfile(t)})),
		faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(c), pgevidence.NewLog()),
		faulty[port.Outbox](f, "Outbox", mocks.NewMockOutbox(c), postgres.NewOutbox()),
		write.NewRunner(tx, pgidem.NewStore()))
	return svc, tenders, objects
}

func TestDocumentRecordingFailsWholeOnAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	svc, tenders, objects := faultyDocuments(t, f)
	keys := fixedKeys{key: []byte("0123456789abcdef0123456789abcdef")}
	svc.WithKeys(faulty[port.KeyService](f, "Keys", mocks.NewMockKeyService(f.ctrl), port.KeyService(keys)))
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	_, _, err = tenders.Accept(ctx, id, &write.Key{Value: "a", Fingerprint: "a"}, d.ID, nil)
	require.NoError(t, err)

	boq := []byte("bill of quantities")
	slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("boq.pdf", boq)}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), boq)
	first, _, err := svc.Record(ctx, id, &write.Key{Value: "r0", Fingerprint: "r0"}, d.ID,
		[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("boq.pdf", boq)}})
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET wrapped_data_key = 'vault:v3:wrapped', data_key_version = 3,
		encrypted_at = now(), object_version_id = 'v1' WHERE id = $1`, first[0].ID)
	require.NoError(t, err)

	sealed, err := domainenvelope.SealAll(keys.key, boq)
	require.NoError(t, err)
	objects.put(first[0].ObjectKey, sealed)

	revised := []byte("bill of quantities, revised")
	files := []documents.Upload{upload("boq-v2.pdf", revised), upload("copy.pdf", boq)}
	var slotsNext []documents.Slot
	failed := failEveryDependency(t, f, id.TenantID, func(int) error {
		var err error
		slotsNext, err = svc.UploadURLs(ctx, id, d.ID, files, false)
		return err
	})
	assert.Contains(t, failed, "Objects.PresignPut")
	assert.Contains(t, failed, "Store.LiveOriginal")
	require.NotNil(t, slotsNext[1].DuplicateOfID)
	objects.put(documents.StagingKey(id.TenantID, slotsNext[0].UploadID), revised)
	objects.put(documents.StagingKey(id.TenantID, slotsNext[1].UploadID), boq)

	f.spare("Objects.Delete")
	failed = failEveryDependency(t, f, id.TenantID, func(attempt int) error {
		_, _, err := svc.Record(ctx, id, &write.Key{Value: fmt.Sprintf("r-%d", attempt), Fingerprint: "r"}, d.ID, []documents.Recording{
			{UploadID: slotsNext[0].UploadID, Upload: files[0], ReplacesDocumentID: &first[0].DocumentID},
			{UploadID: slotsNext[1].UploadID, Upload: files[1]},
		})
		return err
	})
	for _, call := range []string{"Profiles.Latest", "Objects.Head", "Tenders.Lock", "Store.NextVersionNo", "Store.LiveOriginal",
		"Store.Insert", "Evidence.Append", "Tenders.WorkingDepartments", "Outbox.Enqueue"} {
		assert.Contains(t, failed, call)
	}
	assert.Contains(t, outboxTypes(t, d.ID.String()), "TenderAddendumReceived", "the run no failure reached announced the replacement")
	assert.Contains(t, outboxTypes(t, d.ID.String()), "TenderDocumentVersionReceived", "a duplicate of encrypted bytes is announced for ingestion")

	failed = failEveryDependency(t, f, id.TenantID, func(int) error {
		_, err := svc.List(ctx, id, d.ID, portdoc.ListFilter{View: documents.ViewCurrent, Limit: 10})
		return err
	})
	assert.Contains(t, failed, "Store.List")
	failed = failEveryDependency(t, f, id.TenantID, func(int) error {
		_, err := svc.Versions(ctx, id, d.ID, first[0].DocumentID, nil, 10)
		return err
	})
	assert.Contains(t, failed, "Store.Versions")
	failed = failEveryDependency(t, f, id.TenantID, func(int) error {
		_, body, err := svc.Content(ctx, id, d.ID, first[0].DocumentID, first[0].ID)
		if err == nil {
			defer func() { _ = body.Close() }()
			plain, rerr := io.ReadAll(body)
			require.NoError(t, rerr)
			assert.Equal(t, boq, plain)
		}
		return err
	})
	assert.Contains(t, failed, "Keys.UnwrapDataKey")
	assert.Contains(t, failed, "Objects.Get")

	page, err := svc.List(ctx, id, d.ID, portdoc.ListFilter{View: documents.ViewCurrent, Limit: 10})
	require.NoError(t, err)
	var duplicate *documents.Version
	for i := range page.Items {
		if page.Items[i].DuplicateOfID != nil {
			duplicate = &page.Items[i]
		}
	}
	require.NotNil(t, duplicate, "the copy of the encrypted bytes is a duplicate")
	_, body, err := svc.Content(ctx, id, d.ID, duplicate.DocumentID, duplicate.ID)
	require.NoError(t, err)
	defer func() { _ = body.Close() }()
	plain, err := io.ReadAll(body)
	require.NoError(t, err)
	assert.Equal(t, boq, plain, "a duplicate of encrypted bytes is opened with its original's data key")
}

type failingHooks struct{ err error }

func (h failingHooks) CheckRequiredDocuments(context.Context, identity.Identity, uuid.UUID) error {
	return h.err
}

func (h failingHooks) RemovalNotice(context.Context, identity.Identity, uuid.UUID, bool, uuid.UUID) (portdoc.SourceRecipients, error) {
	return nil, h.err
}

func (h failingHooks) SourceRemoved(context.Context, identity.Identity, uuid.UUID, uuid.UUID, string, portdoc.SourceRecipients) error {
	return h.err
}

func TestDocumentRefusalsAndReads(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	record := func(key, name string, b []byte, replaces *uuid.UUID) documents.Version {
		slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload(name, b)}, false)
		require.NoError(t, err)
		objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), b)
		got, _, err := svc.Record(ctx, id, &write.Key{Value: key, Fingerprint: key}, d.ID,
			[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload(name, b), ReplacesDocumentID: replaces}})
		require.NoError(t, err)
		return got[0]
	}
	one := record("r1", "one.pdf", []byte("one"), nil)
	oneV2 := record("r2", "one-v2.pdf", []byte("one, revised"), &one.DocumentID)
	two := record("r3", "two.pdf", []byte("two"), nil)

	tooMany := make([]documents.Upload, documents.MaxBatch+1)
	_, err = svc.UploadURLs(ctx, id, d.ID, tooMany, false)
	assert.Equal(t, "UPLOAD_BATCH_TOO_LARGE", codeName(t, err), "a batch is at most MaxBatch files (§7.2.1 step 3)")
	_, _, err = svc.Record(ctx, id, &write.Key{Value: "many", Fingerprint: "m"}, d.ID, make([]documents.Recording, documents.MaxBatch+1))
	assert.Equal(t, "UPLOAD_BATCH_TOO_LARGE", codeName(t, err))
	big := documents.Upload{ClientFileID: "big", Name: "big.pdf", SizeBytes: 1<<22 + 1, SHA256: upload("x", []byte("x")).SHA256}
	_, err = svc.UploadURLs(ctx, id, d.ID, []documents.Upload{big}, true)
	assert.Equal(t, "ARCHIVE_TOO_LARGE", codeName(t, err), "an archive has its own size limit")
	big.SizeBytes = 1<<20 + 1
	_, err = svc.UploadURLs(ctx, id, d.ID, []documents.Upload{big}, false)
	assert.Equal(t, "UPLOAD_TOO_LARGE", codeName(t, err))

	missing := uuid.New()
	slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("three.pdf", []byte("three"))}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), []byte("three"))
	three := []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("three.pdf", []byte("three"))}}
	before := tenantRows(t, id.TenantID)
	replacing := []documents.Recording{{UploadID: slots[0].UploadID, Upload: three[0].Upload, ReplacesDocumentID: &missing}}
	_, _, err = svc.Record(ctx, id, &write.Key{Value: "rep", Fingerprint: "rep"}, d.ID, replacing)
	assert.Equal(t, "REPLACED_DOCUMENT_NOT_FOUND", codeName(t, err))
	assert.Equal(t, before, tenantRows(t, id.TenantID), "a refused recording writes nothing")

	hookErr := errors.New("required documents check failed")
	svc.WithAuthoring(failingHooks{err: hookErr})
	_, _, err = svc.Record(ctx, id, &write.Key{Value: "hook", Fingerprint: "h"}, d.ID, three)
	assert.ErrorIs(t, err, hookErr, "the Authoring check runs in the recording transaction (§7.2.20)")
	assert.Equal(t, before, tenantRows(t, id.TenantID), "and its refusal rolls the version back")
	svc.WithAuthoring(nil)

	page, err := svc.List(ctx, id, d.ID, portdoc.ListFilter{View: documents.ViewCurrent, Limit: 1})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.NotNil(t, page.Next, "a page with more rows names its last row as the cursor")
	assert.Equal(t, page.Items[0].ID, page.Next.ID)
	versions, err := svc.Versions(ctx, id, d.ID, one.DocumentID, nil, 1)
	require.NoError(t, err)
	require.NotNil(t, versions.Next)
	assert.Equal(t, 1, len(versions.Items))
	after := versions.Next.VersionNo
	rest, err := svc.Versions(ctx, id, d.ID, one.DocumentID, &after, 1)
	require.NoError(t, err)
	assert.Nil(t, rest.Next)
	_, err = svc.Versions(ctx, id, d.ID, missing, nil, 10)
	assert.Equal(t, "DOCUMENT_NOT_FOUND", codeName(t, err))

	_, _, err = svc.Content(ctx, id, d.ID, one.DocumentID, missing)
	assert.Equal(t, "DOCUMENT_VERSION_NOT_FOUND", codeName(t, err))
	_, _, err = svc.Content(ctx, id, d.ID, two.DocumentID, one.ID)
	assert.Equal(t, "DOCUMENT_VERSION_NOT_FOUND", codeName(t, err), "a version of another Document is not found")

	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() + interval '1 day'
		WHERE id = $1`, oneV2.ID)
	require.NoError(t, err)
	reader := identity.Identity{TenantID: id.TenantID, UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}}
	_, _, err = svc.Content(ctx, reader, d.ID, oneV2.DocumentID, oneV2.ID)
	assert.Equal(t, "DOCUMENT_VERSION_NOT_FOUND", codeName(t, err), "only a Tender Admin reads a deleted version")
	_, body, err := svc.Content(ctx, id, d.ID, oneV2.DocumentID, oneV2.ID)
	require.NoError(t, err)
	require.NoError(t, body.Close())

	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, oneV2.ID)
	require.NoError(t, err)
	_, _, err = svc.Content(ctx, id, d.ID, oneV2.DocumentID, oneV2.ID)
	assert.Equal(t, "DOCUMENT_PURGED", codeName(t, err))
}

// eachCall runs body for call 1, 2, ... each in its own subtest, so that the connections a fixture opens close before
// the next one starts. It stops when body reports that no failure was reached.
func eachCall(t *testing.T, limit int, body func(t *testing.T, call int) (reached bool)) {
	t.Helper()
	for call := 1; call <= limit; call++ {
		reached := false
		t.Run(fmt.Sprintf("call-%d", call), func(t *testing.T) { reached = body(t, call) })
		if !reached {
			return
		}
	}
	require.Fail(t, "the operation made more dependency calls than the limit")
}

func TestDocumentRecordingOnAClosedTender(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	create := func(key string) uuid.UUID {
		d, _, err := tenders.Create(ctx, id, &write.Key{Value: key, Fingerprint: key}, lifecycle.NewTender{Title: "Bridge works"})
		require.NoError(t, err)
		return d.ID
	}
	closed := create("closed")
	closeTender(t, closed)
	_, err := svc.UploadURLs(ctx, id, closed, []documents.Upload{upload("a.pdf", []byte("a"))}, false)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed Tender takes no upload (§7.2.1)")

	// A Tender that closes between the check and the lock refuses the recording and keeps nothing.
	tender := create("racing")
	body := []byte("late sheet")
	slots, err := svc.UploadURLs(ctx, id, tender, []documents.Upload{upload("late.pdf", body)}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)
	hook := &lockHook{TenderAccess: svclc.NewGate(tenders), before: func() { closeTender(t, tender) }}
	pool := tenantPool(t, postgres.RoleApp)
	racing := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, hook, pgdoc.NewStore(pool), objects,
		fixedProfile{testProfile(t)}, pgevidence.NewLog(), postgres.NewOutbox(), write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()))
	_, _, err = racing.Record(ctx, id, &write.Key{Value: "late", Fingerprint: "late"}, tender,
		[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("late.pdf", body)}})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
	assert.Equal(t, 1, hook.locks)
	var versions int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM document_version WHERE tender_id = $1`, tender).Scan(&versions))
	assert.Zero(t, versions, "no version is recorded")

	big := upload("big.pdf", []byte("x"))
	big.SizeBytes = 1<<20 + 1
	_, _, err = svc.Record(ctx, id, &write.Key{Value: "big", Fingerprint: "big"}, create("sizing"),
		[]documents.Recording{{UploadID: uuid.New(), Upload: big}})
	assert.Equal(t, "UPLOAD_TOO_LARGE", codeName(t, err), "the declared size is checked again at the recording")
}

func TestDocumentRecordingKeepsAnotherTendersVersionHidden(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	own, _, err := tenders.Create(ctx, id, &write.Key{Value: "own", Fingerprint: "own"}, lifecycle.NewTender{Title: "Own"})
	require.NoError(t, err)
	other, _, err := tenders.Create(ctx, id, &write.Key{Value: "other", Fingerprint: "other"}, lifecycle.NewTender{Title: "Other"})
	require.NoError(t, err)
	body := []byte("bill of quantities")
	slots, err := svc.UploadURLs(ctx, id, other.ID, []documents.Upload{upload("boq.pdf", body)}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)
	item := []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("boq.pdf", body)}}
	_, _, err = svc.Record(ctx, id, &write.Key{Value: "r1", Fingerprint: "r1"}, other.ID, item)
	require.NoError(t, err)

	_, _, err = svc.Record(ctx, id, &write.Key{Value: "r2", Fingerprint: "r2"}, own.ID, item)
	assert.Equal(t, "UPLOAD_NOT_FOUND", codeName(t, err), "an upload id that made a version of another Tender answers as unknown")
}

func TestDocumentRecordingReplaysAfterTheTenderCloses(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	body := []byte("sheet")
	slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("a.pdf", body)}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)
	items := []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("a.pdf", body)}}
	key := &write.Key{Value: "r", Fingerprint: "r"}
	first, replayed, err := svc.Record(ctx, id, key, d.ID, items)
	require.NoError(t, err)
	require.False(t, replayed)

	closeTender(t, d.ID)
	again, replayed, err := svc.Record(ctx, id, key, d.ID, items)
	require.NoError(t, err, "a repeated key replays its first answer before the closed check (§10.3 rule 4)")
	assert.True(t, replayed)
	require.Len(t, again, 1)
	assert.Equal(t, first[0].ID, again[0].ID)
}

func TestDocumentRecordingReplayReadsTheStoredVersions(t *testing.T) {
	f := newArmedFaults(t)
	replay := func(t *testing.T) func() error {
		svc, tenders, objects := faultyDocuments(t, f)
		id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
		ctx := asTenant(id.TenantID)
		d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
		require.NoError(t, err)
		body := []byte("sheet")
		slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("a.pdf", body)}, false)
		require.NoError(t, err)
		objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)
		items := []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("a.pdf", body)}}
		key := &write.Key{Value: "r", Fingerprint: "r"}
		_, replayed, err := svc.Record(ctx, id, key, d.ID, items)
		require.NoError(t, err)
		require.False(t, replayed)
		return func() error {
			_, replayed, err := svc.Record(ctx, id, key, d.ID, items)
			assert.True(t, replayed || err != nil)
			return err
		}
	}
	name, err := failCall(t, f, 0, 1, replay)
	assert.Equal(t, "Store.Get", name, "a replay reads the stored versions last")
	assert.ErrorIs(t, err, f.err)
}

func TestDocumentRecordingRunsTheStageTriggerCheck(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	svc.WithStageTriggers(stageTriggers(t))
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	create := func(key string) uuid.UUID {
		d, _, err := tenders.Create(ctx, id, &write.Key{Value: key, Fingerprint: key}, lifecycle.NewTender{Title: "Bridge works"})
		require.NoError(t, err)
		return d.ID
	}
	live, received := create("live"), create("received")
	startedTender(t, live)
	record := func(tender uuid.UUID, key, name string, role *string) (documents.Version, []documents.Recording) {
		t.Helper()
		body := []byte(name)
		slots, err := svc.UploadURLs(ctx, id, tender, []documents.Upload{upload(name, body)}, false)
		require.NoError(t, err)
		objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)
		items := []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload(name, body), Role: role}}
		got, _, err := svc.Record(ctx, id, &write.Key{Value: key, Fingerprint: key}, tender, items)
		require.NoError(t, err)
		return got[0], items
	}
	drawings := "drawings"

	v, items := record(live, "r1", "dwg.pdf", &drawings)
	record(live, "r2", "note.pdf", nil)
	want := []triggerNotice{{"bid_no_bid", "document_role", v.ID.String()}, {"bid_preparation", "document_role", v.ID.String()}}
	assert.Equal(t, want, triggerNotices(t, live), "a version whose role a stage type names as its trigger tells the Tender Admin (§7.1.34), a role no type names does not")

	_, replayed, err := svc.Record(ctx, id, &write.Key{Value: "r1", Fingerprint: "r1"}, live, items)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, want, triggerNotices(t, live), "a replay checks nothing again")

	record(received, "r3", "dwg2.pdf", &drawings)
	assert.Empty(t, triggerNotices(t, received), "a Tender that is Received gets no notice (§7.1.34 step 5)")
}

func TestUploadURLsAreLimitedPerUserAndPerTenant(t *testing.T) {
	svc, tenders, _ := documentsService(t)
	svc.WithLimiter(ratelimit.New(&memCounter{n: map[string]int64{}}), ratelimit.Limit{PerUser: 2, PerTenant: 3})
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	ended, _, err := tenders.Create(ctx, id, &write.Key{Value: "e", Fingerprint: "e"}, lifecycle.NewTender{Title: "Closed works"})
	require.NoError(t, err)
	closeTender(t, ended.ID)
	files := []documents.Upload{upload("a.pdf", []byte("a"))}

	big := upload("big.pdf", []byte("b"))
	big.SizeBytes = 1<<20 + 1
	_, err = svc.UploadURLs(ctx, id, d.ID, []documents.Upload{big}, false)
	assert.Equal(t, "UPLOAD_TOO_LARGE", codeName(t, err))
	_, err = svc.UploadURLs(ctx, id, ended.ID, files, false)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))

	_, err = svc.UploadURLs(ctx, id, d.ID, files, false)
	require.NoError(t, err, "a refusal of steps 2 and 3 counts nothing against the limiter")
	_, err = svc.UploadURLs(ctx, id, d.ID, files, true)
	require.NoError(t, err, "the archive route shares the limiter")
	_, err = svc.UploadURLs(ctx, id, d.ID, files, false)
	assert.Equal(t, "RATE_LIMITED", codeName(t, err), "a third call of the user in the window is refused (§7.2.1 step 4)")

	other := id
	other.UserID = uuid.New()
	_, err = svc.UploadURLs(ctx, other, d.ID, files, false)
	require.NoError(t, err, "another user has a window of their own")
	_, err = svc.UploadURLs(ctx, other, d.ID, files, false)
	assert.Equal(t, "RATE_LIMITED", codeName(t, err), "the tenant's window is full")
}
