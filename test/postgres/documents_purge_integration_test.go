//go:build integration

package postgres_test

import (
	"context"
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
			size_bytes, media_type, received_at, document_role, role_source, role_confidence, name)
			VALUES ($1, $2, true, 'library_item', $3, 1, $4, $5, 4, 'application/pdf', now() - interval '40 days', 'unknown', 'claim', 0, 'lib.pdf')`,
			id, e.id.TenantID, uuid.New(), "k-"+id.String(), id.String())
		e.objects.put(documents.StagingKey(e.id.TenantID, id), []byte("lib"))
	}
	exec(`UPDATE document_version SET cited = true WHERE id = $1`, named)

	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, n, "the due version and the unnamed tenant-level version")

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
