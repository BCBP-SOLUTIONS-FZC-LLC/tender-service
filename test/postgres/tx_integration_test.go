//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

func TestAReadThatTimesOutOutsideATransactionAnswersUnavailable(t *testing.T) {
	err := postgres.Exec(asTenant(uuid.New()), tenantPool(t, postgres.RoleApp), func(db postgres.DBTX) error {
		_, err := db.Exec(context.Background(), `DO $$ BEGIN RAISE EXCEPTION 'timeout' USING ERRCODE = '57014'; END $$`)
		return err
	})

	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.TenderUnavailable, e.Code, "§9.4")
}

func TestTransactorAnswersALockTimeoutAsUnavailable(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	tenant, tender := uuid.New(), uuid.New()
	ctx := asTenant(tenant)
	require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error { return insertTenderTx(ctx, tender, tenant) }))

	holder, err := pgx.Connect(context.Background(), suite.adminDSN)
	require.NoError(t, err)
	defer func() { _ = holder.Close(context.Background()) }()
	hold, err := holder.Begin(context.Background())
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(context.Background()) }()
	_, err = hold.Exec(context.Background(), `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE`, tender)
	require.NoError(t, err)

	err = tx.RunInTx(ctx, func(ctx context.Context) error {
		dbtx, _ := postgres.TxFrom(ctx)
		if _, err := dbtx.Exec(ctx, `SET LOCAL lock_timeout = '100ms'`); err != nil {
			return err
		}
		_, err := dbtx.Exec(ctx, `UPDATE tender SET title = 'x' WHERE id = $1`, tender)
		return err
	})
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.TenderUnavailable, e.Code, "§8.3 rule 6")
}
