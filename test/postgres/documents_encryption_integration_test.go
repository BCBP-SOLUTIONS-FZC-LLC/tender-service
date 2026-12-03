//go:build integration

package postgres_test

import (
	"context"
	"io"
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

// fixedKeys issues one data key and unwraps only its own token.
type fixedKeys struct{ key []byte }

func (k fixedKeys) DataKey(context.Context, uuid.UUID, string, uuid.UUID) ([]byte, string, int, error) {
	return k.key, "vault:v3:wrapped", 3, nil
}

func (k fixedKeys) UnwrapDataKey(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, wrapped string) ([]byte, error) {
	if wrapped != "vault:v3:wrapped" {
		return nil, assert.AnError
	}
	return k.key, nil
}

func TestDocumentEncryptionJob(t *testing.T) {
	svc, tenders, objects := documentsService(t)
	keys := fixedKeys{key: []byte("0123456789abcdef0123456789abcdef")}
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
	assert.Equal(t, 3, *v.DataKeyVersion)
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
