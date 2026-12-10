//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	svcevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/evidence"
)

func TestPartitionMaintenanceJob(t *testing.T) {
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		_, err := admin(t).Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	oid := func(name string) (oid uint32) {
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT coalesce(to_regclass($1)::oid::text::bigint, 0)`, name).Scan(&oid))
		return oid
	}

	// The partition three months ahead is empty and is in the range the job keeps, so removing it leaves one for the job to create.
	var ahead string
	require.NoError(t, admin(t).QueryRow(ctx,
		`SELECT 'evidence_log_' || to_char(date_trunc('month', timezone('UTC', now())) + interval '3 months', 'YYYYMM')`).Scan(&ahead))
	exec(`DROP TABLE IF EXISTS ` + ahead)
	require.Zero(t, oid(ahead))

	// 1999 lies before every partition, so the row lands in the default partition, which stays empty in steady state.
	stray := uuid.New()
	asReplica(t, `INSERT INTO evidence_log (id, tenant_id, occurred_at, chain_key, seq, entry_type, actor_kind, actor_subject_id, payload, prev_hash, hash)
		VALUES ('`+stray.String()+`', '`+uuid.NewString()+`', '1999-01-01', '`+uuid.NewString()+`', 1, 'GapMoved', 'system', '`+uuid.NewString()+`', '{}',
		        repeat('0', 64), repeat('1', 64))`)
	t.Cleanup(func() { asReplica(t, `DELETE FROM evidence_log WHERE id = '`+stray.String()+`'`) })
	var inDefault int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM evidence_log_default`).Scan(&inDefault))
	require.GreaterOrEqual(t, inDefault, 1)

	pool := tenantPool(t, postgres.RoleLoop)
	m := &evidenceMetrics{broken: map[string]int{}}
	job := svcevidence.NewPartitions(pgevidence.NewIntegrity(pool), m, nopLog{}, 3)

	made, err := job.Run(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, made, 1, "the job creates the absent partition")
	created := oid(ahead)
	assert.NotZero(t, created)
	assert.Equal(t, []int{inDefault}, m.rows, "the loop role counts the default partition through the function and the gauge carries it (§3.9)")

	_, err = job.Run(ctx)
	require.NoError(t, err)
	assert.Equal(t, created, oid(ahead), "an existing partition is left as it is")
}

// TestDefaultPartitionCountFunctionRunsOnlyAsTheLoopRole checks the grant on the definer function that reads the default
// partition: PUBLIC lost its execute right and the loop role alone holds it (LLD §3.9), so a login of any other role is
// refused with insufficient_privilege.
func TestDefaultPartitionCountFunctionRunsOnlyAsTheLoopRole(t *testing.T) {
	ctx := context.Background()

	t.Run("the function's access list names the loop role and no other", func(t *testing.T) {
		var grantees []string
		var owner string
		require.NoError(t, admin(t).QueryRow(ctx, `
			SELECT coalesce(array_agg(DISTINCT CASE WHEN a.grantee = 0 THEN 'PUBLIC' ELSE a.grantee::regrole::text END), '{}'),
			       p.proowner::regrole::text
			FROM pg_proc p, aclexplode(p.proacl) a
			WHERE p.oid = 'evidence_default_partition_rows()'::regprocedure AND a.privilege_type = 'EXECUTE'
			GROUP BY p.proowner`).Scan(&grantees, &owner))
		assert.NotContains(t, grantees, "PUBLIC", "execute is revoked from PUBLIC")
		assert.Contains(t, grantees, postgres.RoleLoop)
		for _, g := range grantees {
			assert.Contains(t, []string{owner, postgres.RoleLoop}, g, "only the owner and the loop role can execute it")
		}
	})

	call := func(role string) error {
		pool := tenantPool(t, role)
		return pgcommon.RunInTx(ctx, pool, pgx.TxOptions{}, func(ctx context.Context, tx pgx.Tx) error {
			var n int64
			return tx.QueryRow(ctx, `SELECT evidence_default_partition_rows()`).Scan(&n)
		})
	}
	cases := []struct {
		name string
		role string
		code string
	}{
		{"the loop role counts the default partition", postgres.RoleLoop, ""},
		{"the application role is refused", postgres.RoleApp, "42501"},
		{"the system role is refused", postgres.RoleSystem, "42501"},
		{"the purge role is refused", postgres.RolePurge, "42501"},
		{"the relay role is refused", postgres.RoleRelay, "42501"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := call(tc.role)
			if tc.code == "" {
				require.NoError(t, err)
				return
			}
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			assert.Equal(t, tc.code, pgErr.Code)
			assert.Contains(t, pgErr.Message, "evidence_default_partition_rows")
		})
	}
}
