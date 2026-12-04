//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func TestGenericStageOfAConfirmedAddendum(t *testing.T) {
	e := newAssignEnv(t)
	tender, err := svclc.NewGate(e.tenders).Load(e.ctx, e.id, e.tender, 0, false)
	require.NoError(t, err)
	_, err = e.assign.PlanGeneric(e.ctx, e.id, tender, nil)
	assert.Equal(t, "STAGE_BINDING_MISSING", codeName(t, err), "a tenant that binds no generic workflow (§7.2.13 step 7)")

	_, err = admin(t).Exec(context.Background(), `UPDATE stage_workflow_binding SET stage_type = 'generic' WHERE workflow_id = $1`, e.workflow)
	require.NoError(t, err)
	other := uuid.New()
	_, err = e.assign.PlanGeneric(e.ctx, e.id, tender, &other)
	assert.Equal(t, "WORKFLOW_BINDING_INVALID", codeName(t, err), "a named workflow the tenant does not bind as generic")
	plan, err := e.assign.PlanGeneric(e.ctx, e.id, tender, nil)
	require.NoError(t, err, "the tenant's only generic workflow is chosen")

	stageID := uuid.New()
	require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(e.ctx, func(ctx context.Context) error {
		return e.assign.InsertGeneric(ctx, e.id, e.tender, stageID, plan)
	}))
	var stageType, cause string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT stage_type FROM stage WHERE id = $1`, stageID).Scan(&stageType))
	assert.Equal(t, lifecycle.StageGeneric, stageType)
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload ->> 'cause' FROM evidence_log WHERE chain_key = $1
		AND entry_type = 'StageStarted' AND payload ->> 'stage_id' = $2`, e.tender, stageID.String()).Scan(&cause))
	assert.Equal(t, lifecycle.CauseAddendumConfirmation, cause, "the confirming person's start (§7.2.13 step 6)")

	_, err = admin(t).Exec(context.Background(), `INSERT INTO stage_workflow_binding (id, tenant_id, workflow_id, stage_type)
		VALUES ($1, $2, $3, 'generic')`, uuid.New(), e.id.TenantID, uuid.New())
	require.NoError(t, err)
	_, err = e.assign.PlanGeneric(e.ctx, e.id, tender, nil)
	assert.Equal(t, "WORKFLOW_REQUIRED", codeName(t, err), "several bound generic workflows with none named")
	tender.State = lifecycle.StateOnHold
	_, err = e.assign.PlanGeneric(e.ctx, e.id, tender, nil)
	assert.Equal(t, "TENDER_ON_HOLD", codeName(t, err))
}
