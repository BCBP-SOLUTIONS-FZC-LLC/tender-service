//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	documentshttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/domainprofile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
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

	// The correction writes its entry and event; a Tender past taking notice queues no further check result.
	events := lifecycleEvents(t, x.tender.String(), "TenderDocumentRoleCorrected")
	require.Len(t, events, 2)
	assert.Equal(t, v.ID.String(), events[0]["document_version_id"])
	assert.Equal(t, v.DocumentID.String(), events[0]["document_id"])
	assert.Equal(t, "bill_of_quantities", events[0]["document_role"])
	assert.Equal(t, x.id.UserID.String(), events[0]["corrected_by"])
	entries := lifecycleEntries(t, x.tender.String(), "DocumentRoleChanged")
	require.Len(t, entries, 2)
	assert.Equal(t, v.ID.String(), entries[1]["document_version_id"])
	assert.Equal(t, "drawings", entries[1]["document_role"])
	closeTender(t, x.tender)
	before := triggerNotices(t, x.tender)
	_, err = x.roles.Correct(x.ctx, x.id, x.tender, v.DocumentID, v.ID, "bill_of_quantities", corrected.RoleVersion+1)
	require.NoError(t, err)
	assert.Equal(t, before, triggerNotices(t, x.tender))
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

// documentsRolesWithGate is the Roles service over the real store with the Tender access a test chooses.
func documentsRolesWithGate(t *testing.T, gate portlc.TenderAccess, ing portdoc.Ingestion) *svcdoc.Roles {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	return svcdoc.NewRoles(tx, gate, pgdoc.NewStore(pool), fixedProfile{}, ing, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(tx, pgidem.NewStore()), 30*time.Second)
}

func TestQuarantineRetry_CompletedKeyRepeated_AuthorisesAndLocatesLikeARead(t *testing.T) {
	x := newRolesEnv(t, newArmedFaults(t))
	v := x.version
	documentsQuarantine(t, v.ID)
	key := x.key()
	_, err := x.roles.Retry(x.ctx, x.id, key, x.tender, v.DocumentID, v.ID)
	require.NoError(t, err)
	otherTender := x.tender2(t)
	viewer := x.id
	viewer.Roles = nil

	_, err = x.roles.Retry(x.ctx, viewer, key, x.tender, v.DocumentID, v.ID)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a caller who lost the Tender Admin role gets no replay")
	_, err = x.roles.Retry(x.ctx, x.id, key, otherTender, v.DocumentID, v.ID)
	assert.Equal(t, "DOCUMENT_VERSION_NOT_FOUND", codeName(t, err), "a version of another Tender is not returned for the key")
	_, err = x.roles.Retry(x.ctx, x.id, key, x.tender, uuid.New(), v.ID)
	assert.Equal(t, "DOCUMENT_VERSION_NOT_FOUND", codeName(t, err), "nor is a version of another Document")

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, x.tender)
	require.NoError(t, err)
	viewOnly := documentsRolesWithGate(t, documentsExtractionGrantsGate(t, documentsExtractionGrants{level: access.LevelView}), x.ing)
	_, err = viewOnly.Retry(x.ctx, x.id, key, x.tender, v.DocumentID, v.ID)
	assert.Equal(t, "GRANT_LEVEL_INSUFFICIENT", codeName(t, err), "a caller who lost edit access gets no replay")
	assert.Equal(t, 1, x.ing.calls, "ingestion was asked once")

	editor := documentsRolesWithGate(t, documentsExtractionGrantsGate(t, documentsExtractionGrants{level: access.LevelEdit}), x.ing)
	again, err := editor.Retry(x.ctx, x.id, key, x.tender, v.DocumentID, v.ID)
	require.NoError(t, err, "a caller with the role and edit access still replays")
	assert.Equal(t, v.ID, again.ID)
}

func TestQuarantineRetry_DeletedVersion_AnswersDocumentAlreadyDeletedAndCallsNoPeer(t *testing.T) {
	x := newRolesEnv(t, newArmedFaults(t))
	v := x.version
	documentsQuarantine(t, v.ID)
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() + interval '1 day' WHERE id = $1`, v.ID)
	require.NoError(t, err)

	_, err = x.roles.Retry(x.ctx, x.id, x.key(), x.tender, v.DocumentID, v.ID)

	assert.Equal(t, "DOCUMENT_ALREADY_DELETED", codeName(t, err))
	assert.Zero(t, x.ing.calls, "the re-index peer is not called for a deleted version")
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT ingest_state::text FROM document_version WHERE id = $1`, v.ID).Scan(&state))
	assert.Equal(t, "quarantined", state)
}

type rolesEnv struct {
	*versionsEnv
	roles   *svcdoc.Roles
	ing     *fakeIngestion
	metrics *countedMetrics
	tender  uuid.UUID
	version documents.Version
}

// tender2 creates another Tender of the tenant.
func (x *rolesEnv) tender2(t *testing.T) uuid.UUID { return x.versionsEnv.tender(t) }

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
	assert.Equal(t, "Tenders.Load", name, "the first call of a retry checks the caller's access to the Tender, before the answer of its key is read (§10.3 rule 8)")
	assert.ErrorIs(t, err, f.err)
	name, err = failCall(t, f, 2, 0, retry)
	assert.Equal(t, "Store.Get", name, "the second call reads the version the path names")
	assert.ErrorIs(t, err, f.err)
	name, err = failCall(t, f, 3, 0, retry)
	assert.Equal(t, "Tx.RunInTx", name, "the third call looks for the answer of its key (§10.3 rule 4)")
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
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() + interval '1 day' WHERE id = $1`, v.ID)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, v.ID)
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

func TestQuarantineRetryRoute_EveryTenderStateOneKeyAndTheRole(t *testing.T) {
	e := newDocsHTTP(t)
	held := e.recordOver(t, "held.pdf", []byte("held sheet"), nil)
	closed := e.recordOver(t, "closed.pdf", []byte("closed sheet"), nil)
	other := e.recordOver(t, "other.pdf", []byte("other sheet"), nil)
	for _, v := range []map[string]any{held, closed, other} {
		documentsQuarantine(t, v["version_id"])
	}
	path := func(tender uuid.UUID, v map[string]any) string {
		return documentsRetryPath(tender, v["document_id"], v["version_id"])
	}

	admins := e.id
	admins.Roles = []string{identity.RoleTenantAdmin}
	for _, tender := range []uuid.UUID{e.tender, uuid.New()} {
		e.api.keyed(admins, http.MethodPost, path(tender, held), nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	}

	lifecycleSetState(t, e.tender.String(), "on_hold")
	key := uuid.NewString()
	got := e.api.do(e.id, http.MethodPost, path(e.tender, held), nil, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "received", got["ingest_state"], "a held Tender's version is retried")
	e.api.do(e.id, http.MethodPost, path(e.tender, other), nil, "Idempotency-Key", key).
		refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
	lifecycleSetState(t, e.tender.String(), "received")
	closeTender(t, e.tender)
	got = e.api.keyed(e.id, http.MethodPost, path(e.tender, closed), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "received", got["ingest_state"], "and a closed Tender's")
}

func documentsQuarantine(t *testing.T, version any) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = 'parse_failed' WHERE id = $1`, version)
	require.NoError(t, err)
}

func documentsRetryPath(tender, document, version any) string {
	return fmt.Sprintf("/api/v1/tenders/%v/documents/%v/versions/%v/retry", tender, document, version)
}

func TestDocumentRetryRefusals(t *testing.T) {
	type scene struct {
		e, other *docsHTTP
		v        map[string]any
		foreign  map[string]any
		second   uuid.UUID
	}
	cases := []struct {
		name    string
		status  int
		code    string
		prepare func(t *testing.T, s scene)
		path    func(s scene) string
	}{
		{name: "an unknown Tender", status: http.StatusNotFound, code: "TENDER_NOT_FOUND",
			path: func(s scene) string { return documentsRetryPath(uuid.New(), s.v["document_id"], s.v["version_id"]) }},
		{name: "a Tender of another tenant", status: http.StatusNotFound, code: "TENDER_NOT_FOUND",
			path: func(s scene) string { return documentsRetryPath(s.other.tender, s.v["document_id"], s.v["version_id"]) }},
		{name: "an unknown version", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			path: func(s scene) string { return documentsRetryPath(s.e.tender, s.v["document_id"], uuid.New()) }},
		{name: "a version of another tenant", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			path: func(s scene) string {
				return documentsRetryPath(s.e.tender, s.foreign["document_id"], s.foreign["version_id"])
			}},
		{name: "a version of another Tender", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			path: func(s scene) string { return documentsRetryPath(s.second, s.v["document_id"], s.v["version_id"]) }},
		{name: "a version with no Tender", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			prepare: func(t *testing.T, s scene) {
				_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET tender_id = NULL, tenant_level = true, tenant_purpose = 'library_item'
					WHERE id = $1`, s.v["version_id"])
				require.NoError(t, err)
			},
			path: func(s scene) string { return documentsRetryPath(s.e.tender, s.v["document_id"], s.v["version_id"]) }},
		{name: "another document of the Tender", status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND",
			path: func(s scene) string { return documentsRetryPath(s.e.tender, uuid.New(), s.v["version_id"]) }},
		{name: "a purged version", status: http.StatusGone, code: "DOCUMENT_PURGED",
			prepare: func(t *testing.T, s scene) {
				_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person',
					purge_due_at = now() + interval '1 day' WHERE id = $1`, s.v["version_id"])
				require.NoError(t, err)
				_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, s.v["version_id"])
				require.NoError(t, err)
			},
			path: func(s scene) string { return documentsRetryPath(s.e.tender, s.v["document_id"], s.v["version_id"]) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, other := newDocsHTTP(t), newDocsHTTP(t)
			s := scene{e: e, other: other, v: e.recordOver(t, "sheet.pdf", []byte("sheet "+tc.name), nil),
				foreign: other.recordOver(t, "other.pdf", []byte("other "+tc.name), nil), second: e.versionsEnv.tender(t)}
			documentsQuarantine(t, s.v["version_id"])
			documentsQuarantine(t, s.foreign["version_id"])
			if tc.prepare != nil {
				tc.prepare(t, s)
			}
			before, foreignBefore := tenantRows(t, e.id.TenantID), tenantRows(t, other.id.TenantID)

			e.api.keyed(e.id, http.MethodPost, tc.path(s), nil).refused(t, tc.status, tc.code)

			assert.Zero(t, e.ing.calls, "a refused retry asks ingestion for nothing")
			assert.Zero(t, other.ing.calls)
			assert.Equal(t, before, tenantRows(t, e.id.TenantID), "and writes nothing")
			assert.Equal(t, foreignBefore, tenantRows(t, other.id.TenantID))
		})
	}
}

func TestDocumentRetryNeedsEditGrantOnARestrictedTender(t *testing.T) {
	cases := []struct {
		name   string
		level  access.Level
		status int
		code   string
	}{
		{name: "a view grant", level: access.LevelView, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "no grant", status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "an edit grant", level: access.LevelEdit, status: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			v := e.recordOver(t, "sheet.pdf", []byte("sheet "+tc.name), nil)
			documentsQuarantine(t, v["version_id"])
			documentsRestrict(t, e.tender)
			pool := tenantPool(t, postgres.RoleApp)
			tx := postgres.NewTransactor(pool)
			gate := documentsGate(t, documentsGrants{levels: map[uuid.UUID]access.Level{e.tender: tc.level}})
			roles := svcdoc.NewRoles(tx, gate, pgdoc.NewStore(pool), fixedProfile{}, e.ing, pgevidence.NewLog(), postgres.NewOutbox(),
				write.NewRunner(tx, pgidem.NewStore()), 30*time.Second)
			api := newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Roles: roles}))
			before := tenantRows(t, e.id.TenantID)

			got := api.keyed(e.id, http.MethodPost, documentsRetryPath(e.tender, v["document_id"], v["version_id"]), nil)

			if tc.status == http.StatusOK {
				got.ok(t, http.StatusOK)
				assert.Equal(t, 1, e.ing.calls)
				return
			}
			got.refused(t, tc.status, tc.code)
			assert.Zero(t, e.ing.calls)
			assert.Equal(t, before, tenantRows(t, e.id.TenantID))
		})
	}
}

// documentsAfterGet runs a function once, after the first read of a version.
type documentsAfterGet struct {
	portdoc.RoleStore
	after func()
}

func (s *documentsAfterGet) Get(ctx context.Context, tenantID, versionID uuid.UUID) (documents.Version, error) {
	v, err := s.RoleStore.Get(ctx, tenantID, versionID)
	if f := s.after; f != nil {
		s.after = nil
		f()
	}
	return v, err
}

func documentsRolesOn(t *testing.T, e *versionsEnv, store portdoc.RoleStore, ing portdoc.Ingestion) *svcdoc.Roles {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	if store == nil {
		store = pgdoc.NewStore(pool)
	}
	return svcdoc.NewRoles(tx, svclc.NewGate(e.tenders), store, fixedProfile{}, ing, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(tx, pgidem.NewStore()), 30*time.Second)
}

func TestQuarantineRetryAnswersFromAKeyAnotherRequestCompleted(t *testing.T) {
	cases := []struct {
		name                   string
		outerCalls, innerCalls int
		viaStore               bool
	}{
		{name: "after the read of the version", outerCalls: 0, innerCalls: 1, viaStore: true},
		{name: "between the peer call and the effect", outerCalls: 1, innerCalls: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionsEnv(t)
			tender := e.tender(t)
			v := e.record(t, tender, "sheet.pdf", []byte("sheet "+tc.name))
			documentsQuarantine(t, v.ID)
			key := e.key()
			outerIng, innerIng := &fakeIngestion{}, &fakeIngestion{}
			inner := documentsRolesOn(t, e, nil, innerIng)
			complete := func() {
				done, err := inner.Retry(e.ctx, e.id, key, tender, v.DocumentID, v.ID)
				require.NoError(t, err)
				require.Equal(t, documents.IngestReceived, done.IngestState)
			}
			var store portdoc.RoleStore
			if tc.viaStore {
				store = &documentsAfterGet{RoleStore: pgdoc.NewStore(tenantPool(t, postgres.RoleApp)), after: complete}
			} else {
				outerIng.during = func() {
					documentsExpireLease(t, e.id.TenantID, key.Value)
					complete()
				}
			}
			outer := documentsRolesOn(t, e, store, outerIng)

			got, err := outer.Retry(e.ctx, e.id, key, tender, v.DocumentID, v.ID)

			require.NoError(t, err, "the key was completed by another request, so this one answers its result (§10.3 rule 8)")
			assert.Equal(t, documents.IngestReceived, got.IngestState)
			assert.Equal(t, tc.outerCalls, outerIng.calls)
			assert.Equal(t, tc.innerCalls, innerIng.calls)
			assert.Equal(t, 1, count(entryTypes(t, tender), documents.EntryIngestMoved), "the version moved once")
		})
	}
}

func TestQuarantineRetryWaitsForTheTenderLock(t *testing.T) {
	e := newVersionsEnv(t)
	tender := e.tender(t)
	v := e.record(t, tender, "sheet.pdf", []byte("sheet"))
	documentsQuarantine(t, v.ID)
	reached := make(chan struct{})
	ing := &fakeIngestion{during: func() { close(reached) }}
	roles := documentsRolesOn(t, e, nil, ing)

	ctx := context.Background()
	tx, err := admin(t).Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	_, err = tx.Exec(ctx, `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE`, tender)
	require.NoError(t, err)
	var holderPID int
	require.NoError(t, tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID))

	type outcome struct {
		v   documents.Version
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		got, err := roles.Retry(e.ctx, e.id, e.key(), tender, v.DocumentID, v.ID)
		done <- outcome{got, err}
	}()
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the retry never asked ingestion")
	}
	probe := admin(t)
	require.Eventually(t, func() bool {
		var waiting int
		require.NoError(t, probe.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, holderPID).Scan(&waiting))
		return waiting == 1
	}, 30*time.Second, 20*time.Millisecond, "the retry waits on the Tender row another writer holds")
	var state string
	require.NoError(t, probe.QueryRow(ctx, `SELECT ingest_state::text FROM document_version WHERE id = $1`, v.ID).Scan(&state))
	assert.Equal(t, "quarantined", state, "the version is not updated before the Tender row is locked")

	require.NoError(t, tx.Rollback(ctx))
	select {
	case got := <-done:
		require.NoError(t, got.err)
		assert.Equal(t, documents.IngestReceived, got.v.IngestState)
	case <-time.After(30 * time.Second):
		t.Fatal("the retry never finished after the lock was released")
	}
}

func TestQuarantineRetryRecordsTheMoveInTheTenderChain(t *testing.T) {
	x := newRolesEnv(t, newArmedFaults(t))
	v := x.version
	documentsQuarantine(t, v.ID)
	id := x.id
	id.RequestID = "req-" + uuid.NewString()
	eventsBefore := outboxTypes(t, x.tender.String())

	_, err := x.roles.Retry(x.ctx, id, x.key(), x.tender, v.DocumentID, v.ID)
	require.NoError(t, err)

	rows, err := admin(t).Query(context.Background(), `SELECT actor_kind::text, actor_subject_id, trace_id, payload->>'document_version_id',
		payload->>'from_state', payload->>'to_state' FROM evidence_log WHERE chain_key = $1 AND entry_type = $2`, x.tender, documents.EntryIngestMoved)
	require.NoError(t, err)
	defer rows.Close()
	type entry struct {
		kind, trace, version, from, to string
		actor                          uuid.UUID
	}
	var got []entry
	for rows.Next() {
		var en entry
		var trace *string
		require.NoError(t, rows.Scan(&en.kind, &en.actor, &trace, &en.version, &en.from, &en.to))
		if trace != nil {
			en.trace = *trace
		}
		got = append(got, en)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []entry{{kind: "person", actor: id.UserID, trace: id.RequestID, version: v.ID.String(), from: "quarantined", to: "received"}}, got)
	assert.Equal(t, eventsBefore, outboxTypes(t, x.tender.String()), "a retry publishes no event")
}

// sharedEngineFailure records the same bytes twice and fails their one scan until both are blocked.
func sharedEngineFailure(t *testing.T) (*scanEnv, uuid.UUID, documents.Version, documents.Version, []byte) {
	t.Helper()
	e := newScanEnv(t)
	tender := e.tender(t)
	content := []byte("bill of quantities")
	original := e.recordPending(t, tender, "a.pdf", content)
	duplicate := e.recordPending(t, tender, "b.pdf", content)
	e.client.onSend = func(portdoc.ScanRequest) (portdoc.ScanReport, error) {
		return portdoc.ScanReport{}, portdoc.ErrScanRejected
	}
	e.run(t, time.Hour, time.Hour, original)
	e.run(t, time.Hour, time.Hour, original)
	require.Equal(t, "failed", scanOf(t, duplicate.ID).State)
	e.client.onSend = nil
	return e, tender, original, duplicate, content
}

// §7.2.11 step 8: every version that shares the object returns to pending together, each with its move.
func TestScanRetryReturnsEveryVersionSharingTheObject(t *testing.T) {
	for name, deleteDuplicate := range map[string]bool{"both live": false, "a deleted duplicate": true} {
		t.Run(name, func(t *testing.T) {
			e, tender, original, duplicate, _ := sharedEngineFailure(t)
			if deleteDuplicate {
				_, _, err := e.vers.Delete(e.ctx, e.id, e.key(), tender, duplicate.DocumentID, duplicate.ID, "")
				require.NoError(t, err)
			}

			_, err := e.roles(t).Retry(e.ctx, e.id, e.key(), tender, original.DocumentID, original.ID)
			require.NoError(t, err)

			for _, v := range []documents.Version{original, duplicate} {
				got := scanOf(t, v.ID)
				assert.Equal(t, "pending", got.State)
				assert.Equal(t, "received", got.Ingest)
				assert.Equal(t, "1", schemaScalar(t, `SELECT count(*)::text FROM evidence_log WHERE chain_key = $1 AND entry_type = $2
					AND payload->>'document_version_id' = $3 AND payload->>'to_state' = 'received'`, tender, documents.EntryIngestMoved, v.ID.String()))
			}
		})
	}
}

// §7.2.22 step 12: a version whose object was cleared and encrypted since takes that state, as a new duplicate does.
func TestScanRetryOfADuplicateTakesTheStateOfItsClearedOriginal(t *testing.T) {
	e, tender, original, duplicate, content := sharedEngineFailure(t)
	_, err := unguarded(t).Exec(context.Background(), `UPDATE document_version SET scan_state = 'pending', ingest_state = 'received',
		quarantine_reason = NULL, scan_completed_at = NULL WHERE id = $1`, original.ID)
	require.NoError(t, err)
	e.encrypt(t, tender, original, content)

	got, err := e.roles(t).Retry(e.ctx, e.id, e.key(), tender, duplicate.DocumentID, duplicate.ID)
	require.NoError(t, err)

	assert.Equal(t, documents.ScanClean, got.ScanState)
	body, err := e.download(t, tender, got)
	require.NoError(t, err)
	assert.Equal(t, string(content), body)
	assert.Equal(t, "1", schemaScalar(t, `SELECT count(*)::text FROM outbox_events WHERE event_type = 'TenderDocumentVersionReceived'
		AND payload::jsonb #>> '{data,document_version_id}' = $1`, duplicate.ID.String()), "ingestion hears of it")
}

func documentsRolePath(tender uuid.UUID, v map[string]any) string {
	return fmt.Sprintf("/api/v1/tenders/%v/documents/%v/versions/%v/role", tender, v["document_id"], v["version_id"])
}

func documentsRoleBody(role string, expected any) map[string]any {
	return map[string]any{"document_role": role, "expected_role_version": expected}
}

// documentsRoleAPI is the role correction route over the real services, with the Tender gate and profile source a test chooses.
func documentsRoleAPI(t *testing.T, gate portlc.TenderAccess, profiles port.ProfileSource) *httpAPI {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	roles := svcdoc.NewRoles(tx, gate, pgdoc.NewStore(pool), profiles, &fakeIngestion{}, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(tx, pgidem.NewStore()), 30*time.Second)
	return newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{Roles: roles}))
}

func documentsRoleProfile(t *testing.T) profile.Profile {
	t.Helper()
	p, err := profile.Parse([]byte(documentsHTTPProfile))
	require.NoError(t, err)
	return p
}

func documentsRoleState(t *testing.T, version any) (role string, roleVersion int) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT document_role::text, role_version FROM document_version WHERE id = $1`, version).
		Scan(&role, &roleVersion))
	return role, roleVersion
}

func TestDocumentRoleCorrection_RestrictedTender_NeedsEditGrant(t *testing.T) {
	cases := []struct {
		name   string
		level  access.Level
		status int
		code   string
	}{
		{name: "a view grant", level: access.LevelView, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "no grant", status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "an edit grant", level: access.LevelEdit, status: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			v := e.recordOver(t, "sheet.pdf", []byte("sheet "+tc.name), nil)
			documentsRestrict(t, e.tender)
			gate := documentsGate(t, documentsGrants{levels: map[uuid.UUID]access.Level{e.tender: tc.level}})
			api := documentsRoleAPI(t, gate, fixedProfile{documentsRoleProfile(t)})
			_, roleBefore := documentsRoleState(t, v["version_id"])
			before := tenantRows(t, e.id.TenantID)

			got := api.do(e.id, http.MethodPut, documentsRolePath(e.tender, v), documentsRoleBody("drawings", v["role_version"]))

			if tc.status == http.StatusOK {
				got.ok(t, http.StatusOK)
				role, roleAfter := documentsRoleState(t, v["version_id"])
				assert.Equal(t, "drawings", role)
				assert.Equal(t, roleBefore+1, roleAfter)
				return
			}
			got.refused(t, tc.status, tc.code)
			_, roleAfter := documentsRoleState(t, v["version_id"])
			assert.Equal(t, roleBefore, roleAfter)
			assert.Equal(t, before, tenantRows(t, e.id.TenantID), "a refused correction writes nothing")
		})
	}
}

func TestDocumentRoleCorrection_UnknownTenderOrVersion_Answers404(t *testing.T) {
	cases := []struct {
		name string
		code string
		path func(e, other *docsHTTP, v, foreign map[string]any) string
	}{
		{name: "an unknown Tender", code: "TENDER_NOT_FOUND",
			path: func(_, _ *docsHTTP, v, _ map[string]any) string { return documentsRolePath(uuid.New(), v) }},
		{name: "a Tender of another tenant", code: "TENDER_NOT_FOUND",
			path: func(_, other *docsHTTP, v, _ map[string]any) string { return documentsRolePath(other.tender, v) }},
		{name: "an unknown version", code: "DOCUMENT_VERSION_NOT_FOUND",
			path: func(e, _ *docsHTTP, v, _ map[string]any) string {
				return documentsRolePath(e.tender, map[string]any{"document_id": v["document_id"], "version_id": uuid.New()})
			}},
		{name: "a version of another tenant", code: "DOCUMENT_VERSION_NOT_FOUND",
			path: func(e, _ *docsHTTP, _, foreign map[string]any) string { return documentsRolePath(e.tender, foreign) }},
		{name: "another document of the Tender", code: "DOCUMENT_VERSION_NOT_FOUND",
			path: func(e, _ *docsHTTP, v, _ map[string]any) string {
				return documentsRolePath(e.tender, map[string]any{"document_id": uuid.New(), "version_id": v["version_id"]})
			}},
		{name: "a version of another Tender", code: "DOCUMENT_VERSION_NOT_FOUND",
			path: func(_, _ *docsHTTP, v, _ map[string]any) string { return documentsRolePath(v["second"].(uuid.UUID), v) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, other := newDocsHTTP(t), newDocsHTTP(t)
			v := e.recordOver(t, "sheet.pdf", []byte("sheet "+tc.name), nil)
			foreign := other.recordOver(t, "other.pdf", []byte("other "+tc.name), nil)
			v["second"] = e.versionsEnv.tender(t)
			before, foreignBefore := tenantRows(t, e.id.TenantID), tenantRows(t, other.id.TenantID)

			e.api.do(e.id, http.MethodPut, tc.path(e, other, v, foreign), documentsRoleBody("drawings", v["role_version"])).
				refused(t, http.StatusNotFound, tc.code)

			assert.Equal(t, before, tenantRows(t, e.id.TenantID), "a refused correction writes nothing")
			assert.Equal(t, foreignBefore, tenantRows(t, other.id.TenantID))
		})
	}
}

func TestDocumentRoleCorrection_RoleLength_CountsUpToOneHundredCharacters(t *testing.T) {
	cases := []struct {
		name   string
		role   string
		status int
		code   string
		field  bool
	}{
		{name: "101 characters", role: strings.Repeat("a", 101), status: http.StatusBadRequest, code: "VALIDATION_FAILED", field: true},
		{name: "100 characters", role: strings.Repeat("a", 100), status: http.StatusUnprocessableEntity, code: "ROLE_NOT_IN_TAXONOMY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			v := e.recordOver(t, "sheet.pdf", []byte("sheet "+tc.name), nil)
			_, roleBefore := documentsRoleState(t, v["version_id"])

			got := e.api.do(e.id, http.MethodPut, documentsRolePath(e.tender, v), documentsRoleBody(tc.role, v["role_version"]))

			got.refused(t, tc.status, tc.code)
			if tc.field {
				errs, _ := got.JSON(t)["validationErrors"].([]any)
				require.Len(t, errs, 1, "body: %s", got.Body)
				assert.Equal(t, "document_role", errs[0].(map[string]any)["field"])
			}
			_, roleAfter := documentsRoleState(t, v["version_id"])
			assert.Equal(t, roleBefore, roleAfter)
		})
	}
}

func TestDocumentRoleCorrection_RoleTheVersionAlreadyHolds_Answers200AndRecordsACorrection(t *testing.T) {
	e := newDocsHTTP(t)
	v := e.recordOver(t, "sheet.pdf", []byte("sheet"), nil)
	path := documentsRolePath(e.tender, v)
	first := e.api.do(e.id, http.MethodPut, path, documentsRoleBody("drawings", v["role_version"])).ok(t, http.StatusOK).JSON(t)
	_, roleBefore := documentsRoleState(t, v["version_id"])
	entries, events := count(entryTypes(t, e.tender), documents.EntryRoleChanged), count(outboxTypes(t, e.tender.String()), documents.EventDocumentRoleCorrected)

	again := e.api.do(e.id, http.MethodPut, path, documentsRoleBody("drawings", first["role_version"])).ok(t, http.StatusOK).JSON(t)

	role, roleAfter := documentsRoleState(t, v["version_id"])
	assert.Equal(t, "drawings", role)
	assert.Equal(t, roleBefore+1, roleAfter, "a person confirming the role raises the role number, which keeps an ingestion proposal from replacing it")
	assert.Equal(t, "person", again["role_source"])
	assert.Equal(t, entries+1, count(entryTypes(t, e.tender), documents.EntryRoleChanged))
	assert.Equal(t, events+1, count(outboxTypes(t, e.tender.String()), documents.EventDocumentRoleCorrected))
}

func TestDocumentRoleCorrection_DeletedVersion_Answers409AlreadyDeleted(t *testing.T) {
	e := newDocsHTTP(t)
	v := e.recordOver(t, "sheet.pdf", []byte("sheet"), nil)
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person',
		purge_due_at = now() + interval '1 day' WHERE id = $1`, v["version_id"])
	require.NoError(t, err)
	roleBefore, numberBefore := documentsRoleState(t, v["version_id"])
	before := tenantRows(t, e.id.TenantID)

	e.api.do(e.id, http.MethodPut, documentsRolePath(e.tender, v), documentsRoleBody("drawings", v["role_version"])).
		refused(t, http.StatusConflict, "DOCUMENT_ALREADY_DELETED")

	role, number := documentsRoleState(t, v["version_id"])
	assert.Equal(t, roleBefore, role)
	assert.Equal(t, numberBefore, number)
	assert.Equal(t, before, tenantRows(t, e.id.TenantID), "a refused correction writes nothing")
}

func TestDocumentRoleCorrection_RoleNumberOutsideTheInt32Range_Answers400(t *testing.T) {
	cases := []struct {
		name     string
		expected any
		status   int
		code     string
	}{
		{name: "number that wraps to the current one", expected: int64(1<<32) + 1, status: http.StatusBadRequest, code: "VALIDATION_FAILED"},
		{name: "one above the largest number", expected: int64(1 << 31), status: http.StatusBadRequest, code: "VALIDATION_FAILED"},
		{name: "the largest number", expected: int64(1<<31 - 1), status: http.StatusConflict, code: "ROLE_VERSION_CONFLICT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			v := e.recordOver(t, "sheet.pdf", []byte("sheet "+tc.name), nil)
			require.EqualValues(t, 1, v["role_version"], "a wrapped number can only match a current number of 1")
			roleBefore, numberBefore := documentsRoleState(t, v["version_id"])

			got := e.api.do(e.id, http.MethodPut, documentsRolePath(e.tender, v), documentsRoleBody("drawings", tc.expected))

			got.refused(t, tc.status, tc.code)
			if tc.status == http.StatusBadRequest {
				errs, _ := got.JSON(t)["validationErrors"].([]any)
				require.Len(t, errs, 1, "body: %s", got.Body)
				assert.Equal(t, "expected_role_version", errs[0].(map[string]any)["field"])
			}
			role, number := documentsRoleState(t, v["version_id"])
			assert.Equal(t, roleBefore, role)
			assert.Equal(t, numberBefore, number)
		})
	}
}

func TestDocumentRoleCorrection_TenderGoneAtTheLock_Answers404(t *testing.T) {
	e := newDocsHTTP(t)
	v := e.recordOver(t, "sheet.pdf", []byte("sheet"), nil)
	var removed int
	hook := &lockHook{TenderAccess: svclc.NewGate(e.tenders), before: func() {
		conn := admin(t)
		_, err := conn.Exec(context.Background(), `SET session_replication_role = replica`)
		require.NoError(t, err)
		tag, err := conn.Exec(context.Background(), `DELETE FROM tender WHERE id = $1`, e.tender)
		require.NoError(t, err)
		removed = int(tag.RowsAffected())
	}}
	api := documentsRoleAPI(t, hook, fixedProfile{documentsRoleProfile(t)})
	_, roleBefore := documentsRoleState(t, v["version_id"])

	api.do(e.id, http.MethodPut, documentsRolePath(e.tender, v), documentsRoleBody("drawings", v["role_version"])).
		refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	assert.Equal(t, 1, removed, "the Tender was removed after the access check and before the lock")
	assert.Equal(t, 1, hook.locks)
	_, roleAfter := documentsRoleState(t, v["version_id"])
	assert.Equal(t, roleBefore, roleAfter)
	assert.Zero(t, count(entryTypes(t, e.tender), documents.EntryRoleChanged))
	assert.Zero(t, count(outboxTypes(t, e.tender.String()), documents.EventDocumentRoleCorrected))
}

func TestDocumentRoleCorrection_TwoCallsWithTheSameRoleNumber_OneSucceedsAndOneConflicts(t *testing.T) {
	e := newDocsHTTP(t)
	v := e.recordOver(t, "sheet.pdf", []byte("sheet"), nil)
	path := documentsRolePath(e.tender, v)
	_, roleBefore := documentsRoleState(t, v["version_id"])
	ctx := context.Background()

	// A second connection holds the Tender row, so both requests pass their reads and meet at the lock.
	holder, err := admin(t).Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = holder.Rollback(ctx) })
	_, err = holder.Exec(ctx, `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE`, e.tender)
	require.NoError(t, err)
	var holderPID int
	require.NoError(t, holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID))

	roles := []string{"drawings", "specification"}
	results := make(chan *apiResponse, len(roles))
	var wg sync.WaitGroup
	for _, role := range roles {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- e.api.do(e.id, http.MethodPut, path, documentsRoleBody(role, v["role_version"]))
		}()
	}
	probe := admin(t)
	require.Eventually(t, func() bool {
		var waiting int
		// The second waiter queues behind the first for the row, so it is blocked by the first, not by the holder.
		err := probe.QueryRow(ctx, `WITH RECURSIVE chain(pid) AS (
			SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))
			UNION
			SELECT a.pid FROM pg_stat_activity a JOIN chain c ON c.pid = ANY(pg_blocking_pids(a.pid))
		) SELECT count(*) FROM chain`, holderPID).Scan(&waiting)
		return err == nil && waiting == len(roles)
	}, 30*time.Second, 20*time.Millisecond, "both corrections wait on the Tender row")
	require.NoError(t, holder.Rollback(ctx))

	var statuses, codes []string
	for range roles {
		select {
		case r := <-results:
			statuses = append(statuses, fmt.Sprint(r.Status))
			codes = append(codes, r.Code())
		case <-time.After(30 * time.Second):
			t.Fatal("a correction never finished after the lock was released")
		}
	}
	wg.Wait()

	assert.ElementsMatch(t, []string{"200", "409"}, statuses)
	assert.ElementsMatch(t, []string{"", "ROLE_VERSION_CONFLICT"}, codes)
	_, roleAfter := documentsRoleState(t, v["version_id"])
	assert.Equal(t, roleBefore+1, roleAfter, "only the winner raised the role number")
	assert.Equal(t, 1, count(entryTypes(t, e.tender), documents.EntryRoleChanged))
	assert.Equal(t, 1, count(outboxTypes(t, e.tender.String()), documents.EventDocumentRoleCorrected))
}

func TestDocumentRoleCorrection_CorruptProfileCacheEntry_IsAMissAndTheProfileIsFetched(t *testing.T) {
	e := newDocsHTTP(t)
	v := e.recordOver(t, "sheet.pdf", []byte("sheet"), nil)
	var asked atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(documentsHTTPProfile))
	}))
	t.Cleanup(server.Close)
	key := domainprofile.LatestKey(e.id.TenantID)
	cache := &documentsMemCache{items: map[string][]byte{key: []byte("not json")}}
	source := domainprofile.New(peer.New("domain_profile", server.URL, nil), cache, 10*time.Second)
	api := documentsRoleAPI(t, svclc.NewGate(e.tenders), source)

	got := api.do(e.id, http.MethodPut, documentsRolePath(e.tender, v), documentsRoleBody("drawings", v["role_version"])).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "drawings", got["document_role"])
	assert.EqualValues(t, 1, asked.Load(), "the unreadable entry is no hit, so the peer is asked")
	repaired, _ := cache.Get(context.Background(), key)
	assert.True(t, json.Valid(repaired), "the fetched profile replaces the corrupt entry")
}
