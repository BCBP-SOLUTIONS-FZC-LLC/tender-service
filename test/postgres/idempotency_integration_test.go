//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
)

func TestIdempotencyKeyLifecycle(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	store := pgidem.NewStore()
	tenant := uuid.New()
	ctx := asTenant(tenant)
	lease := time.Now().Add(time.Minute)

	claim := func(fp string) *idempotency.Record {
		var rec *idempotency.Record
		require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error {
			var err error
			rec, err = store.Claim(ctx, tenant, "key-1", fp, &lease)
			return err
		}))
		return rec
	}
	assert.Nil(t, claim("fp"), "a new key is inserted")

	rec := claim("fp")
	require.NotNil(t, rec)
	assert.Equal(t, idempotency.InFlight, idempotency.Decide(*rec, "fp", time.Now()))
	assert.Equal(t, idempotency.Reused, idempotency.Decide(*rec, "other", time.Now()))

	later := time.Now().Add(2 * time.Minute)
	result := idempotency.Result{Status: 201, Type: "tender", ID: uuid.New(), ArtifactID: uuid.New(), UserID: uuid.New()}
	require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error {
		require.NoError(t, store.TakeOver(ctx, tenant, "key-1", later))
		return store.Complete(ctx, tenant, "key-1", result)
	}))

	rec = claim("fp")
	require.NotNil(t, rec)
	assert.Equal(t, &result, rec.Result)
	assert.Nil(t, rec.LeaseUntil, "completion clears the lease")
	assert.Equal(t, idempotency.Replay, idempotency.Decide(*rec, "fp", time.Now()))

	err := tx.RunInTx(ctx, func(ctx context.Context) error {
		return store.Complete(ctx, tenant, "key-1", result)
	})
	assert.ErrorIs(t, err, pgidem.ErrNotInFlight)

	other := uuid.New()
	var seen *idempotency.Record
	require.NoError(t, tx.RunInTx(asTenant(other), func(ctx context.Context) error {
		var err error
		seen, err = store.Claim(ctx, other, "key-1", "fp", nil)
		return err
	}))
	assert.Nil(t, seen, "a key is unique per tenant (§10.3 rule 2)")

	_, err = store.Claim(context.Background(), tenant, "k", "fp", nil)
	assert.ErrorIs(t, err, postgres.ErrNoTx)
}

// poisonTx fails a statement in the transaction of ctx, so the transaction refuses every later statement.
func poisonTx(t *testing.T, ctx context.Context) {
	t.Helper()
	tx, ok := postgres.TxFrom(ctx)
	require.True(t, ok, "the context carries a transaction")
	_, err := tx.Exec(ctx, `SELECT 1/0`)
	require.Error(t, err)
}

var errPoisoned = errors.New("transaction poisoned on purpose")

func TestIdempotencyStoreNeedsATransaction(t *testing.T) {
	store := pgidem.NewStore()
	ctx, tenant := context.Background(), uuid.New()
	calls := map[string]func() error{
		"Lookup":            func() error { _, err := store.Lookup(ctx, tenant, "k"); return err },
		"TakeOver":          func() error { return store.TakeOver(ctx, tenant, "k", time.Now()) },
		"Complete":          func() error { return store.Complete(ctx, tenant, "k", idempotency.Result{Status: 201}) },
		"SetPending":        func() error { return store.SetPending(ctx, tenant, "k", "tender", uuid.New()) },
		"SetPendingRequest": func() error { return store.SetPendingRequest(ctx, tenant, "k", "vault:v1:x") },
		"Release":           func() error { return store.Release(ctx, tenant, "k") },
		"DeleteExpired":     func() error { _, err := store.DeleteExpired(ctx, 10); return err },
	}
	for name, call := range calls {
		assert.ErrorIs(t, call(), postgres.ErrNoTx, name)
	}
}

func TestIdempotencyStoreNamesTheStatementThatFailed(t *testing.T) {
	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
	store := pgidem.NewStore()
	tenant := uuid.New()
	failed := map[string]error{}
	err := tx.RunInTx(asTenant(tenant), func(ctx context.Context) error {
		poisonTx(t, ctx)
		_, failed["insert idempotency key"] = store.Claim(ctx, tenant, "k", "fp", nil)
		_, failed["look up idempotency key"] = store.Lookup(ctx, tenant, "k")
		failed["take over idempotency key"] = store.TakeOver(ctx, tenant, "k", time.Now())
		failed["complete idempotency key"] = store.Complete(ctx, tenant, "k", idempotency.Result{Status: 201})
		failed["name idempotency key row"] = store.SetPending(ctx, tenant, "k", "tender", uuid.New())
		failed["store idempotency key request"] = store.SetPendingRequest(ctx, tenant, "k", "vault:v1:x")
		failed["release idempotency key"] = store.Release(ctx, tenant, "k")
		return errPoisoned
	})
	require.ErrorIs(t, err, errPoisoned)
	for label, got := range failed {
		assert.ErrorContains(t, got, label)
		assert.NotErrorIs(t, got, pgidem.ErrNotInFlight, label)
	}
	var pruned int64
	err = tx.RunInTx(asTenant(tenant), func(ctx context.Context) error {
		poisonTx(t, ctx)
		var e error
		pruned, e = store.DeleteExpired(ctx, 10)
		if e != nil {
			return errPoisoned
		}
		return nil
	})
	assert.ErrorIs(t, err, errPoisoned, "pruning on a failed transaction reports the failure")
	assert.Zero(t, pruned)
}

func TestReleasedKeyRunsAgainButACompletedOneStays(t *testing.T) {
	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
	store := pgidem.NewStore()
	tenant := uuid.New()
	ctx := asTenant(tenant)
	lease := time.Now().Add(time.Minute)
	claim := func(key string) *idempotency.Record {
		var rec *idempotency.Record
		require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error {
			var err error
			rec, err = store.Claim(ctx, tenant, key, "fp", &lease)
			return err
		}))
		return rec
	}
	release := func(key string) {
		require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error { return store.Release(ctx, tenant, key) }))
	}

	require.Nil(t, claim("leased"))
	release("leased")
	assert.Nil(t, claim("leased"), "a released key is claimed afresh (§7.4.4 step 6)")

	require.Nil(t, claim("done"))
	result := idempotency.Result{Status: 201, Type: "decision", ID: uuid.New()}
	require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error { return store.Complete(ctx, tenant, "done", result) }))
	release("done")
	rec := claim("done")
	require.NotNil(t, rec, "a completed key is never released")
	assert.Equal(t, &result, rec.Result)
}
