//go:build integration

package postgres_test

import (
	"context"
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
	return got[0]
}

func TestTenantDocumentsAreRecordedEncryptedAndAnnounced(t *testing.T) {
	svc, _, objects := documentsService(t)
	keys := fixedKeys{key: []byte("0123456789abcdef0123456789abcdef")}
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

	view, err := svc.TenantVersion(ctx, id.TenantID, library.ID)
	require.NoError(t, err)
	assert.Equal(t, documents.PurposeLibraryItem, view.Purpose)
	assert.False(t, view.Deleted)

	_, err = svc.TenantVersion(ctx, id.TenantID, uuid.New())
	require.Error(t, err)
	_, err = svc.TenantVersion(ctx, uuid.New(), library.ID)
	require.Error(t, err, "another tenant's version is not found")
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
