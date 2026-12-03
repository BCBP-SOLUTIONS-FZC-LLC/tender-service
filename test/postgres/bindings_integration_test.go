//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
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
