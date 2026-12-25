//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	sealedfile "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// restoredFinal puts the final object an encryption job of an earlier life left, bound to the named version.
func restoredFinal(m *memObjects, key string, bound uuid.UUID, hash string, size int64) {
	m.put(key, bytes.Repeat([]byte{1}, int(sealedfile.SealedSize(size))))
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.metadata == nil {
		m.metadata = map[string]map[string]string{}
	}
	m.metadata[key] = map[string]string{
		sealedfile.MetaWrappedKey: "restored-key", sealedfile.MetaKeyVersion: "3",
		sealedfile.MetaBoundVersion: bound.String(), sealedfile.MetaContentHash: hash,
	}
}

// §20.6 row Scan states, for document versions.
func TestRestoreScansBringsDocumentVersionsBackToWhatTheirObjectsProve(t *testing.T) {
	ctx := context.Background()
	e := newScanEnv(t)
	pool := tenantPool(t, postgres.RoleLoop)
	store := pgdoc.NewStore(pool)
	job := svcdoc.NewRestoreScans(e.verdicts, store, store.Files(), store.Files(), e.objects)
	tender := e.tender(t)
	asked := e.recordPending(t, tender, "asked.pdf", []byte("asked again"))
	proven := e.recordPending(t, tender, "proven.pdf", []byte("proven by its object"))
	duplicate := e.recordPending(t, tender, "copy.pdf", []byte("proven by its object"))
	lost := e.recordPending(t, tender, "lost.pdf", []byte("lost"))
	unproven := e.recordPending(t, tender, "unproven.pdf", []byte("bound to another row"))
	e.run(t, time.Hour, time.Hour, asked) // leaves an open request on the restored row
	require.True(t, scanOf(t, asked.ID).Requested)

	for _, v := range []documents.Version{proven, lost, unproven} {
		require.NoError(t, e.objects.DeleteStaged(ctx, documents.StagingKey(e.id.TenantID, v.ID)))
	}
	restoredFinal(e.objects.memObjects, proven.ObjectKey, proven.ID, proven.ContentHash, proven.SizeBytes)
	restoredFinal(e.objects.memObjects, unproven.ObjectKey, uuid.New(), unproven.ContentHash, unproven.SizeBytes)

	got, err := job.RecoverScans(ctx, e.id.TenantID)

	require.NoError(t, err)
	assert.Equal(t, 1, got.Asked)
	assert.Equal(t, 1, got.Restored)
	assert.Equal(t, 1, got.Unproven)
	assert.Equal(t, 1, got.Missing)
	assert.ElementsMatch(t, []portlc.UnrecreatedObject{
		{Key: unproven.ObjectKey, Reason: "object_unproven"}, {Key: lost.ObjectKey, Reason: "object_missing"},
	}, got.Listed)

	again := scanOf(t, asked.ID)
	assert.Equal(t, "pending", again.State)
	assert.False(t, again.Requested, "the scan job opens a new request")
	for _, v := range []documents.Version{proven, duplicate} {
		assert.Equal(t, "clean restored-key 3 v1", schemaScalar(t, `SELECT concat_ws(' ', scan_state, wrapped_data_key, data_key_version, object_version_id)
			FROM document_version WHERE id = $1`, v.ID))
	}
	assert.Equal(t, "2", schemaScalar(t, `SELECT count(*)::text FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDocumentVersionReceived'`,
		tender.String()), "the file and its duplicate are announced")
	assert.Equal(t, scanColumns{State: "failed", Ingest: "quarantined", Reason: "object_missing"}, scanOf(t, lost.ID))
	assert.Equal(t, "1", schemaScalar(t, `SELECT count(*)::text FROM evidence_log WHERE chain_key = $1 AND actor_sub_at_time = 'tender-service/restore_reconciliation'`, tender),
		"the quarantine is recorded as a restore repair")
	assert.Equal(t, "pending", scanOf(t, unproven.ID).State)

	later, err := job.RecoverScans(ctx, e.id.TenantID)
	require.NoError(t, err)
	assert.Zero(t, later.Restored+later.Missing, "a second run repairs nothing twice")

	other, err := job.RecoverScans(ctx, uuid.New())
	require.NoError(t, err)
	assert.Equal(t, portlc.ScanRecovery{}, other, "another tenant sees none of these files")

	page, err := store.PendingScans(asTenant(e.id.TenantID), e.id.TenantID, uuid.Nil, 1)
	require.NoError(t, err)
	assert.Len(t, page, 1)
}

// §20.6 rows Scan states and blocked files under object lock, for Deliverable files.
func TestRestoreScansRestoresADeliverableFileAndListsSealedCopiesOfBlockedOnes(t *testing.T) {
	ctx := context.Background()
	e := newAuthHTTP(t)
	s := authoringFileUploaded(t, e, false, authoringFileTierless)
	version := uuid.MustParse(authoringFileConfirm(t, s, 1, "").ok(t, http.StatusCreated).JSON(t)["id"].(string))
	pool := tenantPool(t, postgres.RoleLoop)
	store := pgdoc.NewStore(pool)
	verdicts := svcdoc.NewScanVerdicts(postgres.NewTransactor(pool), store, svclc.NewLockGate(pglc.NewStore(pool)), pgevidence.NewLog(),
		postgres.NewOutbox(), port.NopMetrics{}, nopLog{}, scanMaxAttempts).WithFiles(store.Files(), e.svc)
	job := svcdoc.NewRestoreScans(verdicts, store, store.Files(), store.Files(), e.objects)
	key := schemaScalar(t, `SELECT object_key FROM content_version WHERE id = $1`, version)
	hash := schemaScalar(t, `SELECT content_hash FROM content_version WHERE id = $1`, version)
	require.NoError(t, e.objects.DeleteStaged(ctx, "staging/tenants/"+e.id.TenantID.String()+"/"+s.upload.String()))
	restoredFinal(e.objects, key, version, hash, int64(len(s.content)))

	got, err := job.RecoverScans(ctx, e.id.TenantID)

	require.NoError(t, err)
	assert.Equal(t, portlc.ScanRecovery{Restored: 1}, got)
	assert.Equal(t, "clean "+version.String(), schemaScalar(t, `SELECT concat_ws(' ', scan_state, bound_version_id) FROM content_version WHERE id = $1`, version))
	assert.Equal(t, "approved", schemaScalar(t, `SELECT state::text FROM section WHERE id = $1`, s.section), "the Section moves as after an encryption")

	// The scan blocks the file, and a sealed copy made of it stays under its object lock.
	sealed := "sealed/" + uuid.NewString()
	authoringFileExec(t, `UPDATE content_version SET scan_state = 'infected' WHERE id = $1`, version)
	db := admin(t)
	_, err = db.Exec(ctx, `SET session_replication_role = replica`) // a sealed artifact without its approval
	require.NoError(t, err)
	_, err = db.Exec(ctx, `INSERT INTO artifact (id, tenant_id, deliverable_id, rendering_template, state, source_versions, rendered_object_key,
		rendered_hash, sealed_object_key, sealed_hash, approver_subject_id, sealed_at, auth_time)
		VALUES ($1, $2, $3, 'native_file', 'sealed', jsonb_build_array($4::text), 'r', 'h', $5, 'h', $6, now(), now())`,
		uuid.New(), e.id.TenantID, s.deliverable, version.String(), sealed, uuid.New())
	require.NoError(t, err)
	_, err = db.Exec(ctx, `SET session_replication_role = DEFAULT`)
	require.NoError(t, err)

	listed, err := job.RecoverScans(ctx, e.id.TenantID)

	require.NoError(t, err)
	assert.Equal(t, portlc.ScanRecovery{Blocked: 1,
		BlockedList: []portlc.UnrecreatedObject{{Key: sealed, Reason: "blocked_file_under_object_lock"}}}, listed)
}
