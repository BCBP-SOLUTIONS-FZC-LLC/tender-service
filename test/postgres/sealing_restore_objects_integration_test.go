//go:build integration

package postgres_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// listedSealed lists the objects of the test's bucket with the modification time a test names.
type listedSealed struct {
	*subSealed
	modified time.Time
}

func (l listedSealed) ListSealed(_ context.Context, prefix string, fn func(port.SealedObject) error) error {
	l.mu.Lock()
	var keys []string
	for k := range l.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	l.mu.Unlock()
	slices.Sort(keys)
	for _, k := range keys {
		if err := fn(port.SealedObject{Key: k, ModifiedAt: l.modified}); err != nil {
			return err
		}
	}
	return nil
}

// loseSubmissions deletes the rows a restore would have lost, as the retention purge role does, and nothing else.
func loseSubmissions(t *testing.T, ids ...uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	tx, err := admin(t).Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SET LOCAL ROLE tender_purge`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `DELETE FROM submission_record WHERE id = ANY($1)`, ids)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
}

func TestRestoreObjectsRecreateLostSubmissionRecordsFromTheirSealedObjects(t *testing.T) {
	ctx := context.Background()
	e := newSubEnv(t)
	e.activate(t)
	tenant := e.id.TenantID
	letter, _, err := e.record("letter", sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: time.Now().UTC()})
	require.NoError(t, err)
	offer, _, err := e.record("offer", e.offer())
	require.NoError(t, err)

	store := pgseal.NewStore(tenantPool(t, postgres.RoleLoop))
	originals := map[uuid.UUID]sealing.Submission{}
	for _, r := range []sealing.Submission{letter, offer} {
		got, err := store.Submission(asTenant(tenant), tenant, r.ID)
		require.NoError(t, err)
		originals[r.ID] = got
	}
	// The letter's object says it was sealed under another format and profile; the offer's object says nothing of either.
	e.sealed.meta[letter.SealedObjectKey]["seal-version"], e.sealed.meta[letter.SealedObjectKey]["tsa-profile"] = "2", "public"
	delete(e.sealed.meta[offer.SealedObjectKey], "seal-version")
	delete(e.sealed.meta[offer.SealedObjectKey], "tsa-profile")
	loseSubmissions(t, letter.ID, offer.ID)
	audit := issuesOf(t, e)
	job := restoreJobOf(t, e, audit, time.Now())
	since := time.Now().Add(-time.Hour)

	got, err := job.RecoverSealed(ctx, tenant, since)
	require.NoError(t, err)
	assert.Equal(t, 2, got.Recreated)
	assert.Zero(t, got.NotRecreated, "%v", got.Listed)
	for id, want := range originals {
		row, err := store.Submission(asTenant(tenant), tenant, id)
		require.NoError(t, err, "the row is back")
		assert.Equal(t, want.TenderID, row.TenderID)
		assert.Equal(t, want.Kind, row.Kind)
		assert.Equal(t, want.Channel, row.Channel)
		assert.True(t, want.SentAt.Equal(row.SentAt), "sent_at")
		assert.Equal(t, want.IssuedBy, row.IssuedBy)
		assert.Equal(t, want.ProofDocumentVersionID, row.ProofDocumentVersionID)
		assert.Equal(t, want.IncludedArtifactIDs, row.IncludedArtifactIDs)
		assert.Equal(t, want.SealedObjectKey, row.SealedObjectKey)
		assert.Equal(t, want.SealedHash, row.SealedHash)
		assert.Equal(t, want.SealKeyVersion, row.SealKeyVersion)
		if id == letter.ID {
			assert.Equal(t, 2, row.SealVersion, "the seal's format version comes back from the object's metadata")
			assert.Equal(t, "public", row.TSAProfile, "and its timestamp authority profile")
		} else {
			assert.Equal(t, 1, row.SealVersion, "an object with no seal version is the first format")
			assert.Equal(t, "platform", row.TSAProfile, "and the one profile")
		}
		assert.True(t, want.SealedAt.Equal(row.SealedAt), "sealed_at")
		assert.Equal(t, want.Source, row.Source)
		var entries int
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'SubmissionRecorded'
			AND payload ->> 'submission_id' = $2`, e.tender, id.String()).Scan(&entries))
		assert.Equal(t, 2, entries, "the original entry stays in this test's log, and the run appends its own under the job's actor")
	}

	again, err := job.RecoverSealed(ctx, tenant, since)
	require.NoError(t, err)
	assert.Zero(t, again.Recreated+again.NotRecreated, "a repeat run finds every row present")

	later, err := restoreJobOf(t, e, audit, time.Now().Add(-48*time.Hour)).RecoverSealed(ctx, tenant, since)
	require.NoError(t, err)
	assert.Zero(t, later.Recreated+later.NotRecreated, "an object written before the restore point is left alone")
}

// issuesOf is an Audit Log that holds the issue events the service enqueued for the environment's Tender.
func issuesOf(t *testing.T, e *subEnv) *auditOf {
	t.Helper()
	audit := &auditOf{entries: map[uuid.UUID][]portlc.AuditEntry{}}
	for _, payload := range responseJSONRows(t, `SELECT (payload::jsonb -> 'data')::text FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderSubmissionIssued'`, e.tender.String()) {
		audit.entries[e.id.TenantID] = append(audit.entries[e.id.TenantID], auditRow(t, uuid.NewString(), "tender.submission.issued", payload))
	}
	return audit
}

// restoreJobOf is the reconciliation over the sealed objects of the environment, all written at the time given.
func restoreJobOf(t *testing.T, e *subEnv, audit portlc.AuditLog, modified time.Time) *svcseal.RestoreObjects {
	t.Helper()
	pool := tenantPool(t, postgres.RoleLoop)
	store := pgseal.NewStore(pool)
	return svcseal.NewRestoreObjects(svcseal.RestoreDeps{
		Tx: postgres.NewTransactor(pool), Store: store, Submissions: store, Sealed: e.sealed, RecordKeys: e.dataKeys, Evidence: pgevidence.NewLog(),
		Listing: listedSealed{subSealed: e.sealed, modified: modified}, Audit: audit,
	})
}

func TestRestoreObjectsRecreateTheIssuedRecordAndListItsCorrection(t *testing.T) {
	e := newSubEnv(t)
	e.activate(t)
	letter := sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: time.Now().UTC()}
	original, _, err := e.record("letter", letter)
	require.NoError(t, err)
	correction, _, err := e.correct("first", original.ID, svcseal.CorrectionInput{SubmissionBody: letter})
	require.NoError(t, err)
	loseSubmissions(t, correction.ID, original.ID)

	got, err := restoreJobOf(t, e, issuesOf(t, e), time.Now()).RecoverSealed(context.Background(), e.id.TenantID, time.Now().Add(-time.Hour))

	require.NoError(t, err, "a record that cannot be recreated is a finding, not a failure of the run")
	assert.Equal(t, 1, got.Recreated, "%v", got.Listed)
	require.Equal(t, 1, got.NotRecreated)
	assert.Equal(t, correction.SealedObjectKey, got.Listed[0].Key)
	assert.Contains(t, got.Listed[0].Reason, "corrects another")
}

func TestRestoreObjectsRecreateNoRecordTheAuditLogDoesNotConfirm(t *testing.T) {
	ctx := context.Background()
	e := newSubEnv(t)
	e.activate(t)
	tenant := e.id.TenantID
	letter, _, err := e.record("letter", sealing.SubmissionBody{Kind: sealing.SubmissionClientLetter, Channel: "email", SentAt: time.Now().UTC()})
	require.NoError(t, err)
	loseSubmissions(t, letter.ID)
	since := time.Now().Add(-time.Hour)
	rows := func() (n int) {
		t.Helper()
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM submission_record WHERE id = $1`, letter.ID).Scan(&n))
		return n
	}

	_, err = restoreJobOf(t, e, &auditOf{failing: map[uuid.UUID]bool{tenant: true}}, time.Now()).RecoverSealed(ctx, tenant, since)
	require.Error(t, err, "an Audit Log that cannot be read leaves the tenant for another run")
	assert.Zero(t, rows())

	got, err := restoreJobOf(t, e, &auditOf{}, time.Now()).RecoverSealed(ctx, tenant, since)
	require.NoError(t, err)
	assert.Zero(t, got.Recreated)
	require.Equal(t, 1, got.NotRecreated)
	assert.Equal(t, letter.SealedObjectKey, got.Listed[0].Key)
	assert.Contains(t, got.Listed[0].Reason, "Audit Log")
	assert.Zero(t, rows())

	got, err = restoreJobOf(t, e, issuesOf(t, e), time.Now()).RecoverSealed(ctx, tenant, since)
	require.NoError(t, err)
	assert.Equal(t, 1, got.Recreated, "a run after the event reached the Audit Log recreates the record")
	assert.Equal(t, 1, rows())
}

func TestRestoreObjectsLeaveARecordWhoseReferencesTheRestoreLost(t *testing.T) {
	ctx := context.Background()
	e := newSubEnv(t)
	e.activate(t)
	tenant := e.id.TenantID
	offer, _, err := e.record("offer", e.offer())
	require.NoError(t, err)
	loseSubmissions(t, offer.ID)
	// The proof of delivery was uploaded after the restore point too, and its row is gone.
	tx, err := admin(t).Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SET LOCAL ROLE tender_purge`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `DELETE FROM document_version WHERE id = $1`, e.proof)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	got, err := restoreJobOf(t, e, issuesOf(t, e), time.Now()).RecoverSealed(ctx, tenant, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	assert.Zero(t, got.Recreated)
	require.Equal(t, 1, got.NotRecreated)
	assert.Equal(t, offer.SealedObjectKey, got.Listed[0].Key)
	assert.Contains(t, got.Listed[0].Reason, "proof_document_version")
	var rows int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM submission_record WHERE id = $1`, offer.ID).Scan(&rows))
	assert.Zero(t, rows, "no row is invented")
}

func TestRestoreStoreReadsWhichRowsExistAndWhichReferencesAreGone(t *testing.T) {
	e := newSubEnv(t)
	tenant := e.id.TenantID
	store := pgseal.NewStore(tenantPool(t, postgres.RoleLoop))
	ctx := asTenant(tenant)

	present, err := store.SealedRowExists(ctx, tenant, sealing.TableArtifact, e.artifact)
	require.NoError(t, err)
	assert.True(t, present)
	present, err = store.SealedRowExists(ctx, tenant, sealing.TableArtifact, uuid.New())
	require.NoError(t, err)
	assert.False(t, present)
	present, err = store.SealedRowExists(ctx, tenant, sealing.TableSubmission, uuid.New())
	require.NoError(t, err)
	assert.False(t, present)
	other, err := store.SealedRowExists(ctx, uuid.New(), sealing.TableArtifact, e.artifact)
	require.NoError(t, err)
	assert.False(t, other, "another tenant does not see the row")
	_, err = store.SealedRowExists(ctx, tenant, "tender", uuid.New())
	require.Error(t, err)

	gone := uuid.New()
	missing, err := store.MissingSubmissionReferences(ctx, sealing.Submission{
		TenantID: tenant, TenderID: e.tender, ProofDocumentVersionID: &e.proof, AboutDocumentVersionID: &gone, CorrectsID: &gone,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"about_document_version", "corrected_submission"}, missing)
	missing, err = store.MissingSubmissionReferences(ctx, sealing.Submission{TenantID: tenant, TenderID: gone})
	require.NoError(t, err)
	assert.Equal(t, []string{"tender"}, missing)
	missing, err = store.MissingSubmissionReferences(ctx, sealing.Submission{TenantID: tenant, TenderID: e.tender, SubmissionPackageID: &gone})
	require.NoError(t, err)
	assert.Equal(t, []string{"submission_package"}, missing, "an offer whose package was lost is left, not failed on its foreign key")
}
