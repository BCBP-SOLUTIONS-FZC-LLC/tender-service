//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	lifecyclehttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func TestBindingUniqueIndexesAndVersion(t *testing.T) {
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	tenant := uuid.New()
	ctx := asTenant(tenant)
	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
	upsert := func(b lifecycle.Binding) (lifecycle.Binding, error) {
		var out lifecycle.Binding
		err := tx.RunInTx(ctx, func(ctx context.Context) error {
			var e error
			out, e = store.UpsertBinding(ctx, uuid.New(), tenant, b)
			return e
		})
		return out, err
	}

	first := lifecycle.Binding{WorkflowID: uuid.New(), StageType: "bid_preparation"}
	b, err := upsert(first)
	require.NoError(t, err)
	assert.Equal(t, int64(1), b.RecordVersion)
	b, err = upsert(first)
	require.NoError(t, err)
	assert.Equal(t, int64(2), b.RecordVersion, "a repeated binding bumps the version")

	_, err = upsert(lifecycle.Binding{WorkflowID: uuid.New(), StageType: "bid_preparation"})
	require.ErrorIs(t, err, lifecycle.ErrStageBindingExists)

	_, err = upsert(lifecycle.Binding{WorkflowID: uuid.New(), StageType: "generic"})
	require.NoError(t, err)
	_, err = upsert(lifecycle.Binding{WorkflowID: uuid.New(), StageType: "generic"})
	require.NoError(t, err, "the generic stage type may bind several workflows")

	_, err = upsert(lifecycle.Binding{WorkflowID: uuid.New(), StageType: "vendor_bid_evaluation", PerPackage: true})
	require.NoError(t, err)
	_, err = upsert(lifecycle.Binding{WorkflowID: uuid.New(), StageType: "vendor_bid_evaluation", PerPackage: true})
	require.ErrorIs(t, err, lifecycle.ErrPackageWorkflowBound)

	all, err := store.Bindings(ctx, tenant)
	require.NoError(t, err)
	assert.Len(t, all, 4)
	removed, err := store.DeleteBinding(ctx, tenant, first.WorkflowID)
	require.NoError(t, err)
	assert.True(t, removed)
	_, err = store.Binding(ctx, tenant, first.WorkflowID)
	assert.ErrorIs(t, err, lifecycle.ErrNotFound)
}

func TestStageBindingsRoute_DatabaseFailsReadingTheBindings_Answers500WithoutDetail(t *testing.T) {
	closed := tenantPool(t, postgres.RoleApp)
	closed.Close()
	api := newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Bindings: svclc.NewBindings(nil, pglc.NewStore(closed), nil, nil)}))

	got := api.do(tenderAdmin(), http.MethodGet, "/api/v1/stage-bindings", nil)

	got.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	assert.Empty(t, got.JSON(t)["detail"], "the driver's message is not shown")
}

// lifecycleFailingEvidence is the real evidence log whose append is refused, as a log that cannot be written.
type lifecycleFailingEvidence struct{ *pgevidence.Log }

func (lifecycleFailingEvidence) Append(context.Context, evidence.Draft) (evidence.Entry, error) {
	return evidence.Entry{}, errors.New("evidence log unavailable")
}

func lifecycleTenantAdmin() identity.Identity {
	return identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}}
}

func lifecycleInsertBinding(t *testing.T, tenant, workflow uuid.UUID) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO stage_workflow_binding (id, tenant_id, workflow_id, stage_type) VALUES ($1, $2, $3, 'bid_preparation')`,
		uuid.New(), tenant, workflow)
	require.NoError(t, err)
}

func lifecycleBindingCount(t *testing.T, tenant, workflow uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM stage_workflow_binding WHERE tenant_id = $1 AND workflow_id = $2`,
		tenant, workflow).Scan(&n))
	return n
}

func TestStageBindingDeleteRoute_WorkflowBoundOnlyInAnotherTenant_Answers204AndKeepsTheOtherBinding(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	api := newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{
		Bindings: svclc.NewBindings(postgres.NewTransactor(pool), pglc.NewStore(pool), nil, pgevidence.NewLog()),
	}))
	caller, other := lifecycleTenantAdmin(), uuid.New()
	workflow := uuid.New()
	lifecycleInsertBinding(t, other, workflow)

	got := api.do(caller, http.MethodDelete, "/api/v1/stage-bindings/"+workflow.String(), nil)

	assert.Equal(t, http.StatusNoContent, got.Status, "body: %s", got.Body)
	assert.Equal(t, 1, lifecycleBindingCount(t, other, workflow), "the other tenant's binding is kept")
	assert.Equal(t, 0, lifecycleBindingCount(t, caller.TenantID, workflow))
}

func TestStageBindingDeleteRoute_EvidenceAppendFailsAfterTheRowDelete_Answers500AndRollsTheDeleteBack(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	api := newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{
		Bindings: svclc.NewBindings(postgres.NewTransactor(pool), pglc.NewStore(pool), nil, lifecycleFailingEvidence{pgevidence.NewLog()}),
	}))
	caller, workflow := lifecycleTenantAdmin(), uuid.New()
	lifecycleInsertBinding(t, caller.TenantID, workflow)

	got := api.do(caller, http.MethodDelete, "/api/v1/stage-bindings/"+workflow.String(), nil)

	got.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	assert.Equal(t, 1, lifecycleBindingCount(t, caller.TenantID, workflow), "the delete rolled back with the failed append")
}
