//go:build integration

package postgres_test

import (
	"context"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

func TestDocumentPurgeJob(t *testing.T) {
	e := newVersionsEnv(t)
	ctx := context.Background()
	pool := tenantPool(t, postgres.RolePurge)
	job := svcdoc.NewPurge(postgres.NewTransactor(pool), pgdoc.NewStore(pool), e.objects, pgevidence.NewLog(), postgres.NewOutbox(), nopLog{}, 50)
	exec := func(sql string, args ...any) {
		_, err := admin(t).Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	purgedAt := func(id uuid.UUID) (purged bool, name *string) {
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT purged_at IS NOT NULL, name FROM document_version WHERE id = $1`, id).Scan(&purged, &name))
		return purged, name
	}

	tid := e.tender(t)
	due := e.record(t, tid, "due.pdf", []byte("due bytes"))
	cited := e.record(t, tid, "cited.pdf", []byte("cited bytes"))
	later := e.record(t, tid, "later.pdf", []byte("later bytes"))
	for _, v := range []documents.Version{due, cited, later} {
		_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tid, v.DocumentID, v.ID, "")
		require.NoError(t, err)
	}
	exec(`UPDATE document_version SET deleted_at = now() - interval '8 days', purge_due_at = now() - interval '1 day' WHERE id = ANY($1)`, []uuid.UUID{due.ID, cited.ID})
	exec(`UPDATE document_version SET cited = true WHERE id = $1`, cited.ID)
	unnamed, named := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{unnamed, named} {
		exec(`INSERT INTO document_version (id, tenant_id, tenant_level, tenant_purpose, document_id, version_no, object_key, content_hash,
			size_bytes, media_type, received_at, document_role, role_source, role_confidence, name, scan_state, scan_completed_at)
			VALUES ($1, $2, true, 'library_item', $3, 1, $4, $5, 4, 'application/pdf', now() - interval '40 days', 'unknown', 'claim', 0, 'lib.pdf', 'clean', now())`,
			id, e.id.TenantID, uuid.New(), "k-"+id.String(), id.String())
		e.objects.put(documents.StagingKey(e.id.TenantID, id), []byte("lib"))
	}
	exec(`UPDATE document_version SET cited = true WHERE id = $1`, named)

	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	var own int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM document_version WHERE tenant_id = $1 AND purged_at IS NOT NULL`, e.id.TenantID).Scan(&own))
	assert.Equal(t, 2, own, "the due version and the unnamed tenant-level version")
	assert.GreaterOrEqual(t, n, own, "the run counts every version it purged, other tenants' included")

	purged, name := purgedAt(due.ID)
	assert.True(t, purged)
	assert.Nil(t, name, "the purge clears the file name")
	_, err = e.objects.Head(ctx, documents.StagingKey(e.id.TenantID, due.ID))
	assert.Error(t, err, "the stored object is deleted")
	assert.Equal(t, documents.EntryPurged, last(entryTypes(t, tid)))
	assert.Equal(t, "TenderDocumentPurged", last(outboxTypes(t, tid.String())))

	for _, id := range []uuid.UUID{cited.ID, later.ID, named} {
		purged, _ := purgedAt(id)
		assert.False(t, purged, "a cited, not yet due or named version stays")
	}

	var reason string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT deleted_reason FROM document_version WHERE id = $1`, unnamed).Scan(&reason))
	assert.Equal(t, documents.ReasonUnnamed, reason)
	purged, _ = purgedAt(unnamed)
	assert.True(t, purged, "an unnamed version is purged in the same run")
	assert.Equal(t, []string{documents.EntryDeleted, documents.EntryPurged}, entryTypes(t, e.id.TenantID))
	assert.Empty(t, outboxTypes(t, e.id.TenantID.String()), "tenant-level purges announce nothing in release phase 1")

	n, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func last(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[len(s)-1]
}

// ownedPurges limits the purge job to the versions of one tenant: it reports the due versions of that tenant only and
// answers the deletion of unnamed tenant-level versions with the ones the test prepared, so that no other test's rows
// are purged.
type ownedPurges struct {
	portdoc.PurgeStore
	tenant  uuid.UUID
	unnamed []documents.Version
}

func (o ownedPurges) DeleteUnnamed(context.Context, int) ([]documents.Version, error) {
	return o.unnamed, nil
}

func (o ownedPurges) DuePurges(ctx context.Context, limit int) ([]documents.Version, error) {
	all, err := o.PurgeStore.DuePurges(ctx, limit)
	var own []documents.Version
	for _, v := range all {
		if v.TenantID == o.tenant {
			own = append(own, v)
		}
	}
	return own, err
}

type purgeFixture struct {
	*versionsEnv
	job     *svcdoc.Purge
	tender  uuid.UUID
	due     documents.Version
	unnamed uuid.UUID
	log     *recordLog
}

func newPurgeFixture(t *testing.T, f *armedFaults) purgeFixture {
	t.Helper()
	e := newVersionsEnv(t)
	ctx := context.Background()
	pool := tenantPool(t, postgres.RolePurge)
	exec := func(sql string, args ...any) {
		_, err := admin(t).Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	tid := e.tender(t)
	due := e.record(t, tid, "due.pdf", []byte("due bytes"))
	_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tid, due.DocumentID, due.ID, "")
	require.NoError(t, err)
	exec(`UPDATE document_version SET deleted_at = now() - interval '8 days', purge_due_at = now() - interval '1 day' WHERE id = $1`, due.ID)
	unnamed := uuid.New()
	exec(`INSERT INTO document_version (id, tenant_id, tenant_level, tenant_purpose, document_id, version_no, object_key, content_hash,
		size_bytes, media_type, received_at, document_role, role_source, role_confidence, name, scan_state, scan_completed_at)
		VALUES ($1, $2, true, 'library_item', $3, 1, $4, $5, 4, 'application/pdf', now() - interval '40 days', 'unknown', 'claim', 0, 'lib.pdf', 'clean', now())`,
		unnamed, e.id.TenantID, uuid.New(), "k-"+unnamed.String(), unnamed.String())
	exec(`UPDATE document_version SET deleted_at = now(), deleted_reason = 'unnamed', purge_due_at = now() WHERE id = $1`, unnamed)
	e.objects.put(documents.StagingKey(e.id.TenantID, unnamed), []byte("lib"))
	row, err := pgdoc.NewStore(tenantPool(t, postgres.RoleApp)).Get(asTenant(e.id.TenantID), e.id.TenantID, unnamed)
	require.NoError(t, err)

	c := f.ctrl
	log := &recordLog{}
	store := ownedPurges{PurgeStore: pgdoc.NewStore(pool), tenant: e.id.TenantID, unnamed: []documents.Version{row}}
	job := svcdoc.NewPurge(
		faulty[port.Transactor](f, "Tx", mocks.NewMockTransactor(c), port.Transactor(postgres.NewTransactor(pool))),
		faulty[portdoc.PurgeStore](f, "Store", documentsmocks.NewMockPurgeStore(c), portdoc.PurgeStore(store)),
		faulty[port.ObjectStore](f, "Objects", mocks.NewMockObjectStore(c), port.ObjectStore(e.objects)),
		faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(c), pgevidence.NewLog()),
		faulty[port.Outbox](f, "Outbox", mocks.NewMockOutbox(c), postgres.NewOutbox()), log, 5000)
	return purgeFixture{versionsEnv: e, job: job, tender: tid, due: due, unnamed: unnamed, log: log}
}

func (x purgeFixture) purged(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	var yes bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT purged_at IS NOT NULL FROM document_version WHERE id = $1`, id).Scan(&yes))
	return yes
}

func occurrences(s []string, want string) int {
	n := 0
	for _, v := range s {
		if v == want {
			n++
		}
	}
	return n
}

func TestPurgeJobRecoversFromAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	var failed []string
	// The deletion of unnamed versions and the read of the due ones are the first five dependency calls.
	const claimCalls = 5
	eachCall(t, 60, func(t *testing.T, call int) bool {
		x := newPurgeFixture(t, f)
		f.arm(call)
		n, err := x.job.RunOnce(context.Background())
		name, fired := f.result()
		f.arm(0)
		if !fired {
			require.NoError(t, err)
			assert.Equal(t, 2, n)
			assert.Zero(t, x.log.count())
			return false
		}
		failed = append(failed, name)
		if call <= claimCalls {
			assert.ErrorIs(t, err, f.err, "a failed %s ends the pass", name)
			assert.False(t, x.purged(t, x.due.ID), "a failed %s purges nothing", name)
		} else {
			require.NoError(t, err, "a version that fails does not fail the pass (%s)", name)
			assert.Equal(t, 1, x.log.count(), "the failure of %s is logged once", name)
		}
		_, err = x.job.RunOnce(context.Background())
		require.NoError(t, err)
		assert.True(t, x.purged(t, x.due.ID), "the next pass purges the due version after a failed %s", name)
		assert.True(t, x.purged(t, x.unnamed), "and the unnamed one")
		assert.Equal(t, 1, occurrences(entryTypes(t, x.tender), documents.EntryPurged), "the Tender's chain records the purge once")
		assert.Equal(t, 1, occurrences(outboxTypes(t, x.tender.String()), "TenderDocumentPurged"), "and announces it once")
		assert.Equal(t, 1, occurrences(entryTypes(t, x.id.TenantID), documents.EntryPurged), "the tenant's chain records the tenant-level purge once")
		return true
	})
	for _, call := range []string{"Tx.RunInTx", "Store.DeleteUnnamed", "Evidence.Append", "Store.DuePurges", "Store.ObjectSharers", "Objects.DeleteStaged",
		"Tx.RunInTenantTx", "Store.Purge", "Outbox.Enqueue"} {
		assert.Contains(t, failed, call)
	}
}

func TestPurgeJobDeletesTheSharedStagingObjectWithTheLastUnencryptedDuplicate(t *testing.T) {
	e := newVersionsEnv(t)
	ctx := context.Background()
	pool := tenantPool(t, postgres.RolePurge)
	job := svcdoc.NewPurge(postgres.NewTransactor(pool), ownedPurges{PurgeStore: pgdoc.NewStore(pool), tenant: e.id.TenantID}, e.objects,
		pgevidence.NewLog(), postgres.NewOutbox(), nopLog{}, 50)
	tid := e.tender(t)
	original := e.record(t, tid, "original.pdf", []byte("same bytes"))
	duplicate := e.record(t, tid, "copy.pdf", []byte("same bytes"))
	require.NotNil(t, duplicate.DuplicateOfID)
	for _, v := range []documents.Version{original, duplicate} {
		_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tid, v.DocumentID, v.ID, "")
		require.NoError(t, err)
	}
	// The original is due first, so its purge finds the duplicate sharing the object and leaves it.
	_, err := admin(t).Exec(ctx, `UPDATE document_version SET deleted_at = now() - interval '8 days',
		purge_due_at = now() - interval '2 days' WHERE id = $1`, original.ID)
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `UPDATE document_version SET deleted_at = now() - interval '8 days',
		purge_due_at = now() - interval '1 day' WHERE id = $1`, duplicate.ID)
	require.NoError(t, err)

	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	var originalFirst bool
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT o.purged_at < d.purged_at FROM document_version o, document_version d
		WHERE o.id = $1 AND d.id = $2`, original.ID, duplicate.ID).Scan(&originalFirst))
	require.True(t, originalFirst, "the original was purged while the duplicate still shared its object")

	_, err = e.objects.Head(ctx, documents.StagingKey(e.id.TenantID, original.ID))
	assert.ErrorIs(t, err, port.ErrObjectMissing, "the duplicate's purge deletes the staging object it shared")
}
