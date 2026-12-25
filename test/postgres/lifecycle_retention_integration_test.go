//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"path"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// purgeObjects records the deletes of the purge and answers the keys a test names as kept under their lock or as failing.
type purgeObjects struct {
	mu     sync.Mutex
	docs   []string
	sealed []string
	keep   map[string]bool
	fail   map[string]bool
}

func (o *purgeObjects) DeleteDocumentObject(_ context.Context, key string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fail[key] {
		return errors.New("object store unavailable")
	}
	o.docs = append(o.docs, key)
	return nil
}

func (o *purgeObjects) DeleteSealedObject(_ context.Context, key string) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sealed = append(o.sealed, key)
	return o.keep[key], nil
}

func (o *purgeObjects) has(key string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Contains(o.docs, key) || slices.Contains(o.sealed, key)
}

// tenderRows counts the rows a Tender has in the tables the purge removes.
func tenderRows(t *testing.T, db *pgx.Conn, tender uuid.UUID) map[string]int {
	t.Helper()
	queries := map[string]string{
		"tender":           `SELECT count(*) FROM tender WHERE id = $1`,
		"stage":            `SELECT count(*) FROM stage WHERE tender_id = $1`,
		"deliverable":      `SELECT count(*) FROM deliverable WHERE tender_id = $1`,
		"section":          `SELECT count(*) FROM section WHERE tender_id = $1`,
		"content_version":  `SELECT count(*) FROM content_version WHERE section_id IN (SELECT id FROM section WHERE tender_id = $1)`,
		"comment":          `SELECT count(*) FROM comment WHERE section_id IN (SELECT id FROM section WHERE tender_id = $1)`,
		"review_outcome":   `SELECT count(*) FROM review_outcome WHERE section_id IN (SELECT id FROM section WHERE tender_id = $1)`,
		"document_version": `SELECT count(*) FROM document_version WHERE tender_id = $1`,
		"submission":       `SELECT count(*) FROM submission_record WHERE tender_id = $1`,
		"risk_profile":     `SELECT count(*) FROM risk_profile WHERE tender_id = $1`,
		"kti_version":      `SELECT count(*) FROM kti_version WHERE tender_id = $1`,
		"handover":         `SELECT count(*) FROM handover WHERE tender_id = $1 OR matched_tender_id = $1`,
		"privacy_request":  `SELECT count(*) FROM privacy_request WHERE tender_id = $1`,
		"evidence_log":     `SELECT count(*) FROM evidence_log WHERE chain_key = $1`,
		"chain_head":       `SELECT count(*) FROM chain_head WHERE chain_key = $1`,
		"integrity_check":  `SELECT count(*) FROM integrity_check WHERE chain_key = $1`,
		"bid_cost_item":    `SELECT count(*) FROM bid_cost_item WHERE tender_id = $1`,
	}
	out := map[string]int{}
	for name, q := range queries {
		var n int
		require.NoError(t, db.QueryRow(context.Background(), q, tender).Scan(&n), name)
		out[name] = n
	}
	return out
}

func purgeJob(t *testing.T, objects *purgeObjects, batch int) *svclc.Retention {
	t.Helper()
	pool := tenantPool(t, postgres.RolePurge)
	store := pglc.NewStore(pool)
	return svclc.NewRetention(postgres.NewTransactor(pool), store, objects, pgevidence.NewLog(), postgres.NewOutbox(), nopLog{}, batch)
}

func TestRetentionPurgeJob(t *testing.T) {
	ctx := context.Background()
	db := admin(t)

	// A Tender with rows in every module's tables, including the cycles of Sections, content versions and
	// comments, a duplicate document version, a handover's document and an erasure request that names a version.
	e := newReviewEnv(t)
	scope, version := e.prepared(t)
	e.engine.afterDefer = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	_, _, err := e.outcome(e.reviewer, "return", scope, version, authoring.TierReview, false)
	require.NoError(t, err)
	tenant, old := e.id.TenantID, e.tender
	docA, docB := insertDocumentVersion(t, tenant, old), insertDocumentVersion(t, tenant, old)
	_, err = unguarded(t).Exec(ctx, `UPDATE document_version SET duplicate_of_id = $2 WHERE id = $1`, docB, docA)
	require.NoError(t, err)
	handover, handed := uuid.New(), uuid.New()
	_, err = db.Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected,
		sender_check, mail_kind, mail_kind_source, unreadable)
		VALUES ($1, $2, $3, now(), now() + interval '1 day', 'p', 'passed', 'unsure', 'none', false)`, handover, tenant, "m-"+handover.String())
	require.NoError(t, err)
	_, err = db.Exec(ctx, `UPDATE handover SET state = 'attached', decided_at = now(), decided_by_subject_id = $2, matched_tender_id = $3,
		tender_id = $3 WHERE id = $1`, handover, uuid.New(), old)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key, content_hash, size_bytes,
		media_type, received_at, document_role, role_source, role_confidence, source)
		VALUES ($1, $2, $3, $4, 1, $5, $6, 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'mail_attachment')`,
		handed, tenant, handover, uuid.New(), "handover-"+handed.String(), handed.String())
	require.NoError(t, err)
	request := uuid.New()
	_, err = db.Exec(ctx, `INSERT INTO privacy_request (id, tenant_id, kind, subject_kind, tender_id, document_version_id, legal_determination_ref,
		basis, reference, requested_by_subject_id) VALUES ($1, $2, 'erasure', 'document_version', $3, $4, 'ref', 'legal_instruction', 'r', $5)`,
		request, tenant, old, docA, uuid.New())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin(t).Exec(context.Background(), `DELETE FROM privacy_request WHERE id = $1`, request)
	})
	insertRiskProfile(t, tenant, old, "1")
	_, err = db.Exec(ctx, `INSERT INTO tender_outcome (id, tenant_id, tender_id, chain_seq, final_state, closed_on)
		VALUES ($1, $2, $3, 1, 'lost', '2016-01-01')`, uuid.New(), tenant, old)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `INSERT INTO bid_cost_item (tenant_id, tender_id, category, amount) VALUES ($1, $2, 'bonds', 1)`, tenant, old)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `INSERT INTO integrity_check (id, tenant_id, kind, chain_key, started_at, finished_at, result, first_bad_seq)
		VALUES ($1, $2, 'chain_verification', $3, now(), now(), 'broken', 2)`, uuid.New(), tenant, old)
	require.NoError(t, err)
	var contentKey, objKey string
	require.NoError(t, db.QueryRow(ctx, `SELECT object_key FROM content_version WHERE id = $1`, version).Scan(&contentKey))
	require.NoError(t, db.QueryRow(ctx, `SELECT object_key FROM document_version WHERE id = $1`, docA).Scan(&objKey))
	sealedKey := "tenants/" + tenant.String() + "/artifacts/" + uuid.NewString() + "/sealed.pdf"
	_, err = db.Exec(ctx, `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at, issued_by_subject_id,
		sealed_object_key, sealed_hash, seal_key_version, sealed_at) VALUES ($1, $2, $3, 'clarification', 'email', now(), $4, $5, 'h', 1, now())`,
		uuid.New(), tenant, old, uuid.New(), sealedKey)
	require.NoError(t, err)

	terminal := func(id uuid.UUID, interval string) {
		_, err := db.Exec(ctx, `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, id)
		require.NoError(t, err)
		_, err = db.Exec(ctx, `UPDATE tender SET terminal_at = now() - $2::interval WHERE id = $1`, id, interval)
		require.NoError(t, err)
	}
	terminal(old, "10 years")
	recent := seedTender(t, db, tenant, "assessing", nil)
	terminal(recent, "3 years")
	running := seedTender(t, db, tenant, "active", nil)
	short := uuid.New()
	_, err = db.Exec(ctx, `INSERT INTO tenant_settings (tenant_id, record_retention_years) VALUES ($1, 1)`, short)
	require.NoError(t, err)
	shortOld, shortNew := seedTender(t, db, short, "assessing", nil), seedTender(t, db, short, "assessing", nil)
	terminal(shortOld, "2 years")
	terminal(shortNew, "6 months")
	older := seedTender(t, db, tenant, "assessing", nil)
	terminal(older, "9 years")

	before := tenderRows(t, db, old)
	for _, table := range []string{"tender", "stage", "deliverable", "section", "content_version", "comment", "review_outcome", "document_version",
		"submission", "risk_profile", "kti_version", "handover", "privacy_request", "evidence_log", "chain_head", "integrity_check",
		"bid_cost_item"} {
		assert.Positive(t, before[table], "the seed holds a %s row", table)
	}

	objects := &purgeObjects{keep: map[string]bool{sealedKey: true}, fail: map[string]bool{objKey: true}}
	job := purgeJob(t, objects, 1)
	n, err := job.RunOnce(ctx)
	require.Error(t, err, "a failed object delete is reported")
	assert.Zero(t, n)
	assert.Equal(t, 1, tenderRows(t, db, old)["tender"], "the Tender stays for the next run, with its rows")

	delete(objects.fail, objKey)
	for _, step := range []struct {
		purged uuid.UUID
		others []uuid.UUID
	}{{old, []uuid.UUID{older, shortOld}}, {older, []uuid.UUID{shortOld}}, {shortOld, nil}} {
		n, err = job.RunOnce(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1, n, "the batch is one Tender, the oldest terminal one first")
		assert.Zero(t, tenderRows(t, db, step.purged)["tender"])
		for _, id := range step.others {
			assert.Equal(t, 1, tenderRows(t, db, id)["tender"])
		}
	}
	for table, n := range tenderRows(t, db, old) {
		if table != "tender_outcome" {
			assert.Zero(t, n, "%s rows of a purged Tender", table)
		}
	}
	var outcomes int
	require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM tender_outcome WHERE tender_id = $1`, old).Scan(&outcomes))
	assert.Equal(t, 1, outcomes, "the outcome record outlives its Tender for the client history and the reporting export (§2.18.7)")
	assert.Equal(t, 1, tenderRows(t, db, shortNew)["tender"])
	assert.Equal(t, 1, tenderRows(t, db, recent)["tender"], "inside the default 7 years")
	assert.Equal(t, 1, tenderRows(t, db, running)["tender"], "a Tender with no terminal_at is never purged")

	for _, key := range []string{contentKey, objKey, "handover-" + handed.String()} {
		assert.True(t, objects.has(key), "object %s is deleted", key)
	}
	assert.True(t, objects.has(sealedKey), "a sealed object is offered for deletion; the store keeps it under its lock")

	var kept struct {
		tender, version *uuid.UUID
		ref, reference  string
	}
	require.NoError(t, db.QueryRow(ctx, `SELECT tender_id, document_version_id, legal_determination_ref, reference FROM privacy_request WHERE id = $1`,
		request).Scan(&kept.tender, &kept.version, &kept.ref, &kept.reference), "a privacy request outlives the purge (§19.1)")
	assert.Nil(t, kept.tender, "its link to the purged Tender is cleared")
	assert.Nil(t, kept.version, "and its link to the purged document version")
	assert.Equal(t, "ref", kept.ref, "the request keeps its own content")
	assert.Equal(t, "r", kept.reference)

	var counts map[string]any
	require.NoError(t, db.QueryRow(ctx, `SELECT payload -> 'counts' FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'TenderPurged' AND payload ->> 'tender_id' = $2`, tenant, old.String()).Scan(&counts))
	assert.EqualValues(t, 1, counts["tender"], "the entry holds the counts removed")
	assert.EqualValues(t, 1, counts["bid_cost_item"])
	assert.EqualValues(t, before["document_version"]+1, counts["document_version"], "the Tender's versions and the handover's")
	var published int
	require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderPurged'`,
		old.String()).Scan(&published))
	assert.Equal(t, 1, published, "the event is ordered by the Tender id")

	again, err := job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Zero(t, again, "a purged Tender matches no row")
	var entries int
	require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'TenderPurged'
		AND payload ->> 'tender_id' = $2`, tenant, old.String()).Scan(&entries))
	assert.Equal(t, 1, entries, "TenderPurged in the tenant chain, once")

	t.Run("the delete order follows the foreign keys", func(t *testing.T) {
		order := map[string]int{}
		for i, table := range pglc.PurgeTables() {
			order[table] = i
		}
		rows, err := db.Query(ctx, `SELECT c.conrelid::regclass::text, c.confrelid::regclass::text, c.condeferrable, c.confdeltype = 'n'
			FROM pg_constraint c WHERE c.contype = 'f' AND c.connamespace = 'public'::regnamespace`)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var child, parent string
			var deferrable, setNull bool
			require.NoError(t, rows.Scan(&child, &parent, &deferrable, &setNull))
			ci, childPurged := order[child]
			pi, parentPurged := order[parent]
			switch {
			case setNull:
			case parentPurged && !childPurged:
				t.Errorf("%s names %s, which the purge deletes, and the purge does not delete %s", child, parent, child)
			case parentPurged && childPurged && child != parent && !deferrable:
				assert.Less(t, ci, pi, "%s names %s and goes first", child, parent)
			}
		}
		require.NoError(t, rows.Err())

		tables, err := db.Query(ctx, `SELECT table_name FROM information_schema.columns
			WHERE table_schema = 'public' AND column_name = 'tender_id' ORDER BY table_name`)
		require.NoError(t, err)
		defer tables.Close()
		for tables.Next() {
			var name string
			require.NoError(t, tables.Scan(&name))
			if name == "privacy_request" || name == "tender_outcome" {
				continue // kept for the tenant's life: a request's foreign keys set null, and an outcome names no purged row
			}
			assert.Contains(t, order, name, "%s holds a tender_id and is purged with its Tender", name)
		}
		require.NoError(t, tables.Err())
	})
}

// TestRetentionPurgeSkipsATenderAnotherTransactionHoldsAndTakesItNextRun holds a due Tender's row from a second connection
// while the job runs: the job's lock skips the row instead of waiting for it, purges the other Tender, and takes the held
// one on its next run (LLD §19.2).
func TestRetentionPurgeSkipsATenderAnotherTransactionHoldsAndTakesItNextRun(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant := uuid.New()
	due := func() uuid.UUID {
		id := seedTender(t, db, tenant, "assessing", nil)
		_, err := db.Exec(ctx, `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, id)
		require.NoError(t, err)
		_, err = db.Exec(ctx, `UPDATE tender SET terminal_at = now() - interval '10 years' WHERE id = $1`, id)
		require.NoError(t, err)
		t.Cleanup(func() { notDue(t, id) })
		return id
	}
	held, free := due(), due()
	heldVersion := insertDocumentVersion(t, tenant, held)
	var heldKey string
	require.NoError(t, db.QueryRow(ctx, `SELECT object_key FROM document_version WHERE id = $1`, heldVersion).Scan(&heldKey))

	// A second connection holds the Tender row, as another writer in the middle of a change does.
	holder, err := pgx.Connect(ctx, suite.adminDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = holder.Close(context.Background()) })
	hold, err := holder.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hold.Rollback(context.Background()) })
	var locked uuid.UUID
	require.NoError(t, hold.QueryRow(ctx, `SELECT id FROM tender WHERE id = $1 FOR UPDATE`, held).Scan(&locked))
	var visible int
	require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM (SELECT id FROM tender WHERE id = $1 FOR UPDATE SKIP LOCKED) x`, held).Scan(&visible))
	require.Zero(t, visible, "the row is held while the job runs")

	// The deadline only ends a run that waited for the row, which the skip makes unnecessary.
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	objects := &purgeObjects{}
	job := purgeJob(t, objects, 100)
	_, err = job.RunOnce(runCtx)
	require.NoError(t, err, "the job does not wait for a Tender another transaction holds")
	require.True(t, objects.has(heldKey), "the job reached the held Tender before it found its row held")

	assert.Equal(t, 1, tenderRows(t, db, held)["tender"], "the held Tender is skipped and stays for the next run")
	assert.Equal(t, 1, tenderRows(t, db, held)["document_version"], "with its rows")
	assert.Zero(t, tenderRows(t, db, free)["tender"], "the other Tender of the batch is purged")
	var purged int
	require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'TenderPurged'
		AND payload ->> 'tender_id' = $2`, tenant, held.String()).Scan(&purged))
	assert.Zero(t, purged, "a skipped Tender gets no TenderPurged entry")
	require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderPurged'`,
		held.String()).Scan(&purged))
	assert.Zero(t, purged, "and no TenderPurged event")

	require.NoError(t, hold.Rollback(ctx))
	_, err = job.RunOnce(runCtx)
	require.NoError(t, err)
	assert.Zero(t, tenderRows(t, db, held)["tender"], "the next run takes the Tender once its row is free")
	assert.Zero(t, tenderRows(t, db, held)["document_version"])
}

// notDue ends a test Tender's wait for purge, so the cross-tenant purge of a later test does not take it. A terminal
// Tender keeps its terminal_at, so the date moves to now.
func notDue(t *testing.T, id uuid.UUID) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET terminal_at = now() WHERE id = $1`, id)
	require.NoError(t, err)
}

// TestRetentionPurgeJobDeletesInTheReplicaBucketsToo checks that a Tender is purged only once its objects are gone from the
// replica as well as the primary, and that a replica failure leaves the Tender with its rows for the next run (LLD §19.2
// steps 3 and 8).
func TestRetentionPurgeJobDeletesInTheReplicaBucketsToo(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant := uuid.New()
	id := seedTender(t, db, tenant, "assessing", nil)
	_, err := db.Exec(ctx, `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, id)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `UPDATE tender SET terminal_at = now() - interval '10 years' WHERE id = $1`, id)
	require.NoError(t, err)
	t.Cleanup(func() { notDue(t, id) })
	var docKey string
	require.NoError(t, db.QueryRow(ctx, `SELECT object_key FROM document_version WHERE id = $1`, insertDocumentVersion(t, tenant, id)).Scan(&docKey))
	sealedKey := "tenants/" + tenant.String() + "/artifacts/" + uuid.NewString() + "/sealed.pdf"
	_, err = db.Exec(ctx, `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at, issued_by_subject_id,
		sealed_object_key, sealed_hash, seal_key_version, sealed_at) VALUES ($1, $2, $3, 'clarification', 'email', now(), $4, $5, 'h', 1, now())`,
		uuid.New(), tenant, id, uuid.New(), sealedKey)
	require.NoError(t, err)

	primary, replica := &purgeObjects{}, &purgeObjects{fail: map[string]bool{docKey: true}}
	pool := tenantPool(t, postgres.RolePurge)
	job := svclc.NewRetention(postgres.NewTransactor(pool), pglc.NewStore(pool), primary, pgevidence.NewLog(), postgres.NewOutbox(), nopLog{}, 100).
		WithReplica(replica)

	_, err = job.RunOnce(ctx)
	require.Error(t, err, "a replica failure is reported")
	assert.True(t, primary.has(docKey), "the primary delete ran before the replica's")
	assert.Equal(t, 1, tenderRows(t, db, id)["tender"], "the Tender stays for the next run")
	assert.Equal(t, 1, tenderRows(t, db, id)["document_version"], "with its rows")

	delete(replica.fail, docKey)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.True(t, replica.has(docKey), "the document is deleted in the replica")
	assert.True(t, replica.has(sealedKey), "the sealed object is offered for deletion in the replica")
	assert.Zero(t, tenderRows(t, db, id)["tender"], "the Tender is purged once both buckets are done")
}

// TestRetentionPurgeKeepsAMailFiledUnderAnotherTender checks that purging a Tender a mail was only suggested for leaves
// the mail filed elsewhere, with its files, and clears the suggestion (LLD §3.3).
func TestRetentionPurgeKeepsAMailFiledUnderAnotherTender(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant := uuid.New()
	purged := outcomeTender(t, db, tenant, "declined", "10 years")
	kept := seedTender(t, db, tenant, "assessing", nil)
	mail := func() uuid.UUID {
		id := uuid.New()
		_, err := db.Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected,
			sender_check, mail_kind, mail_kind_source, unreadable, matched_tender_id)
			VALUES ($1, $2, $3, now(), now() + interval '1 day', 'p', 'passed', 'unsure', 'none', false, $4)`,
			id, tenant, "m-"+id.String(), purged)
		require.NoError(t, err)
		_, err = db.Exec(ctx, `INSERT INTO handover_file_link (tenant_id, handover_id, link_no, state, state_changed_at)
			VALUES ($1, $2, 1, 'fetched', now())`, tenant, id)
		require.NoError(t, err)
		return id
	}
	file := func(handover uuid.UUID, tender *uuid.UUID) string {
		id := uuid.New()
		key := "tenants/" + tenant.String() + "/handovers/" + handover.String() + "/documents/" + id.String()
		_, err := db.Exec(ctx, `INSERT INTO document_version (id, tenant_id, tender_id, handover_id, document_id, version_no, object_key,
			content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, source, mail_link_no)
			VALUES ($1, $2, $3, $4, $5, 1, $6, $7, 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'mail_link', 1)`,
			id, tenant, tender, handover, uuid.New(), key, id.String())
		require.NoError(t, err)
		return key
	}
	elsewhere, held := mail(), mail()
	_, err := db.Exec(ctx, `UPDATE handover SET state = 'attached', decided_at = now(), decided_by_subject_id = $2, tender_id = $3 WHERE id = $1`,
		elsewhere, uuid.New(), kept)
	require.NoError(t, err)
	keptKey, heldKey := file(elsewhere, &kept), file(held, nil)

	objects := &purgeObjects{}
	_, err = purgeJob(t, objects, 1_000_000).RunOnce(ctx)
	require.NoError(t, err)

	require.Zero(t, tenderRows(t, db, purged)["tender"])
	var suggested *uuid.UUID
	require.NoError(t, db.QueryRow(ctx, `SELECT matched_tender_id FROM handover WHERE id = $1`, elsewhere).Scan(&suggested))
	assert.Nil(t, suggested, "the suggestion of a purged Tender is cleared")
	left := func(table, column string, id uuid.UUID) int {
		var n int
		require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE `+column+` = $1`, id).Scan(&n))
		return n
	}
	assert.Equal(t, 1, left("handover_file_link", "handover_id", elsewhere), "its link stays")
	assert.Equal(t, 1, left("document_version", "handover_id", elsewhere), "and its file")
	assert.False(t, objects.has(keptKey), "and its object")
	assert.Zero(t, left("handover", "id", held), "an unfiled mail suggested for the purged Tender goes with it")
	assert.True(t, objects.has(heldKey))
}

// TestRetentionPurgeDeletesTheStagingObjectsStillHeld checks that the purge names the staging object of every file whose
// plain bytes may still be there (LLD §19.2 step 2).
func TestRetentionPurgeDeletesTheStagingObjectsStillHeld(t *testing.T) {
	ctx := context.Background()
	e := newReviewEnv(t)
	db := admin(t)
	_, content := e.prepared(t)
	tenant, tender := e.id.TenantID, e.tender
	version := func(set string) string {
		id := insertDocumentVersion(t, tenant, tender)
		if set != "" {
			_, err := unguarded(t).Exec(ctx, `UPDATE document_version SET `+set+` WHERE id = $1`, id)
			require.NoError(t, err)
		}
		return "k-" + id.String()
	}
	const encrypted = `wrapped_data_key = 'w', data_key_version = 1, object_version_id = 'o', encrypted_at = now()`
	never := version("")
	unswept := version(encrypted)
	swept := version(encrypted + `, bytes_removed_at = now()`)
	var contentKey string
	require.NoError(t, db.QueryRow(ctx, `SELECT object_key FROM content_version WHERE id = $1`, content).Scan(&contentKey))
	_, err := unguarded(t).Exec(ctx, `UPDATE content_version SET file_name = 'a.pdf', media_type = 'application/pdf', size_bytes = 4,
		scan_state = 'pending' WHERE id = $1`, content)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, tender)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `UPDATE tender SET terminal_at = now() - interval '10 years' WHERE id = $1`, tender)
	require.NoError(t, err)
	t.Cleanup(func() { notDue(t, tender) })

	objects := &purgeObjects{}
	_, err = purgeJob(t, objects, 1_000_000).RunOnce(ctx)
	require.NoError(t, err)

	staging := func(key string) string { return "staging/tenants/" + tenant.String() + "/" + path.Base(key) }
	assert.True(t, objects.has(staging(never)), "a version never encrypted")
	assert.True(t, objects.has(staging(unswept)), "a version the sweep has not reached")
	assert.True(t, objects.has(staging(contentKey)), "a file version that is not clean")
	assert.False(t, objects.has(staging(swept)), "a swept version has no staging object")
	assert.True(t, objects.has(swept))
}

// TestOldestPurgeDueAgeCoversAtLeastTheTendersOfTheTestsOwnTenant reads the age through the system role. The query scans every
// tenant, so the test asserts a floor from its own Tender, measured on the database's clock, and not an exact value.
func TestOldestPurgeDueAgeCoversAtLeastTheTendersOfTheTestsOwnTenant(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant := uuid.New()
	_, err := db.Exec(ctx, `INSERT INTO tenant_settings (tenant_id, record_retention_years) VALUES ($1, 1)`, tenant)
	require.NoError(t, err)
	terminal := func(interval string) uuid.UUID {
		id := seedTender(t, db, tenant, "assessing", nil)
		_, err := db.Exec(ctx, `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, id)
		require.NoError(t, err)
		_, err = db.Exec(ctx, `UPDATE tender SET terminal_at = now() - $2::interval WHERE id = $1`, id, interval)
		require.NoError(t, err)
		t.Cleanup(func() { notDue(t, id) })
		return id
	}
	oldest := terminal("5 years")
	terminal("2 years")
	terminal("3 months")

	// The Tender fell due when its one year of retention ended, four years before now.
	var floor float64
	require.NoError(t, db.QueryRow(ctx, `SELECT extract(epoch FROM clock_timestamp() - (terminal_at + interval '1 year')) FROM tender WHERE id = $1`,
		oldest).Scan(&floor))
	require.Positive(t, floor)

	store := pglc.NewStore(tenantPool(t, postgres.RoleSystem))
	age, err := store.OldestPurgeDueAge(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, age.Seconds(), floor, "the oldest due Tender of every tenant is at least as old as this tenant's")
}

var outcomePaths = map[string][]string{
	"rejected": {"rejected"},
	"declined": {"assessing", "declined"},
	"lost":     {"assessing", "active", "submitted", "lost"},
}

// outcomeTender seeds a Tender in a terminal state whose terminal_at is age (a Postgres interval) before the database's now.
func outcomeTender(t *testing.T, db *pgx.Conn, tenant uuid.UUID, state, age string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	id := uuid.New()
	_, err := db.Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, id, tenant)
	require.NoError(t, err)
	for _, step := range outcomePaths[state] {
		_, err = db.Exec(ctx, `UPDATE tender SET state = $2::tender_state WHERE id = $1`, id, step)
		require.NoError(t, err)
	}
	_, err = db.Exec(ctx, `UPDATE tender SET terminal_at = now() - $2::interval WHERE id = $1`, id, age)
	require.NoError(t, err)
	t.Cleanup(func() { notDue(t, id) })
	return id
}

func outcomeSettings(t *testing.T, db *pgx.Conn, tenant uuid.UUID, years int) {
	t.Helper()
	_, err := db.Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, record_retention_years) VALUES ($1, $2)`, tenant, years)
	require.NoError(t, err)
}

func outcomeDue(t *testing.T) map[uuid.UUID]bool {
	t.Helper()
	rows, err := pglc.NewStore(tenantPool(t, postgres.RolePurge)).DueForPurge(context.Background(), 1_000_000)
	require.NoError(t, err)
	out := map[uuid.UUID]bool{}
	for _, r := range rows {
		out[r.TenderID] = true
	}
	return out
}

// TestRetentionSelectsEachTenderByItsOutcomesPeriod checks that a Tender Rejected at intake falls due after 3 years whatever the
// tenant's record retention is, and every other terminal state after the tenant's years, 7 with no settings row (LLD §19.2 step 1).
func TestRetentionSelectsEachTenderByItsOutcomesPeriod(t *testing.T) {
	db := admin(t)
	noRow, short := uuid.New(), uuid.New()
	outcomeSettings(t, db, short, 1)

	cases := []struct {
		name string
		id   uuid.UUID
		due  bool
	}{
		{"rejected 4 years, default tenant", outcomeTender(t, db, noRow, "rejected", "4 years"), true},
		{"rejected 2 years, default tenant", outcomeTender(t, db, noRow, "rejected", "2 years"), false},
		{"declined 6 years, default 7", outcomeTender(t, db, noRow, "declined", "6 years"), false},
		{"declined 8 years, default 7", outcomeTender(t, db, noRow, "declined", "8 years"), true},
		{"lost 6 years, default 7", outcomeTender(t, db, noRow, "lost", "6 years"), false},
		{"lost 8 years, default 7", outcomeTender(t, db, noRow, "lost", "8 years"), true},
		{"rejected 2 years, tenant keeps 1", outcomeTender(t, db, short, "rejected", "2 years"), false},
		{"rejected 4 years, tenant keeps 1", outcomeTender(t, db, short, "rejected", "4 years"), true},
		{"lost 2 years, tenant keeps 1", outcomeTender(t, db, short, "lost", "2 years"), true},
		{"declined 2 years, tenant keeps 1", outcomeTender(t, db, short, "declined", "2 years"), true},
		{"declined 6 months, tenant keeps 1", outcomeTender(t, db, short, "declined", "6 months"), false},
	}
	due := outcomeDue(t)
	for _, c := range cases {
		assert.Equal(t, c.due, due[c.id], c.name)
	}
}

// TestRetentionAppliesAChangedRecordRetentionOnTheNextRun checks that the next selection reads the current value for a Tender that
// is already closed (LLD §2.18.13 rule 8), and that the 3 years of a Rejected Tender do not move with it.
func TestRetentionAppliesAChangedRecordRetentionOnTheNextRun(t *testing.T) {
	db := admin(t)
	tenant := uuid.New()
	outcomeSettings(t, db, tenant, 10)
	lost := outcomeTender(t, db, tenant, "lost", "8 years")
	rejected := outcomeTender(t, db, tenant, "rejected", "2 years")

	before := outcomeDue(t)
	assert.False(t, before[lost], "8 years is inside a 10 year retention")
	assert.False(t, before[rejected])

	_, err := db.Exec(context.Background(), `UPDATE tenant_settings SET record_retention_years = 5 WHERE tenant_id = $1`, tenant)
	require.NoError(t, err)
	shorter := outcomeDue(t)
	assert.True(t, shorter[lost], "a shorter period purges the Tender whose new period has already passed")
	assert.False(t, shorter[rejected], "the Rejected period is 3 years, not the setting")

	_, err = db.Exec(context.Background(), `UPDATE tenant_settings SET record_retention_years = 50 WHERE tenant_id = $1`, tenant)
	require.NoError(t, err)
	longer := outcomeDue(t)
	assert.False(t, longer[lost], "a longer period keeps the Tender again")
}

// TestRetentionPurgeTakesARejectedTenderAfterThreeYearsUnderALongerSetting checks that the purge locks the Tender the selection
// named, so a Rejected Tender 4 years old is deleted although the tenant keeps records 7 years (LLD §19.2 step 1).
func TestRetentionPurgeTakesARejectedTenderAfterThreeYearsUnderALongerSetting(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant := uuid.New()
	rejected := outcomeTender(t, db, tenant, "rejected", "4 years")
	declined := outcomeTender(t, db, tenant, "declined", "4 years")

	_, err := purgeJob(t, &purgeObjects{}, 1_000_000).RunOnce(ctx)
	require.NoError(t, err)
	assert.Zero(t, tenderRows(t, db, rejected)["tender"], "the Rejected Tender is purged")
	assert.Equal(t, 1, tenderRows(t, db, declined)["tender"], "a Declined Tender of the same age stays")
}

// TestOldestPurgeDueAgeUsesThreeYearsForARejectedTender reads the age through the system role. The query scans every tenant, so the
// test asserts a floor from its own Tender on the database's clock. A tenant keeping records 50 years makes the Tender due only
// under the 3 year period.
func TestOldestPurgeDueAgeUsesThreeYearsForARejectedTender(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant := uuid.New()
	outcomeSettings(t, db, tenant, 50)
	id := outcomeTender(t, db, tenant, "rejected", "40 years")

	var floor float64
	require.NoError(t, db.QueryRow(ctx, `SELECT extract(epoch FROM clock_timestamp() - (terminal_at + interval '3 years')) FROM tender WHERE id = $1`,
		id).Scan(&floor))
	require.Positive(t, floor)

	age, err := pglc.NewStore(tenantPool(t, postgres.RoleSystem)).OldestPurgeDueAge(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, age.Seconds(), floor, "the Rejected Tender fell due 3 years after its terminal_at")
}

// TestPurgeStillDueFollowsTheRetentionSettingAsItStands checks the read the purge makes before its first delete (LLD §19.2 step 3).
func TestPurgeStillDueFollowsTheRetentionSettingAsItStands(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant := uuid.New()
	id := outcomeTender(t, db, tenant, "declined", "8 years")
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))

	due, err := store.PurgeStillDue(ctx, tenant, id)
	require.NoError(t, err)
	assert.True(t, due, "older than the default 7 years")

	outcomeSettings(t, db, tenant, 10)
	due, err = store.PurgeStillDue(ctx, tenant, id)
	require.NoError(t, err)
	assert.False(t, due, "the retention was raised since")
}

// TestRetentionPurgeRemovesAPackagesArchiveAndConvertedFiles checks that the whole-Tender purge lists a package's archive
// and every converted file its manifest names (LLD §19.2 step 2, §19.1 "Submission packages").
func TestRetentionPurgeRemovesAPackagesArchiveAndConvertedFiles(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant := uuid.New()
	id := seedTender(t, db, tenant, "assessing", nil)
	_, err := db.Exec(ctx, `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, id)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `UPDATE tender SET terminal_at = now() - interval '10 years' WHERE id = $1`, id)
	require.NoError(t, err)
	t.Cleanup(func() { notDue(t, id) })

	pkg := uuid.New()
	archive := "tenants/" + tenant.String() + "/packages/" + pkg.String() + "/package.zip"
	first := "tenants/" + tenant.String() + "/packages/" + pkg.String() + "/converted/1"
	second := "tenants/" + tenant.String() + "/packages/" + pkg.String() + "/converted/2"
	manifest := `[{"path":"a.pdf","converted_key":"` + first + `"},{"path":"b.pdf"},{"path":"c.pdf","converted_key":"` + second + `"}]`
	_, err = db.Exec(ctx, `INSERT INTO submission_package (id, tenant_id, tender_id, kind, requested_by_subject_id, artifact_ids, rules,
		rules_source, rules_hash) VALUES ($1, $2, $3, 'main_offer', $4, '{}', '{}', 'none', 'r')`, pkg, tenant, id, uuid.New())
	require.NoError(t, err)
	_, err = db.Exec(ctx, `UPDATE submission_package SET state = 'assembled', manifest = $2::jsonb, checks = '[]', failed_check_count = 0,
		object_key = $3, package_hash = 'h', size_bytes = 1, assembled_at = now() WHERE id = $1`, pkg, manifest, archive)
	require.NoError(t, err)

	objects := &purgeObjects{}
	job := purgeJob(t, objects, 100)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)

	// Package objects live in the artifact bucket (LLD §3.6).
	for _, key := range []string{archive, first, second} {
		assert.Contains(t, objects.sealed, key, "the purge deletes %s from the artifact bucket", key)
		assert.NotContains(t, objects.docs, key, "the purge does not send %s to the document bucket", key)
	}
	var left int
	require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM submission_package WHERE tender_id = $1`, id).Scan(&left))
	assert.Zero(t, left)
}
