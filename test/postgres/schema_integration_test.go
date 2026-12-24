//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pgdomain "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

var unscoped = []string{"key_destruction", "state_transition", "tenant_departure"}

func TestMigrationsCreateTheVerifiedSchema(t *testing.T) {
	ctx := context.Background()
	conn := admin(t)

	// The service's tables, without the migration tracking tables and the
	// events library's outbox and inbox tables.
	var tables int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r','p') AND NOT c.relispartition
		  AND c.relname NOT LIKE '%migrations' AND c.relname NOT LIKE 'outbox%'
		  AND c.relname NOT LIKE 'inbox%' AND c.relname <> 'processed_events'`).Scan(&tables))
	assert.Equal(t, 51, tables, "the 48 tables of LLD §1.3, the two-person rule waiver table of §3.8, the bid cost item table and the handover link table")

	version, dirty, err := postgres.SchemaVersion(ctx, suite.adminDSN, migrations.FS)
	require.NoError(t, err)
	assert.False(t, dirty)
	assert.Equal(t, uint(migrationCount), version)

	for _, ext := range []string{"pgcrypto", "btree_gin"} {
		var ok bool
		require.NoError(t, conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = $1)`, ext).Scan(&ok))
		assert.True(t, ok, ext)
	}
}

func TestEveryTenantTableForcesRowLevelSecurity(t *testing.T) {
	ctx := context.Background()
	rows, err := admin(t).Query(ctx, `
		SELECT c.relname, c.relrowsecurity, c.relforcerowsecurity,
		       EXISTS (SELECT 1 FROM pg_policy p WHERE p.polrelid = c.oid AND p.polname = 'tenant_isolation')
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r','p') AND NOT c.relispartition
		  AND c.relname NOT LIKE 'outbox%' AND c.relname NOT LIKE 'inbox%' AND c.relname <> 'processed_events'
		  AND EXISTS (SELECT 1 FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped)`)
	require.NoError(t, err)
	defer rows.Close()
	var without []string
	scoped := 0
	for rows.Next() {
		var name string
		var rls, force, policy bool
		require.NoError(t, rows.Scan(&name, &rls, &force, &policy))
		if !rls {
			without = append(without, name)
			continue
		}
		scoped++
		assert.True(t, force, "%s must force row-level security", name)
		assert.True(t, policy, "%s must carry the tenant_isolation policy", name)
	}
	require.NoError(t, rows.Err())
	sort.Strings(without)
	assert.Equal(t, 48, scoped)
	assert.Subset(t, unscoped, without, "only the move and departure tables go without row-level security")
}

func TestRolesHaveTheirAttributes(t *testing.T) {
	ctx := context.Background()
	want := map[string]bool{postgres.RoleApp: false, postgres.RoleLoop: false, postgres.RoleSystem: true, postgres.RolePurge: true}
	for role, bypass := range want {
		var got, super bool
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT rolbypassrls, rolsuper FROM pg_roles WHERE rolname = $1`, role).Scan(&got, &super))
		assert.Equal(t, bypass, got, "%s BYPASSRLS", role)
		assert.False(t, super, "%s must not be a superuser", role)
	}
}

func TestSchemaGateReadsTheAppliedVersionAsEachServiceRole(t *testing.T) {
	supported := postgres.SchemaRange(migrations.Supported())
	require.Equal(t, uint(migrationCount), supported.Min, "the image's own migrations are the applied ones")
	tooNew := postgres.SchemaRange{Min: migrationCount + 1, Max: migrationCount + 2}
	for _, role := range []string{postgres.RoleApp, postgres.RoleLoop} {
		pool := tenantPool(t, role)
		assert.NoError(t, postgres.NewSchemaGate(pool, supported, nopLog{}).Ping(context.Background()), role)
		assert.ErrorIs(t, postgres.NewSchemaGate(pool, tooNew, nopLog{}).Ping(context.Background()), postgres.ErrSchemaOutsideRange, role)
	}
	err := tenantPool(t, postgres.RoleRelay).WithConn(context.Background(), func(ctx context.Context, conn *pgxpool.Conn) error {
		_, err := conn.Exec(ctx, `SELECT * FROM schema_version()`)
		return err
	})
	assert.Error(t, err, "a role the function is not granted to cannot read the version")
}

func tenantPool(t *testing.T, role string) *pgcommon.Pool {
	t.Helper()
	pool, err := pgcommon.NewPool(context.Background(), pgcommon.Config{
		DSN: roleDSN(role, "tender"), PoolName: "test", MaxConns: 2, GUCProvider: pgcommon.GUCSetFromContext, PGBouncerMode: true,
	})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func asTenant(tenant uuid.UUID) context.Context {
	return pgcommon.WithGUCSet(context.Background(), pgdomain.GUCSet{TenantID: tenant.String()})
}

func insertTender(ctx context.Context, pool *pgcommon.Pool, id, tenant uuid.UUID) error {
	return pgcommon.RunInTx(ctx, pool, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, id, tenant)
		return err
	})
}

func TestRowLevelSecurityIsolatesTenants(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	a, b := uuid.New(), uuid.New()
	id := uuid.New()
	require.NoError(t, insertTender(asTenant(a), pool, id, a))

	count := func(ctx context.Context) int {
		var n int
		require.NoError(t, pgcommon.RunInTx(ctx, pool, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM tender WHERE id = $1`, id).Scan(&n)
		}))
		return n
	}
	assert.Equal(t, 1, count(asTenant(a)))
	assert.Equal(t, 0, count(asTenant(b)), "another tenant sees no row")
	assert.Equal(t, 0, count(context.Background()), "a use with no identity sees no row (§17.1.2 rule 2)")

	err := insertTender(asTenant(b), pool, uuid.New(), a)
	require.ErrorContains(t, err, `new row violates row-level security policy for table "tender"`, "a row of another tenant is refused by the policy's check")
	assert.Equal(t, 1, count(asTenant(a)), "the refused insert left no row behind")
}

func TestMoveTableRefusesAnIllegalMove(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tenant, id := uuid.New(), uuid.New()
	ctx := asTenant(tenant)
	require.NoError(t, insertTender(ctx, pool, id, tenant))

	move := func(to string) error {
		return pgcommon.RunInTx(ctx, pool, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE tender SET state = $2::tender_state WHERE id = $1`, id, to)
			return err
		})
	}
	err := move("active")
	require.ErrorContains(t, err, "illegal Tender move received to active", "Received to Active has no row in the move table (LLD §2.1.1)")

	require.NoError(t, move("assessing"))

	var version int64
	require.NoError(t, pgcommon.RunInTx(ctx, pool, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT record_version FROM tender WHERE id = $1`, id).Scan(&version)
	}))
	assert.Equal(t, int64(2), version, "a change bumps the record version")
}

func TestClaimFunctionsRunOnlyAsTheLoopLogin(t *testing.T) {
	ctx := context.Background()
	var appCan, loopCan bool
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT
		has_function_privilege('tender_app', 'claim_risk_checks(int, interval)', 'EXECUTE'),
		has_function_privilege('tender_loop', 'claim_risk_checks(int, interval)', 'EXECUTE')`).Scan(&appCan, &loopCan))
	assert.False(t, appCan, "the application role holds no claim function (§3.2)")
	assert.True(t, loopCan)
}

func TestEvidenceLogRefusesUpdateAndDelete(t *testing.T) {
	ctx := context.Background()
	// tgtype bits: 8 = DELETE, 16 = UPDATE.
	var guarded bool
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_trigger tg JOIN pg_proc p ON p.oid = tg.tgfoid
		WHERE tg.tgrelid = 'evidence_log'::regclass AND p.proname = 'refuse_change'
		  AND (tg.tgtype & 8) <> 0 AND (tg.tgtype & 16) <> 0)`).Scan(&guarded))
	assert.True(t, guarded, "the database refuses update and delete on evidence_log (§17.4 rule 5)")
}

func TestEvidencePartitionsExistForTheComingMonths(t *testing.T) {
	ctx := context.Background()
	var n int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM pg_inherits WHERE inhparent = 'evidence_log'::regclass`).Scan(&n))
	assert.GreaterOrEqual(t, n, 5, "the default partition and the current and next three months")
}

func TestMigrationsRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := fmt.Sprintf("roundtrip_%d", time.Now().UnixNano())
	_, err := admin(t).Exec(ctx, "CREATE DATABASE "+db)
	require.NoError(t, err)
	dsn := fmt.Sprintf("postgres://postgres:postgres@%s:%s/%s?sslmode=disable", suite.host, suite.port, db)

	require.NoError(t, postgres.Migrate(ctx, dsn, migrations.FS, nopLog{}))
	require.NoError(t, postgres.Migrate(ctx, dsn, migrations.FS, nopLog{}), "a second run changes nothing")

	down, err := downRunner(dsn)
	require.NoError(t, err)
	require.NoError(t, down(ctx), "every down migration reverses its up migration")

	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	var left int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename IN ('tender','evidence_log','stage')`).Scan(&left))
	assert.Zero(t, left)

	require.NoError(t, postgres.Migrate(ctx, dsn, migrations.FS, nopLog{}), "the schema comes back after a full down")
}

// plainSchemaOwner creates a database owned by a migration role with only what the design gives it: it is no
// superuser and bypasses nothing. It may act as the system role, which owns the claim functions (LLD §3.2).
func plainSchemaOwner(t *testing.T) (ownerDSN, db string) {
	t.Helper()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	role, db := "migrate_"+suffix, "owned_"+suffix
	conn := admin(t)
	for _, stmt := range []string{
		"CREATE ROLE " + role + " LOGIN NOSUPERUSER NOCREATEROLE NOBYPASSRLS PASSWORD '" + rolePassword + "'",
		"GRANT " + postgres.RoleSystem + " TO " + role + " WITH INHERIT FALSE, SET TRUE",
		"CREATE DATABASE " + db + " OWNER " + role,
	} {
		_, err := conn.Exec(context.Background(), stmt)
		require.NoError(t, err)
	}
	return roleDSN(role, db), db
}

func superuser(t *testing.T, db string) *pgx.Conn {
	t.Helper()
	dsn := fmt.Sprintf("postgres://postgres:postgres@%s:%s/%s?sslmode=disable", suite.host, suite.port, db)
	conn, err := pgx.Connect(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func TestMigrationsApplyAsAPlainSchemaOwner(t *testing.T) {
	ctx := context.Background()
	dsn, db := plainSchemaOwner(t)
	require.NoError(t, postgres.Migrate(ctx, dsn, migrations.FS, nopLog{}))

	conn := superuser(t, db)
	var claims, otherOwner, wrongGrant int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*),
		count(*) FILTER (WHERE pg_get_userbyid(proowner) <> 'tender_system'),
		count(*) FILTER (WHERE NOT has_function_privilege('tender_loop', oid, 'EXECUTE')
		                    OR has_function_privilege('tender_app', oid, 'EXECUTE'))
		FROM pg_proc WHERE pronamespace = 'public'::regnamespace AND starts_with(proname, 'claim_')`).
		Scan(&claims, &otherOwner, &wrongGrant))
	assert.Positive(t, claims)
	assert.Zero(t, otherOwner, "the system role owns every claim function (§3.2)")
	assert.Zero(t, wrongGrant, "the loop login, and not the application, runs every claim function (§3.2)")
	var purgeClaims, systemCreates bool
	require.NoError(t, conn.QueryRow(ctx, `SELECT
		has_function_privilege('tender_purge', 'claim_privacy_requests(privacy_request_kind, int, interval)', 'EXECUTE'),
		has_schema_privilege('tender_system', 'public', 'CREATE')`).Scan(&purgeClaims, &systemCreates))
	assert.True(t, purgeClaims, "the erasure job claims under the retention purge role (§19.4 step 2)")
	assert.False(t, systemCreates, "the system role keeps no right to create in the schema")

	down, err := downRunner(dsn)
	require.NoError(t, err)
	require.NoError(t, down(ctx))
	require.NoError(t, postgres.Migrate(ctx, dsn, migrations.FS, nopLog{}), "the schema comes back after a full down")
}

// A migration role that is no superuser is subject to the forced row-level security of chain_head, and chain_append
// runs as it, so every job's append must carry the chain's tenant.
func TestAppendsUnderASchemaOwnerThatBypassesNothing(t *testing.T) {
	ctx := context.Background()
	dsn, db := plainSchemaOwner(t)
	require.NoError(t, postgres.Migrate(ctx, dsn, migrations.FS, nopLog{}))

	dir := t.TempDir()
	cfg := config.Database{StatementTimeout: 5 * time.Second, LockTimeout: 2 * time.Second, PGBouncerMode: true}
	open := func(role string, tenantScoped bool) *pgcommon.Pool {
		file := filepath.Join(dir, role)
		require.NoError(t, os.WriteFile(file, []byte(roleDSN(role, db)), 0o600))
		pool, err := postgres.Open(ctx, postgres.PoolSpec{
			Name: role, URLFile: config.SecretFile(file), MaxConns: 2, Role: role, TenantScoped: tenantScoped,
		}, cfg, nopLog{})
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		return pool
	}
	purge, loop, app := open(postgres.RolePurge, false), open(postgres.RoleLoop, true), open(postgres.RoleApp, true)

	tenant := uuid.New()
	log := pgevidence.NewLog()
	old := time.Date(2000, time.June, 1, 0, 0, 0, 0, time.UTC)
	// The purge role starts the chain and then meets the head another login advanced.
	for i, pool := range []*pgcommon.Pool{purge, loop, purge} {
		draft := gapDraft(tenant, tenant)
		draft.OccurredAt = old
		var seq int64
		require.NoError(t, postgres.NewTransactor(pool).RunInTenantTx(ctx, tenant, func(ctx context.Context) error {
			e, err := log.Append(ctx, draft)
			seq = e.Seq
			return err
		}), "append %d", i+1)
		assert.Equal(t, int64(i+1), seq)
	}

	// One transaction of the document purge appends to several tenants' chains and carries none of them (§7.2.9).
	other := uuid.New()
	require.NoError(t, postgres.NewTransactor(purge).RunInTx(ctx, func(ctx context.Context) error {
		for _, id := range []uuid.UUID{tenant, other} {
			draft := gapDraft(id, id)
			draft.OccurredAt = old
			if _, err := log.Append(ctx, draft); err != nil {
				return err
			}
		}
		tx, _ := postgres.TxFrom(ctx)
		var left string
		if err := tx.QueryRow(ctx, `SELECT coalesce(current_setting('app.tenant_id', true), '')`).Scan(&left); err != nil {
			return err
		}
		assert.Empty(t, left, "the append leaves the caller's tenant as it found it")
		return nil
	}))
	// The append gives a tenant-scoped caller no way into another tenant's chain.
	err := postgres.NewTransactor(app).RunInTenantTx(ctx, other, func(ctx context.Context) error {
		draft := gapDraft(tenant, tenant)
		draft.ChainKey = uuid.New()
		draft.OccurredAt = old
		_, err := log.Append(ctx, draft)
		return err
	})
	require.ErrorContains(t, err, "row-level security")

	// The other functions that run as the migration role.
	var partitions, inDefault int
	require.NoError(t, loop.WithConn(ctx, func(ctx context.Context, conn *pgxpool.Conn) error {
		return conn.QueryRow(ctx, `SELECT create_evidence_partitions(6), evidence_default_partition_rows()`).Scan(&partitions, &inDefault)
	}))
	assert.Positive(t, partitions)
	assert.Equal(t, 5, inDefault, "the count reads past row-level security")
	var version int64
	require.NoError(t, app.WithConn(ctx, func(ctx context.Context, conn *pgxpool.Conn) error {
		return conn.QueryRow(ctx, `SELECT version FROM schema_version()`).Scan(&version)
	}))
	assert.Positive(t, version)
}

func TestPoolsRefuseTheWrongRole(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	write := func(name, dsn string) config.SecretFile {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(dsn), 0o600))
		return config.SecretFile(p)
	}
	db := config.Database{StatementTimeout: 5 * time.Second, LockTimeout: 2 * time.Second}

	pool, err := postgres.Open(ctx, postgres.PoolSpec{Name: "app", URLFile: write("app", roleDSN(postgres.RoleApp, "tender")), MaxConns: 2, Role: postgres.RoleApp, TenantScoped: true}, db, nopLog{})
	require.NoError(t, err)
	require.NoError(t, pool.Ping(ctx))
	pool.Close()

	_, err = postgres.Open(ctx, postgres.PoolSpec{Name: "app", URLFile: write("loop", roleDSN(postgres.RoleLoop, "tender")), MaxConns: 2, Role: postgres.RoleApp, TenantScoped: true}, db, nopLog{})
	require.ErrorIs(t, err, postgres.ErrWrongRole)

	relay, err := postgres.Open(ctx, postgres.PoolSpec{Name: "relay", URLFile: write("relay", roleDSN(postgres.RoleRelay, "tender")), MaxConns: 2, Role: postgres.RoleRelay}, db, nopLog{})
	require.NoError(t, err)
	relay.Close()

	_, err = postgres.Open(ctx, postgres.PoolSpec{Name: "relay", URLFile: write("relay2", roleDSN(postgres.RoleApp, "tender")), MaxConns: 2, Role: postgres.RoleRelay}, db, nopLog{})
	require.ErrorIs(t, err, postgres.ErrWrongRole, "a relay that cannot bypass row-level security publishes nothing")
}

func privileges(t *testing.T, role, table string) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT
		concat_ws(',',
		  CASE WHEN has_table_privilege($1, $2, 'SELECT') THEN 'S' END,
		  CASE WHEN has_table_privilege($1, $2, 'INSERT') THEN 'I' END,
		  CASE WHEN has_table_privilege($1, $2, 'UPDATE') THEN 'U' END,
		  CASE WHEN has_table_privilege($1, $2, 'DELETE') THEN 'D' END)`, role, table).Scan(&s))
	return s
}

func TestRoleGrantsFollowTheTableClasses(t *testing.T) {
	type grant struct{ role, table, want, why string }
	cases := []grant{
		{postgres.RoleApp, "tender", "S,I,U,D", "DML on source tables (§3.2)"},
		{postgres.RoleApp, "state_transition", "S", "the move table is reference data the move triggers read"},
		{postgres.RoleApp, "tenant_departure", "S,I,U", "INSERT, SELECT and UPDATE on tenant_departure (§3.2)"},
		{postgres.RoleApp, "key_destruction", "", "no rights on key_destruction (§3.2)"},
		{postgres.RoleSystem, "key_destruction", "S", "the destruction reconciler reads the register and writes nothing (§15.2)"},
		{postgres.RoleSystem, "tender", "S", "the system role inserts and deletes nothing (§3.2)"},
		{postgres.RolePurge, "evidence_log", "S,I,U,D", "the purge role deletes under retention (§3.11)"},
		{postgres.RolePurge, "tenant_departure", "S,I,U", "departure rows outlive the tenant's deletion (§3.2)"},
		{postgres.RolePurge, "key_destruction", "S,I,U", "departure rows outlive the tenant's deletion (§3.2)"},
		{postgres.RolePurge, "state_transition", "S", "the move table is reference data"},
	}
	for _, table := range []string{"content_version", "counterparty_response", "evidence_log", "integrity_check", "review_outcome", "risk_profile", "submission_record"} {
		cases = append(cases, grant{postgres.RoleApp, table, "S,I", "INSERT and SELECT on log and immutable tables (§3.2)"})
	}
	for _, c := range cases {
		assert.Equal(t, c.want, privileges(t, c.role, c.table), "%s on %s: %s", c.role, c.table, c.why)
		if c.role == postgres.RoleApp {
			assert.Equal(t, c.want, privileges(t, postgres.RoleLoop, c.table), "the loop role holds the application role's rights on %s (§3.2)", c.table)
		}
	}
}

func TestEvidencePartitionsAreReachableOnlyThroughTheParent(t *testing.T) {
	ctx := context.Background()
	// A later run of partition_maintenance creates partitions after the migration.
	_, err := admin(t).Exec(ctx, `SELECT create_evidence_partitions(6)`)
	require.NoError(t, err)

	rows, err := admin(t).Query(ctx, `SELECT inhrelid::regclass::text FROM pg_inherits WHERE inhparent = 'evidence_log'::regclass`)
	require.NoError(t, err)
	parts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.NotEmpty(t, parts)
	for _, p := range parts {
		for _, role := range []string{postgres.RoleApp, postgres.RoleLoop, postgres.RoleSystem, postgres.RolePurge} {
			assert.Empty(t, privileges(t, role, p), "%s on partition %s: a partition bypasses the parent's row-level security", role, p)
		}
	}
}

func TestEvidencePartitionBoundsIgnoreTheSessionTimeZone(t *testing.T) {
	var settings []string
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT coalesce(proconfig, '{}') FROM pg_proc WHERE proname = 'create_evidence_partitions'`).Scan(&settings))
	assert.Contains(t, settings, "TimeZone=UTC", "month bounds are UTC whatever the caller's time zone (§3.2)")
}

func TestOneLivePackagePerKindAndEnvelope(t *testing.T) {
	var def string
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT pg_get_indexdef('submission_package_live_uq'::regclass)`).Scan(&def))
	assert.Contains(t, def, "(tenant_id, tender_id, kind, envelope) NULLS NOT DISTINCT")
	assert.Contains(t, def, "WHERE (state = 'assembling'::", "a package a record names stays assembled beside a later one (§3.6)")
}

func TestIndexesKeepTheirLLDShape(t *testing.T) {
	def := func(name string) string {
		var s string
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT pg_get_indexdef($1::regclass)`, name).Scan(&s))
		return s
	}
	assert.Contains(t, def("submission_package_due_idx"), "(next_attempt_at) WHERE",
		"a claim across tenants reads its index in due order, so the due column leads (§10.9)")
	assert.Contains(t, def("deliverable_tender_live_idx"), "INCLUDE (owning_department_id, contributing_department_ids) WHERE",
		"the covering columns and the predicate of §3.5 are kept")
	assert.Contains(t, def("document_purge_due_idx"), "(purge_due_at) WHERE",
		"the purge job reads versions across tenants in due order, so no tenant column leads (§3.5)")
	assert.Contains(t, def("generation_citation_expires_idx"), "(expires_at)",
		"the pruning job deletes expired rows across tenants, so no tenant column leads (§3.8)")
	assert.Contains(t, def("integrity_check_prune_idx"), "(finished_at) WHERE",
		"the pruning job reads old verifications across tenants (§15.2)")
	assert.Contains(t, def("evidence_log_entry_type_idx"), "(tenant_id, chain_key, entry_type)",
		"a lookup by entry type reads the entries of one type in a chain, not the whole chain")
	for index, shape := range map[string][]string{
		"document_version_scan_due_idx":       {"(scan_next_attempt_at NULLS FIRST, created_at) WHERE", "'pending'"},
		"document_version_content_hash_idx":   {"(tenant_id, content_hash)"},
		"document_version_byte_sweep_idx":     {"(sweep_next_attempt_at NULLS FIRST, created_at) WHERE", "bytes_removed_at IS NULL", "'unscannable'"},
		"document_version_encryption_due_idx": {"'clean'"},
		"document_tender_hash_uq":             {"'pending'", "'clean'", "staging_hash_mismatch"},
		"document_tenant_hash_uq":             {"'pending'", "'clean'", "staging_hash_mismatch"},
		"content_version_scan_due_idx":        {"(scan_next_attempt_at NULLS FIRST, created_at) WHERE", "scan_cleared_at IS NULL"},
		"content_version_encryption_due_idx":  {"(encryption_next_attempt_at NULLS FIRST, created_at) WHERE", "scan_cleared_at IS NOT NULL"},
		"content_version_content_hash_idx":    {"(tenant_id, content_hash)"},
		"content_version_byte_sweep_idx":      {"(sweep_next_attempt_at NULLS FIRST, created_at) WHERE", "bytes_removed_at IS NULL", "'unscannable'"},
		"content_version_object_idx":          {"(tenant_id, object_key)"},
		"scan_request_hash_idx":               {"(tenant_id, content_hash)"},
	} {
		got := def(index)
		for _, part := range shape {
			assert.Contains(t, got, part, "%s keeps its shape of §3.4 and §3.5", index)
		}
	}
}

// scanDocument inserts a pending document version whose object key is its own.
func scanDocument(t *testing.T, tenant, tender uuid.UUID, hash string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), insertScanDocument, id, tenant, tender, uuid.New(), "t/"+id.String(), hash)
	require.NoError(t, err)
	return id
}

const insertScanDocument = `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key, content_hash,
	size_bytes, media_type, received_at, document_role, role_source, role_confidence)
	VALUES ($1, $2, $3, $4, 1, $5, $6, 4, 'application/pdf', now(), 'unknown', 'claim', 0)`

const insertScanFile = `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash, author_subject_id,
	file_name, media_type, size_bytes, scan_state, created_at)
	VALUES ($1, $2, $3, $4, $5, 'h', $6, 'boq.xlsx', 'application/pdf', 4, 'pending', now() + make_interval(secs => $4::integer))`

// scanFile inserts a pending file version of the Section. A higher version number is a later version.
func scanFile(t *testing.T, tenant, section uuid.UUID, versionNo int, objectKey string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), insertScanFile, id, tenant, section, versionNo, objectKey, uuid.New())
	require.NoError(t, err)
	return id
}

const encryptedFile = `wrapped_data_key = 'k', data_key_version = 1, encrypted_at = now(), object_version_id = 'ov', bound_version_id = id`

func TestDocumentScanMoveTable(t *testing.T) {
	tenant, tender := uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
	a, b, c := scanDocument(t, tenant, tender, "a"), scanDocument(t, tenant, tender, "b"), scanDocument(t, tenant, tender, "c")
	move := func(table string, id uuid.UUID, name, set, refusedBy string) moveStep {
		return moveStep{name: table + " " + name, sql: "UPDATE " + table + " SET " + set + " WHERE id = $1", args: []any{id}, refusedBy: refusedBy}
	}
	doc := func(id uuid.UUID, name, set, refusedBy string) moveStep {
		return move("document_version", id, name, set, refusedBy)
	}
	insert := func(state string) moveStep {
		id := uuid.New()
		return moveStep{name: "document inserted " + state, sql: `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no,
			object_key, content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, scan_state, scan_completed_at)
			VALUES ($1, $2, $3, $4, 1, 'k', $5, 4, 'application/pdf', now(), 'unknown', 'claim', 0, $6::document_scan_state, now())`,
			args: []any{id, tenant, tender, uuid.New(), id.String(), state}}
	}
	refusedInsert := insert("infected")
	refusedInsert.refusedBy = "document_scan"
	const done = `, scan_completed_at = now()`
	walkMachine(t, []moveStep{
		insert("clean"),
		refusedInsert,
		doc(a, "pending to failed", `scan_state = 'failed'`+done, ""),
		doc(a, "failed to clean", `scan_state = 'clean'`, "document_scan"),
		doc(a, "failed to pending", `scan_state = 'pending', scan_completed_at = NULL`, ""),
		doc(a, "pending to clean", `scan_state = 'clean'`+done, ""),
		doc(a, "clean to pending", `scan_state = 'pending', scan_completed_at = NULL`, "document_scan"),
		doc(a, "clean to infected", `scan_state = 'infected'`, ""),
		doc(a, "infected to clean", `scan_state = 'clean'`, "document_scan"),
		doc(b, "pending to unscannable", `scan_state = 'unscannable'`+done, ""),
		doc(b, "unscannable to failed", `scan_state = 'failed'`, "document_scan"),
		doc(b, "unscannable to infected", `scan_state = 'infected'`, ""),
		doc(c, "pending to infected", `scan_state = 'infected'`+done, ""),
	})

	section, typed := reviewFixture(t, uuid.New(), uuid.New())
	owner := uuid.MustParse(schemaScalar(t, `SELECT tenant_id::text FROM section WHERE id = $1`, section))
	d, e := scanFile(t, owner, section, 2, "d"), scanFile(t, owner, section, 3, "e")
	file := func(id uuid.UUID, name, set, refusedBy string) moveStep {
		return move("content_version", id, name, set, refusedBy)
	}
	walkMachine(t, []moveStep{
		file(d, "pending to clean", `scan_state = 'clean', `+encryptedFile+done, ""),
		file(d, "clean to unscannable", `scan_state = 'unscannable'`, "document_scan"),
		file(d, "clean to infected", `scan_state = 'infected'`, ""),
		file(e, "pending to failed", `scan_state = 'failed'`+done, ""),
		file(e, "failed to infected", `scan_state = 'infected'`, ""),
		file(e, "infected to pending", `scan_state = 'pending', scan_completed_at = NULL`, "document_scan"),
	})
	assert.Equal(t, "true", schemaScalar(t, `SELECT (scan_state IS NULL)::text FROM content_version WHERE id = $1`, typed),
		"typed text carries no scan state (§3.5)")
}

func TestScanColumnsHoldTheirShape(t *testing.T) {
	tenant, tender := uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
	doc := scanDocument(t, tenant, tender, "shape")
	section, _ := reviewFixture(t, uuid.New(), uuid.New())
	owner := uuid.MustParse(schemaScalar(t, `SELECT tenant_id::text FROM section WHERE id = $1`, section))
	file := scanFile(t, owner, section, 2, "shape")
	refused := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		_, err := admin(t).Exec(context.Background(), sql, args...)
		require.ErrorContains(t, err, "violates check constraint", sql)
	}
	set := func(table, columns string) string { return "UPDATE " + table + " SET " + columns + " WHERE id = $1" }

	refused(t, set("document_version", `wrapped_data_key = 'k', data_key_version = 1, encrypted_at = now(), object_version_id = 'ov'`), doc)
	refused(t, set("document_version", `scan_completed_at = now()`), doc)
	refused(t, set("document_version", `scan_state = 'clean'`), doc)
	refused(t, set("document_version", `scan_threats = '{eicar}'`), doc)
	refused(t, set("document_version", `scan_state = 'infected', scan_completed_at = now(), scan_threats = array_fill('x'::text, ARRAY[21])`), doc)

	refused(t, set("content_version", `scan_state = 'clean', scan_completed_at = now()`), file)
	refused(t, set("content_version", `wrapped_data_key = 'k', data_key_version = 1, encrypted_at = now(), object_version_id = 'ov'`), file)
	refused(t, set("content_version", encryptedFile), file)
	refused(t, set("content_version", `scan_completed_at = now()`), file)

	insert := `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash, author_subject_id, %s)
		VALUES ($1, $2, $3, $4, 'k', 'h', $5, %s)`
	for i, c := range [][2]string{
		{"file_name, media_type, size_bytes", "'a', 'b', 4"},
		{"file_name, media_type, scan_state", "'a', 'b', 'pending'"},
		{"scan_state", "'pending'"},
		{"size_bytes", "4"},
	} {
		refused(t, fmt.Sprintf(insert, c[0], c[1]), uuid.New(), owner, section, 10+i, uuid.New())
	}

	refused(t, `INSERT INTO scan_request (tenant_id, request_id, target_kind, target_id, object_key, object_version_id, content_hash,
		attempt, requested_at, verdict) VALUES ($1, $2, 'document_version', $3, 'k', 'v', 'h', 1, now(), 'clean')`, tenant, uuid.New(), doc)
}

func TestABlockedVersionIsNoLiveOriginal(t *testing.T) {
	ctx := context.Background()
	tenant, tender := uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
	again := func() error {
		id := uuid.New()
		_, err := admin(t).Exec(ctx, insertScanDocument, id, tenant, tender, uuid.New(), "t/"+id.String(), "same")
		return err
	}
	first := scanDocument(t, tenant, tender, "same")
	require.ErrorContains(t, again(), "document_tender_hash_uq", "a pending version is a live original")
	_, err := admin(t).Exec(ctx, `UPDATE document_version SET scan_state = 'unscannable', scan_completed_at = now() WHERE id = $1`, first)
	require.NoError(t, err)
	require.NoError(t, again(), "a blocked version holds no usable bytes of that hash (§3.4)")
}

func TestContentVersionStaysImmutableOutsideItsFileColumns(t *testing.T) {
	ctx := context.Background()
	tenant := uuid.New()
	section, typed := reviewFixture(t, tenant, uuid.New())
	file := scanFile(t, tenant, section, 2, "guard")
	app := tenantPool(t, postgres.RoleApp)
	exec := func(sql string, args ...any) error {
		return pgcommon.RunInTx(asTenant(tenant), app, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql, args...)
			return err
		})
	}
	require.NoError(t, exec(`UPDATE content_version SET scan_attempts = 1, scan_request_id = $2 WHERE id = $1`, file, uuid.New()))
	require.NoError(t, exec(`UPDATE content_version SET scan_state = 'clean', scan_completed_at = now(), `+encryptedFile+` WHERE id = $1`, file))
	require.ErrorContains(t, exec(`UPDATE content_version SET content_hash = 'x' WHERE id = $1`, file), "permission denied")

	for name, sql := range map[string]string{
		"a fixed column":      `UPDATE content_version SET content_hash = 'x' WHERE id = $1`,
		"the object version":  `UPDATE content_version SET object_version_id = 'other' WHERE id = $1`,
		"the data key":        `UPDATE content_version SET wrapped_data_key = 'other' WHERE id = $1`,
		"the key version":     `UPDATE content_version SET data_key_version = 2 WHERE id = $1`,
		"the encryption time": `UPDATE content_version SET encrypted_at = now() + interval '1 second' WHERE id = $1`,
		"the bound version":   `UPDATE content_version SET bound_version_id = gen_random_uuid() WHERE id = $1`,
		"a delete":            `DELETE FROM content_version WHERE id = $1`,
	} {
		_, err := admin(t).Exec(ctx, sql, file)
		require.ErrorContains(t, err, "immutable table content_version", name)
	}
	_, err := admin(t).Exec(ctx, `UPDATE content_version SET scan_attempts = 1 WHERE id = $1`, typed)
	require.ErrorContains(t, err, "immutable table content_version", "typed text has no column that changes")
}

func TestScanRequestIsTenantScoped(t *testing.T) {
	ctx := context.Background()
	a, b := uuid.New(), uuid.New()
	pool := tenantPool(t, postgres.RoleApp)
	id := uuid.New()
	require.NoError(t, pgcommon.RunInTx(asTenant(a), pool, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO scan_request (tenant_id, request_id, target_kind, target_id, object_key, object_version_id,
			content_hash, attempt, requested_at) VALUES ($1, $2, 'document_version', $3, 'k', 'v', 'h', 1, now())`, a, id, uuid.New())
		return err
	}))
	for tenant, want := range map[uuid.UUID]int{a: 1, b: 0} {
		require.NoError(t, pgcommon.RunInTx(asTenant(tenant), pool, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
			var n int
			require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM scan_request WHERE request_id = $1`, id).Scan(&n))
			assert.Equal(t, want, n)
			return nil
		}))
	}
	var app string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT privilege_type FROM information_schema.role_table_grants
		WHERE grantee = 'tender_system' AND table_name = 'scan_request'`).Scan(&app))
	assert.Equal(t, "SELECT", app)
}

// claimedScans runs a claim function as the loop login and returns the rows of the tenant, as kind:id. A claim reads
// across tenants, so its limit is wide enough that rows other tests left behind cannot crowd these out.
func claimedScans(t *testing.T, loop *pgcommon.Pool, tenant uuid.UUID, call string) []string {
	t.Helper()
	var out []string
	require.NoError(t, pgcommon.RunInTx(context.Background(), loop, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
		out = nil
		rows, err := tx.Query(ctx, `SELECT target_kind::text || ':' || version_id::text FROM `+call+` WHERE tenant_id = $1`, tenant)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				return err
			}
			out = append(out, s)
		}
		return rows.Err()
	}))
	return out
}

func documentTarget(id uuid.UUID) string { return "document_version:" + id.String() }
func contentTarget(id uuid.UUID) string  { return "content_version:" + id.String() }

func TestScanClaimsReadAcrossTenants(t *testing.T) {
	ctx := context.Background()
	tenant := uuid.New()
	section, _ := reviewFixture(t, tenant, uuid.New())
	tender := uuid.MustParse(schemaScalar(t, `SELECT tender_id::text FROM section WHERE id = $1`, section))
	exec := func(sql string, args ...any) {
		_, err := admin(t).Exec(ctx, sql, args...)
		require.NoError(t, err, sql)
	}
	loop := tenantPool(t, postgres.RoleLoop)

	due := scanDocument(t, tenant, tender, "due")
	later := scanDocument(t, tenant, tender, "later")
	exec(`UPDATE document_version SET scan_next_attempt_at = now() + interval '1 day' WHERE id = $1`, later)
	quarantined := scanDocument(t, tenant, tender, "engine")
	exec(`UPDATE document_version SET scan_state = 'failed', scan_completed_at = now(), ingest_state = 'quarantined',
		quarantine_reason = 'engine_error' WHERE id = $1`, quarantined)
	blocked := scanDocument(t, tenant, tender, "blocked")
	exec(`UPDATE document_version SET scan_state = 'infected', scan_completed_at = now() WHERE id = $1`, blocked)
	unencrypted := scanDocument(t, tenant, tender, "clean")
	exec(`UPDATE document_version SET scan_state = 'clean', scan_completed_at = now() WHERE id = $1`, unencrypted)
	sealed := scanDocument(t, tenant, tender, "sealed")
	exec(`UPDATE document_version SET scan_state = 'clean', scan_completed_at = now(), wrapped_data_key = 'k', data_key_version = 1,
		encrypted_at = now(), object_version_id = 'ov' WHERE id = $1`, sealed)
	// A copy of the due version's object belongs to that version.
	exec(insertScanDocument, uuid.New(), tenant, tender, uuid.New(), "t/"+due.String(), "copy")

	first := scanFile(t, tenant, section, 2, "file")
	scanFile(t, tenant, section, 3, "file")
	cleared := scanFile(t, tenant, section, 4, "cleared")
	exec(`UPDATE content_version SET scan_cleared_at = now() WHERE id = $1`, cleared)
	clearedToo := scanFile(t, tenant, section, 5, "cleared")
	exec(`UPDATE content_version SET scan_cleared_at = now() WHERE id = $1`, clearedToo)
	gone := scanFile(t, tenant, section, 6, "gone")
	exec(`UPDATE content_version SET scan_state = 'unscannable', scan_completed_at = now() WHERE id = $1`, gone)

	claim := "claim_document_scans(100000, interval '1 hour')"
	got := claimedScans(t, loop, tenant, claim)
	assert.Contains(t, got, documentTarget(due))
	assert.Contains(t, got, contentTarget(first), "the earliest pending version of a stored file is the one scanned")
	assert.Len(t, got, 2, "due, own-object, uncleared versions only")
	assert.Empty(t, claimedScans(t, loop, tenant, claim), "a claimed row is leased")
	assert.Equal(t, "true", schemaScalar(t, `SELECT (scan_next_attempt_at > clock_timestamp())::text FROM content_version WHERE id = $1`, first))

	assert.ElementsMatch(t, []string{documentTarget(blocked), documentTarget(sealed), contentTarget(gone)},
		claimedScans(t, loop, tenant, "claim_swept_bytes(100000)"),
		"blocked or encrypted rows lose their plain bytes; an engine error keeps them for the rescan (§7.2.22)")
	exec(`UPDATE document_version SET bytes_removed_at = now() WHERE id = $1`, blocked)
	assert.NotContains(t, claimedScans(t, loop, tenant, "claim_swept_bytes(100000)"), documentTarget(blocked))

	encrypt := claimedScans(t, loop, tenant, "claim_document_encryptions(100000, interval '1 hour')")
	assert.ElementsMatch(t, []string{documentTarget(unencrypted), contentTarget(cleared)}, encrypt,
		"a clean document version and the earliest cleared file of each stored object")

	var appCan bool
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT has_function_privilege('tender_app', 'claim_document_scans(int, interval)', 'EXECUTE')
		OR has_function_privilege('tender_app', 'claim_swept_bytes(int)', 'EXECUTE')`).Scan(&appCan))
	assert.False(t, appCan, "the application role holds no claim function (§3.2)")
}

func TestSweepClaimIsLeased(t *testing.T) {
	ctx := context.Background()
	tenant := uuid.New()
	section, _ := reviewFixture(t, tenant, uuid.New())
	tender := uuid.MustParse(schemaScalar(t, `SELECT tender_id::text FROM section WHERE id = $1`, section))
	loop := tenantPool(t, postgres.RoleLoop)
	doc := scanDocument(t, tenant, tender, "swept")
	file := scanFile(t, tenant, section, 2, "swept")
	for _, table := range []string{"document_version", "content_version"} {
		_, err := admin(t).Exec(ctx, "UPDATE "+table+" SET scan_state = 'unscannable', scan_completed_at = now() WHERE tenant_id = $1 AND scan_state = 'pending'", tenant)
		require.NoError(t, err)
	}
	both := []string{documentTarget(doc), contentTarget(file)}

	assert.ElementsMatch(t, both, claimedScans(t, loop, tenant, "claim_swept_bytes(100000)"))
	assert.Empty(t, claimedScans(t, loop, tenant, "claim_swept_bytes(100000)"), "a claimed row is leased")
	for table, id := range map[string]uuid.UUID{"document_version": doc, "content_version": file} {
		assert.Equal(t, "true", schemaScalar(t, `SELECT (sweep_next_attempt_at > clock_timestamp() + interval '14 minutes'
			AND sweep_next_attempt_at <= clock_timestamp() + interval '15 minutes')::text FROM `+table+` WHERE id = $1`, id), table)
		_, err := admin(t).Exec(ctx, "UPDATE "+table+" SET sweep_next_attempt_at = now() WHERE id = $1", id)
		require.NoError(t, err)
	}
	assert.ElementsMatch(t, both, claimedScans(t, loop, tenant, "claim_swept_bytes(100000)"), "a lease that passed is claimed again")
}

func TestDocumentVersionBytesNeverChange(t *testing.T) {
	ctx := context.Background()
	tenant, tender := uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
	doc := scanDocument(t, tenant, tender, "fixed")
	exec := func(set string) error {
		_, err := admin(t).Exec(ctx, "UPDATE document_version SET "+set+" WHERE id = $1", doc)
		return err
	}
	for _, set := range []string{
		`object_key = 'other'`, `content_hash = 'other'`, `size_bytes = 5`, `media_type = 'text/plain'`,
		`document_id = gen_random_uuid()`, `version_no = 2`, `received_at = received_at + interval '1 second'`,
	} {
		require.ErrorContains(t, exec(set), "a document version never changes its bytes", set)
	}
	require.NoError(t, exec(`scan_state = 'clean', scan_completed_at = now()`))
	require.NoError(t, exec(`wrapped_data_key = 'k', data_key_version = 1, encrypted_at = now(), object_version_id = 'ov'`))
	for _, set := range []string{
		`object_version_id = 'other'`, `wrapped_data_key = 'other'`, `data_key_version = 2`, `encrypted_at = encrypted_at + interval '1 second'`,
	} {
		require.ErrorContains(t, exec(set), "a document version never changes its bytes", set)
	}
}

// LLD §3.4: duplicate_of_id is set from null only by a restore, a scan retry or the filing of a held version.
func TestDuplicateOfChangesOnlyInTheThreeMovesThatSetIt(t *testing.T) {
	ctx := context.Background()
	tenant, tender := uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
	original, other := scanDocument(t, tenant, tender, "original"), scanDocument(t, tenant, tender, "other")
	exec := func(doc uuid.UUID, set string, args ...any) error {
		_, err := admin(t).Exec(ctx, "UPDATE document_version SET "+set+" WHERE id = $1", append([]any{doc}, args...)...)
		return err
	}
	link := func(doc uuid.UUID, set string) error { return exec(doc, set+"duplicate_of_id = $2", original) }
	const refused = "duplicate_of_id is set only by"

	plain := scanDocument(t, tenant, tender, "plain")
	require.ErrorContains(t, link(plain, ""), refused, "no other move sets it")

	deleted := scanDocument(t, tenant, tender, "restored")
	require.NoError(t, exec(deleted, `deleted_at = now(), deleted_reason = 'person', purge_due_at = now() + interval '1 day'`))
	require.ErrorContains(t, link(deleted, ""), refused, "a deleted version that stays deleted")
	require.NoError(t, link(deleted, "deleted_at = NULL, deleted_reason = NULL, purge_due_at = NULL, "), "a restore")
	require.ErrorContains(t, exec(deleted, "duplicate_of_id = $2", other), refused, "a set value never changes")
	require.ErrorContains(t, exec(deleted, "duplicate_of_id = NULL"), refused)

	retried := scanDocument(t, tenant, tender, "retried")
	require.NoError(t, exec(retried, `scan_state = 'failed', scan_completed_at = now()`))
	require.NoError(t, link(retried, "scan_state = 'pending', scan_completed_at = NULL, "), "a scan retry")

	handover, held := uuid.New(), uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected,
		sender_check, mail_kind, mail_kind_source, unreadable)
		VALUES ($1, $2, $3, now(), now() + interval '1 day', 'p', 'passed', 'unsure', 'none', false)`, handover, tenant, "m-"+handover.String())
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key,
		content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, source)
		VALUES ($1, $2, $3, $1, 1, $4, 'held', 1, 'application/pdf', now(), 'unknown', 'claim', 0, 'mail_attachment')`, held, tenant, handover, "h/"+held.String())
	require.NoError(t, err)
	require.NoError(t, exec(held, "tender_id = $2, duplicate_of_id = $3", tender, original), "the filing of a held version")
}

func TestHandoverLinksAndVersionSources(t *testing.T) {
	ctx := context.Background()
	tenant, handover, person := uuid.New(), uuid.New(), uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected,
		sender_check, mail_kind, mail_kind_source, unreadable)
		VALUES ($1, $2, $3, now(), now() + interval '1 day', 'p', 'passed', 'unsure', 'none', false)`, handover, tenant, "m-"+handover.String())
	require.NoError(t, err)
	link := func(no int, state string, reason, by any) error {
		_, err := admin(t).Exec(ctx, `INSERT INTO handover_file_link (tenant_id, handover_id, link_no, state, reason, state_changed_at,
			state_changed_by_subject_id) VALUES ($1, $2, $3, $4, $5, now(), $6)`, tenant, handover, no, state, reason, by)
		return err
	}
	require.NoError(t, link(1, "fetched", nil, nil))
	require.NoError(t, link(2, "needs_download", "folder", nil))
	require.Error(t, link(3, "fetched", "folder", nil), "a fetched link has no reason")
	require.Error(t, link(3, "needs_download", nil, nil), "a link left out has a reason")
	require.Error(t, link(3, "uploaded", "folder", nil), "a link never starts uploaded")
	require.Error(t, link(101, "fetched", nil, nil))
	require.Error(t, link(1, "fetched", nil, nil), "one row per link number")

	move := func(no int, state string, by any) error {
		_, err := admin(t).Exec(ctx, `UPDATE handover_file_link SET state = $3, state_changed_by_subject_id = $4
			WHERE handover_id = $1 AND link_no = $2`, handover, no, state, by)
		return err
	}
	require.Error(t, move(1, "needs_download", person), "a fetched link does not move")
	require.Error(t, move(2, "not_needed", nil), "a person marks a link")
	require.NoError(t, move(2, "not_needed", person))
	require.Error(t, move(2, "uploaded", person))
	require.NoError(t, move(2, "needs_download", person))
	require.NoError(t, move(2, "uploaded", person))
	require.Error(t, move(2, "needs_download", person), "an upload is final")

	version := func(source string, handoverID, linkNo, uploader any) error {
		id := uuid.New()
		_, err := admin(t).Exec(ctx, `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key,
			content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, source, mail_link_no, uploaded_by_subject_id)
			VALUES ($1, $2, $3, $1, 1, $4, $4, 1, 'application/pdf', now(), 'unknown', 'claim', 0, $5, $6, $7)`,
			id, tenant, handoverID, "v/"+id.String(), source, linkNo, uploader)
		return err
	}
	require.NoError(t, version("mail_attachment", handover, nil, nil))
	require.NoError(t, version("mail_link", handover, 1, nil))
	require.NoError(t, version("mail_link", handover, 2, person))
	require.Error(t, version("upload", handover, nil, nil), "a handover's file came by mail")
	require.Error(t, version("mail_link", handover, nil, nil), "a linked file names its link")
	require.Error(t, version("mail_link", handover, 9, nil), "the link exists")
	require.Error(t, version("mail_attachment", handover, 1, nil))
	require.Error(t, version("mail_attachment", handover, nil, person))
}

func TestScanClaimSkipsADepartingTenant(t *testing.T) {
	tenant, tender := uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
	scanDocument(t, tenant, tender, "departing")
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_departure (departing_tenant_id, state, destruction_started_at)
		VALUES ($1, 'destroying', now())`, tenant)
	require.NoError(t, err)
	assert.Empty(t, claimedScans(t, tenantPool(t, postgres.RoleLoop), tenant, "claim_document_scans(100000, interval '1 hour')"))
}

func TestArtifactKeepsOnlyIndexesAQueryReads(t *testing.T) {
	var present bool
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT to_regclass('artifact_deliverable_sealed_idx') IS NOT NULL`).Scan(&present))
	assert.False(t, present, "no query reads the sealed artifacts of a Deliverable by seal time")
}

func TestTenderInsertIsAMoveFromNone(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tenant := uuid.New()
	err := pgcommon.RunInTx(asTenant(tenant), pool, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at, state) VALUES ($1, $2, 'Bridge works', now(), 'won')`, uuid.New(), tenant)
		return err
	})
	require.ErrorContains(t, err, "illegal Tender move", "a Tender starts in Received: the only move from (none) (§2.1.1)")
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM tender WHERE tenant_id = $1`, tenant).Scan(&n))
	assert.Equal(t, 0, n, "the refused insert left no row behind")
}

// reviewFixture inserts a Tender, a Stage, a Deliverable and an In review Section declaring tiers 1 and 2
// whose one content version is authored by author.
func reviewFixture(t *testing.T, tenant, author uuid.UUID) (section, version uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	tender := uuid.New()
	_, err := admin(t).Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, tender, tenant)
	require.NoError(t, err)
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	deliverable := uuid.New()
	section, version = uuid.New(), uuid.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version, eligibility,
			owning_department_id, prepare_node_key, review_node_key) VALUES ($1, $2, $3, $4, 'offer', 'Offer', 'v1', 'generatable', $5, 'p', 'r')`,
			[]any{deliverable, tenant, tender, stage, uuid.New()}},
		{`INSERT INTO section (id, tenant_id, deliverable_id, tender_id, position, title, skeleton_entry_key, section_type, tiers)
			VALUES ($1, $2, $3, $4, 1, 'Scope', 'scope', 'descriptive', '{1,2}')`, []any{section, tenant, deliverable, tender}},
		{`INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash, author_subject_id)
			VALUES ($1, $2, $3, 1, 'k', 'h', $4)`, []any{version, tenant, section, author}},
		{`UPDATE section SET state = 'drafting', tier_reached = 1, current_content_version_id = $2 WHERE id = $1`, []any{section, version}},
		{`UPDATE section SET state = 'in_review' WHERE id = $1`, []any{section}},
	} {
		_, err := admin(t).Exec(ctx, q.sql, q.args...)
		require.NoError(t, err, q.sql)
	}
	return section, version
}

func TestTwoPersonRuleRefusesAnOutcomeByTheAuthor(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tenant, author := uuid.New(), uuid.New()
	ctx := asTenant(tenant)
	section, version := reviewFixture(t, tenant, author)
	outcome := func(actor uuid.UUID) error {
		return pgcommon.RunInTx(ctx, pool, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO review_outcome (id, tenant_id, section_id, content_version_id, tier, approved, actor_subject_id)
				VALUES ($1, $2, $3, $4, 2, true, $5)`, uuid.New(), tenant, section, version, actor)
			return err
		})
	}

	err := outcome(author)
	require.ErrorContains(t, err, "ERROR: two-person rule", "the author of a content version may not act at a later tier (§7.3.24 rule 4)")

	waiver := uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO two_person_rule_waiver (id, tenant_id, switched_off_at, switched_off_by, protected)
		VALUES ($1, $2, now(), $3, 'p')`, waiver, tenant, author)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, two_person_rule, two_person_rule_waiver_id)
		VALUES ($1, false, $2)`, tenant, waiver)
	require.NoError(t, err)
	require.NoError(t, outcome(author), "with the rule off one person may act at several tiers (§7.3.24 rule 5)")
}

func TestComputedMachinesRefuseIllegalMoves(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tenant, author := uuid.New(), uuid.New()
	ctx := asTenant(tenant)
	section, version := reviewFixture(t, tenant, author)
	exec := func(sql string, args ...any) error {
		return pgcommon.RunInTx(ctx, pool, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql, args...)
			return err
		})
	}
	refused := func(t *testing.T, err error) {
		t.Helper()
		require.ErrorContains(t, err, "illegal ")
	}

	t.Run("comment", func(t *testing.T) {
		id := uuid.New()
		refused(t, exec(`INSERT INTO comment (id, tenant_id, section_id, content_version_id, author_subject_id, protected, resolved_by_subject_id, resolved_at)
			VALUES ($1, $2, $3, $4, $5, 'p', $5, now())`, id, tenant, section, version, author))
		require.NoError(t, exec(`INSERT INTO comment (id, tenant_id, section_id, content_version_id, author_subject_id, protected)
			VALUES ($1, $2, $3, $4, $5, 'p')`, id, tenant, section, version, author))
		require.NoError(t, exec(`UPDATE comment SET resolved_by_subject_id = $2, resolved_at = now() WHERE id = $1`, id, author))
		require.NoError(t, exec(`UPDATE comment SET resolved_by_subject_id = NULL, resolved_at = NULL WHERE id = $1`, id))
	})

	t.Run("automation run", func(t *testing.T) {
		var deliverable uuid.UUID
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT deliverable_id FROM section WHERE id = $1`, section).Scan(&deliverable))
		id := uuid.New()
		generation := "g-" + id.String()
		refused(t, exec(`INSERT INTO automation_run (id, tenant_id, deliverable_id, generation_id, artefact_id, started_by_subject_id,
			starter_tenant_roles, starter_departments, plan, residency_mode, principal_id, recipients, auto_release_outline)
			VALUES ($1, $2, $3, $5, 'a', $4, '{}', '{}', 'p', 'r', $4, '[]', false)`, id, tenant, deliverable, author, generation))
		require.NoError(t, exec(`INSERT INTO automation_run (id, tenant_id, deliverable_id, started_by_subject_id,
			starter_tenant_roles, starter_departments, plan, residency_mode, principal_id, recipients, auto_release_outline)
			VALUES ($1, $2, $3, $4, '{}', '{}', 'p', 'r', $4, '[]', false)`, id, tenant, deliverable, author))
		require.NoError(t, exec(`UPDATE automation_run SET generation_id = $2, artefact_id = 'a' WHERE id = $1`, id, generation))
		refused(t, exec(`UPDATE automation_run SET generation_id = NULL, artefact_id = NULL WHERE id = $1`, id))
	})

	t.Run("addendum assessment", func(t *testing.T) {
		var tender uuid.UUID
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT tender_id FROM section WHERE id = $1`, section).Scan(&tender))
		id := uuid.New()
		require.NoError(t, exec(`INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key, content_hash,
			size_bytes, media_type, received_at, document_role, role_source, role_confidence, addendum_reasons)
			VALUES ($1, $2, $3, $4, 1, 'k', 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0, '{deadline_moved}')`,
			id, tenant, tender, uuid.New()))
		require.NoError(t, exec(`UPDATE document_version SET addendum_material = false, addendum_decided_at = now(),
			addendum_decided_by_subject_id = $2 WHERE id = $1`, id, author))
		refused(t, exec(`UPDATE document_version SET addendum_material = true WHERE id = $1`, id))
	})
}

// moveStep is one statement of a machine's walk. refusedBy names the machine whose move table must refuse it; an empty
// refusedBy means the move is legal.
type moveStep struct {
	name      string
	sql       string
	args      []any
	refusedBy string
}

// walkMachine runs the steps in order on one connection. A refusal is a check violation that names the machine, which
// tells the move trigger apart from a CHECK constraint.
func walkMachine(t *testing.T, steps []moveStep) {
	t.Helper()
	conn := admin(t)
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			_, err := conn.Exec(context.Background(), s.sql, s.args...)
			if s.refusedBy == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "machine "+s.refusedBy, "the move is refused")
		})
	}
}

func TestDocumentLifecycleMoveTable(t *testing.T) {
	tenant, tender, id := uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
	walkMachine(t, []moveStep{
		{name: "insert as live", sql: `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key, content_hash,
			size_bytes, media_type, received_at, document_role, role_source, role_confidence)
			VALUES ($1, $2, $3, $4, 1, 'k', 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0)`, args: []any{id, tenant, tender, uuid.New()}},
		{name: "live to deleted", sql: `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person',
			purge_due_at = now() + interval '1 day' WHERE id = $1`, args: []any{id}},
		{name: "deleted to live", sql: `UPDATE document_version SET deleted_at = NULL, deleted_reason = NULL, purge_due_at = NULL WHERE id = $1`, args: []any{id}},
		{name: "live to deleted again", sql: `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person',
			purge_due_at = now() + interval '1 day' WHERE id = $1`, args: []any{id}},
		{name: "deleted to purged", sql: `UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, args: []any{id}},
		{name: "purged to deleted", sql: `UPDATE document_version SET purged_at = NULL WHERE id = $1`, args: []any{id}, refusedBy: "document_lifecycle"},
	})
	assert.Equal(t, "true", schemaScalar(t, `SELECT (purged_at IS NOT NULL)::text FROM document_version WHERE id = $1`, id), "the refused move left the version purged")
}

// schemaScalar reads one value of one row, as text, through the admin connection.
func schemaScalar(t *testing.T, query string, args ...any) string {
	t.Helper()
	var out string
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&out))
	return out
}

func TestClassificationSourceMoveTable(t *testing.T) {
	tenant, tender, moved, claimed := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
	insert := func(source string) string {
		return `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key, content_hash,
			size_bytes, media_type, received_at, document_role, role_source, role_confidence)
			VALUES ($1, $2, $3, $4, 1, 'k', '` + source + `', 4, 'application/pdf', now(), 'unknown', '` + source + `', 0)`
	}
	walkMachine(t, []moveStep{
		{name: "moved version keeps a proposal", sql: insert("proposal"), args: []any{moved, tenant, tender, uuid.New()}},
		{name: "proposal to person", sql: `UPDATE document_version SET role_source = 'person' WHERE id = $1`, args: []any{moved}},
		{name: "person to proposal", sql: `UPDATE document_version SET role_source = 'proposal' WHERE id = $1`, args: []any{moved},
			refusedBy: "classification_source"},
		{name: "insert as claim", sql: insert("claim"), args: []any{claimed, tenant, tender, uuid.New()}},
		{name: "claim to proposal", sql: `UPDATE document_version SET role_source = 'proposal' WHERE id = $1`, args: []any{claimed}},
	})
	assert.Equal(t, "person", schemaScalar(t, `SELECT role_source FROM document_version WHERE id = $1`, moved), "the refused move left the person's classification")
	assert.Equal(t, "proposal", schemaScalar(t, `SELECT role_source FROM document_version WHERE id = $1`, claimed))
}

func TestTenderRestrictionMoveTable(t *testing.T) {
	tenant, id := uuid.New(), uuid.New()
	walkMachine(t, []moveStep{
		{name: "insert as restricted", sql: `INSERT INTO tender (id, tenant_id, title, received_at, restricted) VALUES ($1, $2, 'Bridge works', now(), true)`,
			args: []any{uuid.New(), tenant}, refusedBy: "tender_restriction"},
		{name: "insert as unrestricted", sql: `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, args: []any{id, tenant}},
		{name: "unrestricted to restricted", sql: `UPDATE tender SET restricted = true WHERE id = $1`, args: []any{id}},
	})
}

func TestTerminalFailureMoveTable(t *testing.T) {
	tenant, id := uuid.New(), uuid.New()
	walkMachine(t, []moveStep{
		{name: "insert as open", sql: `INSERT INTO terminal_failure (id, tenant_id, operation, inputs, attempts, error_code, last_attempt_at)
			VALUES ($1, $2, 'stage_start', '{}', 1, 'X', now())`, args: []any{id, tenant}},
		{name: "open to replayed", sql: `UPDATE terminal_failure SET resolved_at = now(), resolution = 'replayed', resolved_by_subject_id = $2 WHERE id = $1`,
			args: []any{id, uuid.New()}},
		{name: "replayed to dismissed", sql: `UPDATE terminal_failure SET resolution = 'dismissed' WHERE id = $1`, args: []any{id}, refusedBy: "terminal_failure"},
		{name: "replayed to open", sql: `UPDATE terminal_failure SET resolved_at = NULL, resolution = NULL, resolved_by_subject_id = NULL WHERE id = $1`,
			args: []any{id}, refusedBy: "terminal_failure"},
	})
}

func TestComplianceItemMoveTable(t *testing.T) {
	tenant, tender, id := uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
	walkMachine(t, []moveStep{
		{name: "insert as withdrawn", sql: `INSERT INTO compliance_item (id, tenant_id, tender_id, statement, recorded_by_subject_id, protected,
			withdrawn_at, withdrawn_by_subject_id) VALUES ($1, $2, $3, 'complies', $4, 'p', now(), $4)`,
			args: []any{uuid.New(), tenant, tender, uuid.New()}, refusedBy: "compliance_item"},
		{name: "insert as active", sql: `INSERT INTO compliance_item (id, tenant_id, tender_id, statement, recorded_by_subject_id, protected)
			VALUES ($1, $2, $3, 'complies', $4, 'p')`, args: []any{id, tenant, tender, uuid.New()}},
		{name: "active to withdrawn", sql: `UPDATE compliance_item SET withdrawn_at = now(), withdrawn_by_subject_id = $2 WHERE id = $1`, args: []any{id, uuid.New()}},
		{name: "withdrawn to active", sql: `UPDATE compliance_item SET withdrawn_at = NULL, withdrawn_by_subject_id = NULL WHERE id = $1`, args: []any{id}},
	})
	assert.Equal(t, "false", schemaScalar(t, `SELECT (withdrawn_at IS NOT NULL)::text FROM compliance_item WHERE id = $1`, id), "the item ends active")
}

func TestDecisionApprovalMoveTable(t *testing.T) {
	tenant, tender, decision, slot := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
	approver := uuid.New()
	walkMachine(t, []moveStep{
		{name: "insert the decision with its open slot", sql: `WITH d AS (INSERT INTO decision_record (id, tenant_id, tender_id, kind, outcome, state, accountable_subject_id, taken_at,
			auth_time, inputs, rationale_hash, protected)
			VALUES ($1, $2, $3, 'reject', 'reject', 'awaiting_approval', $4, now(), now(), '{}', 'h', 'p') RETURNING id)
			INSERT INTO decision_approval (id, tenant_id, decision_id, approver_role) SELECT $5, $2, id, 'tender_admin' FROM d`,
			args: []any{decision, tenant, tender, approver, slot}},
		{name: "insert a filled slot", sql: `INSERT INTO decision_approval (id, tenant_id, decision_id, approver_role, approved_by_subject_id, approved_at, auth_time)
			VALUES ($1, $2, $3, 'tender_admin', $4, now(), now())`, args: []any{uuid.New(), tenant, decision, approver}, refusedBy: "decision_approval"},
		{name: "open to filled", sql: `UPDATE decision_approval SET approved_by_subject_id = $2, approved_at = now(), auth_time = now() WHERE id = $1`, args: []any{slot, approver}},
		{name: "filled to open", sql: `UPDATE decision_approval SET approved_by_subject_id = NULL, approved_at = NULL, auth_time = NULL WHERE id = $1`,
			args: []any{slot}, refusedBy: "decision_approval"},
	})
	assert.Equal(t, approver.String(), schemaScalar(t, `SELECT approved_by_subject_id::text FROM decision_approval WHERE id = $1`, slot), "the refused move left the slot filled")
}

// approvalFixture is a Tender with one decision in the state, holding one open slot, and the slot's id.
func approvalFixture(t *testing.T, state string) (tenant, tender, decision, slot uuid.UUID) {
	t.Helper()
	tenant, tender, decision, slot = uuid.New(), uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
	extra := ""
	switch state {
	case "sealed":
		extra = `, canonical_hash = 'c', seal = '\x01', seal_key_version = 1, sealed_at = now()`
	case "cancelled":
		extra = `, cancelled_at = now(), cancel_reason = 'tender_closed'`
	}
	// A decision awaits approval only with a slot at commit, so the decision and its slot go in together, then it moves on.
	_, err := admin(t).Exec(context.Background(), `WITH d AS (INSERT INTO decision_record (id, tenant_id, tender_id, kind, outcome, state, accountable_subject_id, taken_at,
		auth_time, inputs, rationale_hash, protected)
		VALUES ($1, $2, $3, 'reject', 'reject', 'awaiting_approval', $4, now(), now(), '{}', 'h', 'p') RETURNING id)
		INSERT INTO decision_approval (id, tenant_id, decision_id, approver_role) SELECT $5, $2, id, 'tender_admin' FROM d`,
		decision, tenant, tender, uuid.New(), slot)
	require.NoError(t, err)
	if extra != "" {
		_, err = admin(t).Exec(context.Background(), `UPDATE decision_record SET state = $2::decision_state`+extra+` WHERE id = $1`, decision, state)
		require.NoError(t, err)
	}
	return tenant, tender, decision, slot
}

func fillSlot(t *testing.T, slot uuid.UUID) error {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE decision_approval SET approved_by_subject_id = $2, approved_at = now(), auth_time = now() WHERE id = $1`, slot, uuid.New())
	return err
}

func TestDecisionApprovalSlotFreezesOnceFilled(t *testing.T) {
	_, _, _, slot := approvalFixture(t, "awaiting_approval")
	require.NoError(t, fillSlot(t, slot), "an open slot of a decision awaiting approval fills")
	before := schemaScalar(t, `SELECT to_jsonb(a)::text FROM decision_approval a WHERE id = $1`, slot)

	changes := map[string]string{
		"the approver":      `approved_by_subject_id = gen_random_uuid()`,
		"the approval time": `approved_at = approved_at + interval '1 minute'`,
		"the auth time":     `auth_time = auth_time + interval '1 minute'`,
		"the warnings":      `warnings = ARRAY['approver_is_decider']`,
		"the role":          `approver_role = 'tender_member'`,
		"the decision":      `decision_id = gen_random_uuid()`,
		"the tenant":        `tenant_id = gen_random_uuid()`,
		"the slot id":       `id = gen_random_uuid()`,
	}
	for name, set := range changes {
		t.Run("a change of "+name+" is refused", func(t *testing.T) {
			_, err := admin(t).Exec(context.Background(), `UPDATE decision_approval SET `+set+` WHERE id = $1`, slot)
			require.ErrorContains(t, err, "filled approval slot", "the trigger refuses it")
		})
	}
	t.Run("a delete is refused", func(t *testing.T) {
		_, err := admin(t).Exec(context.Background(), `DELETE FROM decision_approval WHERE id = $1`, slot)
		require.ErrorContains(t, err, "filled approval slot")
	})
	t.Run("an update that changes nothing is allowed", func(t *testing.T) {
		_, err := admin(t).Exec(context.Background(), `UPDATE decision_approval SET warnings = warnings WHERE id = $1`, slot)
		require.NoError(t, err)
	})
	assert.Equal(t, before, schemaScalar(t, `SELECT to_jsonb(a)::text FROM decision_approval a WHERE id = $1`, slot), "the slot is as it was filled")
}

func TestDecisionApprovalSlotFillsOnlyWhileTheDecisionAwaitsApproval(t *testing.T) {
	for _, state := range []string{"sealed", "cancelled"} {
		t.Run(state, func(t *testing.T) {
			_, _, _, slot := approvalFixture(t, state)
			require.ErrorContains(t, fillSlot(t, slot), "not awaiting approval", "a slot of a "+state+" decision stays open (LLD §2.12.6)")
			assert.Equal(t, "false", schemaScalar(t, `SELECT (approved_at IS NOT NULL)::text FROM decision_approval WHERE id = $1`, slot))
		})
	}
}

func TestDecisionApprovalSlotKeepsItsLegitimatePaths(t *testing.T) {
	t.Run("a cancelled decision keeps its slots open", func(t *testing.T) {
		_, _, decision, slot := approvalFixture(t, "awaiting_approval")
		_, err := admin(t).Exec(context.Background(), `UPDATE decision_record SET state = 'cancelled', cancelled_at = now(), cancel_reason = 'tender_closed' WHERE id = $1`, decision)
		require.NoError(t, err)
		assert.Equal(t, "false", schemaScalar(t, `SELECT (approved_at IS NOT NULL)::text FROM decision_approval WHERE id = $1`, slot))
	})
	t.Run("the last approval fills the slot and seals the decision in one transaction", func(t *testing.T) {
		_, _, decision, slot := approvalFixture(t, "awaiting_approval")
		conn := admin(t)
		tx, err := conn.Begin(context.Background())
		require.NoError(t, err)
		_, err = tx.Exec(context.Background(), `UPDATE decision_approval SET approved_by_subject_id = $2, approved_at = now(), auth_time = now() WHERE id = $1`, slot, uuid.New())
		require.NoError(t, err)
		_, err = tx.Exec(context.Background(), `UPDATE decision_record SET state = 'sealed', canonical_hash = 'c', seal = '\x01', seal_key_version = 1, sealed_at = now() WHERE id = $1`, decision)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(context.Background()))
	})
	t.Run("the retention purge deletes and changes a filled slot", func(t *testing.T) {
		tenant, _, _, slot := approvalFixture(t, "awaiting_approval")
		require.NoError(t, fillSlot(t, slot))
		purge := tenantPool(t, postgres.RolePurge)
		require.NoError(t, pgcommon.RunInTx(asTenant(tenant), purge, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE decision_approval SET warnings = ARRAY['approver_is_decider'] WHERE id = $1`, slot); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `DELETE FROM decision_approval WHERE id = $1`, slot)
			return err
		}))
		assert.Equal(t, "0", schemaScalar(t, `SELECT count(*)::text FROM decision_approval WHERE id = $1`, slot))
	})
	t.Run("the application role deletes an open slot", func(t *testing.T) {
		tenant, _, _, slot := approvalFixture(t, "cancelled")
		app := tenantPool(t, postgres.RoleApp)
		require.NoError(t, pgcommon.RunInTx(asTenant(tenant), app, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM decision_approval WHERE id = $1`, slot)
			return err
		}))
	})
}

func TestIdempotencyKeyMoveTable(t *testing.T) {
	tenant := uuid.New()
	walkMachine(t, []moveStep{
		{name: "insert as completed", sql: `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, response_status, expires_at)
			VALUES ($1, 'done', 'f', 200, now() + interval '1 hour')`, args: []any{tenant}, refusedBy: "idempotency_key"},
		{name: "insert as in flight", sql: `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, expires_at)
			VALUES ($1, 'k', 'f', now() + interval '1 hour')`, args: []any{tenant}},
		{name: "in flight to completed", sql: `UPDATE idempotency_key SET response_status = 200 WHERE tenant_id = $1 AND idempotency_key = 'k'`, args: []any{tenant}},
		{name: "completed to in flight", sql: `UPDATE idempotency_key SET response_status = NULL WHERE tenant_id = $1 AND idempotency_key = 'k'`,
			args: []any{tenant}, refusedBy: "idempotency_key"},
	})
}

func TestPricingHandoffMoveTable(t *testing.T) {
	tenant, author := uuid.New(), uuid.New()
	section, _ := reviewFixture(t, tenant, author)
	var tender, deliverable uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT tender_id, deliverable_id FROM section WHERE id = $1`, section).Scan(&tender, &deliverable))
	kti, id := uuid.New(), uuid.New()
	walkMachine(t, []moveStep{
		{name: "insert the KTI version", sql: `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, profile_version, protected)
			VALUES ($1, $2, $3, 1, 'v1', 'p')`, args: []any{kti, tenant, tender}},
		{name: "insert as returned", sql: `INSERT INTO pricing_handoff (id, tenant_id, tender_id, sent_at, sent_by_subject_id, kti_version_id, bundle_object_key,
			bundle_hash, bundle_size_bytes, bundle_version_ids, returned_at, priced_deliverable_id, direct_cost, indirect_cost, risk_cost, currency)
			VALUES ($1, $2, $3, now(), $4, $5, 'k', 'h', 1, '{}', now(), $6, 1, 1, 1, 'USD')`, args: []any{uuid.New(), tenant, tender, author, kti, deliverable}, refusedBy: "pricing_handoff"},
		{name: "insert as sent", sql: `INSERT INTO pricing_handoff (id, tenant_id, tender_id, sent_at, sent_by_subject_id, kti_version_id, bundle_object_key, bundle_hash,
			bundle_size_bytes, bundle_version_ids) VALUES ($1, $2, $3, now(), $4, $5, 'k', 'h', 1, '{}')`, args: []any{id, tenant, tender, author, kti}},
		{name: "sent to returned", sql: `UPDATE pricing_handoff SET returned_at = now(), priced_deliverable_id = $2, direct_cost = 1, indirect_cost = 1,
			risk_cost = 1, currency = 'USD' WHERE id = $1`, args: []any{id, deliverable}},
		{name: "returned to sent", sql: `UPDATE pricing_handoff SET returned_at = NULL, priced_deliverable_id = NULL, direct_cost = NULL, indirect_cost = NULL,
			risk_cost = NULL, currency = NULL WHERE id = $1`, args: []any{id}, refusedBy: "pricing_handoff"},
	})
	assert.Equal(t, "USD", schemaScalar(t, `SELECT currency FROM pricing_handoff WHERE id = $1`, id), "the refused move left the handoff returned")
}

func TestTenderOutcomeMoveTable(t *testing.T) {
	tenant, tender := uuid.New(), uuid.New()
	walkMachine(t, []moveStep{
		{name: "insert as contracted", sql: `INSERT INTO tender_outcome (id, tenant_id, tender_id, chain_seq, final_state, closed_on)
			VALUES ($1, $2, $3, 1, 'contracted', '2026-01-01')`, args: []any{uuid.New(), tenant, uuid.New()}, refusedBy: "tender_outcome"},
		{name: "insert as won", sql: `INSERT INTO tender_outcome (id, tenant_id, tender_id, chain_seq, final_state, closed_on)
			VALUES ($1, $2, $3, 1, 'won', '2026-01-01')`, args: []any{uuid.New(), tenant, tender}},
		{name: "won to contracted", sql: `UPDATE tender_outcome SET final_state = 'contracted' WHERE tender_id = $1`, args: []any{tender}},
		{name: "contracted to won", sql: `UPDATE tender_outcome SET final_state = 'won' WHERE tender_id = $1`, args: []any{tender}, refusedBy: "tender_outcome"},
	})
}

// The chain trigger advances the head as its definer, so the application and loop roles never change last_seq or
// last_hash themselves; they still lock the head row to read it (LLD §3.9, §10.5).
func TestChainHeadIsAdvancedOnlyByTheTrigger(t *testing.T) {
	tenant, chain := uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO chain_head (tenant_id, chain_key, last_seq, last_hash)
		VALUES ($1, $2, 1, repeat('1', 64))`, tenant, chain)
	require.NoError(t, err)

	for _, role := range []string{postgres.RoleApp, postgres.RoleLoop} {
		t.Run(role, func(t *testing.T) {
			pool := tenantPool(t, role)
			ctx := asTenant(tenant)
			for _, set := range []string{"last_seq = 9", "last_hash = repeat('9', 64)", "updated_at = now()"} {
				err := pgcommon.RunInTx(ctx, pool, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `UPDATE chain_head SET `+set+` WHERE chain_key = $1`, chain)
					return err
				})
				require.ErrorContains(t, err, "permission denied for table chain_head", set)
			}
			var last int64
			require.NoError(t, pgcommon.RunInTx(ctx, pool, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT last_seq FROM chain_head WHERE chain_key = $1 FOR UPDATE`, chain).Scan(&last)
			}), "the append still locks the head")
			assert.Equal(t, int64(1), last)
		})
	}
	var seq int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT last_seq FROM chain_head WHERE chain_key = $1`, chain).Scan(&seq))
	assert.Equal(t, int64(1), seq)
}

func TestExpiredExportClaimsAreASystemFunctionOfTheLoopAlone(t *testing.T) {
	var app, loop, purge, definer bool
	var owner string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT
		has_function_privilege('tender_app', oid, 'EXECUTE'), has_function_privilege('tender_loop', oid, 'EXECUTE'),
		has_function_privilege('tender_purge', oid, 'EXECUTE'), prosecdef, proowner::regrole::text
		FROM pg_proc WHERE proname = 'claim_expired_privacy_exports'`).Scan(&app, &loop, &purge, &definer, &owner))
	assert.Equal(t, []bool{false, true, false, true}, []bool{app, loop, purge, definer})
	assert.Equal(t, "tender_system", owner)
}
