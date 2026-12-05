//go:build integration

package postgres_test

import (
	"context"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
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
	// during runs inside the re-index request, as an ingestion event applied while the request is in flight.
	during func()
}

func (f *fakeIngestion) Reindex(context.Context, uuid.UUID, uuid.UUID) error {
	f.calls++
	if f.during != nil {
		f.during()
	}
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

func TestRoleCorrectionRunsTheStageTriggerCheck(t *testing.T) {
	x := newRolesEnv(t, newArmedFaults(t))
	x.roles.WithStageTriggers(stageTriggers(t))
	startedTender(t, x.tender)
	v := x.version

	corrected, err := x.roles.Correct(x.ctx, x.id, x.tender, v.DocumentID, v.ID, "bill_of_quantities", v.RoleVersion)
	require.NoError(t, err)
	assert.Equal(t, []triggerNotice{{"prequalification", "document_role", v.ID.String()}}, triggerNotices(t, x.tender))

	_, err = x.roles.Correct(x.ctx, x.id, x.tender, v.DocumentID, v.ID, "drawings", corrected.RoleVersion)
	require.NoError(t, err)
	assert.Equal(t, []triggerNotice{
		{"bid_no_bid", "document_role", v.ID.String()}, {"bid_preparation", "document_role", v.ID.String()},
		{"prequalification", "document_role", v.ID.String()},
	}, triggerNotices(t, x.tender), "a role changed to another trigger adds its notices and keeps the earlier one")
}

func TestQuarantineRetryOfAVersionIngestionAlreadyMoved(t *testing.T) {
	x := newRolesEnv(t, newArmedFaults(t))
	v := x.version
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = 'parse_failed' WHERE id = $1`, v.ID)
	require.NoError(t, err)
	x.ing.during = func() {
		_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'indexed', quarantine_reason = NULL WHERE id = $1`, v.ID)
		require.NoError(t, err)
	}

	key := x.key()
	got, err := x.roles.Retry(x.ctx, x.id, key, x.tender, v.DocumentID, v.ID)
	require.NoError(t, err, "the DocumentIndexed event won the race, which §7.2.12 step 3 allows")
	assert.Equal(t, documents.IngestIndexed, got.IngestState)
	assert.NotContains(t, entryTypes(t, x.tender), documents.EntryIngestMoved, "the retry moved nothing, so it records no move")

	again, err := x.roles.Retry(x.ctx, x.id, key, x.tender, v.DocumentID, v.ID)
	require.NoError(t, err, "the key is complete, so a repeat replays")
	assert.Equal(t, documents.IngestIndexed, again.IngestState)
	assert.Equal(t, 1, x.ing.calls)
}

func TestQuarantineRetryReplaysItsFirstAnswer(t *testing.T) {
	x := newRolesEnv(t, newArmedFaults(t))
	v := x.version
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = 'parse_failed' WHERE id = $1`, v.ID)
	require.NoError(t, err)

	key := x.key()
	first, err := x.roles.Retry(x.ctx, x.id, key, x.tender, v.DocumentID, v.ID)
	require.NoError(t, err)
	assert.Equal(t, documents.IngestReceived, first.IngestState)
	again, err := x.roles.Retry(x.ctx, x.id, key, x.tender, v.DocumentID, v.ID)
	require.NoError(t, err, "a repeated key replays its first answer before the quarantine check (§10.3 rule 4)")
	assert.Equal(t, first.ID, again.ID)
	assert.Equal(t, 1, x.ing.calls, "ingestion is asked once")
	_, err = x.roles.Retry(x.ctx, x.id, x.key(), x.tender, v.DocumentID, v.ID)
	assert.Equal(t, "VERSION_NOT_QUARANTINED", codeName(t, err), "a new key still meets the check")
}

type rolesEnv struct {
	*versionsEnv
	roles   *svcdoc.Roles
	ing     *fakeIngestion
	metrics *countedMetrics
	tender  uuid.UUID
	version documents.Version
}

func newRolesEnv(t *testing.T, f *armedFaults) *rolesEnv {
	t.Helper()
	e := newVersionsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7","taxonomy":{"document_roles":["bill_of_quantities","drawings","unknown"]}}`))
	require.NoError(t, err)
	c := f.ctrl
	tx := faulty[port.Transactor](f, "Tx", mocks.NewMockTransactor(c), port.Transactor(postgres.NewTransactor(pool)))
	ing := &fakeIngestion{}
	metrics := &countedMetrics{}
	roles := svcdoc.NewRoles(tx,
		faulty[portlc.TenderAccess](f, "Tenders", lifecyclemocks.NewMockTenderAccess(c), svclc.NewGate(e.tenders)),
		faulty[portdoc.RoleStore](f, "Store", documentsmocks.NewMockRoleStore(c), portdoc.RoleStore(pgdoc.NewStore(pool))),
		faulty[port.ProfileSource](f, "Profiles", mocks.NewMockProfileSource(c), port.ProfileSource(fixedProfile{prof})),
		faulty[portdoc.Ingestion](f, "Ingestion", documentsmocks.NewMockIngestion(c), portdoc.Ingestion(ing)),
		faulty[port.EvidenceLog](f, "Evidence", mocks.NewMockEvidenceLog(c), pgevidence.NewLog()),
		faulty[port.Outbox](f, "Outbox", mocks.NewMockOutbox(c), postgres.NewOutbox()),
		write.NewRunner(tx, pgidem.NewStore()), 30*time.Second).WithMetrics(metrics)
	roles.WithAuthoring(faulty[portdoc.AuthoringHooks](f, "Hooks", documentsmocks.NewMockAuthoringHooks(c), portdoc.AuthoringHooks(permissiveHooks{})))
	tid := e.tender(t)
	return &rolesEnv{versionsEnv: e, roles: roles, ing: ing, metrics: metrics, tender: tid, version: e.record(t, tid, "a.pdf", []byte("sheet"))}
}

func TestRoleWritesFailWholeOnAnyDependencyFailure(t *testing.T) {
	f := newArmedFaults(t)
	x := newRolesEnv(t, f)
	v := x.version

	failed := failEveryDependency(t, f, x.id.TenantID, func(int) error {
		_, err := x.roles.Correct(x.ctx, x.id, x.tender, v.DocumentID, v.ID, "bill_of_quantities", v.RoleVersion)
		return err
	})
	for _, call := range []string{"Tenders.Load", "Store.Get", "Profiles.Latest", "Tx.RunInTx", "Tenders.Lock", "Store.SetRoleByPerson", "Evidence.Append",
		"Outbox.Enqueue", "Hooks.CheckRequiredDocuments"} {
		assert.Contains(t, failed, call)
	}

	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = 'parse_failed' WHERE id = $1`, v.ID)
	require.NoError(t, err)
	// The read of the version after the commit is covered by its own run below.
	f.spare("Store.Get")
	failed = failEveryDependency(t, f, x.id.TenantID, func(attempt int) error {
		_, err := x.roles.Retry(x.ctx, x.id, x.keyOf(attempt, "retry"), x.tender, v.DocumentID, v.ID)
		return err
	})
	for _, call := range []string{"Ingestion.Reindex", "Tenders.Lock", "Store.RetryQuarantined", "Evidence.Append"} {
		assert.Contains(t, failed, call)
	}
	assert.Contains(t, x.metrics.retries, "error", "an ingestion failure that is no refusal counts as an error")
	assert.Contains(t, x.metrics.retries, "success")
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT ingest_state::text FROM document_version WHERE id = $1`, v.ID).Scan(&state))
	assert.Equal(t, "received", state, "the run no failure returned the version to Received")
}

func TestRoleRetryReadsTheVersionBeforeAndAfter(t *testing.T) {
	f := newArmedFaults(t)
	retry := func(t *testing.T) func() error {
		x := newRolesEnv(t, f)
		_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = 'parse_failed' WHERE id = $1`, x.version.ID)
		require.NoError(t, err)
		return func() error {
			_, err := x.roles.Retry(x.ctx, x.id, x.keyOf(1, "retry"), x.tender, x.version.DocumentID, x.version.ID)
			return err
		}
	}
	name, err := failCall(t, f, 1, 0, retry)
	assert.Equal(t, "Tx.RunInTx", name, "the first call of a retry looks for the answer of its key (§10.3 rule 4)")
	assert.ErrorIs(t, err, f.err)
	name, err = failCall(t, f, 3, 0, retry)
	assert.Equal(t, "Store.Get", name, "the third call of a retry reads the version to retry")
	assert.ErrorIs(t, err, f.err)
	name, err = failCall(t, f, 0, 1, retry)
	assert.Equal(t, "Store.Get", name, "the last call reads the version back after the commit")
	assert.ErrorIs(t, err, f.err)
}

func TestRoleRetryOfAQuarantinedArchiveAsksIngestionForNothing(t *testing.T) {
	f := newArmedFaults(t)
	x := newRolesEnv(t, f)
	v := x.version
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET archive_expansion = 'pending', ingest_state = 'quarantined',
		quarantine_reason = 'archive_unreadable' WHERE id = $1`, v.ID)
	require.NoError(t, err)
	_, err = x.roles.Retry(x.ctx, x.id, x.key(), x.tender, v.DocumentID, v.ID)
	require.NoError(t, err)
	assert.Zero(t, x.ing.calls, "an archive is expanded again by its job, so ingestion is not asked")
	assert.Empty(t, x.metrics.retries)
}

func TestRoleRefusalsAndStaleRepair(t *testing.T) {
	f := newArmedFaults(t)
	x := newRolesEnv(t, f)
	v := x.version
	viewer := x.id
	viewer.Roles = nil
	_, err := x.roles.Correct(x.ctx, viewer, x.tender, v.DocumentID, v.ID, "drawings", v.RoleVersion)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "only a Tender Admin corrects a role")
	_, err = x.roles.Correct(x.ctx, x.id, x.tender, uuid.New(), v.ID, "drawings", v.RoleVersion)
	assert.Equal(t, "DOCUMENT_VERSION_NOT_FOUND", codeName(t, err))
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() + interval '1 day',
		purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, v.ID)
	require.NoError(t, err)
	_, err = x.roles.Correct(x.ctx, x.id, x.tender, v.DocumentID, v.ID, "drawings", v.RoleVersion)
	assert.Equal(t, "DOCUMENT_PURGED", codeName(t, err))

	outcome, err := x.roles.RepairStale(x.ctx, port.StaleRow{TenantID: x.id.TenantID, Key: "missing-key"})
	require.NoError(t, err)
	assert.Equal(t, port.StaleReleased, outcome)
	f.arm(1)
	outcome, err = x.roles.RepairStale(x.ctx, port.StaleRow{TenantID: x.id.TenantID, Key: "missing-key"})
	f.arm(0)
	assert.ErrorIs(t, err, f.err)
	assert.Equal(t, port.StaleLeft, outcome, "a row that could not be released is left for the next sweep")
}
