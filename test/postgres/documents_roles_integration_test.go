//go:build integration

package postgres_test

import (
	"context"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type fakeIngestion struct {
	calls int
	err   error
}

func (f *fakeIngestion) Reindex(context.Context, uuid.UUID, uuid.UUID) error {
	f.calls++
	return f.err
}

func TestRoleCorrectionAndQuarantineRetry(t *testing.T) {
	docs, tenders, objects := documentsService(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7","taxonomy":{"document_roles":["bill_of_quantities","drawings","unknown"]}}`))
	require.NoError(t, err)
	ing := &fakeIngestion{}
	tx := postgres.NewTransactor(pool)
	roles := svcdoc.NewRoles(tx, svclc.NewGate(tenders), pgdoc.NewStore(pool), fixedProfile{prof}, ing, pgevidence.NewLog(),
		postgres.NewOutbox(), write.NewRunner(tx, pgidem.NewStore()), 30*time.Second)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	b := []byte("sheet")
	slots, err := docs.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("a.pdf", b)}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), b)
	got, _, err := docs.Record(ctx, id, &write.Key{Value: "r", Fingerprint: "r"}, d.ID, []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("a.pdf", b)}})
	require.NoError(t, err)
	v := got[0]

	corrected, err := roles.Correct(ctx, id, d.ID, v.DocumentID, v.ID, "drawings", v.RoleVersion)
	require.NoError(t, err)
	assert.Equal(t, "drawings", corrected.Role)
	assert.Equal(t, documents.RolePerson, corrected.RoleSource)
	assert.Equal(t, v.RoleVersion+1, corrected.RoleVersion, "every change of role raises the role number")
	_, err = roles.Correct(ctx, id, d.ID, v.DocumentID, v.ID, "bill_of_quantities", v.RoleVersion)
	assert.Equal(t, "ROLE_VERSION_CONFLICT", codeName(t, err), "a stale role number matches no row")
	_, err = roles.Correct(ctx, id, d.ID, v.DocumentID, v.ID, "nope", corrected.RoleVersion)
	assert.Equal(t, "ROLE_NOT_IN_TAXONOMY", codeName(t, err))

	_, err = roles.Retry(ctx, id, &write.Key{Value: "x", Fingerprint: "x"}, d.ID, v.DocumentID, v.ID)
	assert.Equal(t, "VERSION_NOT_QUARANTINED", codeName(t, err))
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = 'parse_failed', ingest_failure_count = 2 WHERE id = $1`, v.ID)
	require.NoError(t, err)

	ing.err = errcode.New(errcode.IngestionRefused, "")
	_, err = roles.Retry(ctx, id, &write.Key{Value: "y", Fingerprint: "y"}, d.ID, v.DocumentID, v.ID)
	assert.Equal(t, "INGESTION_REFUSED", codeName(t, err))
	ing.err = nil
	retried, err := roles.Retry(ctx, id, &write.Key{Value: "z", Fingerprint: "z"}, d.ID, v.DocumentID, v.ID)
	require.NoError(t, err)
	assert.Equal(t, documents.IngestReceived, retried.IngestState)
	assert.Nil(t, retried.QuarantineReason, "the retry clears the reason")
	assert.Equal(t, 2, retried.IngestFailures, "and keeps the failure count")
	assert.Equal(t, 2, ing.calls)

	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = 'staging_hash_mismatch' WHERE id = $1`, v.ID)
	require.NoError(t, err)
	_, err = roles.Retry(ctx, id, &write.Key{Value: "w", Fingerprint: "w"}, d.ID, v.DocumentID, v.ID)
	assert.Equal(t, "QUARANTINE_NOT_RETRYABLE", codeName(t, err), "ingestion never received those bytes")

	var corrections int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM outbox_events WHERE event_type = 'TenderDocumentRoleCorrected' AND ordering_key = $1`, d.ID.String()).Scan(&corrections))
	assert.Equal(t, 1, corrections)
}

func TestStaleQuarantineRetryRowIsReleased(t *testing.T) {
	docs, tenders, objects := documentsService(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7","taxonomy":{"document_roles":["drawings","unknown"]}}`))
	require.NoError(t, err)
	ing := &fakeIngestion{}
	tx := postgres.NewTransactor(pool)
	roles := svcdoc.NewRoles(tx, svclc.NewGate(tenders), pgdoc.NewStore(pool), fixedProfile{prof}, ing, pgevidence.NewLog(),
		postgres.NewOutbox(), write.NewRunner(tx, pgidem.NewStore()), 30*time.Second)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := tenders.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	b := []byte("sheet")
	slots, err := docs.UploadURLs(ctx, id, d.ID, []documents.Upload{upload("a.pdf", b)}, false)
	require.NoError(t, err)
	objects.put(documents.StagingKey(id.TenantID, slots[0].UploadID), b)
	got, _, err := docs.Record(ctx, id, &write.Key{Value: "r", Fingerprint: "r"}, d.ID, []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("a.pdf", b)}})
	require.NoError(t, err)
	v := got[0]
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = 'parse_failed' WHERE id = $1`, v.ID)
	require.NoError(t, err)

	ing.err = errcode.New(errcode.IngestionRefused, "")
	key := &write.Key{Value: "stale-retry", Fingerprint: "s"}
	_, err = roles.Retry(ctx, id, key, d.ID, v.DocumentID, v.ID)
	require.Equal(t, "INGESTION_REFUSED", codeName(t, err))
	makeStale(t, id.TenantID, key.Value)

	loop := tenantPool(t, postgres.RoleLoop)
	sweep := write.NewSweep(pgidem.NewClaims(loop)).Repair(roles, svcdoc.ResultQuarantineRetry)
	res, err := sweep.Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Released, "the row goes so the retry runs from the start (§8.6)")
	_, found := keyRow(t, id.TenantID, key.Value)
	assert.False(t, found)

	ing.err = nil
	retried, err := roles.Retry(ctx, id, key, d.ID, v.DocumentID, v.ID)
	require.NoError(t, err, "the released key runs again")
	assert.Equal(t, documents.IngestReceived, retried.IngestState)
}
