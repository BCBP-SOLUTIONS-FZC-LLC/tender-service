//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// departureWork reads one tenant's departure through the purge role the job runs under.
func departureWork(t *testing.T, store *pglc.Store, tenant uuid.UUID) lifecycle.Departure {
	t.Helper()
	d, err := store.Departure(context.Background(), tenant)
	require.NoError(t, err)
	return d
}

func TestTheEncryptionWriteGateClosesWhenTheDestructionStartsForEveryRole(t *testing.T) {
	ctx := context.Background()
	purge := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	tenant, other := uuid.New(), uuid.New()
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	readers := map[string]*pglc.Store{}
	for _, role := range []string{postgres.RoleApp, postgres.RoleLoop, postgres.RolePurge, postgres.RoleSystem} {
		readers[role] = pglc.NewStore(tenantPool(t, role))
	}
	closed := func() map[string]bool {
		out := map[string]bool{}
		for role, s := range readers {
			c, err := s.EncryptionClosed(ctx, tenant)
			require.NoError(t, err, role)
			out[role] = c
		}
		return out
	}
	every := func(want bool) map[string]bool {
		out := map[string]bool{}
		for role := range readers {
			out[role] = want
		}
		return out
	}

	assert.Equal(t, every(false), closed(), "a tenant with no departure encrypts (LLD §3.10)")
	require.NoError(t, purge.InsertDeparture(ctx, tenant, lifecycle.DepartureWindowOpen, portlc.DepartureTimes{ChangedAt: &at, WindowOpenedAt: &at}))
	assert.Equal(t, every(false), closed(), "an open window still encrypts")
	ok, err := purge.MoveDeparture(ctx, tenant, lifecycle.DepartureWindowOpen, lifecycle.DepartureClosed, portlc.DepartureTimes{ChangedAt: &at})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, every(false), closed(), "a closed departure still encrypts")

	purged := uuid.Must(uuid.NewV7())
	ok, err = purge.MoveDeparture(ctx, tenant, lifecycle.DepartureClosed, lifecycle.DepartureDestroying,
		portlc.DepartureTimes{ChangedAt: &at, DestructionStartedAt: &at, PurgedEventID: &purged})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, every(true), closed(), "from TenantMembershipsPurged no new encryption (LLD §3.10)")
	for step := 1; step <= 7; step++ {
		ok, err = purge.SetDestructionStep(ctx, tenant, step)
		require.NoError(t, err)
		require.True(t, ok, "step %d", step)
	}
	ok, err = purge.MarkDestroyed(ctx, tenant, at)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, every(true), closed(), "a destroyed tenant stays closed")

	c, err := readers[postgres.RoleApp].EncryptionClosed(ctx, other)
	require.NoError(t, err)
	assert.False(t, c, "the gate is per tenant")
}

func TestDepartureStateMachine(t *testing.T) {
	ctx := context.Background()
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	tenant, exportID := uuid.New(), uuid.New()
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	times := portlc.DepartureTimes{ChangedAt: &at, WindowOpenedAt: &at}

	require.NoError(t, store.InsertDeparture(ctx, tenant, lifecycle.DepartureWindowOpen, times))
	assert.Equal(t, lifecycle.DepartureWindowOpen, departureWork(t, store, tenant).State)

	work, err := store.WithWork(ctx, 1000)
	require.NoError(t, err)
	found := false
	for _, w := range work {
		found = found || w.TenantID == tenant
	}
	assert.True(t, found, "an open window has work for the job")

	ok, err := store.SetContact(ctx, tenant, "cipher")
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = store.StartExport(ctx, tenant, exportID)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = store.StartExport(ctx, tenant, uuid.New())
	require.NoError(t, err)
	assert.False(t, ok, "a second export id does not replace the first")

	parts := []lifecycle.ExportPart{{PartName: "part-0001.zip", SizeBytes: 3, SHA256: "ab"}}
	ready := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)
	_, err = admin(t).Exec(ctx, `UPDATE tenant_departure SET export_ready_at = now() WHERE departing_tenant_id = $1`, tenant)
	require.ErrorContains(t, err, "tenant_departure_export_parts_check", "ready without parts and a manifest hash")
	ok, err = store.MarkExportReady(ctx, tenant, uuid.New(), ready, parts, "manifest")
	require.NoError(t, err)
	assert.False(t, ok, "another export than the started one")
	ok, err = store.MarkExportReady(ctx, tenant, exportID, ready, parts, "manifest")
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = store.MarkExportReady(ctx, tenant, exportID, ready, parts, "manifest")
	require.NoError(t, err)
	assert.False(t, ok, "a ready export is not made ready again")
	other := uuid.New()
	require.NoError(t, store.InsertDeparture(ctx, other, lifecycle.DepartureWindowOpen, times))
	_, err = admin(t).Exec(ctx, `UPDATE tenant_departure SET export_id = $2 WHERE departing_tenant_id = $1`, other, exportID)
	require.ErrorContains(t, err, "tenant_departure_export_idx", "one record holds an export id")
	require.NoError(t, store.InsertDeparture(ctx, uuid.New(), lifecycle.DepartureWindowOpen, times), "any number of records hold no export id")
	version := func() (v int64, updated time.Time) {
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT record_version, updated_at FROM tenant_departure WHERE departing_tenant_id = $1`,
			other).Scan(&v, &updated))
		return v, updated
	}
	before, beforeAt := version()
	_, err = admin(t).Exec(ctx, `UPDATE tenant_departure SET last_attempt_at = now() WHERE departing_tenant_id = $1`, other)
	require.NoError(t, err)
	after, afterAt := version()
	assert.Equal(t, before, after, "an attempt alone is no new version")
	assert.True(t, beforeAt.Equal(afterAt))
	_, err = admin(t).Exec(ctx, `UPDATE tenant_departure SET last_attempt_at = now(), protected = 'c' WHERE departing_tenant_id = $1`, other)
	require.NoError(t, err)
	after, _ = version()
	assert.Equal(t, before+1, after, "any other change is one")
	d := departureWork(t, store, tenant)
	assert.Equal(t, lifecycle.DepartureExportReady, d.State)
	require.NotNil(t, d.ExportID)
	assert.Equal(t, exportID, *d.ExportID)
	assert.Equal(t, parts, d.ExportParts)

	by, err := store.DepartureByExport(ctx, exportID)
	require.NoError(t, err)
	assert.Equal(t, tenant, by.TenantID)

	ok, err = store.SetExportToken(ctx, tenant, uuid.New(), "token-sha", "")
	require.NoError(t, err)
	assert.False(t, ok, "a token for another export")
	ok, err = store.SetExportToken(ctx, tenant, exportID, "keyed-sha", "link-cipher")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "link-cipher", departureWork(t, store, tenant).ExportLinkProtected)
	ok, err = store.SetExportToken(ctx, tenant, exportID, "token-sha", "")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Empty(t, departureWork(t, store, tenant).ExportLinkProtected, "an unkeyed mint clears the replayable link")

	ok, err = store.MoveDeparture(ctx, tenant, lifecycle.DepartureExportReady, lifecycle.DepartureClosed, times)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = store.MoveDeparture(ctx, tenant, lifecycle.DepartureExportReady, lifecycle.DepartureClosed, times)
	require.NoError(t, err)
	assert.False(t, ok, "a move from a state the row has left changes nothing")
	ok, err = store.SetExportToken(ctx, tenant, exportID, "late-sha", "")
	require.NoError(t, err)
	assert.False(t, ok, "a token only while the export is ready")

	_, err = admin(t).Exec(ctx, `UPDATE tenant_departure SET protected = 'former-owner' WHERE departing_tenant_id = $1`, tenant)
	require.NoError(t, err)
	ok, err = store.MoveDeparture(ctx, tenant, lifecycle.DepartureClosed, lifecycle.DepartureWindowOpen, portlc.DepartureTimes{ChangedAt: &at, WindowOpenedAt: &at})
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Empty(t, departureWork(t, store, tenant).Protected, "the owner the closed window wrote to may no longer be the owner (LLD §19.6)")
	reopened := departureWork(t, store, tenant)
	assert.Equal(t, lifecycle.DepartureWindowOpen, reopened.State)
	assert.Nil(t, reopened.ExportID, "a reopened window offers no export of the closed one (LLD §19.6)")
	assert.Nil(t, reopened.ExportReadyAt)
	assert.Empty(t, reopened.ExportParts)
	assert.Empty(t, reopened.ExportManifestHash)
	assert.Empty(t, reopened.ExportTokenSHA256)
	assert.Empty(t, reopened.ExportLinkProtected)
	ok, err = store.MoveDeparture(ctx, tenant, lifecycle.DepartureWindowOpen, lifecycle.DepartureClosed, times)
	require.NoError(t, err)
	assert.True(t, ok)

	_, err = admin(t).Exec(ctx, `UPDATE tenant_departure SET export_id = $2, export_token_sha256 = 'sha', export_link_protected = 'link',
		export_ready_at = now(), export_parts = '[]', export_manifest_sha256 = 'manifest' WHERE departing_tenant_id = $1`,
		tenant, uuid.New())
	require.NoError(t, err)
	ok, err = store.ClearExport(ctx, tenant)
	require.NoError(t, err)
	assert.True(t, ok)
	cleared := departureWork(t, store, tenant)
	assert.Nil(t, cleared.ExportID)
	assert.Empty(t, cleared.ExportTokenSHA256, "the link goes with its export")
	assert.Empty(t, cleared.ExportLinkProtected)

	purged := uuid.Must(uuid.NewV7())
	ok, err = store.MoveDeparture(ctx, tenant, lifecycle.DepartureClosed, lifecycle.DepartureDestroying,
		portlc.DepartureTimes{ChangedAt: &at, DestructionStartedAt: &at, PurgedEventID: &purged})
	require.NoError(t, err, "closed to destroying is a listed transition")
	assert.True(t, ok)
	ok, err = store.SetDestructionStep(ctx, tenant, 3)
	require.NoError(t, err)
	assert.False(t, ok, "a step is taken only after the one before it")
	ok, err = store.MarkDestroyed(ctx, tenant, at)
	require.NoError(t, err)
	assert.False(t, ok, "destroyed only after step 7")
	require.NotNil(t, departureWork(t, store, tenant).PurgedEventID)
	assert.Equal(t, purged, *departureWork(t, store, tenant).PurgedEventID, "the purge that authorises the destruction is kept (§19.6 step 1)")
	for step := 1; step <= 7; step++ {
		ok, err = store.SetDestructionStep(ctx, tenant, step)
		require.NoError(t, err)
		assert.True(t, ok, "step %d", step)
	}
	ok, err = store.MarkDestroyed(ctx, tenant, at)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, lifecycle.DepartureDestroyed, departureWork(t, store, tenant).State)
}

// ddPeers stands in for the peers, the key service, the object store and the cache of a destruction, and records the calls.
type ddPeers struct {
	mu    sync.Mutex
	calls []string
}

func (p *ddPeers) note(call string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, call)
	return nil
}

func (p *ddPeers) DeleteTenantData(_ context.Context, tenant uuid.UUID) error {
	return p.note("peer " + tenant.String())
}
func (p *ddPeers) KeyNames(tenant uuid.UUID) map[string]string {
	return map[string]string{lifecycle.KeyPurposeRecords: "erasure-" + tenant.String(), lifecycle.KeyPurposeDocuments: "document-" + tenant.String()}
}

// Destroy confirms every row's key absent at a fixed time, as the library does once the key store answers.
func (p *ddPeers) Destroy(_ context.Context, tenant uuid.UUID, rows []lifecycle.KeyDestruction) ([]lifecycle.KeyOutcome, error) {
	out := make([]lifecycle.KeyOutcome, len(rows))
	for i, r := range rows {
		out[i] = lifecycle.KeyOutcome{RowID: r.ID, ConfirmedAt: time.Date(2027, 1, 1, 0, 0, 1, 0, time.UTC)}
	}
	return out, p.note("keys " + tenant.String())
}

func (p *ddPeers) Reapply(context.Context, []lifecycle.KeyDestruction) ([]lifecycle.KeyOutcome, error) {
	return nil, nil
}
func (p *ddPeers) DeleteDocumentPrefix(_ context.Context, prefix string) error {
	return p.note("documents " + prefix)
}
func (p *ddPeers) DeleteSealedPrefix(_ context.Context, prefix string) (bool, error) {
	return false, p.note("sealed " + prefix)
}
func (p *ddPeers) DeleteTenant(_ context.Context, tenant uuid.UUID) error {
	return p.note("cache " + tenant.String())
}

// ddOnlyTenant lists the work of one tenant, so a run in a database that other tests share touches no other departure.
type ddOnlyTenant struct {
	*pglc.Store
	tenant uuid.UUID
}

func (s ddOnlyTenant) WithWork(ctx context.Context, limit int) ([]lifecycle.Departure, error) {
	all, err := s.Store.WithWork(ctx, limit)
	var own []lifecycle.Departure
	for _, d := range all {
		if d.TenantID == s.tenant {
			own = append(own, d)
		}
	}
	return own, err
}

// ddTenantTables lists the tables of the schema that hold a tenant_id column. The events library's outbox and inbox rows are
// the Audit Log's record of the destruction and are not rows of a tenant's data.
func ddTenantTables(t *testing.T, db *pgx.Conn) []string {
	t.Helper()
	rows, err := db.Query(context.Background(), `SELECT c.relname FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = 'public'
		JOIN information_schema.columns ic ON ic.table_schema = 'public' AND ic.table_name = c.relname AND ic.column_name = 'tenant_id'
		WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition
		AND c.relname NOT IN ('tenant_departure', 'key_destruction', 'outbox_events', 'outbox_dead_letters', 'processed_events')
		ORDER BY c.relname`)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		out = append(out, name)
	}
	require.NoError(t, rows.Err())
	return out
}

// ddSeedRow inserts one row of a table with the tenant, the Tender when the table names one, and a value of the right type
// for every other required column. Foreign keys and the move triggers are off for the session of db.
func ddSeedRow(ctx context.Context, db *pgx.Conn, table string, tenant, tender uuid.UUID, withTender bool, fks map[string][]ddFK, seq int) error {
	cols, err := db.Query(ctx, `SELECT a.attname, format_type(a.atttypid, a.atttypmod), t.typcategory, t.typname, t.oid::int8, a.attnotnull, a.atthasdef
		FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid
		WHERE a.attrelid = ('public.' || quote_ident($1))::regclass AND a.attnum > 0 AND NOT a.attisdropped AND a.attgenerated = '' AND a.attidentity = ''
		ORDER BY a.attnum`, table)
	if err != nil {
		return err
	}
	type column struct {
		name, format, category, typname string
		oid                             int64
		notNull, hasDefault             bool
	}
	var all []column
	for cols.Next() {
		var c column
		if err := cols.Scan(&c.name, &c.format, &c.category, &c.typname, &c.oid, &c.notNull, &c.hasDefault); err != nil {
			return err
		}
		all = append(all, c)
	}
	cols.Close()
	if err := cols.Err(); err != nil {
		return err
	}
	var names, marks []string
	var args []any
	for _, c := range all {
		var value any
		switch {
		case c.name == "tenant_id":
			value = tenant.String()
		case c.name == "tender_id" && (withTender || c.notNull):
			value = tender.String()
		case ddParent(ctx, db, tenant, fks[table], c.name, c.notNull || withTender, &value):
		case c.name == "id" && table == "tender" && withTender:
			value = tender.String()
		case !c.notNull || c.hasDefault:
			continue
		default:
			value, err = ddValue(ctx, db, c.category, c.typname, c.oid, seq)
			if err != nil {
				return err
			}
		}
		args = append(args, value)
		names = append(names, pgx.Identifier{c.name}.Sanitize())
		marks = append(marks, fmt.Sprintf("$%d::%s", len(args), c.format))
	}
	_, err = db.Exec(ctx, `INSERT INTO `+pgx.Identifier{table}.Sanitize()+` (`+strings.Join(names, ", ")+`) VALUES (`+strings.Join(marks, ", ")+`)`, args...)
	return err
}

// ddFK is one column of a foreign key and the column it references.
type ddFK struct{ column, parent, parentColumn string }

// ddForeignKeys lists the foreign keys of the tables, column by column, and the tables ordered so that a parent comes first.
func ddForeignKeys(t *testing.T, db *pgx.Conn, tables []string) (map[string][]ddFK, []string) {
	t.Helper()
	rows, err := db.Query(context.Background(), `SELECT c.conrelid::regclass::text, c.confrelid::regclass::text, a.attname, pa.attname
		FROM pg_constraint c
		CROSS JOIN LATERAL unnest(c.conkey, c.confkey) AS k(col, pcol)
		JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.col
		JOIN pg_attribute pa ON pa.attrelid = c.confrelid AND pa.attnum = k.pcol
		WHERE c.contype = 'f' ORDER BY 1, 2, 3`)
	require.NoError(t, err)
	defer rows.Close()
	fks := map[string][]ddFK{}
	needs := map[string]map[string]bool{}
	for rows.Next() {
		var table, parent, col, pcol string
		require.NoError(t, rows.Scan(&table, &parent, &col, &pcol))
		if col == "tenant_id" {
			continue
		}
		fks[table] = append(fks[table], ddFK{col, parent, pcol})
		if needs[table] == nil {
			needs[table] = map[string]bool{}
		}
		needs[table][parent] = true
	}
	require.NoError(t, rows.Err())
	var ordered []string
	placed := map[string]bool{}
	for len(ordered) < len(tables) {
		progressed := false
		for _, table := range tables {
			if placed[table] {
				continue
			}
			ready := true
			for parent := range needs[table] {
				if parent != table && slices.Contains(tables, parent) && !placed[parent] {
					ready = false
				}
			}
			if ready {
				placed[table] = true
				ordered = append(ordered, table)
				progressed = true
			}
		}
		if !progressed {
			for _, table := range tables {
				if !placed[table] {
					placed[table] = true
					ordered = append(ordered, table)
				}
			}
		}
	}
	return fks, ordered
}

// ddParent sets value to the referenced column of a row the tenant already has in the parent table, when the column is part of a
// foreign key and wanted.
func ddParent(ctx context.Context, db *pgx.Conn, tenant uuid.UUID, fks []ddFK, column string, wanted bool, value *any) bool {
	if !wanted {
		return false
	}
	for _, fk := range fks {
		if fk.column != column {
			continue
		}
		var v string
		err := db.QueryRow(ctx, `SELECT `+pgx.Identifier{fk.parentColumn}.Sanitize()+`::text FROM `+fk.parent+` WHERE tenant_id::text = $1 LIMIT 1`, tenant.String()).Scan(&v)
		if err != nil {
			return false
		}
		*value = v
		return true
	}
	return false
}

// ddLinkParents points each foreign-key column of the seeded rows at a row of the parent table, the n-th row at the n-th parent, so
// a table seeded before its parent in a foreign-key cycle names a row that exists, and a unique key over two such columns
// stays unique.
func ddLinkParents(ctx context.Context, t *testing.T, db *pgx.Conn, tenant uuid.UUID, tables []string, fks map[string][]ddFK) {
	t.Helper()
	for _, table := range tables {
		for _, fk := range fks[table] {
			if fk.column == "tender_id" || fk.parent == table || !slices.Contains(tables, fk.parent) {
				continue
			}
			col, pcol := pgx.Identifier{fk.column}.Sanitize(), pgx.Identifier{fk.parentColumn}.Sanitize()
			_, err := db.Exec(ctx, `UPDATE `+table+` t SET `+col+` = p.v FROM
				(SELECT ctid AS c, row_number() OVER (ORDER BY ctid) AS rn FROM `+table+` x WHERE tenant_id::text = $1 AND `+col+` IS NOT NULL
					AND NOT EXISTS (SELECT 1 FROM `+fk.parent+` y WHERE y.tenant_id::text = $1 AND y.`+pcol+` = x.`+col+`)) r
				JOIN (SELECT `+pcol+` AS v, row_number() OVER (ORDER BY ctid) AS rn, count(*) OVER () AS n FROM `+fk.parent+` WHERE tenant_id::text = $1) p
				ON p.rn = (r.rn - 1) % p.n + 1 WHERE t.ctid = r.c`, tenant.String())
			require.NoError(t, err, "link %s.%s to %s", table, fk.column, fk.parent)
		}
	}
}

func ddValue(ctx context.Context, db *pgx.Conn, category, typname string, oid int64, seq int) (any, error) {
	switch {
	case typname == "uuid":
		return uuid.NewString(), nil
	case typname == "json" || typname == "jsonb":
		return "{}", nil
	case typname == "bytea":
		return `\x00`, nil
	case category == "E":
		var label string
		err := db.QueryRow(ctx, `SELECT enumlabel FROM pg_enum WHERE enumtypid = $1::int8::oid ORDER BY enumsortorder LIMIT 1`, oid).Scan(&label)
		return label, err
	case category == "N":
		return strconv.Itoa(seq), nil
	case category == "B":
		return "false", nil
	case category == "D":
		if typname == "date" {
			return "today", nil
		}
		return "now", nil
	case category == "A":
		return "{}", nil
	case category == "T":
		return "0", nil
	}
	return "x", nil
}

// TestFullDestructionLeavesNoRowOfTheTenant seeds a row in every table that has a tenant_id column, for the tenant and its Tender,
// runs the departure job through the eight steps over the real store, and finds the tenant in no table afterwards (§19.6
// destruction step 6).
func TestFullDestructionLeavesNoRowOfTheTenant(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant, tender := uuid.New(), uuid.New()
	tables := ddTenantTables(t, db)
	require.NotEmpty(t, tables)

	ddDropChecks(t, db, tenant, tables)
	_, err := db.Exec(ctx, `SET session_replication_role = replica`)
	require.NoError(t, err)
	seeded := map[string]int{}
	fks, ordered := ddForeignKeys(t, db, tables)
	for _, table := range ordered {
		// The first row carries the Tender; the second, in a table that has no Tender column or a unique key, may collide.
		require.NoError(t, ddSeedRow(ctx, db, table, tenant, tender, true, fks, 1), "seed %s", table)
		seeded[table]++
		if err := ddSeedRow(ctx, db, table, tenant, tender, false, fks, 2); err == nil {
			seeded[table]++
		} else {
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr, "seed %s", table)
			require.Equal(t, "23505", pgErr.Code, "seed %s: %v", table, err)
		}
	}
	ddLinkParents(ctx, t, db, tenant, tables, fks)
	_, err = db.Exec(ctx, `SET session_replication_role = DEFAULT`)
	require.NoError(t, err)

	pool := tenantPool(t, postgres.RolePurge)
	store := pglc.NewStore(pool)
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	purged := uuid.Must(uuid.NewV7())
	require.NoError(t, store.InsertDeparture(ctx, tenant, lifecycle.DepartureDestroying,
		portlc.DepartureTimes{ChangedAt: &at, DestructionStartedAt: &at, PurgedEventID: &purged}))

	peers := &ddPeers{}
	job := svclc.NewDeparture(svclc.DepartureDeps{
		Tx: postgres.NewTransactor(pool), Store: ddOnlyTenant{store, tenant}, Destruction: store,
		Objects: peers, Replica: peers, Deleters: []svclc.TenantDeleter{peers}, Keys: peers, Cache: peers,
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Log: nopLog{}, Batch: 1000,
	})
	_, err = job.Run(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, departureWork(t, store, tenant).DestructionStep, "the run waits at step 3 for the relay to publish the purge events")

	_, err = db.Exec(ctx, `UPDATE outbox_events SET published_at = now() WHERE tenant_id = $1 AND event_type = 'TenderPurged'`, tenant.String())
	require.NoError(t, err)
	_, err = job.Run(ctx)
	require.NoError(t, err)
	assert.Equal(t, lifecycle.DepartureDestroyed, departureWork(t, store, tenant).State)

	var left []string
	for _, table := range tables {
		var n int
		require.NoError(t, db.QueryRow(ctx, `SELECT count(*) FROM `+pgx.Identifier{table}.Sanitize()+` WHERE tenant_id::text = $1`, tenant.String()).Scan(&n))
		if n > 0 {
			left = append(left, fmt.Sprintf("%s: %d of %d", table, n, seeded[table]))
		}
	}
	slices.Sort(left)
	assert.Empty(t, left, "rows the destruction left of the tenant")
	var rows, destroyed, announced int
	require.NoError(t, db.QueryRow(ctx, `SELECT count(*), count(destroyed_at), count(destroyed_event_id) FROM key_destruction WHERE departed_tenant_id = $1`, tenant).Scan(&rows, &destroyed, &announced))
	assert.Equal(t, []int{2, 2, 2}, []int{rows, destroyed, announced}, "both register rows stay, marked destroyed, each naming its TenderTenantKeyDestroyed")
}

// ddDropChecks drops the CHECK constraints of the tables, so a row of placeholder values can stand for a table's data, and
// restores them when the test ends, after the rows of the tenant are gone, so no other test sees the change.
func ddDropChecks(t *testing.T, db *pgx.Conn, tenant uuid.UUID, tables []string) {
	t.Helper()
	ctx := context.Background()
	rows, err := db.Query(ctx, `SELECT conrelid::regclass::text, conname, pg_get_constraintdef(oid) FROM pg_constraint
		WHERE contype = 'c' AND conrelid = ANY (SELECT ('public.' || quote_ident(x))::regclass FROM unnest($1::text[]) x) ORDER BY 1, 2`, tables)
	require.NoError(t, err)
	type check struct{ table, name, def string }
	var checks []check
	for rows.Next() {
		var c check
		require.NoError(t, rows.Scan(&c.table, &c.name, &c.def))
		checks = append(checks, c)
	}
	rows.Close()
	require.NoError(t, rows.Err())
	t.Cleanup(func() {
		conn := admin(t)
		_, _ = conn.Exec(ctx, `SET session_replication_role = replica`)
		for _, table := range tables {
			_, _ = conn.Exec(ctx, `DELETE FROM `+pgx.Identifier{table}.Sanitize()+` WHERE tenant_id::text = $1`, tenant.String())
		}
		_, _ = conn.Exec(ctx, `SET session_replication_role = DEFAULT`)
		for _, c := range checks {
			_, err := conn.Exec(ctx, `ALTER TABLE `+c.table+` ADD CONSTRAINT `+pgx.Identifier{c.name}.Sanitize()+` `+c.def)
			assert.NoError(t, err, "restore %s.%s", c.table, c.name)
		}
	})
	for _, c := range checks {
		_, err := db.Exec(ctx, `ALTER TABLE `+c.table+` DROP CONSTRAINT `+pgx.Identifier{c.name}.Sanitize())
		require.NoError(t, err)
	}
}

// deHooked is the departure store of one event handler, which runs a hook once the row is read under its lock.
type deHooked struct {
	portlc.DepartureStore
	afterLock func()
}

func (h *deHooked) LockDeparture(ctx context.Context, tenant uuid.UUID) (lifecycle.Departure, error) {
	d, err := h.DepartureStore.LockDeparture(ctx, tenant)
	if h.afterLock != nil {
		h.afterLock()
	}
	return d, err
}

// deLockWaiters counts the backends waiting on a row lock taken by a departure read.
func deLockWaiters(t *testing.T, db *pgx.Conn) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
		WHERE wait_event_type = 'Lock' AND query ILIKE '%FROM tenant_departure%FOR UPDATE%'`).Scan(&n))
	return n
}

// TestDepartureEventsDoNotLoseAMoveToAConcurrentEvent drives a TenantStateChanged that reactivates a tenant and a
// TenantMembershipsPurged for it into the same row. The purge handler reaches its read while the reactivation holds the row, waits,
// and then judges the row the reactivation left, so the purge moves it on from closed and no move is lost (§19.6 rule 2).
func TestDepartureEventsDoNotLoseAMoveToAConcurrentEvent(t *testing.T) {
	ctx := context.Background()
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	store := pglc.NewStore(pool)
	probe := admin(t)
	tenant := uuid.New()
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, tx.RunInTenantTx(ctx, tenant, func(ctx context.Context) error {
		return store.InsertDeparture(ctx, tenant, lifecycle.DepartureWindowOpen, portlc.DepartureTimes{ChangedAt: &at, WindowOpenedAt: &at})
	}))

	var purgeErr error
	var wg sync.WaitGroup
	interleaved := false
	reactivation := svclc.NewDepartureEvents(&deHooked{DepartureStore: store, afterLock: func() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			purge := svclc.NewDepartureEvents(store, pgevidence.NewLog())
			purgeErr = tx.RunInTenantTx(ctx, tenant, func(ctx context.Context) error {
				return purge.MembershipsPurged(ctx, tenant, at.Add(2*time.Hour), uuid.Must(uuid.NewV7()))
			})
		}()
		require.Eventually(t, func() bool { return deLockWaiters(t, probe) == 1 }, 30*time.Second, 5*time.Millisecond,
			"the purge handler waits on the row the reactivation holds")
		interleaved = true
	}}, pgevidence.NewLog())
	require.NoError(t, tx.RunInTenantTx(ctx, tenant, func(ctx context.Context) error {
		return reactivation.StateChanged(ctx, tenant, lifecycle.TenantActive, at.Add(time.Hour))
	}))
	wg.Wait()

	require.True(t, interleaved, "the purge handler ran between the reactivation's read and its move")
	require.NoError(t, purgeErr)
	d := departureWork(t, pglc.NewStore(tenantPool(t, postgres.RolePurge)), tenant)
	assert.Equal(t, lifecycle.DepartureDestroying, d.State, "the purge moved the row on from closed")
	var moves int
	require.NoError(t, probe.QueryRow(ctx, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND entry_type = $2`,
		tenant, lifecycle.EntryTenantDepartureMoved).Scan(&moves))
	assert.Equal(t, 2, moves, "each move left its evidence entry")
}

// TestDepartureEventsIgnoreACancellationDeliveredAfterALaterStatus delivers a cancellation and the reactivation that followed it
// in the wrong order to a tenant with no departure row. No window opens, and a cancellation later than both opens one (§19.6 rule 2).
func TestDepartureEventsIgnoreACancellationDeliveredAfterALaterStatus(t *testing.T) {
	ctx := context.Background()
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	store := pglc.NewStore(pool)
	events := svclc.NewDepartureEvents(store, pgevidence.NewLog())
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	deliver := func(tenant uuid.UUID, status string, changedAt time.Time) lifecycle.Departure {
		t.Helper()
		var row lifecycle.Departure
		require.NoError(t, tx.RunInTenantTx(ctx, tenant, func(ctx context.Context) error {
			if err := events.StateChanged(ctx, tenant, status, changedAt); err != nil {
				return err
			}
			var err error
			row, err = store.LockDeparture(ctx, tenant)
			return err
		}))
		return row
	}
	entries := func(tenant uuid.UUID) (n int) {
		t.Helper()
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND entry_type = $2`,
			tenant, lifecycle.EntryTenantDepartureMoved).Scan(&n))
		return n
	}
	for _, status := range []string{lifecycle.TenantActive, lifecycle.TenantTrial, "suspended"} {
		t.Run(status, func(t *testing.T) {
			tenant := uuid.New()
			row := deliver(tenant, status, at.Add(time.Hour))
			assert.Equal(t, lifecycle.DepartureClosed, row.State)
			assert.Nil(t, row.WindowOpenedAt)

			row = deliver(tenant, lifecycle.TenantCancelled, at)
			assert.Equal(t, lifecycle.DepartureClosed, row.State, "the cancellation is older than the status the tenant has")
			require.NotNil(t, row.LastStateChangedAt)
			assert.True(t, row.LastStateChangedAt.Equal(at.Add(time.Hour)))
			assert.Zero(t, entries(tenant), "no departure moved")

			row = deliver(tenant, lifecycle.TenantCancelled, at.Add(2*time.Hour))
			assert.Equal(t, lifecycle.DepartureWindowOpen, row.State)
			require.NotNil(t, row.WindowOpenedAt)
			assert.True(t, row.WindowOpenedAt.Equal(at.Add(2*time.Hour)))
			assert.Equal(t, 1, entries(tenant))
		})
	}
}

// TestEveryDepartureMoveIsATransitionOfTheTable walks every move the two state functions make and finds each one a row of
// state_transition, the table the enforce_move trigger checks (§19.6 states).
func TestEveryDepartureMoveIsATransitionOfTheTable(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	states := []string{"", lifecycle.DepartureWindowOpen, lifecycle.DepartureExportReady, lifecycle.DepartureClosed, lifecycle.DepartureDestroying, lifecycle.DepartureDestroyed}
	type move struct{ from, to string }
	var moves []move
	for _, current := range states {
		for _, status := range []string{lifecycle.TenantCancelled, lifecycle.TenantActive, lifecycle.TenantTrial, "suspended"} {
			if to, _, ok := lifecycle.NextState(current, status); ok {
				moves = append(moves, move{current, to})
			}
		}
		if to, ok := lifecycle.StateAfterPurge(current); ok {
			moves = append(moves, move{current, to})
		}
	}
	require.NotEmpty(t, moves)
	for _, m := range moves {
		from := m.from
		if from == "" {
			from = "(none)"
		}
		var listed bool
		require.NoError(t, db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM state_transition WHERE machine = 'tenant_departure' AND from_state = $1 AND to_state = $2)`,
			from, m.to).Scan(&listed))
		assert.True(t, listed, "%s to %s", from, m.to)
	}
}

func TestDepartureWorkListsDestructionsFirstThenTheLeastRecentlyAttempted(t *testing.T) {
	ctx := context.Background()
	store := pglc.NewStore(tenantPool(t, postgres.RolePurge))
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	times := portlc.DepartureTimes{ChangedAt: &at, WindowOpenedAt: &at}
	recent, older, never, destroying, idle := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, tenant := range []uuid.UUID{recent, older, never, destroying, idle} {
		require.NoError(t, store.InsertDeparture(ctx, tenant, lifecycle.DepartureWindowOpen, times))
	}
	for tenant, attempted := range map[uuid.UUID]string{recent: "2027-01-03", older: "2027-01-02"} {
		_, err := admin(t).Exec(ctx, `UPDATE tenant_departure SET last_attempt_at = $2::timestamptz WHERE departing_tenant_id = $1`, tenant, attempted)
		require.NoError(t, err)
	}
	move := func(tenant uuid.UUID, from, to string) {
		t.Helper()
		moved := portlc.DepartureTimes{ChangedAt: &at}
		if to == lifecycle.DepartureDestroying {
			moved.DestructionStartedAt = &at
		}
		ok, err := store.MoveDeparture(ctx, tenant, from, to, moved)
		require.NoError(t, err)
		require.True(t, ok)
	}
	move(destroying, lifecycle.DepartureWindowOpen, lifecycle.DepartureClosed)
	move(destroying, lifecycle.DepartureClosed, lifecycle.DepartureDestroying)
	// Closed with no export left: nothing to do for it.
	move(idle, lifecycle.DepartureWindowOpen, lifecycle.DepartureClosed)

	work, err := store.WithWork(ctx, 100000)
	require.NoError(t, err)

	own := map[uuid.UUID]bool{recent: true, older: true, never: true, destroying: true, idle: true}
	var got []uuid.UUID
	for _, w := range work {
		if own[w.TenantID] {
			got = append(got, w.TenantID)
		}
	}
	assert.Equal(t, []uuid.UUID{destroying, never, older, recent}, got)
}
