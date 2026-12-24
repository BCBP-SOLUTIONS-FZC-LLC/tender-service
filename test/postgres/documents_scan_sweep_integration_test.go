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
