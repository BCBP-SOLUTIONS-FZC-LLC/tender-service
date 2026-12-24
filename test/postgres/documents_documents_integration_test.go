//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	documentshttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/objectstore"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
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
	mu       sync.Mutex
	objects  map[string][]byte
	uploads  map[string]map[int32][]byte
	metadata map[string]map[string]string // by upload id, then by the key it completed into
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
	return port.ObjectInfo{Size: int64(len(b)), SHA256: base64.StdEncoding.EncodeToString(sum[:]), VersionID: "v1", Metadata: m.metadata[key]}, nil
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

func (m *memObjects) DeleteStaged(ctx context.Context, key string) error {
	return m.Delete(ctx, key, "")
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
	return documentsServiceUpTo(t, 1<<20)
}

func documentsServiceUpTo(t *testing.T, documentMaxBytes int64) (*svcdoc.Documents, *svclc.Tenders, *memObjects) {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	tenders := tenderService(t)
	objects := &memObjects{objects: map[string][]byte{}}
	tx := postgres.NewTransactor(pool)
	svc := svcdoc.New(svcdoc.Config{DocumentMaxBytes: documentMaxBytes, ArchiveMaxBytes: 1 << 22}, svclc.NewGate(tenders),
		pgdoc.NewStore(pool), objects, fixedProfile{testProfile(t)}, pgevidence.NewLog(), postgres.NewOutbox(), write.NewRunner(tx, pgidem.NewStore()))
	return svc, tenders, objects
}

// scanClean stores the clean verdict of every file of the tenant that waits for one, as the scan would (§7.2.22), with
// the storage version memObjects reports for every object.
func scanClean(t *testing.T, tenant uuid.UUID) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET scan_state = 'clean', scan_completed_at = now(),
		scan_object_version_id = 'v1' WHERE tenant_id = $1 AND scan_state = 'pending'`, tenant)
	require.NoError(t, err)
}

func upload(name string, b []byte) documents.Upload {
	sum := sha256.Sum256(b)
	return documents.Upload{ClientFileID: name, Name: name, SizeBytes: int64(len(b)), MediaType: "application/pdf", SHA256: hex.EncodeToString(sum[:])}
}

// replacedAfterReceived records a document of a new Tender, accepts it, makes a department work on it and records a
// replacement, which announces a possible addendum. The Tender is restricted first when restrict is set.
func replacedAfterReceived(t *testing.T, id identity.Identity, acl portlc.SystemGrantList, restrict bool) (uuid.UUID, uuid.UUID) {
	t.Helper()
	svc, tenders, objects := documentsService(t)
	tenders.WithGrantList(acl)
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	record := func(key, name string, body []byte, replaces *uuid.UUID) []documents.Version {
		slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload(name, body)}, false)
		require.NoError(t, err)
		objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)
		got, _, err := svc.Record(ctx, id, &write.Key{Value: key, Fingerprint: key}, d.ID,
			[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload(name, body), ReplacesDocumentID: replaces}})
		require.NoError(t, err)
		return got
	}
	first := record("r1", "boq.pdf", []byte("bill of quantities"), nil)
	_, _, err = tenders.Accept(ctx, id, &write.Key{Value: "a", Fingerprint: "a"}, d.ID, nil)
	require.NoError(t, err)
	department := workingDepartment(t, id.TenantID, d.ID)
	if restrict {
		_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, d.ID)
		require.NoError(t, err)
	}
	record("r2", "boq-v2.pdf", []byte("bill of quantities, revised"), &first[0].DocumentID)
	return d.ID, department
}

func newRecorder() identity.Identity {
	return identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
}

func TestAddendumEventNamesItsRecipients(t *testing.T) {
	t.Run("an ordinary Tender names its working departments and keeps the affected departments", func(t *testing.T) {
		tender, department := replacedAfterReceived(t, newRecorder(), &fakeACL{}, false)
		assert.Equal(t, []string{"department:" + department.String()}, recipientsOf(t, tender, "TenderAddendumReceived"))
		var affected string
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload->'data'->>'affected_department_ids' FROM outbox_events
			WHERE ordering_key = $1 AND event_type = 'TenderAddendumReceived'`, tender.String()).Scan(&affected))
		assert.JSONEq(t, `["`+department.String()+`"]`, affected)
	})
	t.Run("a restricted Tender names its grant holders but not the person who recorded", func(t *testing.T) {
		recorder, holder := newRecorder(), uuid.New()
		acl := &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{
			holder:          {UserID: holder, Level: access.LevelView},
			recorder.UserID: {UserID: recorder.UserID, Level: access.LevelEdit},
		}}
		tender, _ := replacedAfterReceived(t, recorder, acl, true)
		assert.Equal(t, []string{"user:" + holder.String()}, recipientsOf(t, tender, "TenderAddendumReceived"))
	})
	t.Run("a grant list that cannot be read leaves no one named, and the version is recorded", func(t *testing.T) {
		acl := &fakeACL{listErr: errors.New("tender ACL service down")}
		tender, _ := replacedAfterReceived(t, newRecorder(), acl, true)
		assert.Equal(t, []string{}, recipientsOf(t, tender, "TenderAddendumReceived"))
	})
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

	_, _, err = svc.Content(ctx, id, tid, second[1].DocumentID, second[1].ID)
	assert.Equal(t, "DOCUMENT_SCAN_PENDING", codeName(t, err), "nothing is served from the staging area")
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
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET scan_state = 'clean', scan_completed_at = now(), wrapped_data_key = 'vault:v3:wrapped', data_key_version = 3,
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

func (m *memObjects) StartUpload(_ context.Context, _ string, metadata map[string]string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := uuid.NewString()
	if m.uploads == nil {
		m.uploads = map[string]map[int32][]byte{}
	}
	if m.metadata == nil {
		m.metadata = map[string]map[string]string{}
	}
	m.uploads[id], m.metadata[id] = map[int32][]byte{}, metadata
	return id, nil
}

func (m *memObjects) ListParts(_ context.Context, _, uploadID string) ([]port.UploadedPart, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	parts, ok := m.uploads[uploadID]
	if !ok {
		return nil, port.ErrObjectMissing
	}
	out := make([]port.UploadedPart, 0, len(parts))
	for n := int32(1); n <= int32(len(parts)); n++ {
		sum := sha256.Sum256(parts[n])
		out = append(out, port.UploadedPart{Number: n, SHA256: base64.StdEncoding.EncodeToString(sum[:])})
	}
	return out, nil
}

func (m *memObjects) UploadPart(_ context.Context, _, uploadID string, part int32, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uploads[uploadID] == nil {
		return port.ErrObjectMissing // an aborted upload takes no part, as in S3
	}
	m.uploads[uploadID][part] = append([]byte(nil), body...)
	return nil
}

func (m *memObjects) AbortUpload(_ context.Context, _, uploadID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.uploads, uploadID)
	return nil
}

func (m *memObjects) CompleteUpload(_ context.Context, key, uploadID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uploads[uploadID] == nil {
		return "", port.ErrObjectMissing
	}
	var all []byte
	for i := int32(1); i <= int32(len(m.uploads[uploadID])); i++ {
		all = append(all, m.uploads[uploadID][i]...)
	}
	m.objects[key], m.metadata[key] = all, m.metadata[uploadID]
	delete(m.uploads, uploadID)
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
	keys := newKeyBook(t)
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
	sealed, wrapped, keyVersion := keys.issue(t, first[0].ID, boq)
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET scan_state = 'clean', scan_completed_at = now(), wrapped_data_key = $2, data_key_version = $3,
		encrypted_at = now(), object_version_id = 'v1' WHERE id = $1`, first[0].ID, wrapped, keyVersion)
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

	f.spare("Objects.DeleteStaged")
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

func (h failingHooks) PrepareRequiredDocuments(context.Context, uuid.UUID, *string) (profile.RequiredDocumentsInput, error) {
	return profile.RequiredDocumentsInput{}, h.err
}

func (h failingHooks) CheckRequiredDocuments(context.Context, identity.Identity, uuid.UUID, profile.RequiredDocumentsInput) error {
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
	_, _, err = svc.Content(ctx, id, d.ID, oneV2.DocumentID, oneV2.ID)
	assert.Equal(t, "DOCUMENT_SCAN_PENDING", codeName(t, err), "a deleted version is still closed until its scan is clean")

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

func TestDocumentRecordingRepeatedByACallerWhoLostAccess_AnswersTheTenderAsAbsent(t *testing.T) {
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
	_, _, err = svc.Record(ctx, id, key, d.ID, items)
	require.NoError(t, err)

	lost := id
	lost.Roles = nil
	got, _, err := svc.Record(ctx, lost, key, d.ID, items)

	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))
	assert.Empty(t, got, "no stored version is answered")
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

func TestDocumentRecordingARepeatedUploadIdReturnsTheExistingVersion(t *testing.T) {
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
	first, _, err := svc.Record(ctx, id, &write.Key{Value: "r1", Fingerprint: "r1"}, d.ID, items)
	require.NoError(t, err)
	received := count(entryTypes(t, d.ID), documents.EntryReceived)
	events := outboxTypes(t, d.ID.String())
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)

	again, replayed, err := svc.Record(ctx, id, &write.Key{Value: "r2", Fingerprint: "r2"}, d.ID, items)

	require.NoError(t, err)
	assert.ElementsMatch(t, events, outboxTypes(t, d.ID.String()), "nothing is announced twice")
	assert.False(t, replayed, "a new key is no replay")
	require.Len(t, again, 1)
	assert.Equal(t, first[0].ID, again[0].ID)
	assert.Nil(t, again[0].DuplicateOfID, "a version is never linked to itself")
	assert.Equal(t, received, count(entryTypes(t, d.ID), documents.EntryReceived), "nothing is recorded twice")
	assert.Zero(t, count(entryTypes(t, d.ID), documents.EntryDuplicate))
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

// documentsPresignObjects records the checksum of each presign, and fails the presign when err is set.
type documentsPresignObjects struct {
	port.ObjectStore
	mu        sync.Mutex
	err       error
	checksums []string
}

func (o *documentsPresignObjects) PresignPut(ctx context.Context, key, sha256Base64 string, size int64, ttl time.Duration) (port.PresignedPut, error) {
	o.mu.Lock()
	o.checksums = append(o.checksums, sha256Base64)
	o.mu.Unlock()
	if o.err != nil {
		return port.PresignedPut{}, o.err
	}
	return o.ObjectStore.PresignPut(ctx, key, sha256Base64, size, ttl)
}

// documentsLiveOriginalFails fails the duplicate lookup of an upload slot.
type documentsLiveOriginalFails struct {
	portdoc.Store
	err error
}

func (s documentsLiveOriginalFails) LiveOriginal(context.Context, uuid.UUID, uuid.UUID, string) (documents.Version, error) {
	return documents.Version{}, s.err
}

// documentsUploadAPI serves the upload route over the gate, store and bucket given, with the limiter when one is given.
func documentsUploadAPI(t *testing.T, tenders portlc.TenderAccess, store portdoc.Store, objects port.ObjectStore, limiter *ratelimit.Limiter) *httpAPI {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	if lookup, ok := store.(documentsLiveOriginalFails); ok {
		lookup.Store = pgdoc.NewStore(pool)
		store = lookup
	} else if store == nil {
		store = pgdoc.NewStore(pool)
	}
	svc := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, tenders, store, objects, fixedProfile{testProfile(t)},
		pgevidence.NewLog(), postgres.NewOutbox(), write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()))
	if limiter != nil {
		svc.WithLimiter(limiter, ratelimit.Limit{PerUser: 1000, PerTenant: 1000})
	}
	return newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Documents: svc}))
}

func documentsBase64Of(t *testing.T, hexSum string) string {
	t.Helper()
	raw, err := hex.DecodeString(hexSum)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(raw)
}

func TestDocumentRoutesUploadURLsMintOneSlotPerFile(t *testing.T) {
	same := []byte("the same bytes")
	cases := []struct {
		name  string
		files func(e *docsHTTP) []any
	}{
		{name: "twenty files, the batch limit", files: func(e *docsHTTP) []any {
			files := make([]any, documents.MaxBatch)
			for i := range files {
				files[i] = e.fileBody(fmt.Sprintf("file-%02d.pdf", i), []byte(fmt.Sprintf("content %02d", i)))
			}
			return files
		}},
		{name: "the same bytes twice in one request", files: func(e *docsHTTP) []any {
			return []any{e.fileBody("first.pdf", same), e.fileBody("second.pdf", same)}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			objects := &documentsPresignObjects{ObjectStore: e.objects}
			api := documentsUploadAPI(t, svclc.NewGate(e.tenders), nil, objects, nil)
			files := tc.files(e)

			slots := api.do(e.id, http.MethodPost, e.path("documents", "upload-urls"), map[string]any{"files": files}).
				ok(t, http.StatusOK).JSON(t)["slots"].([]any)
			require.Len(t, slots, len(files))
			require.Len(t, objects.checksums, len(files))
			uploadIDs := map[string]bool{}
			for i, s := range slots {
				slot := s.(map[string]any)
				assert.Equal(t, files[i].(map[string]any)["client_file_id"], slot["client_file_id"], "slots follow the request order")
				uploadIDs[slot["upload_id"].(string)] = true
				assert.Nil(t, slot["duplicate_of_version_id"], "no recorded original of these bytes")
				assert.Equal(t, documentsBase64Of(t, files[i].(map[string]any)["sha256"].(string)), objects.checksums[i],
					"the presign declares the base64 form of the hex SHA-256")
			}
			assert.Len(t, uploadIDs, len(files), "every slot has an upload id of its own")
		})
	}
}

func TestDocumentRoutesUploadURLsRepeatedBodyMintsNewSlotsAndCountsEachCall(t *testing.T) {
	e := newDocsHTTP(t)
	counter := &memCounter{n: map[string]int64{}}
	api := documentsUploadAPI(t, svclc.NewGate(e.tenders), nil, e.objects, ratelimit.New(counter))
	body := map[string]any{"files": []any{e.fileBody("boq.pdf", []byte("bill of quantities"))}}
	key := uuid.NewString()

	seen := map[string]bool{}
	for range 2 {
		slots := api.do(e.id, http.MethodPost, e.path("documents", "upload-urls"), body, "Idempotency-Key", key).
			ok(t, http.StatusOK).JSON(t)["slots"].([]any)
		seen[slots[0].(map[string]any)["upload_id"].(string)] = true
	}
	assert.Len(t, seen, 2, "a repeat is not replayed: each call mints a new upload id")

	counter.mu.Lock()
	defer counter.mu.Unlock()
	user, tenant := int64(0), int64(0)
	for k, n := range counter.n {
		switch {
		case strings.Contains(k, e.id.TenantID.String()) && strings.HasSuffix(k, ":"+e.id.UserID.String()):
			user += n
		case strings.Contains(k, e.id.TenantID.String()) && strings.HasSuffix(k, ":tenant"):
			tenant += n
		}
	}
	assert.Equal(t, int64(2), user, "each call counts against the user's window")
	assert.Equal(t, int64(2), tenant, "each call counts against the tenant's window")
}

func TestDocumentRoutesUploadURLsRefusals(t *testing.T) {
	restricted := func(t *testing.T, e *docsHTTP, check func(grants *mocks.MockGrants)) portlc.TenderAccess {
		t.Helper()
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
		require.NoError(t, err)
		ctrl := gomock.NewController(t)
		grants := mocks.NewMockGrants(ctrl)
		check(grants)
		pool := tenantPool(t, postgres.RoleApp)
		store := pglc.NewStore(pool)
		return svclc.NewGate(svclc.NewTenders(svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store), store, pgevidence.NewLog(),
			postgres.NewOutbox(), write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), openCrypto{}))
	}
	unreachableStore := objectstore.New(s3.New(s3.Options{
		Region: "ap-south-1", BaseEndpoint: aws.String("http://127.0.0.1:1"), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return aws.Credentials{}, errors.New("no credentials") }),
	}), objectstore.Config{DocumentBucket: "documents"})
	cases := []struct {
		name   string
		wire   func(t *testing.T, e *docsHTTP) (portlc.TenderAccess, portdoc.Store, port.ObjectStore)
		status int
		code   string
	}{
		{name: "caller below edit level on a restricted Tender", wire: func(t *testing.T, e *docsHTTP) (portlc.TenderAccess, portdoc.Store, port.ObjectStore) {
			return restricted(t, e, func(g *mocks.MockGrants) {
				g.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, false).Return(access.Grant{Level: access.LevelView}, nil).Times(1)
			}), nil, e.objects
		}, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "access check peer is down on a restricted Tender", wire: func(t *testing.T, e *docsHTTP) (portlc.TenderAccess, portdoc.Store, port.ObjectStore) {
			return restricted(t, e, func(g *mocks.MockGrants) {
				g.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, false).
					Return(access.Grant{}, errcode.New(errcode.TenderACLUnavailable, "")).Times(1)
			}), nil, e.objects
		}, status: http.StatusServiceUnavailable, code: "TENDER_ACL_UNAVAILABLE"},
		{name: "object store cannot presign", wire: func(_ *testing.T, e *docsHTTP) (portlc.TenderAccess, portdoc.Store, port.ObjectStore) {
			return svclc.NewGate(e.tenders), nil, unreachableStore
		}, status: http.StatusServiceUnavailable, code: "OBJECT_STORE_UNAVAILABLE"},
		{name: "duplicate lookup fails in the database", wire: func(_ *testing.T, e *docsHTTP) (portlc.TenderAccess, portdoc.Store, port.ObjectStore) {
			return svclc.NewGate(e.tenders), documentsLiveOriginalFails{err: errors.New("connection reset by peer")}, e.objects
		}, status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			tenders, store, objects := portlc.TenderAccess(svclc.NewGate(e.tenders)), portdoc.Store(nil), port.ObjectStore(e.objects)
			if tc.wire != nil {
				tenders, store, objects = tc.wire(t, e)
			}
			api := documentsUploadAPI(t, tenders, store, objects, nil)

			got := api.do(e.id, http.MethodPost, e.path("documents", "upload-urls"),
				map[string]any{"files": []any{e.fileBody("boq.pdf", []byte("bill of quantities"))}})
			got.refused(t, tc.status, tc.code)
			assert.NotContains(t, got.JSON(t), "slots", "a refusal mints no slot")
		})
	}
}

func TestDocumentRoutesArchiveUploadURLsBoundaries(t *testing.T) {
	const archiveMax = int64(1 << 22)
	odd := "ünï/ ..\\ \"x\" <script>" + strings.Repeat("9", 300)
	cases := []struct {
		name     string
		change   map[string]any
		status   int
		code     string
		clientID any
	}{
		{name: "name of exactly 500 characters", change: map[string]any{"name": strings.Repeat("n", 496) + ".zip"}, status: http.StatusOK},
		{name: "size equal to the archive maximum", change: map[string]any{"size_bytes": archiveMax}, status: http.StatusOK},
		{name: "size one byte over the archive maximum", change: map[string]any{"size_bytes": archiveMax + 1}, status: http.StatusRequestEntityTooLarge,
			code: "ARCHIVE_TOO_LARGE"},
		{name: "client file id of any length and content is echoed", change: map[string]any{"client_file_id": odd}, status: http.StatusOK, clientID: odd},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			api := documentsUploadAPI(t, svclc.NewGate(e.tenders), nil, e.objects, nil)
			body := e.fileBody("bundle.zip", []byte("zip bytes"))
			delete(body, "client_file_id")
			for k, v := range tc.change {
				body[k] = v
			}

			got := api.do(e.id, http.MethodPost, e.path("documents", "archive-upload-urls"), body)
			if tc.code != "" {
				got.refused(t, tc.status, tc.code)
				assert.NotContains(t, got.JSON(t), "slots", "a refusal mints no slot")
				return
			}
			slots := got.ok(t, tc.status).JSON(t)["slots"].([]any)
			require.Len(t, slots, 1)
			slot := slots[0].(map[string]any)
			assert.NotEmpty(t, slot["upload_id"])
			if tc.clientID != nil {
				assert.Equal(t, tc.clientID, slot["client_file_id"])
			}
		})
	}
}

func TestDocumentRoutesArchiveUploadURLsOnARestrictedTenderWithAViewGrant(t *testing.T) {
	e := newDocsHTTP(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, false).Return(access.Grant{Level: access.LevelView}, nil).Times(1)
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	gate := svclc.NewGate(svclc.NewTenders(svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store), store, pgevidence.NewLog(),
		postgres.NewOutbox(), write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), openCrypto{}))
	api := documentsUploadAPI(t, gate, nil, e.objects, nil)

	got := api.do(e.id, http.MethodPost, e.path("documents", "archive-upload-urls"), e.fileBody("bundle.zip", []byte("zip bytes")))

	got.refused(t, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT")
	assert.NotContains(t, got.JSON(t), "slots", "a refusal mints no slot")
}

// documentsContentAPI serves the content route over the real store, with the gate, bucket and key service given.
func documentsContentAPI(t *testing.T, tenders portlc.TenderAccess, store portdoc.Store, objects port.ObjectStore, keys port.KeyService) *httpAPI {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	if store == nil {
		store = pgdoc.NewStore(pool)
	}
	svc := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, tenders, store, objects, fixedProfile{testProfile(t)},
		pgevidence.NewLog(), postgres.NewOutbox(), write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore())).WithKeys(keys)
	return newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Documents: svc}))
}

// documentsFailingStore fails the read of one version.
type documentsFailingStore struct {
	portdoc.Store
	err error
}

func (s documentsFailingStore) Get(context.Context, uuid.UUID, uuid.UUID) (documents.Version, error) {
	return documents.Version{}, s.err
}

// documentsReadObjects records each object read, and fails it when err is set.
type documentsReadObjects struct {
	port.ObjectStore
	err      error
	keys     []string
	versions []string
}

func (o *documentsReadObjects) Get(ctx context.Context, key, versionID string) (io.ReadCloser, error) {
	o.keys, o.versions = append(o.keys, key), append(o.versions, versionID)
	if o.err != nil {
		return nil, o.err
	}
	return o.ObjectStore.Get(ctx, key, versionID)
}

func documentsContentPath(e *docsHTTP, v documents.Version) string {
	return e.path("documents", v.DocumentID.String(), "versions", v.ID.String(), "content")
}

func TestDocumentRoutesContentByVersionState(t *testing.T) {
	e := newDocsHTTP(t)
	reader := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}}
	deleted := `deleted_at = now(), deleted_reason = 'person', purge_due_at = now() + interval '1 day'`
	purged := `purged_at = now(), name = NULL, folder_path = NULL`
	quarantined := `ingest_state = 'quarantined', quarantine_reason = 'scan_failed'`
	mismatched := `ingest_state = 'quarantined', quarantine_reason = 'staging_hash_mismatch'`
	cases := []struct {
		name   string
		update string
		caller identity.Identity
		status int
		code   string
	}{
		{name: "deleted, read by a Tender Admin", update: deleted, caller: e.id, status: http.StatusOK},
		{name: "deleted, read without Tender Admin", update: deleted, caller: reader, status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND"},
		{name: "purged, read by a Tender Admin", update: purged, caller: e.id, status: http.StatusGone, code: "DOCUMENT_PURGED"},
		{name: "purged, read without Tender Admin", update: purged, caller: reader, status: http.StatusGone, code: "DOCUMENT_PURGED"},
		{name: "quarantined, read by a Tender Admin", update: quarantined, caller: e.id, status: http.StatusOK},
		{name: "quarantined, read without Tender Admin", update: quarantined, caller: reader, status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND"},
		{name: "quarantined by a staging hash mismatch, read by a Tender Admin", update: mismatched, caller: e.id, status: http.StatusConflict, code: "DOCUMENT_BLOCKED"},
		{name: "quarantined by a staging hash mismatch, read without Tender Admin", update: mismatched, caller: reader, status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			content := []byte("content of " + tc.name)
			v := e.record(t, e.tender, uuid.NewString()+".pdf", content)
			// A version whose staged bytes do not match its hash is never encrypted.
			if tc.update != mismatched {
				e.encrypt(t, e.tender, v, content)
			}
			if tc.update == purged {
				_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET `+deleted+` WHERE id = $1`, v.ID)
				require.NoError(t, err)
			}
			_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET `+tc.update+` WHERE id = $1`, v.ID)
			require.NoError(t, err)

			got := e.api.do(tc.caller, http.MethodGet, documentsContentPath(e, v), nil)
			if tc.code != "" {
				got.refused(t, tc.status, tc.code)
				assert.NotContains(t, string(got.Body), string(content))
				return
			}
			got.ok(t, tc.status)
			assert.Equal(t, content, got.Body)
		})
	}
}

func TestDocumentRoutesContentOnAClosedOrHeldTender(t *testing.T) {
	cases := []struct {
		name  string
		moves func(t *testing.T, e *docsHTTP)
	}{
		{name: "closed", moves: func(t *testing.T, e *docsHTTP) { closeTender(t, e.tender) }},
		{name: "on hold", moves: func(t *testing.T, e *docsHTTP) {
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'on_hold' WHERE id = $1`, e.tender)
			require.NoError(t, err)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			content := []byte("plan issued before the Tender was " + tc.name)
			v := e.record(t, e.tender, "plan.pdf", content)
			e.encrypt(t, e.tender, v, content)
			tc.moves(t, e)
			var state string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM tender WHERE id = $1`, e.tender).Scan(&state))
			require.NotEqual(t, "received", state)

			got := e.api.do(e.id, http.MethodGet, documentsContentPath(e, v), nil).ok(t, http.StatusOK)
			assert.Equal(t, content, got.Body)
		})
	}
}

func TestDocumentRoutesContentOutsideTheRequestedScope(t *testing.T) {
	e := newDocsHTTP(t)
	other := newDocsHTTP(t)
	ctx := context.Background()
	handover := uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected)
		VALUES ($1, $2, 'm1', now(), now() + interval '14 days', 'vault:v1:x')`, handover, e.id.TenantID)
	require.NoError(t, err)
	staged, stagedDocument := uuid.New(), uuid.New()
	_, err = admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key, content_hash,
		size_bytes, media_type, received_at, document_role, role_source, role_confidence, name)
		VALUES ($1, $2, $3, $4, 1, 'k', 'h', 7, 'application/pdf', now(), 'unknown', 'claim', 0, 'staged.pdf')`, staged, e.id.TenantID, handover, stagedDocument)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, staged), []byte("foreign"))

	own := e.record(t, e.tender, "own.pdf", []byte("own bytes"))
	second := e.record(t, e.tender, "second.pdf", []byte("second bytes"))
	elsewhere := e.record(t, e.versionsEnv.tender(t), "elsewhere.pdf", []byte("bytes of another Tender"))
	foreign := other.record(t, other.tender, "foreign.pdf", []byte("bytes of another tenant"))
	path := func(document, version uuid.UUID) string {
		return e.path("documents", document.String(), "versions", version.String(), "content")
	}

	cases := []struct {
		name string
		path string
		code string
		leak string
	}{
		{name: "version of another Tender", path: path(elsewhere.DocumentID, elsewhere.ID), code: "DOCUMENT_VERSION_NOT_FOUND", leak: "bytes of another Tender"},
		{name: "version of another Document", path: path(own.DocumentID, second.ID), code: "DOCUMENT_VERSION_NOT_FOUND", leak: "second bytes"},
		{name: "version staged by a handover, with no Tender", path: path(stagedDocument, staged), code: "DOCUMENT_VERSION_NOT_FOUND", leak: "foreign"},
		{name: "version of another tenant", path: path(foreign.DocumentID, foreign.ID), code: "DOCUMENT_VERSION_NOT_FOUND", leak: "bytes of another tenant"},
		{name: "Tender that does not exist", path: "/api/v1/tenders/" + uuid.NewString() + "/documents/" + own.DocumentID.String() + "/versions/" + own.ID.String() + "/content",
			code: "TENDER_NOT_FOUND", leak: "own bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := e.api.do(e.id, http.MethodGet, tc.path, nil)
			got.refused(t, http.StatusNotFound, tc.code)
			assert.NotContains(t, string(got.Body), tc.leak)
		})
	}
}

func TestDocumentRoutesContentOfARestrictedTender(t *testing.T) {
	e := newDocsHTTP(t)
	content := []byte("restricted plan")
	v := e.record(t, e.tender, "plan.pdf", content)
	e.encrypt(t, e.tender, v, content)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)

	cases := []struct {
		name   string
		grant  access.Grant
		status int
		code   string
	}{
		{name: "no grant", grant: access.Grant{}, status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "grant at view level", grant: access.Grant{Level: access.LevelView}, status: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, false).Return(tc.grant, nil).Times(1)
			pool := tenantPool(t, postgres.RoleApp)
			store := pglc.NewStore(pool)
			tenders := svclc.NewTenders(svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(),
				write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), openCrypto{})
			api := documentsContentAPI(t, svclc.NewGate(tenders), nil, e.objects, e.dataKey)

			got := api.do(e.id, http.MethodGet, documentsContentPath(e, v), nil)
			if tc.code != "" {
				got.refused(t, tc.status, tc.code)
				assert.NotContains(t, string(got.Body), string(content))
				return
			}
			got.ok(t, tc.status)
			assert.Equal(t, content, got.Body)
		})
	}
}

func TestDocumentRoutesContentDependencyFailures(t *testing.T) {
	cases := []struct {
		name      string
		encrypted bool
		wire      func(t *testing.T, e *docsHTTP, objects *documentsReadObjects) (portdoc.Store, port.KeyService)
		status    int
		code      string
		reads     int
	}{
		{name: "version read fails in the database", wire: func(t *testing.T, e *docsHTTP, _ *documentsReadObjects) (portdoc.Store, port.KeyService) {
			return documentsFailingStore{Store: pgdoc.NewStore(tenantPool(t, postgres.RoleApp)), err: errors.New("connection reset by peer")}, e.dataKey
		}, status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
		{name: "the key service cannot be reached", encrypted: true, wire: func(*testing.T, *docsHTTP, *documentsReadObjects) (portdoc.Store, port.KeyService) {
			return nil, documentsDownKeys{}
		}, status: http.StatusServiceUnavailable, code: "ENCRYPTION_UNAVAILABLE"},
		{name: "a version not yet encrypted reads nothing from staging", wire: func(_ *testing.T, e *docsHTTP, _ *documentsReadObjects) (portdoc.Store, port.KeyService) {
			return nil, e.dataKey
		}, status: http.StatusConflict, code: "DOCUMENT_SCAN_PENDING"},
		{name: "object store read of a sealed object fails", encrypted: true, wire: func(_ *testing.T, e *docsHTTP, objects *documentsReadObjects) (portdoc.Store, port.KeyService) {
			objects.err = errcode.New(errcode.ObjectStoreUnavailable, "")
			return nil, e.dataKey
		}, status: http.StatusServiceUnavailable, code: "OBJECT_STORE_UNAVAILABLE", reads: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			content := []byte("content of " + tc.name)
			v := e.record(t, e.tender, "plan.pdf", content)
			if tc.encrypted {
				e.encrypt(t, e.tender, v, content)
			}
			objects := &documentsReadObjects{ObjectStore: e.objects}
			store, keys := tc.wire(t, e, objects)
			api := documentsContentAPI(t, svclc.NewGate(e.tenders), store, objects, keys)

			got := api.do(e.id, http.MethodGet, documentsContentPath(e, v), nil)
			got.refused(t, tc.status, tc.code)
			assert.Len(t, objects.keys, tc.reads, "the objects read before the failure")
			var problem map[string]any
			require.NoError(t, json.Unmarshal(got.Body, &problem))
			if tc.code == "INTERNAL_ERROR" {
				assert.Empty(t, problem["detail"], "an unclassified failure answers with no detail")
			}
			assert.NotContains(t, string(got.Body), string(content))
		})
	}
}

func TestDocumentRoutesContentOfAnEncryptedVersion(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, e *docsHTTP, content []byte) documents.Version
		check func(t *testing.T, objects *documentsReadObjects, v documents.Version)
	}{
		{name: "duplicate with an object of its own", setup: func(t *testing.T, e *docsHTTP, content []byte) documents.Version {
			original := e.record(t, e.tender, "plan.pdf", content)
			dup := e.record(t, e.tender, "copy.pdf", content)
			require.NotNil(t, dup.DuplicateOfID)
			require.Equal(t, original.ID, *dup.DuplicateOfID)
			key := documents.ObjectKey(e.id.TenantID, e.tender, dup.ID)
			sealed, wrapped, keyVersion := e.dataKey.issue(t, dup.ID, content)
			e.objects.put(key, sealed)
			_, err := unguarded(t).Exec(context.Background(), `UPDATE document_version SET object_key = $2, object_version_id = 'ov1',
				scan_state = 'clean', scan_completed_at = now(), wrapped_data_key = $3, data_key_version = $4, encrypted_at = now() WHERE id = $1`, dup.ID, key, wrapped, keyVersion)
			require.NoError(t, err)
			return dup
		}, check: func(t *testing.T, objects *documentsReadObjects, v documents.Version) {
			assert.Equal(t, []string{documents.ObjectKey(v.TenantID, *v.TenderID, v.ID)}, objects.keys, "the duplicate's own object is read, not its original's")
			assert.Equal(t, []string{"ov1"}, objects.versions)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			content := []byte("plan, " + tc.name)
			v := tc.setup(t, e, content)
			objects := &documentsReadObjects{ObjectStore: e.objects}
			api := documentsContentAPI(t, svclc.NewGate(e.tenders), nil, objects, e.dataKey)

			got := api.do(e.id, http.MethodGet, documentsContentPath(e, v), nil).ok(t, http.StatusOK)
			assert.Equal(t, content, got.Body)
			assert.Equal(t, "attachment; filename="+*v.Name, got.Header.Get("Content-Disposition"))
			assert.Equal(t, strconv.Itoa(len(content)), got.Header.Get("Content-Length"), "the length of the file, not of the sealed object")
			assert.Equal(t, v.MediaType, got.Header.Get("Content-Type"))
			tc.check(t, objects, v)
		})
	}
}

// documentsStagedItem stages the bytes of one file and returns the recording item that names them.
func documentsStagedItem(t *testing.T, e *docsHTTP, name string, content []byte) map[string]any {
	t.Helper()
	uploadID := uuid.New()
	e.objects.put(documents.StagingKey(e.id.TenantID, uploadID), content)
	item := e.fileBody(name, content)
	delete(item, "client_file_id")
	item["upload_id"] = uploadID
	return item
}

func documentsVersionCount(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM document_version WHERE tender_id = $1`, tender).Scan(&n))
	return n
}

// documentsRecordAPI serves the recording route over the gate and bucket given, with the real store and a fixed profile.
func documentsRecordAPI(t *testing.T, tenders portlc.TenderAccess, objects port.ObjectStore) *httpAPI {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	svc := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, tenders, pgdoc.NewStore(pool), objects, fixedProfile{testProfile(t)},
		pgevidence.NewLog(), postgres.NewOutbox(), write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()))
	return newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Documents: svc}))
}

func TestDocumentRoutesRecord_TwentyDocuments_Answers201WithEveryVersionInOrder(t *testing.T) {
	e := newDocsHTTP(t)
	items := make([]any, documents.MaxBatch)
	for i := range items {
		items[i] = documentsStagedItem(t, e, fmt.Sprintf("file-%02d.pdf", i), []byte(fmt.Sprintf("record %s %02d", uuid.NewString(), i)))
	}

	got := e.api.keyed(e.id, http.MethodPost, e.path("documents"), map[string]any{"documents": items}).ok(t, http.StatusCreated)

	versions := got.JSON(t)["versions"].([]any)
	require.Len(t, versions, documents.MaxBatch)
	for i, v := range versions {
		assert.Equal(t, items[i].(map[string]any)["upload_id"].(uuid.UUID).String(), v.(map[string]any)["version_id"], "versions follow the request order")
	}
	assert.Equal(t, documents.MaxBatch, documentsVersionCount(t, e.tender))
	assert.Len(t, recordingEntries(t, e.tender), documents.MaxBatch, "one evidence entry per version")
}

func TestDocumentRoutesRecord_ItemWithClientFileID_IsAcceptedAndIgnored(t *testing.T) {
	e := newDocsHTTP(t)
	item := documentsStagedItem(t, e, "notes.pdf", []byte("notes "+uuid.NewString()))
	item["client_file_id"] = "browser-side-id"

	got := e.api.keyed(e.id, http.MethodPost, e.path("documents"), map[string]any{"documents": []any{item}}).ok(t, http.StatusCreated)

	version := got.JSON(t)["versions"].([]any)[0].(map[string]any)
	assert.Equal(t, item["upload_id"].(uuid.UUID).String(), version["version_id"])
	assert.NotContains(t, version, "client_file_id", "the field is not kept or answered")
}

func TestDocumentRoutesRecord_NoRoleAndNoRuleMatches_RecordsUnknownRoleAsClaimWithZeroConfidence(t *testing.T) {
	e := newDocsHTTP(t)
	item := documentsStagedItem(t, e, "site-notes.pdf", []byte("notes "+uuid.NewString()))

	got := e.api.keyed(e.id, http.MethodPost, e.path("documents"), map[string]any{"documents": []any{item}}).ok(t, http.StatusCreated)

	version := got.JSON(t)["versions"].([]any)[0].(map[string]any)
	assert.Equal(t, "unknown", version["document_role"])
	assert.Equal(t, "claim", version["role_source"])
	assert.InDelta(t, 0, version["role_confidence"], 0)
}

func TestDocumentRoutesRecord_RestrictedTenderBelowEditLevel_Refuses(t *testing.T) {
	cases := []struct {
		name   string
		grant  access.Grant
		status int
		code   string
	}{
		{name: "grant at view level", grant: access.Grant{Level: access.LevelView}, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "no grant", grant: access.Grant{}, status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			ctrl := gomock.NewController(t)
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, false).Return(tc.grant, nil).Times(3)
			pool := tenantPool(t, postgres.RoleApp)
			store := pglc.NewStore(pool)
			gate := svclc.NewGate(svclc.NewTenders(svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store), store,
				pgevidence.NewLog(), postgres.NewOutbox(), write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()), openCrypto{}))
			api := documentsRecordAPI(t, gate, e.objects)
			item := documentsStagedItem(t, e, "plan.pdf", []byte("plan "+uuid.NewString()))

			api.keyed(e.id, http.MethodPost, e.path("documents"), map[string]any{"documents": []any{item}}).refused(t, tc.status, tc.code)
			files := map[string]any{"files": []any{e.fileBody("plan.pdf", []byte("plan"))}}
			api.do(e.id, http.MethodPost, e.path("documents", "upload-urls"), files).refused(t, tc.status, tc.code)
			api.do(e.id, http.MethodPost, e.path("documents", "archive-upload-urls"), e.fileBody("set.zip", []byte("set"))).refused(t, tc.status, tc.code)

			assert.Zero(t, documentsVersionCount(t, e.tender), "a refused recording writes nothing")
		})
	}
}

func TestDocumentRoutesUploadAndRecord_TenderStandingRoleAndArchiveLimit(t *testing.T) {
	e := newDocsHTTP(t)
	api := documentsRecordAPI(t, svclc.NewGate(e.tenders), e.objects)
	content := []byte("plan " + uuid.NewString())
	routes := map[string]any{
		"/documents/upload-urls":         map[string]any{"files": []any{e.fileBody("plan.pdf", content)}},
		"/documents/archive-upload-urls": e.fileBody("plan.pdf", content),
	}
	archive := routes["/documents/archive-upload-urls"]
	recording := func(item map[string]any) map[string]any { return map[string]any{"documents": []any{item}} }
	item := documentsStagedItem(t, e, "plan.pdf", content)

	stranger := e.id
	stranger.TenantID, stranger.UserID = uuid.New(), uuid.New()
	unknown := "/api/v1/tenders/" + uuid.NewString()
	for route, body := range routes {
		api.do(e.id, http.MethodPost, unknown+route, body).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
		api.do(stranger, http.MethodPost, "/api/v1/tenders/"+e.tender.String()+route, body).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	}
	api.keyed(e.id, http.MethodPost, unknown+"/documents", recording(item)).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	api.keyed(stranger, http.MethodPost, e.path("documents"), recording(item)).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	roleless := documentsStagedItem(t, e, "plan.pdf", content)
	roleless["document_role"] = "not_a_role"
	api.keyed(e.id, http.MethodPost, e.path("documents"), recording(roleless)).refused(t, http.StatusUnprocessableEntity, "ROLE_NOT_IN_TAXONOMY")
	huge := documentsStagedItem(t, e, "set.zip", content)
	huge["kind"], huge["size_bytes"] = "archive", 1<<22+1
	api.keyed(e.id, http.MethodPost, e.path("documents"), recording(huge)).refused(t, http.StatusRequestEntityTooLarge, "ARCHIVE_TOO_LARGE")
	assert.Zero(t, documentsVersionCount(t, e.tender))

	first := api.keyed(e.id, http.MethodPost, e.path("documents"), recording(item)).ok(t, http.StatusCreated).JSON(t)["versions"].([]any)[0].(map[string]any)
	named := func(tender string) any {
		return api.do(e.id, http.MethodPost, "/api/v1/tenders/"+tender+"/documents/archive-upload-urls", archive).
			ok(t, http.StatusOK).JSON(t)["slots"].([]any)[0].(map[string]any)["duplicate_of_version_id"]
	}
	assert.Equal(t, first["version_id"], named(e.tender.String()), "an archive slot names the live original of the same bytes")
	assert.Nil(t, named(e.versionsEnv.tender(t).String()), "of this Tender only")

	closeTender(t, e.tender)
	api.do(e.id, http.MethodPost, e.path("documents", "archive-upload-urls"), archive).refused(t, http.StatusConflict, "TENDER_CLOSED")
	unstaged := documentsStagedItem(t, e, "late.pdf", []byte("late"))
	unstaged["upload_id"] = uuid.New()
	api.keyed(e.id, http.MethodPost, e.path("documents"), recording(unstaged)).refused(t, http.StatusConflict, "TENDER_CLOSED")
}

// undeletableObjects refuses every delete.
type undeletableObjects struct{ port.ObjectStore }

func (undeletableObjects) Delete(context.Context, string, string) error {
	return errors.New("delete refused")
}

func (undeletableObjects) DeleteStaged(context.Context, string) error {
	return errors.New("delete refused")
}

func TestDocumentRecordingOfADuplicateWhoseStagedObjectCannotBeDeletedStillSucceeds(t *testing.T) {
	_, tenders, objects := documentsService(t)
	pool := tenantPool(t, postgres.RoleApp)
	svc := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, svclc.NewGate(tenders), pgdoc.NewStore(pool),
		undeletableObjects{objects}, fixedProfile{testProfile(t)}, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()))
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	body := []byte("sheet")
	record := func(key, name string) documents.Version {
		slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload(name, body)}, false)
		require.NoError(t, err)
		objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), body)
		got, _, err := svc.Record(ctx, id, &write.Key{Value: key, Fingerprint: key}, d.ID,
			[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload(name, body)}})
		require.NoError(t, err)
		return got[0]
	}
	original := record("r1", "a.pdf")
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET scan_state = 'clean', scan_completed_at = now(), wrapped_data_key = 'vault:v1:k', data_key_version = 1,
		encrypted_at = now(), object_version_id = 'v1' WHERE id = $1`, original.ID)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, d.ID)
	require.NoError(t, err)

	copied := record("r2", "b.pdf")

	require.NotNil(t, copied.DuplicateOfID)
	assert.Equal(t, original.ID, *copied.DuplicateOfID)
	assert.Equal(t, 2, documentsVersionCount(t, d.ID))
	events := lifecycleEvents(t, d.ID.String(), documents.EventDocumentVersionReceived)
	require.Len(t, events, 1, "a duplicate of encrypted bytes is announced at the recording, the unencrypted original is not")
	assert.Equal(t, copied.ID.String(), events[0]["document_version_id"])
	assert.Equal(t, true, events[0]["tender_restricted"])
	assert.Equal(t, "vault:v1:k", events[0]["wrapped_data_key"])
}

// recordingCheckHooks lets a recording reach its transaction and runs check there.
type recordingCheckHooks struct {
	failingHooks
	check func() error
}

func (recordingCheckHooks) PrepareRequiredDocuments(context.Context, uuid.UUID, *string) (profile.RequiredDocumentsInput, error) {
	return profile.RequiredDocumentsInput{}, nil
}

func (h recordingCheckHooks) CheckRequiredDocuments(context.Context, identity.Identity, uuid.UUID, profile.RequiredDocumentsInput) error {
	return h.check()
}

// claimedAfterReplay claims the key under another body once the request has found it unused.
type claimedAfterReplay struct {
	portlc.TenderAccess
	claim func()
}

func (c *claimedAfterReplay) Load(ctx context.Context, id identity.Identity, tenderID uuid.UUID, need access.Level, allowRole bool) (lifecycle.Tender, error) {
	c.claim()
	return c.TenderAccess.Load(ctx, id, tenderID, need, allowRole)
}

func TestDocumentRecordingUnderAClaimedKeyOrAFailedCheckWritesNothing(t *testing.T) {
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
	claim := func(key, fingerprint string) {
		_, err := admin(t).Exec(context.Background(), `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, expires_at)
			VALUES ($1, $2, $3, now() + interval '10 years', now() + interval '11 years')`, id.TenantID, key, fingerprint)
		require.NoError(t, err)
	}
	before := 0
	unchanged := func(t *testing.T) {
		t.Helper()
		assert.Equal(t, before, documentsVersionCount(t, d.ID))
		assert.NotContains(t, outboxTypes(t, d.ID.String()), "TenderDocumentVersionReceived")
	}

	claim("flight", "same")
	_, _, err = svc.Record(ctx, id, &write.Key{Value: "flight", Fingerprint: "same"}, d.ID, items)
	assert.Equal(t, "IDEMPOTENCY_KEY_IN_FLIGHT", codeName(t, err))
	unchanged(t)

	pool := tenantPool(t, postgres.RoleApp)
	hook := &claimedAfterReplay{TenderAccess: svclc.NewGate(tenders), claim: func() { claim("reused", "another body") }}
	raced := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, hook, pgdoc.NewStore(pool), objects,
		fixedProfile{testProfile(t)}, pgevidence.NewLog(), postgres.NewOutbox(), write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore()))
	_, _, err = raced.Record(ctx, id, &write.Key{Value: "reused", Fingerprint: "mine"}, d.ID, items)
	assert.Equal(t, "IDEMPOTENCY_KEY_REUSED", codeName(t, err))
	unchanged(t)

	down := errors.New("required documents check failed")
	key := &write.Key{Value: "checked", Fingerprint: "checked"}
	svc.WithAuthoring(recordingCheckHooks{check: func() error { return down }})
	_, _, err = svc.Record(ctx, id, key, d.ID, items)
	assert.ErrorIs(t, err, down)
	unchanged(t)

	svc.WithAuthoring(nil)
	got, replayed, err := svc.Record(ctx, id, key, d.ID, items)
	require.NoError(t, err, "the key of the failed request is free")
	assert.False(t, replayed)
	assert.Len(t, got, 1)
}

func TestDocumentRecordingsOfOneKeyAtOnceRecordOnce(t *testing.T) {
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
	key := &write.Key{Value: "twice", Fingerprint: "twice"}
	observer := admin(t)

	type answer struct {
		versions []documents.Version
		replayed bool
		err      error
	}
	second := make(chan answer, 1)
	record := func() answer {
		got, replayed, err := svc.Record(ctx, id, key, d.ID, items)
		return answer{got, replayed, err}
	}
	var holding bool
	svc.WithAuthoring(recordingCheckHooks{check: func() error {
		if holding {
			return nil
		}
		holding = true
		// The second request starts while the first holds its claimed key, and must wait on that row.
		go func() { second <- record() }()
		require.Eventually(t, func() bool {
			var n int
			return observer.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
				AND wait_event_type = 'Lock' AND query LIKE '%INSERT INTO idempotency_key%'`).Scan(&n) == nil && n > 0
		}, 30*time.Second, 10*time.Millisecond)
		return nil
	}})
	first := record()
	require.NoError(t, first.err)
	var other answer
	select {
	case other = <-second:
	case <-time.After(30 * time.Second):
		require.Fail(t, "the second request never answered")
	}
	require.NoError(t, other.err)
	assert.False(t, first.replayed)
	assert.True(t, other.replayed)
	assert.Equal(t, first.versions[0].ID, other.versions[0].ID)
	assert.Equal(t, 1, documentsVersionCount(t, d.ID))
}

func TestDocumentRoutesRecord_ObjectStoreHeadFails_MapsTheStoreAnswer(t *testing.T) {
	cases := []struct {
		name       string
		headStatus int
		status     int
		code       string
	}{
		{name: "server error", headStatus: http.StatusInternalServerError, status: http.StatusServiceUnavailable, code: "OBJECT_STORE_UNAVAILABLE"},
		{name: "access denied", headStatus: http.StatusForbidden, status: http.StatusServiceUnavailable, code: "OBJECT_STORE_UNAVAILABLE"},
		{name: "object not found", headStatus: http.StatusNotFound, status: http.StatusUnprocessableEntity, code: "UPLOAD_OBJECT_MISSING"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			var mu sync.Mutex
			var seen []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				seen = append(seen, r.Method+" "+r.URL.Path)
				mu.Unlock()
				w.WriteHeader(tc.headStatus)
			}))
			t.Cleanup(srv.Close)
			bucket := objectstore.New(s3.New(s3.Options{
				Region: "ap-south-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true, RetryMaxAttempts: 1,
				Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
					return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
				}),
			}), objectstore.Config{DocumentBucket: "documents", CallTimeout: time.Minute})
			api := documentsRecordAPI(t, svclc.NewGate(e.tenders), bucket)
			item := documentsStagedItem(t, e, "plan.pdf", []byte("plan "+uuid.NewString()))

			api.keyed(e.id, http.MethodPost, e.path("documents"), map[string]any{"documents": []any{item}}).refused(t, tc.status, tc.code)

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, seen, 1, "the staged object is asked for once")
			assert.Equal(t, "HEAD /documents/"+documents.StagingKey(e.id.TenantID, item["upload_id"].(uuid.UUID)), seen[0])
			assert.Zero(t, documentsVersionCount(t, e.tender), "a refused recording writes nothing")
		})
	}
}

func TestDocumentVersions_CursorOnAnUnknownDocument_Answers404AndOnAKnownOneAnEmptyPage(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	slots, err := svc.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("one.pdf", []byte("one"))}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), []byte("one"))
	recorded, _, err := svc.Record(ctx, id, &write.Key{Value: "r", Fingerprint: "r"}, d.ID,
		[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("one.pdf", []byte("one"))}})
	require.NoError(t, err)
	pastTheEnd := 1

	_, err = svc.Versions(ctx, id, d.ID, uuid.New(), &pastTheEnd, 10)
	assert.Equal(t, "DOCUMENT_NOT_FOUND", codeName(t, err), "a cursor does not make an unknown Document an empty list")

	page, err := svc.Versions(ctx, id, d.ID, recorded[0].DocumentID, &pastTheEnd, 10)
	require.NoError(t, err)
	assert.Empty(t, page.Items, "a Document read past its last version is an empty page")
	assert.Nil(t, page.Next)
}

// documentsLoggedContentAPI is documentsContentAPI with the service and the route logging to log.
func documentsLoggedContentAPI(t *testing.T, tenders portlc.TenderAccess, objects port.ObjectStore, keys port.KeyService, log port.Logger) *httpAPI {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	svc := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, tenders, pgdoc.NewStore(pool), objects, fixedProfile{testProfile(t)},
		pgevidence.NewLog(), postgres.NewOutbox(), write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore())).WithKeys(keys).WithLogger(log)
	return newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Documents: svc, Log: log}))
}

// documentsDownKeys is a key service that cannot be reached: the adapter answers every call with ENCRYPTION_UNAVAILABLE
// (LLD §7.2.19).
type documentsDownKeys struct{ port.KeyService }

func (documentsDownKeys) UnwrapDataKey(context.Context, uuid.UUID, string, uuid.UUID, string) (*libenv.DataKey, error) {
	return nil, errcode.New(errcode.EncryptionUnavailable, "")
}

// documentsNoKeys answers every unwrap with no data key.
type documentsNoKeys struct{ port.KeyService }

func (documentsNoKeys) UnwrapDataKey(context.Context, uuid.UUID, string, uuid.UUID, string) (*libenv.DataKey, error) {
	return nil, nil
}

func TestDocumentRoutesContent_ObjectGoneFromTheBucket_Answers404AndLogsTheVersion(t *testing.T) {
	e := newDocsHTTP(t)
	content := []byte("sealed content that is lost")
	v := e.record(t, e.tender, "plan.pdf", content)
	e.encrypt(t, e.tender, v, content)
	require.NoError(t, e.objects.Delete(context.Background(), documents.ObjectKey(e.id.TenantID, e.tender, v.ID), ""))
	log := &errorLog{}
	api := documentsLoggedContentAPI(t, svclc.NewGate(e.tenders), e.objects, e.dataKey, log)

	api.do(e.id, http.MethodGet, documentsContentPath(e, v), nil).refused(t, http.StatusNotFound, "DOCUMENT_VERSION_NOT_FOUND")

	require.Len(t, log.loggedFor(e.tender), 1, "the lost object is logged once")
	logged := log.loggedFor(e.tender)[0]
	assert.Equal(t, v.ID.String(), logged["version_id"])
	assert.Equal(t, v.DocumentID.String(), logged["document_id"])
}

func TestDocumentRoutesContent_NoUnwrappedKey_Answers503EncryptionUnavailable(t *testing.T) {
	e := newDocsHTTP(t)
	content := []byte("sealed plan")
	v := e.record(t, e.tender, "plan.pdf", content)
	e.encrypt(t, e.tender, v, content)
	api := documentsLoggedContentAPI(t, svclc.NewGate(e.tenders), e.objects, documentsNoKeys{e.dataKey}, nopLog{})

	got := api.do(e.id, http.MethodGet, documentsContentPath(e, v), nil)

	got.refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")
	assert.NotContains(t, string(got.Body), string(content))
}

func TestDocumentRoutesContent_SealedPartFailsToOpenAfterTheHeaders_LogsTheStreamFailure(t *testing.T) {
	e := newDocsHTTP(t)
	content := []byte("sealed plan")
	v := e.record(t, e.tender, "plan.pdf", content)
	e.encrypt(t, e.tender, v, content)
	objectKey := documents.ObjectKey(e.id.TenantID, e.tender, v.ID)
	sealed, err := e.objects.Get(context.Background(), objectKey, "")
	require.NoError(t, err)
	tampered, err := io.ReadAll(sealed)
	require.NoError(t, err)
	tampered[0] ^= 0xff
	e.objects.put(objectKey, tampered)
	log := &errorLog{}
	api := documentsLoggedContentAPI(t, svclc.NewGate(e.tenders), e.objects, e.dataKey, log)

	got := api.do(e.id, http.MethodGet, documentsContentPath(e, v), nil)

	assert.Equal(t, http.StatusOK, got.Status, "the headers are sent before the first part is opened")
	assert.Empty(t, got.Body)
	require.Len(t, log.loggedFor(e.tender), 1, "the failed stream is logged once")
	logged := log.loggedFor(e.tender)[0]
	assert.Equal(t, v.ID.String(), logged["version_id"])
	assert.Equal(t, v.DocumentID.String(), logged["document_id"])
}
