//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func tenderService(t *testing.T) *svclc.Tenders {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:test", nil).AnyTimes()
	store := pglc.NewStore(pool)
	access := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), mocks.NewMockGrants(ctrl), store)
	writes := write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore())
	return svclc.NewTenders(access, store, pgevidence.NewLog(), postgres.NewOutbox(), writes, crypto)
}

func insertStage(t *testing.T, tenant, tender uuid.UUID, stageType string, instance bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var inst *uuid.UUID
	if instance {
		v := uuid.New()
		inst = &v
	}
	_, err := admin(t).Exec(context.Background(), `
		INSERT INTO stage (id, tenant_id, tender_id, stage_type, workflow_id, workflow_version_id, started_by_subject_id,
		                   workflow_instance_id, engine_applied)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, CASE WHEN $8::uuid IS NULL THEN NULL ELSE 'running'::engine_posture END)`,
		id, tenant, tender, stageType, uuid.New(), uuid.New(), uuid.New(), inst)
	require.NoError(t, err)
	return id
}

func TestHoldThenCounterpartyWithdrawal(t *testing.T) {
	svc := tenderService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)

	d, _, err := svc.Create(ctx, id, &write.Key{Value: "create", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	tid := d.ID
	_, _, err = svc.Accept(ctx, id, &write.Key{Value: "accept", Fingerprint: "a"}, tid, nil)
	require.NoError(t, err)
	running := insertStage(t, id.TenantID, tid, "bid_preparation", true)
	notStarted := insertStage(t, id.TenantID, tid, "expression_of_interest", false)

	held, _, err := svc.Hold(ctx, id, &write.Key{Value: "hold", Fingerprint: "h"}, tid, svclc.Hold{Reason: "client asked"})
	require.NoError(t, err)
	assert.Equal(t, lifecycle.StateOnHold, held.State)
	assert.Equal(t, lifecycle.StateAssessing, *held.HeldFromState)
	assert.Equal(t, 2, held.EngineCallsPending, "both Stages now want paused")

	replay, replayed, err := svc.Hold(ctx, id, &write.Key{Value: "hold", Fingerprint: "h"}, tid, svclc.Hold{Reason: "client asked"})
	require.NoError(t, err)
	assert.True(t, replayed, "a repeated key replays the result")
	assert.Equal(t, lifecycle.StateOnHold, replay.State)

	w, _, err := svc.CounterpartyWithdrawal(ctx, id, &write.Key{Value: "withdraw", Fingerprint: "w"}, tid, svclc.Withdrawal{Party: "Client", Reason: "budget cut"})
	require.NoError(t, err)
	assert.Equal(t, lifecycle.StateWithdrawn, w.State)
	assert.NotNil(t, w.TerminalAt, "the move trigger stamps a terminal state")

	type stageRow struct {
		state, wanted string
		ended         bool
	}
	read := func(sid uuid.UUID) stageRow {
		var r stageRow
		require.NoError(t, admin(t).QueryRow(context.Background(),
			`SELECT state::text, engine_wanted::text, ended_at IS NOT NULL FROM stage WHERE id = $1`, sid).Scan(&r.state, &r.wanted, &r.ended))
		return r
	}
	assert.Equal(t, stageRow{"cancelled", "cancelled", true}, read(running), "closed-state effects cancel every live Stage (§7.1.13)")
	assert.Equal(t, stageRow{"cancelled", "cancelled", true}, read(notStarted))

	var entries int
	var types []string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE chain_key = $1`, tid).Scan(&entries))
	assert.Equal(t, 6, entries, "recorded, accepted, held, withdrawn and two StageMoved entries")
	var texts int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_entry_text WHERE chain_key = $1`, tid).Scan(&texts))
	assert.Equal(t, 2, texts, "the hold reason and the withdrawal party and reason")

	rows, err := admin(t).Query(context.Background(), `SELECT event_type FROM outbox_events WHERE ordering_key = $1 ORDER BY ordering_seq`, tid.String())
	require.NoError(t, err)
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		types = append(types, s)
	}
	assert.Equal(t, []string{"TenderReceived", "TenderAccepted", "TenderHeld", "TenderWithdrawn"}, types, "ordered by the Tender")
}

func TestContractExecutionKeepsThePostBidStageRunning(t *testing.T) {
	svc := tenderService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := svc.Create(ctx, id, &write.Key{Value: "c", Fingerprint: "c"}, lifecycle.NewTender{Title: "Plant"})
	require.NoError(t, err)
	for _, s := range []string{"assessing", "active", "submitted", "won"} {
		_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, d.ID, s)
		require.NoError(t, err)
	}
	postBid := insertStage(t, id.TenantID, d.ID, "post_bid_award", true)
	strategy := insertStage(t, id.TenantID, d.ID, "tender_strategy", true)

	res, _, err := svc.RecordContractExecution(ctx, id, &write.Key{Value: "x", Fingerprint: "x"}, d.ID, svclc.ContractExecution{ExecutedOn: "2026-12-01"})
	require.NoError(t, err)
	assert.Equal(t, lifecycle.StateContracted, res.State)
	assert.Equal(t, "2026-12-01", *res.ContractExecutedOn)

	var postState, strategyState string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM stage WHERE id = $1`, postBid).Scan(&postState))
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM stage WHERE id = $1`, strategy).Scan(&strategyState))
	assert.Equal(t, "in_progress", postState, "§7.1.12 step 5")
	assert.Equal(t, "cancelled", strategyState)
}
