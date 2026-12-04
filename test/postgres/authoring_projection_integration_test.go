//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

// asReplica runs statements with triggers off, as a restore would, to remove or alter rows the service never deletes.
func asReplica(t *testing.T, statements ...string) {
	t.Helper()
	ctx := context.Background()
	tx, err := admin(t).Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	for _, s := range statements {
		_, err = tx.Exec(ctx, s)
		require.NoError(t, err, s)
	}
	require.NoError(t, tx.Commit(ctx))
}

func TestProjectionRecreatesRowsFromTheLog(t *testing.T) {
	// The pass reads every chain changed since this time, so rows other tests tampered with are out of its reach.
	since := dbNow(t)
	e := newReviewEnv(t)
	scope, first := e.prepared(t)
	_, _, err := e.outcome(e.reviewer, "o1", scope, first, authoring.TierReview, true)
	require.NoError(t, err)
	var outcomeID uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id FROM review_outcome WHERE section_id = $1`, scope).Scan(&outcomeID))
	method := e.section(t, "method")
	var methodVersion uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id FROM content_version WHERE section_id = $1`, method).Scan(&methodVersion))

	loop := tenantPool(t, postgres.RoleLoop)
	store := pgauth.NewStore(loop)
	job := svcauth.New(svcauth.Deps{Tx: postgres.NewTransactor(loop), Store: store, Reads: store, Objects: e.objects})
	clean, err := job.ProjectionPass(context.Background(), &since, 50, false)
	require.NoError(t, err)
	assert.Zero(t, clean.Absent+clean.Differing+clean.Failed, "every row matches its entry")
	assert.GreaterOrEqual(t, clean.Chains, 1)

	asReplica(t,
		`DELETE FROM review_outcome WHERE id = '`+outcomeID.String()+`'`,
		`UPDATE content_version SET content_hash = 'tampered' WHERE id = '`+first.String()+`'`,
		`DELETE FROM content_version WHERE id = '`+methodVersion.String()+`'`,
	)
	found, err := job.ProjectionPass(context.Background(), &since, 50, false)
	require.NoError(t, err)
	assert.Equal(t, 2, found.Absent, "the rebuild exercise finds the missing version and outcome and writes nothing (§7.3.26 item 9)")
	assert.Equal(t, 1, found.Differing)
	assert.Zero(t, found.Inserted)

	repaired, err := job.ProjectionPass(context.Background(), &since, 50, true)
	require.NoError(t, err)
	assert.Equal(t, 2, repaired.Inserted, "an absent row is re-created from its entry, versions before outcomes (§7.3.26 item 1)")
	assert.Equal(t, 1, repaired.Differing, "a differing row is counted and never changed")
	assert.Zero(t, repaired.MissingObjects, "the re-created version's object exists (§7.3.26 item 2)")
	var hash string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT content_hash FROM content_version WHERE id = $1`, first).Scan(&hash))
	assert.Equal(t, "tampered", hash)
	again, err := job.ProjectionPass(context.Background(), &since, 50, false)
	require.NoError(t, err)
	assert.Zero(t, again.Absent, "the re-created rows match their entries")
	assert.Equal(t, 1, again.Differing)
}
