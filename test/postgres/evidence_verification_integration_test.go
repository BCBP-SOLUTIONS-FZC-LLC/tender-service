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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/evidence"
)

// evidenceMetrics records the evidence metrics a job sets.
type evidenceMetrics struct {
	port.NopMetrics
	broken  map[string]int
	anchors []string
	rows    []int
}

func (m *evidenceMetrics) ChainVerificationBroken(run string, n int) { m.broken[run] = n }
func (m *evidenceMetrics) CheckpointAnchor(outcome string)           { m.anchors = append(m.anchors, outcome) }
func (m *evidenceMetrics) EvidenceDefaultPartitionRows(n int)        { m.rows = append(m.rows, n) }

// newChain writes a Tender chain of the tenant with n entries through the application's own append.
func newChain(t *testing.T, tenant uuid.UUID, n int) uuid.UUID {
	t.Helper()
	tender := uuid.New()
	ctx := asTenant(tenant)
	log := pgevidence.NewLog()
	require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(ctx, func(ctx context.Context) error {
		if err := insertTenderTx(ctx, tender, tenant); err != nil {
			return err
		}
		if err := log.CreateTenderChain(ctx, tenant, tender); err != nil {
			return err
		}
		for range n {
			if _, err := log.Append(ctx, gapDraft(tenant, tender)); err != nil {
				return err
			}
		}
		return nil
	}))
	return tender
}

type check struct {
	result      string
	firstBadSeq *int64
}

// checksOf reads the tenant's chain verification rows, grouped by chain.
func checksOf(t *testing.T, tenant uuid.UUID) map[uuid.UUID][]check {
	t.Helper()
	rows, err := admin(t).Query(context.Background(),
		`SELECT chain_key, result::text, first_bad_seq FROM integrity_check WHERE tenant_id = $1 AND kind = 'chain_verification'`, tenant)
	require.NoError(t, err)
	defer rows.Close()
	out := map[uuid.UUID][]check{}
	for rows.Next() {
		var key uuid.UUID
		var c check
		require.NoError(t, rows.Scan(&key, &c.result, &c.firstBadSeq))
		out[key] = append(out[key], c)
	}
	require.NoError(t, rows.Err())
	return out
}

func newVerification(t *testing.T, m port.Metrics) *svcevidence.Verification {
	t.Helper()
	pool := tenantPool(t, postgres.RoleLoop)
	integrity := pgevidence.NewIntegrity(pool)
	return svcevidence.NewVerification(postgres.NewTransactor(pool), integrity, integrity, m, nopLog{}, 2)
}

func TestChainVerificationJob(t *testing.T) {
	tenant := uuid.New()
	unchanged := newChain(t, tenant, 2)
	// The daily run reads only the chains changed since this time, so chains other tests tampered with are out of its reach.
	since := dbNow(t)
	intact, forged, missing := newChain(t, tenant, 3), newChain(t, tenant, 3), newChain(t, tenant, 3)
	asReplica(t,
		`UPDATE evidence_log SET payload = jsonb_set(payload, '{to_state}', '"forged"') WHERE chain_key = '`+forged.String()+`' AND seq = 2`,
		`DELETE FROM evidence_log WHERE chain_key = '`+missing.String()+`' AND seq = 2`,
	)

	m := &evidenceMetrics{broken: map[string]int{}}
	job := newVerification(t, m)
	report, err := job.Daily(context.Background(), since)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, report.Chains, 3)
	assert.GreaterOrEqual(t, report.Broken, 2)

	bad := int64(2)
	got := checksOf(t, tenant)
	assert.Equal(t, []check{{result: "intact"}}, got[intact], "an intact chain writes one intact row")
	assert.Equal(t, []check{{result: "broken", firstBadSeq: &bad}}, got[forged], "a changed payload breaks its entry's hash")
	assert.Equal(t, []check{{result: "broken", firstBadSeq: &bad}}, got[missing], "a removed entry breaks the sequence at its place")
	assert.NotContains(t, got, unchanged, "a chain unchanged since the last run is not read (§15.2)")
	assert.GreaterOrEqual(t, m.broken["daily"], 2, "the gauge carries the run's broken chains under run daily (§13.4)")
	assert.NotContains(t, m.broken, "full")

	_, err = job.Daily(context.Background(), since)
	require.NoError(t, err)
	assert.Len(t, checksOf(t, tenant)[intact], 2, "each run writes its own row for the chain")
}

func TestChainVerificationFullJob(t *testing.T) {
	tenant := uuid.New()
	unchanged, intact, forged := newChain(t, tenant, 2), newChain(t, tenant, 2), newChain(t, tenant, 2)
	asReplica(t, `UPDATE evidence_log SET hash = repeat('0', 64) WHERE chain_key = '`+forged.String()+`' AND seq = 1`)

	m := &evidenceMetrics{broken: map[string]int{}}
	report, err := newVerification(t, m).Full(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, report.Chains, 3)

	one := int64(1)
	got := checksOf(t, tenant)
	assert.Equal(t, []check{{result: "intact"}}, got[unchanged], "the full run reads every chain, changed or not (§15.2)")
	assert.Equal(t, []check{{result: "intact"}}, got[intact])
	assert.Equal(t, []check{{result: "broken", firstBadSeq: &one}}, got[forged])
	assert.GreaterOrEqual(t, m.broken["full"], 1, "the gauge carries the run under run full (§13.4)")
	assert.NotContains(t, m.broken, "daily")
}
