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
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

// ownedSweep claims only the test's own versions.
type ownedSweep struct {
	portdoc.SweepStore
	refs []portdoc.SweptRef
}

func (o ownedSweep) ClaimSwept(context.Context, int) ([]portdoc.SweptRef, error) { return o.refs, nil }

// §7.2.22 step 16: the staged copy of an encrypted file and every copy of a blocked one are removed.
func TestByteSweepRemovesTheBytesThatMustNotStay(t *testing.T) {
	e := newScanEnv(t)
	tender := e.tender(t)
	clean := e.recordPending(t, tender, "clean.pdf", []byte("clean bytes"))
	blocked := e.recordPending(t, tender, "blocked.pdf", []byte("blocked bytes"))
	e.client.onSend = func(r portdoc.ScanRequest) (portdoc.ScanReport, error) {
		if r.ObjectKey == documents.StagingKey(clean.TenantID, clean.ID) {
			return report(r, documents.ScanClean, ""), nil
		}
		return report(r, documents.ScanInfected, documents.ReasonMalwareFound, "Eicar-Test-Signature"), nil
	}
	e.run(t, time.Hour, time.Hour, clean, blocked)
	e.encrypt(t, tender, clean, []byte("clean bytes"))
	pool := tenantPool(t, postgres.RoleLoop)
	sweep := svcdoc.NewByteSweep(10, postgres.NewTransactor(pool), ownedSweep{SweepStore: pgdoc.NewStore(pool), refs: []portdoc.SweptRef{
		{TenantID: e.id.TenantID, Kind: documents.TargetDocumentVersion, VersionID: clean.ID},
		{TenantID: e.id.TenantID, Kind: documents.TargetDocumentVersion, VersionID: blocked.ID},
	}}, e.objects, nopLog{})

	n, err := sweep.RunOnce(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 2, n)
	for _, v := range []documents.Version{clean, blocked} {
		_, err := e.objects.Head(context.Background(), documents.StagingKey(v.TenantID, v.ID))
		assert.Error(t, err, "no staged copy stays")
		assert.Equal(t, "true", schemaScalar(t, `SELECT (bytes_removed_at IS NOT NULL)::text FROM document_version WHERE id = $1`, v.ID))
	}
	_, err = e.objects.Head(context.Background(), documents.ObjectKey(e.id.TenantID, tender, clean.ID))
	assert.NoError(t, err, "the encrypted object of the clean file stays")
}

// §7.2.22 step 16 and §20.6 row Scan states: after a restore the object a row cannot prove stays, and the Tender's
// purge still names it.
func TestByteSweepKeepsTheObjectARestoreCouldNotProve(t *testing.T) {
	ctx := context.Background()
	e := newScanEnv(t)
	tender := e.tender(t)
	v := e.recordPending(t, tender, "unproven.pdf", []byte("bound to another row"))
	require.NoError(t, e.objects.DeleteStaged(ctx, documents.StagingKey(v.TenantID, v.ID)))
	restoredFinal(e.objects.memObjects, v.ObjectKey, uuid.New(), v.ContentHash, v.SizeBytes)
	pool := tenantPool(t, postgres.RoleLoop)
	store := pgdoc.NewStore(pool)
	got, err := svcdoc.NewRestoreScans(e.verdicts, store, store.Files(), store.Files(), e.objects).RecoverScans(ctx, e.id.TenantID)
	require.NoError(t, err)
	require.Equal(t, 1, got.Unproven)

	e.run(t, time.Hour, time.Hour, v)
	require.Equal(t, scanColumns{State: "failed", Ingest: "quarantined", Reason: "object_missing"}, scanOf(t, v.ID))
	sweep := svcdoc.NewByteSweep(1, postgres.NewTransactor(pool), ownedSweep{SweepStore: store, refs: []portdoc.SweptRef{
		{TenantID: e.id.TenantID, Kind: documents.TargetDocumentVersion, VersionID: v.ID},
	}}, e.objects, nopLog{})
	_, err = sweep.RunOnce(ctx)
	require.NoError(t, err)

	_, err = e.objects.Head(ctx, v.ObjectKey)
	assert.NoError(t, err, "the object may be the only copy of the file")
	assert.Equal(t, "true", schemaScalar(t, `SELECT (bytes_removed_at IS NOT NULL)::text FROM document_version WHERE id = $1`, v.ID))
	purge := tenantPool(t, postgres.RolePurge)
	require.NoError(t, postgres.NewTransactor(purge).RunInTenantTx(ctx, e.id.TenantID, func(ctx context.Context) error {
		named, err := pglc.NewStore(purge).ObjectsOf(ctx, e.id.TenantID, tender)
		assert.Contains(t, named.Documents, v.ObjectKey, "the purge removes it with the Tender")
		return err
	}))
}

// §7.2.22 step 17: a request goes once no file of its tenant holds its bytes.
func TestOrphanScanRequestsAreRemoved(t *testing.T) {
	e := newScanEnv(t)
	v := e.recordPending(t, e.tender(t), "boq.pdf", []byte(uuid.NewString()))
	e.run(t, time.Hour, time.Hour, v)
	pool := tenantPool(t, postgres.RolePurge)
	store := pgdoc.NewStore(pool)
	remove := func() {
		require.NoError(t, postgres.NewTransactor(pool).RunInTx(context.Background(), func(ctx context.Context) error {
			_, err := store.DeleteOrphanScanRequests(ctx, 1000)
			return err
		}))
	}
	count := func() string {
		return schemaScalar(t, `SELECT count(*)::text FROM scan_request WHERE tenant_id = $1`, e.id.TenantID)
	}

	remove()
	assert.Equal(t, "1", count(), "the file still holds the bytes")
	_, err := unguarded(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person',
		purge_due_at = now(), purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, v.ID)
	require.NoError(t, err)
	remove()
	assert.Equal(t, "0", count())
}
