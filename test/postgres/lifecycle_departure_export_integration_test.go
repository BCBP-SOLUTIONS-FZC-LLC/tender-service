//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// dxpTenant is a tenant that has a row in every table, set up so the reads of the tenant export, the privacy jobs and the
// retention store find rows of each kind: a person who authored text, a version they uploaded, a sealed artifact.
type dxpTenant struct {
	db      *pgx.Conn
	tenant  uuid.UUID
	tender  uuid.UUID
	subject uuid.UUID
	stage   uuid.UUID
	tables  []string
}

// dxpSeed fills every table that has a tenant_id with placeholder rows, as the full destruction test does, and then shapes the
// rows the reads select on. The rows of the tenant are removed when the test ends.
func dxpSeed(t *testing.T) *dxpTenant {
	t.Helper()
	ctx := context.Background()
	d := &dxpTenant{db: admin(t), tenant: uuid.New(), tender: uuid.New(), subject: uuid.New(), stage: uuid.New()}
	d.tables = ddTenantTables(t, d.db)
	require.NotEmpty(t, d.tables)
	ddDropChecks(t, d.db, d.tenant, d.tables)
	_, err := d.db.Exec(ctx, `SET session_replication_role = replica`)
	require.NoError(t, err)
	fks, ordered := ddForeignKeys(t, d.db, d.tables)
	for _, table := range ordered {
		require.NoError(t, ddSeedRow(ctx, d.db, table, d.tenant, d.tender, true, fks, 1), "seed %s", table)
		_ = ddSeedRow(ctx, d.db, table, d.tenant, d.tender, false, fks, 2)
	}
	ddLinkParents(ctx, t, d.db, d.tenant, d.tables, fks)
	for _, sql := range []string{
		`UPDATE integrity_check SET kind = 'chain_verification', first_bad_seq = 3, chain_count = 2,
			result = (SELECT enumlabel FROM pg_enum WHERE enumtypid = 'verification_result'::regtype ORDER BY enumsortorder LIMIT 1)::verification_result
			WHERE tenant_id = $1`,
		`UPDATE artifact SET sealed_object_key = 'sealed/artifact-' || id, sealed_hash = 'hash-' || id WHERE tenant_id = $1`,
		`UPDATE document_version SET scan_state = 'clean', scan_completed_at = now(), wrapped_data_key = 'wrapped', object_version_id = 'v1', data_key_version = 1, encrypted_at = now(), purged_at = NULL WHERE tenant_id = $1`,
		`UPDATE evidence_log SET chain_key = (SELECT chain_key FROM evidence_log WHERE tenant_id = $1 ORDER BY id LIMIT 1) WHERE tenant_id = $1`,
		`UPDATE evidence_log e SET seq = r.rn FROM (SELECT id, row_number() OVER (ORDER BY id) AS rn FROM evidence_log WHERE tenant_id = $1) r WHERE e.id = r.id`,
		`UPDATE chain_head SET chain_key = $2 WHERE ctid IN (SELECT ctid FROM chain_head WHERE tenant_id = $1 ORDER BY chain_key LIMIT 1)`,
		`UPDATE tender SET restricted = true, held_from_state = state WHERE id = $2 AND tenant_id = $1`,
		`UPDATE comment SET author_subject_id = $3, system_authored = false WHERE tenant_id = $1`,
		`UPDATE decision_record SET accountable_subject_id = $3, protected = 'enc-decision' WHERE tenant_id = $1`,
		`UPDATE counterparty_response SET recorded_by_subject_id = $3, protected = 'enc-response' WHERE tenant_id = $1`,
		`UPDATE terminal_failure SET operation = 'stage_start', subject_id = $4, inputs = '{"node_keys": "not a list"}'::jsonb WHERE tenant_id = $1`,
		`UPDATE evidence_log SET entry_type = 'DocumentVersionReceived', actor_subject_id = $3,
			payload = jsonb_build_object('document_version_id', (SELECT id FROM document_version WHERE tenant_id = $1 ORDER BY id LIMIT 1))
			WHERE id = (SELECT id FROM evidence_log WHERE tenant_id = $1 ORDER BY id LIMIT 1)`,
	} {
		sql = strings.NewReplacer("$1", "'"+d.tenant.String()+"'", "$2", "'"+d.tender.String()+"'", "$3", "'"+d.subject.String()+"'", "$4", "'"+d.stage.String()+"'").Replace(sql)
		_, err := d.db.Exec(ctx, sql)
		require.NoError(t, err, sql)
	}
	_, err = d.db.Exec(ctx, `SET session_replication_role = DEFAULT`)
	require.NoError(t, err)
	return d
}

// ids reads the ids of a table of the tenant, in the order a keyset page reads them.
func (d *dxpTenant) ids(t *testing.T, query string, args ...any) []uuid.UUID {
	t.Helper()
	rows, err := d.db.Query(context.Background(), query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		require.NoError(t, rows.Scan(&id))
		out = append(out, id)
	}
	require.NoError(t, rows.Err())
	return out
}

// dxpWalk reads a keyset read one row at a time until it returns an empty page, so each cursor step and the final empty page run.
func dxpWalk[T any](t *testing.T, page func(after uuid.UUID) ([]T, error), idOf func(T) uuid.UUID) ([]T, []uuid.UUID) {
	t.Helper()
	var all []T
	var ids []uuid.UUID
	after := uuid.Nil
	for range 1000 {
		rows, err := page(after)
		require.NoError(t, err)
		if len(rows) == 0 {
			return all, ids
		}
		require.Len(t, rows, 1, "a page of limit 1")
		all = append(all, rows...)
		after = idOf(rows[0])
		ids = append(ids, after)
	}
	require.Fail(t, "the walk did not end")
	return nil, nil
}

func TestLifecycleExportReadsPageThroughATenantsRows(t *testing.T) {
	ctx := context.Background()
	d := dxpSeed(t)
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))

	heads, err := store.ChainHeads(ctx, d.tenant)
	require.NoError(t, err)
	var wantHeads int
	require.NoError(t, d.db.QueryRow(ctx, `SELECT count(*) FROM chain_head WHERE tenant_id = $1`, d.tenant).Scan(&wantHeads))
	require.NotZero(t, wantHeads)
	assert.Len(t, heads, wantHeads)

	var chain uuid.UUID
	var wantSeqs []int64
	require.NoError(t, d.db.QueryRow(ctx, `SELECT chain_key FROM evidence_log WHERE tenant_id = $1 LIMIT 1`, d.tenant).Scan(&chain))
	rows, err := d.db.Query(ctx, `SELECT seq FROM evidence_log WHERE tenant_id = $1 AND chain_key = $2 ORDER BY seq`, d.tenant, chain)
	require.NoError(t, err)
	for rows.Next() {
		var seq int64
		require.NoError(t, rows.Scan(&seq))
		wantSeqs = append(wantSeqs, seq)
	}
	rows.Close()
	require.NoError(t, rows.Err())
	require.NotEmpty(t, wantSeqs)
	var gotSeqs []int64
	for after := int64(0); ; {
		page, err := store.EvidencePage(ctx, d.tenant, chain, after, 1)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		require.Len(t, page, 1)
		assert.NotEmpty(t, page[0].EntryType)
		after = page[0].Seq
		gotSeqs = append(gotSeqs, after)
	}
	assert.Equal(t, wantSeqs, gotSeqs, "the entries come in sequence order, one page at a time")

	checks, checkIDs := dxpWalk(t, func(after uuid.UUID) ([]portlc.ExportCheck, error) { return store.ChecksPage(ctx, d.tenant, after, 1) },
		func(c portlc.ExportCheck) uuid.UUID { return c.ID })
	assert.Equal(t, d.ids(t, `SELECT id FROM integrity_check WHERE tenant_id = $1 ORDER BY id`, d.tenant), checkIDs)
	for _, c := range checks {
		require.NotNil(t, c.FirstBadSeq)
		assert.EqualValues(t, 3, *c.FirstBadSeq)
		require.NotNil(t, c.ChainCount)
		assert.EqualValues(t, 2, *c.ChainCount)
		require.NotNil(t, c.Result)
	}

	for _, et := range lifecycle.ExportTables {
		table := et.Name
		got, gotIDs := dxpWalk(t, func(after uuid.UUID) ([]portlc.ExportRow, error) {
			return store.RowsPage(ctx, table, d.tenant, after, 1)
		},
			func(r portlc.ExportRow) uuid.UUID { return r.ID })
		assert.NotEmpty(t, gotIDs, table)
		assert.Equal(t, d.ids(t, fmt.Sprintf(`SELECT id FROM %s WHERE tenant_id = $1 ORDER BY id`, pgx.Identifier{table}.Sanitize()), d.tenant), gotIDs, table)
		for _, r := range got {
			assert.NotEmpty(t, r.Body, table)
		}
	}
	decisions, err := store.RowsPage(ctx, "decision_record", d.tenant, uuid.Nil, 10)
	require.NoError(t, err)
	require.NotEmpty(t, decisions)
	assert.Equal(t, "enc-decision", decisions[0].Protected, "the protected value rides beside the body")
	_, err = store.RowsPage(ctx, "no_such_table", d.tenant, uuid.Nil, 1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not one the export carries")

	docs, docIDs := dxpWalk(t, func(after uuid.UUID) ([]portlc.ExportDocument, error) {
		return store.DocumentsPage(ctx, d.tenant, after, 1)
	},
		func(r portlc.ExportDocument) uuid.UUID { return r.ID })
	assert.Equal(t, d.ids(t, `SELECT id FROM document_version WHERE tenant_id = $1 AND purged_at IS NULL ORDER BY id`, d.tenant), docIDs)
	for _, doc := range docs {
		assert.Equal(t, "wrapped", doc.WrappedDataKey)
		assert.Equal(t, "v1", doc.ObjectVersionID)
	}

	for kind, query := range map[string]string{
		lifecycle.SealedArtifact:   `SELECT id FROM artifact WHERE tenant_id = $1 AND sealed_object_key IS NOT NULL ORDER BY id`,
		lifecycle.SealedSubmission: `SELECT id FROM submission_record WHERE tenant_id = $1 ORDER BY id`,
	} {
		sealed, sealedIDs := dxpWalk(t, func(after uuid.UUID) ([]portlc.ExportSealed, error) {
			return store.SealedPage(ctx, kind, d.tenant, after, 1)
		},
			func(r portlc.ExportSealed) uuid.UUID { return r.ID })
		assert.NotEmpty(t, sealedIDs, kind)
		assert.Equal(t, d.ids(t, query, d.tenant), sealedIDs, kind)
		for _, s := range sealed {
			assert.NotEmpty(t, s.ObjectKey, kind)
			assert.NotEmpty(t, s.SealedHash, kind)
		}
	}
	_, err = store.SealedPage(ctx, "no_such_kind", d.tenant, uuid.Nil, 1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not one the export carries")
}

// TestLifecycleExportDocumentsNameTheRowThatWrapsTheirKey places three versions in a Tender: one with an object of its own, a
// duplicate that shares its original's object, and a duplicate that holds an object of its own under its own key (LLD §8.2).
func TestLifecycleExportDocumentsNameTheRowThatWrapsTheirKey(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	tenant, tender := uuid.New(), uuid.New()
	_, err := db.Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, tender, tenant)
	require.NoError(t, err)
	t.Cleanup(func() {
		c := admin(t)
		_, _ = c.Exec(ctx, `DELETE FROM document_version WHERE tenant_id = $1`, tenant)
		_, _ = c.Exec(ctx, `DELETE FROM tender WHERE tenant_id = $1`, tenant)
	})
	insert := func(id uuid.UUID, objectKey string, duplicateOf *uuid.UUID) {
		_, err := db.Exec(ctx, `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key, content_hash, size_bytes, media_type,
			received_at, document_role, role_source, role_confidence, wrapped_data_key, object_version_id, data_key_version, encrypted_at, duplicate_of_id, scan_state, scan_completed_at)
			VALUES ($1, $2, $3, $4, 1, $5, $6, 7, 'application/pdf', now(), 'unknown', 'claim', 0, 'wrapped', 'v1', 1, now(), $7, 'clean', now())`,
			id, tenant, tender, uuid.New(), objectKey, id.String(), duplicateOf)
		require.NoError(t, err)
	}
	original, shared, own, repointed := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	keyOf := func(row uuid.UUID) string {
		return fmt.Sprintf("tenants/%s/tenders/%s/documents/%s", tenant, tender, row)
	}
	insert(original, keyOf(original), nil)
	insert(shared, keyOf(original), &original)
	insert(own, keyOf(own), &original)
	// A restore recorded another original than the row whose object and key this duplicate holds.
	insert(repointed, keyOf(original), &own)

	docs, err := store.DocumentsPage(ctx, tenant, uuid.Nil, 10)
	require.NoError(t, err)
	keyRow := map[uuid.UUID]uuid.UUID{}
	for _, doc := range docs {
		keyRow[doc.ID] = doc.KeyRowID
		require.NotNil(t, doc.TenderID)
		assert.Equal(t, tender, *doc.TenderID)
		assert.EqualValues(t, 7, doc.SizeBytes)
		assert.Equal(t, doc.ID.String(), doc.ContentHash, "the export checks each file against the row's hash")
	}
	assert.Equal(t, map[uuid.UUID]uuid.UUID{original: original, shared: original, own: own, repointed: original}, keyRow)
}

// §19.6 export step 2: the Deliverable files with their scan state, and the sealed artifacts that carry a file that is not clean.
func TestLifecycleExportReadsDeliverableFilesAndTheArtifactsTheyClose(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	tenant := uuid.New()
	t.Cleanup(func() {
		c := admin(t)
		_, _ = c.Exec(ctx, `SET session_replication_role = replica`)
		_, _ = c.Exec(ctx, `DELETE FROM content_version WHERE tenant_id = $1`, tenant)
		_, _ = c.Exec(ctx, `DELETE FROM artifact WHERE tenant_id = $1`, tenant)
		_, _ = c.Exec(ctx, `SET session_replication_role = DEFAULT`)
	})
	_, err := db.Exec(ctx, `SET session_replication_role = replica`) // the rows stand without their Sections
	require.NoError(t, err)
	version := func(fileName *string, state *string) uuid.UUID {
		id := uuid.New()
		_, err := db.Exec(ctx, `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash, author_subject_id,
			file_name, media_type, size_bytes, scan_state, scan_completed_at, wrapped_data_key, data_key_version, encrypted_at, object_version_id, bound_version_id)
			VALUES ($1::uuid, $2, $3, 1, 'key-' || $1::uuid::text, 'hash', $4, $5, CASE WHEN $5::text IS NULL THEN NULL ELSE 'application/pdf' END,
			CASE WHEN $5::text IS NULL THEN NULL ELSE 7 END, $6::document_scan_state, CASE WHEN $6::text <> 'pending' THEN now() END,
			CASE WHEN $6::text = 'clean' THEN 'wrapped' END, CASE WHEN $6::text = 'clean' THEN 1 END, CASE WHEN $6::text = 'clean' THEN now() END,
			CASE WHEN $6::text = 'clean' THEN 'v1' END, CASE WHEN $6::text = 'clean' THEN $7::uuid END)`,
			id, tenant, uuid.New(), uuid.New(), fileName, state, uuid.New())
		require.NoError(t, err)
		return id
	}
	name := "drawing.pdf"
	clean, pending, infected := version(&name, ptr("clean")), version(&name, ptr("pending")), version(&name, ptr("infected"))
	version(nil, nil) // a text version is not a file
	artifact := func(template string, source uuid.UUID) uuid.UUID {
		id := uuid.New()
		_, err := db.Exec(ctx, `INSERT INTO artifact (id, tenant_id, deliverable_id, rendering_template, state, source_versions, rendered_object_key,
			rendered_hash, sealed_object_key, sealed_hash, approver_subject_id, sealed_at, auth_time)
			VALUES ($1::uuid, $2, $3, $4, 'sealed', jsonb_build_array($5::text), 'r', 'h', 'sealed-' || $1::uuid::text, 'h', $6, now(), now())`,
			id, tenant, uuid.New(), template, source.String(), uuid.New())
		require.NoError(t, err)
		return id
	}
	ofBlocked, ofPending, ofClean := artifact("native_file", infected), artifact("native_file", pending), artifact("native_file", clean)
	_, err = db.Exec(ctx, `SET session_replication_role = DEFAULT`)
	require.NoError(t, err)

	files, fileIDs := dxpWalk(t, func(after uuid.UUID) ([]portlc.ExportDocument, error) { return store.FilesPage(ctx, tenant, after, 1) },
		func(r portlc.ExportDocument) uuid.UUID { return r.ID })
	assert.ElementsMatch(t, []uuid.UUID{clean, pending, infected}, fileIDs)
	for _, f := range files {
		assert.Equal(t, "key-"+f.ID.String(), f.ObjectKey)
		assert.EqualValues(t, 7, f.SizeBytes)
		if f.ID == clean {
			assert.Equal(t, "clean", f.ScanState)
			assert.Equal(t, "wrapped", f.WrappedDataKey)
			assert.Equal(t, "v1", f.ObjectVersionID)
			assert.NotEqual(t, f.ID, f.KeyRowID, "the key is bound to the row the metadata names")
		}
	}

	sealed, err := store.SealedPage(ctx, lifecycle.SealedArtifact, tenant, uuid.Nil, 10)
	require.NoError(t, err)
	states := map[uuid.UUID]string{}
	for _, s := range sealed {
		states[s.ID] = s.FileState
	}
	assert.Equal(t, map[uuid.UUID]string{ofBlocked: "infected", ofPending: "pending", ofClean: ""}, states)
}

func TestLifecycleExportTendersCarryTheHeldState(t *testing.T) {
	ctx := context.Background()
	d := dxpSeed(t)
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	tenders, err := store.ExportTenders(ctx, d.tenant, nil, 10)
	require.NoError(t, err)
	var held *portlc.ExportTender
	for i := range tenders {
		if tenders[i].ID == d.tender {
			held = &tenders[i]
		}
	}
	require.NotNil(t, held, "the seeded Tender is listed")
	require.NotNil(t, held.HeldFromState)
	assert.Equal(t, held.State, *held.HeldFromState)
	assert.True(t, held.Restricted)
}

// dxpCancelled runs call in a transaction of the pool, with a context that is already cancelled, and returns its error.
func dxpCancelled(t *testing.T, pool *pgcommon.Pool, tenant *uuid.UUID, call func(ctx context.Context) error) error {
	t.Helper()
	var got error
	run := func(ctx context.Context) error {
		c, cancel := context.WithCancel(ctx)
		cancel()
		got = call(c)
		return nil
	}
	tx := postgres.NewTransactor(pool)
	if tenant != nil {
		require.NoError(t, tx.RunInTenantTx(context.Background(), *tenant, run))
	} else {
		require.NoError(t, tx.RunInTx(context.Background(), run))
	}
	return got
}

func TestLifecycleStoreReadsReportACanceledContext(t *testing.T) {
	pool := tenantPool(t, postgres.RolePurge)
	store := pglc.NewStore(pool)
	tenant, id := uuid.New(), uuid.New()
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	calls := map[string]func(ctx context.Context) error{
		"ChainHeads":    func(ctx context.Context) error { _, err := store.ChainHeads(ctx, tenant); return err },
		"EvidencePage":  func(ctx context.Context) error { _, err := store.EvidencePage(ctx, tenant, id, 0, 1); return err },
		"ChecksPage":    func(ctx context.Context) error { _, err := store.ChecksPage(ctx, tenant, id, 1); return err },
		"RowsPage":      func(ctx context.Context) error { _, err := store.RowsPage(ctx, "tender", tenant, id, 1); return err },
		"DocumentsPage": func(ctx context.Context) error { _, err := store.DocumentsPage(ctx, tenant, id, 1); return err },
		"FilesPage":     func(ctx context.Context) error { _, err := store.FilesPage(ctx, tenant, id, 1); return err },
		"SealedPage": func(ctx context.Context) error {
			_, err := store.SealedPage(ctx, lifecycle.SealedArtifact, tenant, id, 1)
			return err
		},
		"ExportTenders":   func(ctx context.Context) error { _, err := store.ExportTenders(ctx, tenant, nil, 1); return err },
		"Departure":       func(ctx context.Context) error { _, err := store.Departure(ctx, tenant); return err },
		"NoteStateChange": func(ctx context.Context) error { return store.NoteStateChange(ctx, tenant, now) },
		"MarkExportReady": func(ctx context.Context) error {
			_, err := store.MarkExportReady(ctx, tenant, id, now, []lifecycle.ExportPart{{PartName: "p"}}, "m")
			return err
		},
		"SetExportToken": func(ctx context.Context) error {
			_, err := store.SetExportToken(ctx, tenant, id, "sha", "link")
			return err
		},
		"KeyDestruction":        func(ctx context.Context) error { _, _, err := store.KeyDestruction(ctx, tenant, "k"); return err },
		"KeyDestructions":       func(ctx context.Context) error { _, err := store.KeyDestructions(ctx, uuid.Nil, 1); return err },
		"TenantKeyDestructions": func(ctx context.Context) error { _, err := store.TenantKeyDestructions(ctx, tenant); return err },
		"RecordKeyAttempt": func(ctx context.Context) error {
			return store.RecordKeyAttempt(ctx, id, now, lifecycle.KeyResultFailed, "engine_unavailable")
		},
		"SetKeyDestroyedEvent": func(ctx context.Context) error { _, err := store.SetKeyDestroyedEvent(ctx, id, id); return err },
		"LastOutboxEvent": func(ctx context.Context) error {
			_, err := store.LastOutboxEvent(ctx, tenant, lifecycle.EventTenantKeyDestroyed)
			return err
		},
		"TendersWithoutPurgeEvent": func(ctx context.Context) error { _, err := store.TendersWithoutPurgeEvent(ctx, tenant, 1); return err },
		"PurgeTender":              func(ctx context.Context) error { _, _, err := store.PurgeTender(ctx, tenant, id); return err },
		"Purge":                    func(ctx context.Context) error { _, _, err := store.Purge(ctx, tenant, id); return err },
		"ObjectsOf":                func(ctx context.Context) error { _, err := store.ObjectsOf(ctx, tenant, id); return err },
		"VersionCited":             func(ctx context.Context) error { _, _, err := store.VersionCited(ctx, tenant, id, id); return err },
		"Complete": func(ctx context.Context) error {
			_, _, err := store.Complete(ctx, tenant, id, map[string]int64{"a": 1})
			return err
		},
		"CompleteExport": func(ctx context.Context) error {
			_, _, err := store.CompleteExport(ctx, tenant, id, "k", 1, "h", 1)
			return err
		},
		"ExpireExport": func(ctx context.Context) error { _, err := store.ExpireExport(ctx, tenant, id); return err },
		"ReplaceProtected": func(ctx context.Context) error {
			_, err := store.ReplaceProtected(ctx, lifecycle.TableComment, tenant, []lifecycle.RowChange{{ID: id, Old: "a", New: "b"}})
			return err
		},
		"Redact": func(ctx context.Context) error {
			_, err := store.Redact(ctx, lifecycle.TableDecision, tenant, id, 1)
			return err
		},
		"UploadedVersions": func(ctx context.Context) error {
			_, err := store.UploadedVersions(ctx, tenant, id, now, id, 1)
			return err
		},
		"Restricted": func(ctx context.Context) error { _, err := store.Restricted(ctx, tenant, []uuid.UUID{id}); return err },
		"AuthoredPage": func(ctx context.Context) error {
			_, err := store.AuthoredPage(ctx, lifecycle.TableComment, tenant, id, id, 1)
			return err
		},
		"StartRefusal": func(ctx context.Context) error { _, err := store.StartRefusal(ctx, tenant, id); return err },
		"BidCostItems": func(ctx context.Context) error { _, err := store.BidCostItems(ctx, tenant, id); return err },
		"TenantBidCostCategories": func(ctx context.Context) error {
			_, err := store.TenantBidCostCategories(ctx, tenant)
			return err
		},
		"ShareTenantBidCostCategories": func(ctx context.Context) error {
			_, err := store.ShareTenantBidCostCategories(ctx, tenant)
			return err
		},
		"SetBidCostItems delete": func(ctx context.Context) error {
			return store.SetBidCostItems(ctx, tenant, id, map[lifecycle.BidCostCategory]*string{lifecycle.BidCostStaffTime: nil})
		},
		"SetBidCostItems upsert": func(ctx context.Context) error {
			amount := "10.00"
			return store.SetBidCostItems(ctx, tenant, id, map[lifecycle.BidCostCategory]*string{lifecycle.BidCostStaffTime: &amount})
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, dxpCancelled(t, pool, nil, call), context.Canceled)
		})
	}
}

func TestLifecycleDepartureStoreReadsBackWhatItWroteAndRefusesWhatIsMalformed(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	tenant, exportID := uuid.New(), uuid.New()
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	t.Cleanup(func() {
		_, _ = admin(t).Exec(ctx, `DELETE FROM tenant_departure WHERE departing_tenant_id = $1`, tenant)
	})

	_, err := store.Departure(ctx, tenant)
	assert.ErrorIs(t, err, lifecycle.ErrNotFound, "a tenant with no departure")
	_, err = store.DepartureByExport(ctx, exportID)
	assert.ErrorIs(t, err, lifecycle.ErrNotFound, "an export no departure holds")

	require.NoError(t, store.InsertDeparture(ctx, tenant, lifecycle.DepartureWindowOpen, portlc.DepartureTimes{ChangedAt: &at, WindowOpenedAt: &at}))
	ok, err := store.SetContact(ctx, tenant, "cipher-contact")
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = store.StartExport(ctx, tenant, exportID)
	require.NoError(t, err)
	require.True(t, ok)
	parts := []lifecycle.ExportPart{{PartName: "part-0001.zip", SizeBytes: 3, SHA256: "ab"}}
	ok, err = store.MarkExportReady(ctx, tenant, exportID, at, parts, "manifest-sha")
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = store.SetExportToken(ctx, tenant, exportID, "token-sha", "cipher-link")
	require.NoError(t, err)
	require.True(t, ok)
	changed := at.Add(time.Hour)
	require.NoError(t, store.NoteStateChange(ctx, tenant, changed))

	d, err := store.Departure(ctx, tenant)
	require.NoError(t, err)
	assert.Equal(t, "cipher-contact", d.Protected)
	assert.Equal(t, "cipher-link", d.ExportLinkProtected)
	assert.Equal(t, "token-sha", d.ExportTokenSHA256)
	assert.Equal(t, "manifest-sha", d.ExportManifestHash)
	assert.Equal(t, parts, d.ExportParts)
	require.NotNil(t, d.LastStateChangedAt)
	assert.True(t, changed.Equal(*d.LastStateChangedAt), "the state change time the store was given")

	_, err = db.Exec(ctx, `UPDATE tenant_departure SET export_parts = '{"not": "a list"}'::jsonb WHERE departing_tenant_id = $1`, tenant)
	require.NoError(t, err)
	_, err = store.Departure(ctx, tenant)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "departure export parts")

	// A ready export is no work for the job, so a window with no export ready carries the malformed list.
	open := uuid.New()
	t.Cleanup(func() { _, _ = admin(t).Exec(ctx, `DELETE FROM tenant_departure WHERE departing_tenant_id = $1`, open) })
	require.NoError(t, store.InsertDeparture(ctx, open, lifecycle.DepartureWindowOpen, portlc.DepartureTimes{ChangedAt: &at, WindowOpenedAt: &at}))
	_, err = db.Exec(ctx, `UPDATE tenant_departure SET export_parts = '{"not": "a list"}'::jsonb WHERE departing_tenant_id = $1`, open)
	require.NoError(t, err)
	_, err = store.WithWork(ctx, 1000)
	require.Error(t, err, "the job's list refuses the malformed row")
	_, err = db.Exec(ctx, `DELETE FROM tenant_departure WHERE departing_tenant_id = ANY($1)`, []uuid.UUID{tenant, open})
	require.NoError(t, err)
}

func TestLifecycleDepartureStoreListsKeyDestructionsAndTendersWithoutPurgeEvent(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	tenant := uuid.New()
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	t.Cleanup(func() {
		c := admin(t)
		_, _ = c.Exec(ctx, `DELETE FROM key_destruction WHERE departed_tenant_id = $1`, tenant)
		_, _ = c.Exec(ctx, `DELETE FROM tender WHERE tenant_id = $1`, tenant)
	})

	_, found, err := store.KeyDestruction(ctx, tenant, "missing")
	require.NoError(t, err)
	assert.False(t, found, "no register row for the key")
	var want []uuid.UUID
	authorizedBy := uuid.New()
	for i, name := range []string{"erasure-a", "erasure-b"} {
		purpose := []string{lifecycle.KeyPurposeRecords, lifecycle.KeyPurposeDocuments}[i]
		r := lifecycle.KeyDestruction{
			ID: uuid.New(), TenantID: tenant, Purpose: purpose, KeyName: name, Reason: "departure", AuthorizedBy: authorizedBy,
			ApprovedAt: at, RecordedAt: at, AuditEvent: uuid.New(),
		}
		ok, err := store.InsertKeyDestruction(ctx, r)
		require.NoError(t, err)
		require.True(t, ok)
		want = append(want, r.ID)
		got, found, err := store.KeyDestruction(ctx, tenant, name)
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, purpose, got.Purpose, "the register row keeps its key's purpose (§3.9)")
		assert.Equal(t, authorizedBy, got.AuthorizedBy)
		assert.True(t, got.ApprovedAt.Equal(at))
	}
	again := lifecycle.KeyDestruction{
		ID: uuid.New(), TenantID: tenant, Purpose: lifecycle.KeyPurposeRecords, KeyName: "erasure-c", Reason: "departure",
		AuthorizedBy: authorizedBy, ApprovedAt: at, RecordedAt: at, AuditEvent: uuid.New(),
	}
	_, err = store.InsertKeyDestruction(ctx, again)
	require.Error(t, err, "a tenant has one register row per key purpose (§3.9 key_destruction)")
	var got []uuid.UUID
	after := uuid.Nil
	for range 1000 {
		page, err := store.KeyDestructions(ctx, after, 2)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		for _, k := range page {
			if k.TenantID == tenant {
				got = append(got, k.ID)
			}
		}
		after = page[len(page)-1].ID
	}
	assert.ElementsMatch(t, want, got, "every register row of the tenant is listed once")

	var tenders []uuid.UUID
	for range 2 {
		id := uuid.New()
		_, err := db.Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, id, tenant)
		require.NoError(t, err)
		tenders = append(tenders, id)
	}
	all, err := store.TendersWithoutPurgeEvent(ctx, tenant, 10)
	require.NoError(t, err)
	assert.ElementsMatch(t, tenders, all)
	one, err := store.TendersWithoutPurgeEvent(ctx, tenant, 1)
	require.NoError(t, err)
	assert.Len(t, one, 1)

	counts, found, err := store.PurgeTender(ctx, tenant, uuid.New())
	require.NoError(t, err)
	assert.False(t, found, "a Tender the tenant does not hold")
	assert.Empty(t, counts)
}

// dxpKeyRow inserts a register row of the tenant for the purpose and removes the tenant's rows when the test ends.
func dxpKeyRow(t *testing.T, store *pglc.Store, tenant uuid.UUID, purpose string) lifecycle.KeyDestruction {
	t.Helper()
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	r := lifecycle.KeyDestruction{
		ID: uuid.New(), TenantID: tenant, Purpose: purpose, KeyName: purpose + "-" + tenant.String(), Reason: lifecycle.ReasonTenantDeparture,
		AuthorizedBy: uuid.New(), ApprovedAt: at, RecordedAt: at, AuditEvent: uuid.New(),
	}
	ok, err := store.InsertKeyDestruction(context.Background(), r)
	require.NoError(t, err)
	require.True(t, ok)
	t.Cleanup(func() {
		_, _ = admin(t).Exec(context.Background(), `DELETE FROM key_destruction WHERE departed_tenant_id = $1`, tenant)
	})
	return r
}

func TestLifecycleDepartureStoreReadsATenantsTwoKeyRowsRecordsFirst(t *testing.T) {
	ctx := context.Background()
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	tenant, other := uuid.New(), uuid.New()
	documents := dxpKeyRow(t, store, tenant, lifecycle.KeyPurposeDocuments)
	records := dxpKeyRow(t, store, tenant, lifecycle.KeyPurposeRecords)
	dxpKeyRow(t, store, other, lifecycle.KeyPurposeRecords)

	got, err := store.TenantKeyDestructions(ctx, tenant)
	require.NoError(t, err)
	require.Len(t, got, 2, "the tenant's rows only (§19.6 step 4)")
	assert.Equal(t, []uuid.UUID{records.ID, documents.ID}, []uuid.UUID{got[0].ID, got[1].ID}, "the erasure key first, whatever the insert order")
	assert.Equal(t, tenant, got[0].TenantID)
	assert.Nil(t, got[0].DestroyedAt)
	assert.Nil(t, got[0].DestroyedEvent)

	none, err := store.TenantKeyDestructions(ctx, uuid.New())
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestLifecycleDepartureStoreRecordsEachKeyAttemptAndSetsDestroyedAtOnce(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	tenant := uuid.New()
	row := dxpKeyRow(t, store, tenant, lifecycle.KeyPurposeRecords)
	first := time.Date(2027, 2, 1, 0, 0, 1, 0, time.UTC)
	type state struct {
		attempts  int
		result    *string
		class     *string
		attemptAt *time.Time
		destroyed *time.Time
	}
	read := func() state {
		var s state
		require.NoError(t, db.QueryRow(ctx, `SELECT attempts, last_result, last_error_class, last_attempt_at, destroyed_at FROM key_destruction WHERE id = $1`,
			row.ID).Scan(&s.attempts, &s.result, &s.class, &s.attemptAt, &s.destroyed))
		return s
	}

	require.NoError(t, store.RecordKeyAttempt(ctx, row.ID, first, lifecycle.KeyResultFailed, "engine_unavailable"))
	s := read()
	assert.Equal(t, 1, s.attempts)
	require.NotNil(t, s.result)
	assert.Equal(t, "failed", *s.result)
	require.NotNil(t, s.class)
	assert.Equal(t, "engine_unavailable", *s.class)
	assert.True(t, s.attemptAt.Equal(first))
	assert.Nil(t, s.destroyed, "a failed attempt never marks the key destroyed")

	second := first.Add(time.Minute)
	require.NoError(t, store.RecordKeyAttempt(ctx, row.ID, second, lifecycle.KeyResultConfirmed, ""))
	s = read()
	assert.Equal(t, 2, s.attempts)
	assert.Equal(t, "confirmed", *s.result)
	assert.Nil(t, s.class, "a later answer without a class clears the earlier one")
	require.NotNil(t, s.destroyed)
	assert.True(t, s.destroyed.Equal(second), "the confirmation sets the destruction time")

	third := second.Add(time.Minute)
	require.NoError(t, store.RecordKeyAttempt(ctx, row.ID, third, lifecycle.KeyResultAlreadyAbsent, ""))
	s = read()
	assert.Equal(t, 3, s.attempts)
	assert.Equal(t, "already_absent", *s.result)
	assert.True(t, s.destroyed.Equal(second), "the destruction time is set once")

	require.NoError(t, store.RecordKeyAttempt(ctx, row.ID, third.Add(time.Minute), lifecycle.KeyResultFailed, "timeout"))
	s = read()
	assert.Equal(t, 4, s.attempts)
	assert.True(t, s.destroyed.Equal(second), "a failed attempt after a confirmation leaves the date")

	absent := dxpKeyRow(t, store, uuid.New(), lifecycle.KeyPurposeDocuments)
	require.NoError(t, store.RecordKeyAttempt(ctx, absent.ID, first, lifecycle.KeyResultAlreadyAbsent, ""))
	var at *time.Time
	require.NoError(t, db.QueryRow(ctx, `SELECT destroyed_at FROM key_destruction WHERE id = $1`, absent.ID).Scan(&at))
	require.NotNil(t, at, "an already absent key counts as destroyed")
	assert.True(t, at.Equal(first))
}

func TestLifecycleDepartureStoreNamesTheDestroyedEventOnce(t *testing.T) {
	ctx := context.Background()
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	tenant := uuid.New()
	row := dxpKeyRow(t, store, tenant, lifecycle.KeyPurposeRecords)
	first, second := uuid.New(), uuid.New()

	set, err := store.SetKeyDestroyedEvent(ctx, row.ID, first)
	require.NoError(t, err)
	assert.True(t, set)
	set, err = store.SetKeyDestroyedEvent(ctx, row.ID, second)
	require.NoError(t, err)
	assert.False(t, set, "the row already names its event")

	got, err := store.TenantKeyDestructions(ctx, tenant)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.NotNil(t, got[0].DestroyedEvent)
	assert.Equal(t, first, *got[0].DestroyedEvent)
}

func TestLifecycleDepartureStoreLastOutboxEventIsTheLaterOfEventsQueuedInOneTransaction(t *testing.T) {
	ctx := context.Background()
	pool := tenantPool(t, postgres.RolePurge)
	store := pglc.NewStore(pool)
	tenant := uuid.New()
	t.Cleanup(func() { _, _ = admin(t).Exec(ctx, `DELETE FROM outbox_events WHERE tenant_id = $1`, tenant.String()) })

	var last []uuid.UUID
	require.NoError(t, postgres.NewTransactor(pool).RunInTenantTx(ctx, tenant, func(ctx context.Context) error {
		for i := range 8 {
			if err := postgres.NewOutbox().Enqueue(ctx, port.Event{
				Type: lifecycle.EventTenantKeyDestroyed, TenantID: tenant, OrderingKey: tenant, Subject: fmt.Sprint(i), Payload: map[string]any{"n": i}, Job: "departure",
			}); err != nil {
				return err
			}
			id, err := store.LastOutboxEvent(ctx, tenant, lifecycle.EventTenantKeyDestroyed)
			if err != nil {
				return err
			}
			last = append(last, id)
		}
		return nil
	}))

	rows, err := admin(t).Query(ctx, `SELECT id FROM outbox_events WHERE tenant_id = $1 AND event_type = $2 ORDER BY ordering_seq`, tenant.String(), lifecycle.EventTenantKeyDestroyed)
	require.NoError(t, err)
	queued, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	require.NoError(t, err)
	assert.Equal(t, queued, last, "after each enqueue the newest row is the one just queued, though every row of the transaction shares a created_at")
}

// TestLifecyclePurgeRefusesATenderAnotherTenantReissues keeps the Tender row of another tenant that names the purged one, which
// no step clears, so the delete of the Tender row fails on its foreign key.
func TestLifecyclePurgeRefusesATenderAnotherTenantReissues(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	tenant, other, tender, reissue := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	t.Cleanup(func() {
		c := admin(t)
		_, _ = c.Exec(ctx, `DELETE FROM tender WHERE tenant_id = $1`, other)
		_, _ = c.Exec(ctx, `DELETE FROM tender WHERE tenant_id = $1`, tenant)
	})
	_, err := db.Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, tender, tenant)
	require.NoError(t, err)
	_, err = db.Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at, reissues_tender_id) VALUES ($1, $2, 'Reissue', now(), $3)`, reissue, other, tender)
	require.NoError(t, err)

	_, _, err = store.PurgeTender(ctx, tenant, tender)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "purge tender")
}

// The erasure completes when a redaction finds no row left, so a row another transaction holds is waited for (§19.4).
func TestRedactionWaitsForARowAnotherTransactionHolds(t *testing.T) {
	for _, tc := range []struct{ table, author string }{
		{lifecycle.TableDecision, "accountable_subject_id"}, {lifecycle.TableResponse, "recorded_by_subject_id"},
	} {
		t.Run(tc.table, func(t *testing.T) {
			ctx := context.Background()
			d := dxpSeed(t)
			pool := tenantPool(t, postgres.RolePurge)
			store, tx := pglc.NewStore(pool), postgres.NewTransactor(pool)
			holder, err := admin(t).Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = holder.Rollback(ctx) }()
			held, err := holder.Exec(ctx, `SELECT 1 FROM `+tc.table+` WHERE tenant_id = $1 AND `+tc.author+` = $2 FOR UPDATE`, d.tenant, d.subject)
			require.NoError(t, err)
			require.Positive(t, held.RowsAffected(), "the seed holds a row of the subject")

			type result struct {
				n   int64
				err error
			}
			done := make(chan result, 1)
			go func() {
				var r result
				r.err = tx.RunInTenantTx(ctx, d.tenant, func(ctx context.Context) (err error) {
					r.n, err = store.Redact(ctx, tc.table, d.tenant, d.subject, 100)
					return err
				})
				done <- r
			}()
			monitor := admin(t)
			require.Eventually(t, func() bool {
				var waiting int
				require.NoError(t, monitor.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
					WHERE wait_event_type = 'Lock' AND query LIKE '%UPDATE ' || $1 || ' SET protected%'`, tc.table).Scan(&waiting))
				return waiting > 0 || len(done) > 0
			}, 10*time.Second, 10*time.Millisecond)
			assert.Empty(t, done, "the redaction waits for the held row and does not pass it by")
			require.NoError(t, holder.Commit(ctx))

			select {
			case r := <-done:
				require.NoError(t, r.err)
				assert.Equal(t, held.RowsAffected(), r.n)
			case <-time.After(30 * time.Second):
				t.Fatal("the redaction did not finish after the row was released")
			}
		})
	}
}

func TestLifecyclePrivacyReadsFindAuthoredTextAndRefuseUnknownTables(t *testing.T) {
	ctx := context.Background()
	d := dxpSeed(t)
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	tx := postgres.NewTransactor(pool)
	require.NoError(t, tx.RunInTenantTx(ctx, d.tenant, func(ctx context.Context) error {
		for _, table := range []string{lifecycle.TableComment, lifecycle.TableDecision, lifecycle.TableResponse} {
			rows, err := store.AuthoredPage(ctx, table, d.tenant, d.subject, uuid.Nil, 10)
			require.NoError(t, err, table)
			assert.NotEmpty(t, rows, table)
		}
		_, err := store.AuthoredPage(ctx, "no_such_table", d.tenant, d.subject, uuid.Nil, 10)
		assert.ErrorContains(t, err, "holds no authored text")

		versions, err := store.UploadedVersions(ctx, d.tenant, d.subject, time.Time{}, uuid.Nil, 10)
		require.NoError(t, err)
		assert.Len(t, versions, 1)

		restricted, err := store.Restricted(ctx, d.tenant, []uuid.UUID{d.tender, uuid.New()})
		require.NoError(t, err)
		assert.Equal(t, []uuid.UUID{d.tender}, restricted)
		none, err := store.Restricted(ctx, d.tenant, nil)
		require.NoError(t, err)
		assert.Empty(t, none)

		cited, found, err := store.VersionCited(ctx, d.tenant, d.tender, uuid.New())
		require.NoError(t, err)
		assert.False(t, cited)
		assert.False(t, found, "a version the Tender does not hold")

		changed, err := store.ReplaceProtected(ctx, lifecycle.TableComment, d.tenant, []lifecycle.RowChange{{ID: uuid.New(), Old: "a", New: "b"}})
		require.NoError(t, err)
		assert.Zero(t, changed, "no row holds the old value")
		_, err = store.ReplaceProtected(ctx, "no_such_table", d.tenant, []lifecycle.RowChange{{ID: uuid.New(), Old: "a", New: "b"}})
		assert.ErrorContains(t, err, "holds no authored text")

		redacted, err := store.Redact(ctx, lifecycle.TableDecision, d.tenant, d.subject, 10)
		require.NoError(t, err)
		assert.NotZero(t, redacted)
		_, err = store.Redact(ctx, "no_such_table", d.tenant, d.subject, 10)
		assert.ErrorContains(t, err, "holds no redactable text")

		_, ok, err := store.Complete(ctx, d.tenant, uuid.New(), map[string]int64{"comment": 1})
		require.NoError(t, err)
		assert.False(t, ok, "no pending erasure request has the id")
		_, ok, err = store.CompleteExport(ctx, d.tenant, uuid.New(), "key", 1, "h", 1)
		require.NoError(t, err)
		assert.False(t, ok)
		ok, err = store.ExpireExport(ctx, d.tenant, uuid.New())
		require.NoError(t, err)
		assert.False(t, ok)
		_, err = store.PrivacyRequest(ctx, d.tenant, uuid.New())
		assert.ErrorIs(t, err, lifecycle.ErrNotFound)

		refusal, err := store.StartRefusal(ctx, d.tenant, uuid.New())
		require.NoError(t, err)
		assert.Empty(t, refusal.Code, "no refusal recorded for the stage")
		_, err = store.StartRefusal(ctx, d.tenant, d.stage)
		assert.Error(t, err, "the recorded node keys are not a list")
		return nil
	}))
}

func TestExportChecksPageReadsATenantCheckpointWithNoResult(t *testing.T) {
	ctx := context.Background()
	tenant, id := uuid.New(), uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO integrity_check (id, tenant_id, kind, started_at, finished_at, heads_hash, anchor_ref, anchor_token)
		VALUES ($1, $2, 'tenant_checkpoint', now(), now(), 'heads', 'anchor', '\x01')`, id, tenant)
	require.NoError(t, err)
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))

	checks, err := store.ChecksPage(ctx, tenant, uuid.Nil, 10)

	require.NoError(t, err)
	require.Len(t, checks, 1)
	assert.Equal(t, id, checks[0].ID)
	assert.Nil(t, checks[0].Result, "a checkpoint carries no verification result")
	require.NotNil(t, checks[0].HeadsHash)
	assert.Equal(t, "heads", *checks[0].HeadsHash)
}
