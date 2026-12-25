//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

// deliver runs the DocumentScanCompleted handler as the dispatcher does: Prepare, then Apply in a tenant transaction.
func (e *scanEnv) deliver(t *testing.T, r portdoc.ScanRequest, got portdoc.ScanReport) {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"request_id": r.RequestID, "object_key": got.ObjectKey, "object_version_id": got.ObjectVersionID, "sha256": got.SHA256,
		"verdict": got.Verdict, "reason": got.Reason, "threats": got.Threats, "engine": got.Engine, "scanned_at": got.ScannedAt,
	})
	require.NoError(t, err)
	h := consumer.ScanHandlers(e.verdicts)["DocumentScanCompleted"][0]
	ev := consumer.Event{ID: uuid.NewString(), Type: "DocumentScanCompleted", TenantID: r.TenantID, Time: time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC), Data: data}
	ctx := context.Background()
	prepared, err := h.Prepare(ctx, ev)
	require.NoError(t, err)
	require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleLoop)).RunInTenantTx(ctx, r.TenantID, func(ctx context.Context) error {
		_, err := h.Apply(ctx, ev, prepared)
		return err
	}))
}

// request is the last request sent for the version.
func (e *scanEnv) request(t *testing.T, v documents.Version) portdoc.ScanRequest {
	t.Helper()
	for i := len(e.client.requests) - 1; i >= 0; i-- {
		if e.client.requests[i].ObjectKey == documents.StagingKey(v.TenantID, v.ID) {
			return e.client.requests[i]
		}
	}
	t.Fatalf("no scan was asked for %s", v.ID)
	return portdoc.ScanRequest{}
}

func quarantineEvents(t *testing.T, version uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM outbox_events
		WHERE event_type = 'TenderDocumentQuarantined' AND payload::jsonb #>> '{data,document_version_id}' = $1`, version.String()).Scan(&n))
	return n
}

func scanMoves(t *testing.T, chain uuid.UUID) int {
	t.Helper()
	n := 0
	for _, e := range entryTypes(t, chain) {
		if e == documents.EntryIngestMoved {
			n++
		}
	}
	return n
}

// §7.2.22 step 7: a clean answer opens the version for encryption, and the download follows once it is encrypted.
func TestScanCompletedCleanOpensTheFileAfterItIsEncrypted(t *testing.T) {
	e := newScanEnv(t)
	tender := e.tender(t)
	content := []byte("bill of quantities")
	v := e.recordPending(t, tender, "boq.pdf", content)
	e.run(t, time.Hour, time.Hour, v)

	e.deliver(t, e.request(t, v), report(e.request(t, v), documents.ScanClean, ""))

	assert.Equal(t, "clean", scanOf(t, v.ID).State)
	_, err := e.download(t, tender, v)
	assertCode(t, errcode.DocumentScanPending, err)
	e.encrypt(t, tender, v, content)
	got, err := e.download(t, tender, v)
	require.NoError(t, err)
	assert.Equal(t, string(content), got)
}

// §7.2.22 steps 7 to 9 and 11: an infected answer blocks every file of the tenant with the same bytes, a Tender Admin
// included, tells people once, and another tenant's copy is left alone.
func TestScanCompletedInfectedBlocksEveryFileWithTheSameBytes(t *testing.T) {
	e := newScanEnv(t)
	first, second := e.tender(t), e.tender(t)
	content := []byte("infected pack")
	a := e.recordPending(t, first, "a.pdf", content)
	twin := e.recordPending(t, first, "twin.pdf", content)
	b := e.recordPending(t, second, "b.pdf", content)
	foreign := newScanEnv(t)
	foreignTender := foreign.tender(t)
	f := foreign.recordPending(t, foreignTender, "f.pdf", content)
	e.run(t, time.Hour, time.Hour, a)
	sent := e.request(t, a)
	infected := report(sent, documents.ScanInfected, documents.ReasonMalwareFound, "Eicar-Test-Signature")

	e.deliver(t, sent, infected)
	e.deliver(t, sent, infected)

	for _, v := range []documents.Version{a, twin, b} {
		got := scanOf(t, v.ID)
		assert.Equal(t, "infected", got.State)
		assert.Equal(t, "quarantined", got.Ingest)
		assert.Equal(t, documents.ReasonMalwareFound, got.Reason)
		assert.Equal(t, 1, quarantineEvents(t, v.ID), "a redelivery tells nobody twice")
	}
	assert.Equal(t, 2, scanMoves(t, first))
	assert.Equal(t, 1, scanMoves(t, second))
	assert.Equal(t, "{Eicar-Test-Signature}", schemaScalar(t, `SELECT scan_threats::text FROM document_version WHERE id = $1`, a.ID))
	assert.Equal(t, "pending", scanOf(t, f.ID).State, "another tenant's copy has its own scan")
	for tender, v := range map[uuid.UUID]documents.Version{first: a, second: b} {
		_, err := e.download(t, tender, v)
		assertCode(t, errcode.DocumentBlocked, err)
	}
	_, err := e.roles(t).Retry(e.ctx, e.id, e.key(), first, a.DocumentID, a.ID)
	assertCode(t, errcode.QuarantineNotRetryable, err)
	_, _, err = e.vers.Move(e.ctx, e.id, e.key(), first, a.DocumentID, a.ID, second, "")
	assertCode(t, errcode.DocumentBlocked, err)
	again := e.recordPending(t, first, "again.pdf", content)
	assert.Equal(t, "pending", scanOf(t, again.ID).State, "a blocked file is never an original, so the bytes are scanned again")
}

// toldAbout is who the quarantine notice of a version names.
func toldAbout(t *testing.T, version uuid.UUID) []string {
	t.Helper()
	var raw []byte
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload::jsonb #> '{data,recipients}' FROM outbox_events
		WHERE event_type = 'TenderDocumentQuarantined' AND payload::jsonb #>> '{data,document_version_id}' = $1`, version.String()).Scan(&raw))
	var entries []struct{ Kind, ID string }
	require.NoError(t, json.Unmarshal(raw, &entries))
	out := []string{}
	for _, r := range entries {
		out = append(out, r.Kind+":"+r.ID)
	}
	return out
}

// §7.2.22 step 8: the person who uploaded a blocked file is told, read from the evidence its recording wrote.
func TestScanCompletedTellsWhoeverUploadedTheFile(t *testing.T) {
	e := newScanEnv(t)
	tender := e.tender(t)
	content := []byte("told pack")
	first := e.id.UserID
	original := e.recordPending(t, tender, "a.pdf", content)
	second := uuid.New()
	e.id.UserID = second
	duplicate := e.recordPending(t, tender, "b.pdf", content)
	e.id.UserID = first
	require.NotNil(t, duplicate.DuplicateOfID)
	e.run(t, time.Hour, time.Hour, original)
	sent := e.request(t, original)

	e.deliver(t, sent, report(sent, documents.ScanInfected, documents.ReasonMalwareFound, "Eicar-Test-Signature"))

	assert.Equal(t, []string{"user:" + first.String()}, toldAbout(t, original.ID))
	assert.Equal(t, []string{"user:" + second.String()}, toldAbout(t, duplicate.ID))
}

// §7.2.22 steps 8 and 13: whoever uploaded an archive is told about a file unpacked from it, which the job recorded.
func TestScanCompletedTellsTheUploaderOfTheArchive(t *testing.T) {
	e := newScanEnv(t)
	tender := e.tender(t)
	archive := e.recordPending(t, tender, "bundle.zip", []byte("archive bytes"))
	entry := e.recordPending(t, tender, "inner.pdf", []byte("unpacked bytes"))
	// As the expansion job records it: the entry names its archive and no person recorded it.
	db := unguarded(t)
	_, err := db.Exec(context.Background(), `UPDATE document_version SET archive_version_id = $2 WHERE id = $1`, entry.ID, archive.ID)
	require.NoError(t, err)
	_, err = db.Exec(context.Background(), `UPDATE evidence_log SET actor_kind = 'system'
		WHERE chain_key = $1 AND payload ->> 'document_version_id' = $2`, tender, entry.ID.String())
	require.NoError(t, err)
	e.run(t, time.Hour, time.Hour, entry)
	sent := e.request(t, entry)

	e.deliver(t, sent, report(sent, documents.ScanUnscannable, "password_protected"))

	assert.Equal(t, []string{"user:" + e.id.UserID.String()}, toldAbout(t, entry.ID))
}

// §7.2.22 step 8: for a version a move created, the person who moved it is told.
func TestScanCompletedTellsWhoeverMovedTheFile(t *testing.T) {
	e := newScanEnv(t)
	source, target := e.tender(t), e.tender(t)
	v := e.recordPending(t, source, "a.pdf", []byte("moved pack"))
	e.run(t, time.Hour, time.Hour, v)
	sent := e.request(t, v)
	mover := uuid.New()
	e.id.UserID = mover
	moved, _, err := e.vers.Move(e.ctx, e.id, e.key(), source, v.DocumentID, v.ID, target, "")
	require.NoError(t, err)

	e.deliver(t, sent, report(sent, documents.ScanInfected, documents.ReasonMalwareFound, "Eicar-Test-Signature"))

	assert.Equal(t, []string{"user:" + mover.String()}, toldAbout(t, moved.Target.ID))
}

// §7.2.22 step 9: infected also applies after clean.
func TestScanCompletedInfectedAfterCleanClosesTheFile(t *testing.T) {
	e := newScanEnv(t)
	tender := e.tender(t)
	content := []byte("late signature")
	v := e.recordPending(t, tender, "boq.pdf", content)
	e.run(t, time.Hour, time.Hour, v)
	sent := e.request(t, v)
	e.deliver(t, sent, report(sent, documents.ScanClean, ""))
	e.encrypt(t, tender, v, content)
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET announced_at = now(), bytes_removed_at = now() WHERE id = $1`, v.ID)
	require.NoError(t, err)

	e.deliver(t, sent, report(sent, documents.ScanInfected, documents.ReasonMalwareFound, "Late.Test"))

	assert.Equal(t, "infected", scanOf(t, v.ID).State)
	_, err = e.download(t, tender, v)
	assertCode(t, errcode.DocumentBlocked, err)
	assert.Equal(t, "false", schemaScalar(t, `SELECT (bytes_removed_at IS NOT NULL)::text FROM document_version WHERE id = $1`, v.ID))
	assert.Equal(t, documents.ReasonMalwareFound, schemaScalar(t, `SELECT payload::jsonb #>> '{data,deleted_reason}' FROM outbox_events
		WHERE event_type = 'TenderDocumentDeleted' AND payload::jsonb #>> '{data,document_version_id}' = $1`, v.ID.String()),
		"ingestion drops a version it was told of")
}

// §7.2.22 step 7: each blocking answer closes the file with its own reason.
func TestScanCompletedBlockingAnswers(t *testing.T) {
	for name, c := range map[string]struct {
		state          documents.ScanState
		reason, stored string
	}{
		"password protected": {documents.ScanUnscannable, "password_protected", "password_protected"},
		"object missing":     {documents.ScanFailed, "object_missing", "object_missing"},
		"hash mismatch":      {documents.ScanFailed, "hash_mismatch", "staging_hash_mismatch"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newScanEnv(t)
			tender := e.tender(t)
			v := e.recordPending(t, tender, "boq.pdf", []byte("bill of quantities"))
			e.run(t, time.Hour, time.Hour, v)

			e.deliver(t, e.request(t, v), report(e.request(t, v), c.state, c.reason))

			got := scanOf(t, v.ID)
			assert.Equal(t, string(c.state), got.State)
			assert.Equal(t, c.stored, got.Reason)
			assert.Equal(t, 1, quarantineEvents(t, v.ID))
			_, err := e.download(t, tender, v)
			assertCode(t, errcode.DocumentBlocked, err)
			_, err = e.roles(t).Retry(e.ctx, e.id, e.key(), tender, v.DocumentID, v.ID)
			assertCode(t, errcode.QuarantineNotRetryable, err)
		})
	}
}

// §7.2.22 step 6: an answer that does not name the latest request changes nothing and is counted.
func TestScanCompletedIgnoresAnAnswerThatMatchesNothing(t *testing.T) {
	for name, spoil := range map[string]func(r *portdoc.ScanRequest, got *portdoc.ScanReport){
		"an unknown request":     func(r *portdoc.ScanRequest, _ *portdoc.ScanReport) { r.RequestID = uuid.New() },
		"another object key":     func(_ *portdoc.ScanRequest, got *portdoc.ScanReport) { got.ObjectKey += "x" },
		"another object version": func(_ *portdoc.ScanRequest, got *portdoc.ScanReport) { got.ObjectVersionID = "v9" },
		"other bytes": func(_ *portdoc.ScanRequest, got *portdoc.ScanReport) {
			got.SHA256 = "0000000000000000000000000000000000000000000000000000000000000000"
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newScanEnv(t)
			v := e.recordPending(t, e.tender(t), "boq.pdf", []byte("bill of quantities"))
			e.run(t, time.Hour, time.Hour, v)
			r := e.request(t, v)
			got := report(r, documents.ScanClean, "")
			spoil(&r, &got)

			e.deliver(t, r, got)

			assert.Equal(t, "pending", scanOf(t, v.ID).State)
			assert.Equal(t, 1, e.metrics.unmatched)
		})
	}
}

// §7.2.22 step 6: only an infected answer of an earlier request still applies.
func TestScanCompletedOfAnEarlierRequestAppliesOnlyWhenInfected(t *testing.T) {
	e := newScanEnv(t)
	v := e.recordPending(t, e.tender(t), "boq.pdf", []byte("bill of quantities"))
	e.run(t, time.Hour, time.Hour, v)
	earlier := e.request(t, v)
	e.client.onRead = func(uuid.UUID) (portdoc.ScanReport, error) { return portdoc.ScanReport{}, portdoc.ErrScanUnavailable }
	e.run(t, time.Hour, 0, v) // the attempt ends uncounted
	e.run(t, time.Hour, time.Hour, v)
	require.NotEqual(t, earlier.RequestID, e.request(t, v).RequestID)

	e.deliver(t, earlier, report(earlier, documents.ScanClean, ""))
	assert.Equal(t, "pending", scanOf(t, v.ID).State)
	e.deliver(t, earlier, report(earlier, documents.ScanInfected, documents.ReasonMalwareFound, "Old.Test"))
	assert.Equal(t, "infected", scanOf(t, v.ID).State)
}

// §7.2.22 steps 6 to 9 and 16: an answer about a Deliverable file writes its scan columns, an infected one reaches it
// by its bytes, and the sweep removes the object of a blocked one.
func TestScanCompletedOfADeliverableFileWritesItsScanState(t *testing.T) {
	e := newScanEnv(t)
	tenant := uuid.New()
	section, _ := reviewFixture(t, tenant, uuid.New())
	file := func(no int, key string) (uuid.UUID, portdoc.ScanRequest) {
		id := scanFile(t, tenant, section, no, key)
		r := portdoc.ScanRequest{TenantID: tenant, RequestID: uuid.New(), ObjectKey: key, ObjectVersionID: "v1", SHA256: "h"}
		_, err := admin(t).Exec(context.Background(), `INSERT INTO scan_request (tenant_id, request_id, target_kind, target_id,
			object_key, object_version_id, content_hash, attempt, requested_at) VALUES ($1, $2, 'content_version', $3, $4, 'v1', 'h', 1, now())`,
			tenant, r.RequestID, id, key)
		require.NoError(t, err)
		_, err = admin(t).Exec(context.Background(), `UPDATE content_version SET scan_request_id = $2, scan_requested_at = now() WHERE id = $1`, id, r.RequestID)
		require.NoError(t, err)
		return id, r
	}
	column := func(id uuid.UUID, expr string) string {
		return schemaScalar(t, `SELECT (`+expr+`)::text FROM content_version WHERE id = $1`, id)
	}
	clean, cleanRequest := file(11, "content/clean")
	locked, lockedRequest := file(12, "content/locked")
	waiting, waitingRequest := file(13, "content/waiting")

	e.deliver(t, cleanRequest, report(cleanRequest, documents.ScanClean, ""))
	e.deliver(t, lockedRequest, report(lockedRequest, documents.ScanUnscannable, "password_protected"))
	e.deliver(t, waitingRequest, report(waitingRequest, documents.ScanFailed, "engine_error"))

	assert.Equal(t, "true", column(clean, "scan_cleared_at IS NOT NULL"))
	assert.Equal(t, "unscannable", column(locked, "scan_state"))
	assert.Equal(t, "password_protected", column(locked, "scan_reason"))
	assert.Equal(t, "pending", column(waiting, "scan_state"), "an engine failure is not the file's verdict")

	e.deliver(t, cleanRequest, report(cleanRequest, documents.ScanInfected, documents.ReasonMalwareFound, "Late.Test"))

	for _, id := range []uuid.UUID{clean, locked, waiting} {
		assert.Equal(t, "infected", column(id, "scan_state"))
	}

	pool := tenantPool(t, postgres.RoleLoop)
	store := pgdoc.NewStore(pool)
	ref := portdoc.SweptRef{TenantID: tenant, Kind: documents.TargetContentVersion, VersionID: clean}
	claimed, err := store.ClaimSwept(context.Background(), 100000)
	require.NoError(t, err)
	assert.Contains(t, claimed, ref)
	sweep := svcdoc.NewByteSweep(10, postgres.NewTransactor(pool), ownedSweep{SweepStore: store, refs: []portdoc.SweptRef{ref}},
		e.objects, nopLog{})
	_, err = sweep.RunOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "true", column(clean, "bytes_removed_at IS NOT NULL"))
}

// §7.2.22 step 18: a record cites only a clean file.
func TestMarkCitedTakesOnlyACleanFile(t *testing.T) {
	e := newScanEnv(t)
	tender := e.tender(t)
	v := e.recordPending(t, tender, "boq.pdf", []byte("bill of quantities"))
	pool := tenantPool(t, postgres.RoleApp)
	store := pgdoc.NewStore(pool)
	cite := func() error {
		return postgres.NewTransactor(pool).RunInTenantTx(context.Background(), e.id.TenantID, func(ctx context.Context) error {
			return store.MarkCited(ctx, e.id.TenantID, tender, []uuid.UUID{v.ID})
		})
	}

	assertCode(t, errcode.DocumentScanPending, cite())
	e.run(t, time.Hour, time.Hour, v)
	e.deliver(t, e.request(t, v), report(e.request(t, v), documents.ScanUnscannable, "too_large"))
	assertCode(t, errcode.DocumentBlocked, cite())
}
