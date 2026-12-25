//go:build integration

package postgres_test

import (
	"context"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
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

func TestProjectionRebuildsAnOutcomeWithTheWaiverItWasMadeUnder(t *testing.T) {
	since := dbNow(t)
	e := newReviewEnv(t)
	waiver := uuid.New()
	authoringExec(t, `INSERT INTO two_person_rule_waiver (id, tenant_id, switched_off_at, switched_off_by, protected)
		VALUES ($1, $2, now(), $3, 'vault:v1:e30=')`, waiver, e.id.TenantID, e.id.UserID)
	authoringExec(t, `INSERT INTO tenant_settings (tenant_id, two_person_rule, two_person_rule_waiver_id) VALUES ($1, false, $2)
		ON CONFLICT (tenant_id) DO UPDATE SET two_person_rule = false, two_person_rule_waiver_id = $2`, e.id.TenantID, waiver)
	scope, version := e.prepared(t)
	_, _, err := e.outcome(e.reviewer, "waived", scope, version, authoring.TierReview, true)
	require.NoError(t, err)
	authoringExec(t, `UPDATE tenant_settings SET two_person_rule = true, two_person_rule_waiver_id = NULL WHERE tenant_id = $1`, e.id.TenantID)
	asReplica(t, `DELETE FROM review_outcome WHERE section_id = '`+scope.String()+`'`)
	loop := tenantPool(t, postgres.RoleLoop)
	store := pgauth.NewStore(loop)

	_, err = svcauth.New(svcauth.Deps{Tx: postgres.NewTransactor(loop), Store: store, Reads: store, Objects: e.objects}).
		ProjectionPass(context.Background(), &since, 50, true)

	require.NoError(t, err)
	var got *uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT two_person_rule_waiver_id FROM review_outcome WHERE section_id = $1`, scope).Scan(&got))
	require.NotNil(t, got, "the repair writes the waiver the entry records (§7.3.26 item 1)")
	assert.Equal(t, waiver, *got)
}

func TestProjectionPassFailuresAndRefusedRebuilds(t *testing.T) {
	// The pass reads every chain changed since this time, so rows other tests tampered with are out of its reach.
	since := dbNow(t)
	e := newReviewEnv(t)
	scope, first := e.prepared(t)
	_, _, err := e.outcome(e.reviewer, "o1", scope, first, authoring.TierReview, true)
	require.NoError(t, err)
	method := e.section(t, "method")
	var methodVersion uuid.UUID
	var methodKey string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id, object_key FROM content_version WHERE section_id = $1`, method).Scan(&methodVersion, &methodKey))
	var outcomeID uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id FROM review_outcome WHERE section_id = $1`, scope).Scan(&outcomeID))

	loop := tenantPool(t, postgres.RoleLoop)
	store := pgauth.NewStore(loop)
	jobDeps := svcauth.Deps{Tx: postgres.NewTransactor(loop), Store: store, Reads: store, Objects: e.objects}
	pass := func(f *armedFaults, batch int, repair bool) (svcauth.ProjectionReport, error) {
		return svcauth.New(faultyAuthoringDeps(f, jobDeps)).ProjectionPass(context.Background(), &since, batch, repair)
	}

	// A failed read ends the pass with the injected error, and the rows stay as they are.
	before := tenantRows(t, e.id.TenantID)
	for _, target := range []string{"Store.ClaimProjectionChains", "Tx.RunInTenantTx", "Store.ProjectionEntries", "Store.ContentVersionRow", "Store.OutcomeRow"} {
		f := newArmedFaults(t)
		err := failNamedCall(t, f, target, func() error { _, err := pass(f, 50, true); return err })
		assert.ErrorIs(t, err, f.err, target)
		assert.Equal(t, before, tenantRows(t, e.id.TenantID), "a failed %s writes nothing", target)
	}

	// One chain per page: the pass continues from the last chain it read.
	clean, err := pass(newArmedFaults(t), 1, false)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, clean.Chains, 1)
	assert.Zero(t, clean.Absent+clean.Differing+clean.Failed)

	// A re-creation that fails is counted and the pass goes on; the row stays absent for the next pass.
	asReplica(t, `DELETE FROM content_version WHERE id = '`+methodVersion.String()+`'`)
	var failedInsert svcauth.ProjectionReport
	fi := newArmedFaults(t)
	// A failed Head is counted like a failed insert, so it does not end the pass either.
	fi.spare("Tx.RunInTenantTx", "Objects.Head")
	err = failNamedCall(t, fi, "Store.InsertContentVersion", func() error {
		var err error
		failedInsert, err = pass(fi, 50, true)
		return err
	})
	require.NoError(t, err)
	assert.Equal(t, 1, failedInsert.Failed)
	assert.Zero(t, failedInsert.Inserted)

	// A version whose object is gone is re-created and reported with its missing object.
	require.NoError(t, e.objects.Delete(context.Background(), methodKey, ""))
	repaired, err := pass(newArmedFaults(t), 50, true)
	require.NoError(t, err)
	assert.Equal(t, 1, repaired.Inserted)
	assert.Equal(t, 1, repaired.MissingObjects, "the re-created version's object is not in the store (§7.3.26 item 2)")

	// A re-creation the database refuses is counted as failed and the pass goes on.
	asReplica(t,
		`DELETE FROM review_outcome WHERE id = '`+outcomeID.String()+`'`,
		`DELETE FROM content_version WHERE section_id = '`+method.String()+`'`,
		`DELETE FROM section WHERE id = '`+method.String()+`'`,
	)
	refused, err := pass(newArmedFaults(t), 50, true)
	require.NoError(t, err)
	assert.Equal(t, 1, refused.Failed, "the version of a Section that is gone cannot be re-created")
	assert.Equal(t, 1, refused.Inserted, "the outcome of the Section that remains is")
	var rows int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM content_version WHERE section_id = $1`, method).Scan(&rows))
	assert.Zero(t, rows)
}

func TestProjectionPassCountsUnreadableEntries(t *testing.T) {
	since := dbNow(t)
	e := newReviewEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	for _, entry := range []string{authoring.EntryContentSubmitted, authoring.EntryReviewRecorded} {
		require.NoError(t, postgres.NewTransactor(pool).RunInTx(e.ctx, func(ctx context.Context) error {
			_, err := pgevidence.NewLog().Append(ctx, evidence.Draft{
				ID: uuid.New(), TenantID: e.id.TenantID, ChainKey: e.tender, OccurredAt: dbNow(t), EntryType: entry,
				Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: e.id.UserID}, Payload: map[string]any{"id": 7}, TraceID: "projection",
			})
			return err
		}))
	}
	loop := tenantPool(t, postgres.RoleLoop)
	store := pgauth.NewStore(loop)
	job := svcauth.New(svcauth.Deps{Tx: postgres.NewTransactor(loop), Store: store, Reads: store})
	report, err := job.ProjectionPass(context.Background(), &since, 50, true)
	require.NoError(t, err)
	assert.Equal(t, 2, report.Failed, "an entry that cannot be read is counted and the pass goes on")
	assert.Zero(t, report.Inserted+report.Absent+report.Differing)
}
