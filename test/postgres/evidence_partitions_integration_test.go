//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
