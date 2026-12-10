//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events/mock"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/outbox"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func TestPruningJob(t *testing.T) {
	ctx := context.Background()
	tenant := uuid.New()
	exec := func(sql string, args ...any) {
		_, err := admin(t).Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	count := func(sql string, args ...any) int {
		var n int
		require.NoError(t, admin(t).QueryRow(ctx, sql, args...).Scan(&n))
		return n
	}
	exec(`INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, expires_at) VALUES
		($1, 'expired', 'f', now() - interval '1 hour'), ($1, 'live', 'f', now() + interval '1 hour')`, tenant)
	exec(`INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, expires_at, result_type) VALUES
		($1, 'unanswered', 'f', now() - interval '1 hour', 'connector_submission')`, tenant)
	for _, row := range []struct {
		age    string
		result string
	}{{"14 months", "intact"}, {"14 months", "broken"}, {"1 month", "intact"}} {
		exec(`INSERT INTO integrity_check (id, tenant_id, kind, chain_key, started_at, finished_at, result, first_bad_seq)
			VALUES ($1, $2, 'chain_verification', $2, now() - $3::interval, now() - $3::interval, $4::verification_result,
			        CASE WHEN $4 = 'broken' THEN 1 END)`, uuid.New(), tenant, row.age, row.result)
	}
	checkpoint := uuid.New()
	exec(`INSERT INTO integrity_check (id, tenant_id, kind, started_at, finished_at, heads_hash, chain_count, anchor_ref, anchor_token)
		VALUES ($1, $2, 'tenant_checkpoint', now() - interval '14 months', now() - interval '14 months', 'h', 1, 'tsa:1', '\x01')`, checkpoint, tenant)
	oldPublished, recent := uuid.New(), uuid.New()
	exec(`INSERT INTO outbox_events (id, event_type, payload, created_at, published_at) VALUES
		($1, 'TenderReceived', '{}', now() - interval '10 days', now() - interval '10 days'),
		($2, 'TenderReceived', '{}', now(), now())`, oldPublished, recent)
	oldClaim, newClaim := uuid.New(), uuid.New()
	exec(`INSERT INTO processed_events (event_id, consumer, processed_at) VALUES
		($1, 'pruning_test', now() - interval '9 days'), ($2, 'pruning_test', now())`, oldClaim, newClaim)

	pool := tenantPool(t, postgres.RolePurge)
	runner, err := outbox.NewRunner(outbox.Config{Pool: pool, Publisher: &mock.Publisher{}, Logger: nopLog{}})
	require.NoError(t, err)
	inbox, err := postgres.NewInbox(pool, "pruning_test")
	require.NoError(t, err)
	idem, evidence := pgidem.NewStore(), pgevidence.NewLog()
	job := svclc.NewPruning(postgres.NewTransactor(pool), 1,
		svclc.PruneStep{Name: "idempotency_key", Run: idem.DeleteExpired, InTx: true},
		svclc.PruneStep{Name: "integrity_check", Run: evidence.DeleteOldIntegrityChecks, InTx: true},
		svclc.PruneStep{Name: "outbox_events", Run: func(ctx context.Context, limit int) (int64, error) {
			return runner.PrunePublished(ctx, 168*time.Hour, limit)
		}},
		svclc.PruneStep{Name: "processed_events", Run: func(ctx context.Context, limit int) (int64, error) {
			return inbox.Prune(ctx, 192*time.Hour, limit)
		}},
	)
	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, 4, "a batch of one repeats until the table is pruned")

	assert.Equal(t, 2, count(`SELECT count(*) FROM idempotency_key WHERE tenant_id = $1`, tenant), "a live key and an unanswered connector submission stay")
	assert.Equal(t, 3, count(`SELECT count(*) FROM integrity_check WHERE tenant_id = $1`, tenant), "a broken check, a recent one and the old checkpoint stay")
	assert.Equal(t, 1, count(`SELECT count(*) FROM integrity_check WHERE id = $1`, checkpoint), "a tenant checkpoint lives as long as the tenant (§19.1)")
	assert.Equal(t, 0, count(`SELECT count(*) FROM outbox_events WHERE id = $1`, oldPublished))
	assert.Equal(t, 1, count(`SELECT count(*) FROM outbox_events WHERE id = $1`, recent))
	assert.Equal(t, 0, count(`SELECT count(*) FROM processed_events WHERE event_id = $1`, oldClaim.String()))
	assert.Equal(t, 1, count(`SELECT count(*) FROM processed_events WHERE event_id = $1`, newClaim.String()))
}

func TestPruningRemovesExpiredCitations(t *testing.T) {
	ctx := context.Background()
	e := newAuthoringEnv(t)
	section := e.section(t, "scope")
	for _, id := range []string{"expired-1", "expired-2", "live"} {
		require.NoError(t, e.store.UpsertCitation(e.ctx, authoring.Citation{
			TenantID: e.id.TenantID, GenerationID: e.tender.String() + id, SectionID: section, ArtefactID: "a", VersionNo: 1,
		}))
	}
	_, err := admin(t).Exec(ctx, `UPDATE generation_citation SET expires_at = now() - interval '1 hour'
		WHERE tenant_id = $1 AND generation_id LIKE $2`, e.id.TenantID, e.tender.String()+"expired%")
	require.NoError(t, err)

	pool := tenantPool(t, postgres.RolePurge)
	job := svclc.NewPruning(postgres.NewTransactor(pool), 1,
		svclc.PruneStep{Name: "generation_citation", Run: pgauth.NewStore(pool).DeleteExpiredCitations, InTx: true})
	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, 2, "a batch of one repeats until no expired row is left")

	var ids []string
	rows, err := admin(t).Query(ctx, `SELECT generation_id FROM generation_citation WHERE tenant_id = $1 ORDER BY generation_id`, e.id.TenantID)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	assert.Equal(t, []string{e.tender.String() + "live"}, ids, "only the live citation stays")
}
