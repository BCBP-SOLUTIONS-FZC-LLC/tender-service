//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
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
