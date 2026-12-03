//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pgdomain "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/db/migrations"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

// unscoped are the tables without row-level security: the move table, which
// holds no tenant data, and the departure tables the purge role works on.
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
	assert.Equal(t, 47, tables, "LLD §1.3: 47 tables")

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
	assert.Equal(t, 44, scoped)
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

// tenantPool opens a pool of role that sets the tenant from the context, as
// the service's pools do (§17.1.2 rule 2).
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
	require.Error(t, err, "a row of another tenant is refused by the policy's check")
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr))
	assert.Equal(t, "42501", pgErr.Code)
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
	require.Error(t, err, "Received to Active has no row in the move table (LLD §2.1.1)")
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr))
	assert.Equal(t, "P0001", pgErr.Code)
	assert.Contains(t, pgErr.Message, "illegal Tender move received to active")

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

	relay, err := postgres.Open(ctx, postgres.PoolSpec{Name: "relay", URLFile: write("relay", roleDSN("tender_relay", "tender")), MaxConns: 2}, db, nopLog{})
	require.NoError(t, err)
	relay.Close()

	_, err = postgres.Open(ctx, postgres.PoolSpec{Name: "relay", URLFile: write("relay2", roleDSN(postgres.RoleApp, "tender")), MaxConns: 2}, db, nopLog{})
	require.ErrorIs(t, err, postgres.ErrWrongRole, "a relay that cannot bypass row-level security publishes nothing")
}
