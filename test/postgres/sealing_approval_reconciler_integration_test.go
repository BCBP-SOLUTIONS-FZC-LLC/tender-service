//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// approvalSweep is the approval reconciler of §7.4.14 on the loop role.
func approvalSweep(t *testing.T, e *approvalEnv) *write.Sweep {
	t.Helper()
	loop := tenantPool(t, postgres.RoleLoop)
	deps := e.deps
	deps.Tx = postgres.NewTransactor(loop)
	deps.Store = pgseal.NewStore(loop)
	deps.Tenders = svclc.NewLockGate(pglc.NewStore(loop))
	return write.NewSweep(pgidem.NewClaims(loop)).Repair(svcseal.NewArtifactService(deps), svcseal.ResultArtifactApproval)
}

// staleApproval leaves the approval half done: the sealed object stored, the artifact still rendered, and the key row's
// lease passed. The claim reads all tenants, so every other pending row is parked for a day.
func staleApproval(t *testing.T, e *approvalEnv, key string) {
	t.Helper()
	e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
	_, _, err := e.approve(e.signer(), key)
	require.Equal(t, "WORKFLOW_ENGINE_UNAVAILABLE", codeName(t, err))
	require.Equal(t, "rendered", artifactState(t, e.artifact))
	makeStale(t, e.id.TenantID, key)
}

func makeStale(t *testing.T, tenant uuid.UUID, key string) {
	t.Helper()
	ctx := context.Background()
	_, err := admin(t).Exec(ctx, `UPDATE idempotency_key SET lease_until = now() + interval '1 day'
		WHERE NOT (tenant_id = $1 AND idempotency_key = $2) AND response_status IS NULL AND result_type IS NOT NULL`, tenant, key)
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `UPDATE idempotency_key SET lease_until = now() - interval '1 minute' WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key)
	require.NoError(t, err)
}

func keyRow(t *testing.T, tenant uuid.UUID, key string) (status *int, found bool) {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT response_status FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		require.NoError(t, rows.Scan(&status))
		found = true
	}
	return status, found
}

func TestApprovalReconcilerWritesTheApprovalOfATaskTheApproverCompleted(t *testing.T) {
	e := newApprovalEnv(t)
	step := e.approveStep().ID
	staleApproval(t, e, "r1")
	e.engine.completed = map[uuid.UUID]uuid.UUID{step: e.approver.UserID}

	res, err := approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
	require.NoError(t, err, "the reconciler completes no step: an engine that refuses completions is never asked")
	assert.Equal(t, 1, res.Repaired)
	assert.Equal(t, "sealed", artifactState(t, e.artifact), "§7.4.14 step 5")
	assert.Contains(t, entryTypes(t, e.tender), "ArtifactSealed")
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableApproved")
	var deliverable string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, e.deliverable).Scan(&deliverable))
	assert.Equal(t, "approved", deliverable)
	status, _ := keyRow(t, e.id.TenantID, "r1")
	require.NotNil(t, status)
	assert.Equal(t, 200, *status)

	got, replayed, err := e.approve(e.signer(), "r1")
	require.NoError(t, err)
	assert.True(t, replayed, "the approver's repeated key answers the repaired approval")
	assert.Equal(t, sealing.ArtifactSealed, got.Artifact.State)
	assert.Equal(t, 1, e.sealed.puts, "the reconciler stores no second object")

	res, err = approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Zero(t, res.Repaired+res.Left+res.Released, "a completed row is not claimed again")
}

func TestApprovalReconcilerWritesTheUnattachedAttemptOfAMovedStep(t *testing.T) {
	moved := []struct {
		name  string
		moved func(e *approvalEnv, step uuid.UUID)
	}{
		{"completed by another person", func(e *approvalEnv, step uuid.UUID) {
			e.engine.completed = map[uuid.UUID]uuid.UUID{step: uuid.New()}
		}},
		{"reassigned", func(e *approvalEnv, _ uuid.UUID) {
			e.approveStep().Holders = []uuid.UUID{uuid.New()}
		}},
	}
	for _, m := range moved {
		t.Run(m.name, func(t *testing.T) {
			e := newApprovalEnv(t)
			staleApproval(t, e, "r2")
			m.moved(e, e.approveStep().ID)

			res, err := approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
			require.NoError(t, err)
			assert.Equal(t, 1, res.Repaired)
			assert.Equal(t, "unattached", artifactState(t, e.artifact), "§7.4.14 step 6")
			assert.Contains(t, entryTypes(t, e.tender), "ApprovalAttemptUnattached")
			assert.NotContains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableApproved")
			status, _ := keyRow(t, e.id.TenantID, "r2")
			require.NotNil(t, status)
			assert.Equal(t, 409, *status)
			_, replayed, err := e.approve(e.signer(), "r2")
			assert.True(t, replayed)
			assert.Equal(t, "STEP_ALREADY_COMPLETED", codeName(t, err))
		})
	}
}

func TestApprovalReconcilerLeavesATaskStillOpen(t *testing.T) {
	e := newApprovalEnv(t)
	staleApproval(t, e, "r3")

	res, err := approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Left, "§7.4.14 step 7")
	assert.Equal(t, "rendered", artifactState(t, e.artifact))
	status, found := keyRow(t, e.id.TenantID, "r3")
	assert.True(t, found)
	assert.Nil(t, status)

	e.engine.completeErr = nil
	makeStale(t, e.id.TenantID, "r3") // the claim held the row for its lease: the retry waits it out
	got, replayed, err := e.approve(e.signer(), "r3")
	require.NoError(t, err, "the approver's retry reuses the sealed object")
	assert.False(t, replayed)
	assert.Equal(t, sealing.ArtifactSealed, got.Artifact.State)
	assert.Equal(t, 1, e.sealed.puts)
}

func TestApprovalReconcilerReleasesAnApprovalWithNoSealedObject(t *testing.T) {
	e := newApprovalEnv(t)
	e.sealed.down = &unavailableError{}
	_, _, err := e.approve(e.signer(), "r4")
	require.Error(t, err)
	e.sealed.down = nil
	require.Zero(t, e.sealed.puts)
	makeStale(t, e.id.TenantID, "r4")

	res, err := approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Released, "no object under the key: the row goes so a retry runs from the start (§7.4.14 step 3)")
	_, found := keyRow(t, e.id.TenantID, "r4")
	assert.False(t, found)

	got, replayed, err := e.approve(e.signer(), "r4")
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, sealing.ArtifactSealed, got.Artifact.State)
}

func TestApprovalReconcilerCompletesTheRowOfAnArtifactThatIsNoLongerRendered(t *testing.T) {
	e := newApprovalEnv(t)
	_, _, err := e.approve(e.signer(), "r5")
	require.NoError(t, err)
	// A retry's effect committed, yet its first request's row never completed: the artifact is sealed, the row is pending.
	_, err = admin(t).Exec(context.Background(), `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, result_type, result_id, expires_at)
		VALUES ($1, 'r5-late', 'r5-late', now() - interval '1 minute', 'artifact_approval', $2, now() + interval '1 hour')`, e.id.TenantID, e.artifact)
	require.NoError(t, err)
	makeStale(t, e.id.TenantID, "r5-late")

	res, err := approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Repaired, "§7.4.14 step 2")
	status, _ := keyRow(t, e.id.TenantID, "r5-late")
	require.NotNil(t, status)
	assert.Equal(t, 200, *status)
	assert.Equal(t, 1, e.sealed.puts)
}

func TestApprovalReconcilerLeavesRowsOfATypeNoRepairTakes(t *testing.T) {
	e := newApprovalEnv(t)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, result_type, result_id, expires_at)
		VALUES ($1, 'other', 'other', now() - interval '1 minute', 'access_grant', $2, now() + interval '1 hour')`, e.id.TenantID, uuid.New())
	require.NoError(t, err)
	makeStale(t, e.id.TenantID, "other")

	res, err := approvalSweep(t, e).Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Unhandled)
	_, found := keyRow(t, e.id.TenantID, "other")
	assert.True(t, found, "a row no repair is registered for is kept")
}
