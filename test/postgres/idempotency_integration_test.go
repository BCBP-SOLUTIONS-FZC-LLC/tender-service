//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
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

// A key past its expiry that the prune has not yet removed counts as absent: the request runs as new, whatever its
// body (§10.3 rule 12). A connector submission with no response is kept past its expiry and still counts.
func TestAnExpiredKeyNotYetPrunedCountsAsAbsent(t *testing.T) {
	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
	store := pgidem.NewStore()
	tenant := uuid.New()
	ctx := asTenant(tenant)
	run := func(fn func(ctx context.Context) error) { require.NoError(t, tx.RunInTx(ctx, fn)) }
	claim := func(key, fp string) (rec *idempotency.Record) {
		run(func(ctx context.Context) (err error) { rec, err = store.Claim(ctx, tenant, key, fp, nil); return err })
		return rec
	}
	lookup := func(key string) (rec *idempotency.Record) {
		run(func(ctx context.Context) (err error) { rec, err = store.Lookup(ctx, tenant, key); return err })
		return rec
	}
	expire := func(key string) {
		_, err := admin(t).Exec(context.Background(), `UPDATE idempotency_key SET expires_at = now() - interval '1 hour'
			WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key)
		require.NoError(t, err)
	}

	require.Nil(t, claim("done", "fp"))
	run(func(ctx context.Context) error {
		return store.Complete(ctx, tenant, "done", idempotency.Result{Status: 201, Type: "tender", ID: uuid.New()})
	})
	expire("done")
	assert.Nil(t, lookup("done"), "an expired result is not replayed")
	assert.Nil(t, claim("done", "other"), "another body runs as new")
	rec := lookup("done")
	require.NotNil(t, rec)
	assert.Equal(t, "other", rec.Fingerprint)
	assert.Nil(t, rec.Result)

	require.Nil(t, claim("connector", "fp"))
	run(func(ctx context.Context) error {
		return store.SetPending(ctx, tenant, "connector", "connector_submission", uuid.New())
	})
	expire("connector")
	require.NotNil(t, lookup("connector"))
	require.NotNil(t, claim("connector", "fp"), "a connector submission with no response stays")
}

// A release or the prune can remove the row between the insert that met it and the read that locks it. The claim then
// inserts it.
func TestAKeyRemovedBeforeItsLockingReadIsInserted(t *testing.T) {
	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
	store := pgidem.NewStore()
	tenant := uuid.New()
	ctx, cancel := context.WithTimeout(asTenant(tenant), 30*time.Second)
	defer cancel()
	claim := func(fp string) (rec *idempotency.Record, err error) {
		err = tx.RunInTx(ctx, func(ctx context.Context) (err error) {
			rec, err = store.Claim(ctx, tenant, "k", fp, nil)
			return err
		})
		return rec, err
	}
	_, err := claim("fp")
	require.NoError(t, err)

	holder, watcher := admin(t), admin(t)
	held, err := holder.Begin(ctx)
	require.NoError(t, err)
	var pid int
	require.NoError(t, held.QueryRow(ctx, `SELECT pg_backend_pid() FROM idempotency_key
		WHERE tenant_id = $1 AND idempotency_key = 'k' FOR UPDATE`, tenant).Scan(&pid))

	type outcome struct {
		rec *idempotency.Record
		err error
	}
	second := make(chan outcome, 1)
	go func() {
		rec, err := claim("other")
		second <- outcome{rec, err}
	}()
	require.Eventually(t, func() bool {
		var waiting int
		err := watcher.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting)
		return err == nil && waiting == 1
	}, 10*time.Second, 10*time.Millisecond, "the claim met the row and waits to lock it")
	_, err = held.Exec(ctx, `DELETE FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = 'k'`, tenant)
	require.NoError(t, err)
	require.NoError(t, held.Commit(ctx))

	got := <-second
	require.NoError(t, got.err)
	assert.Nil(t, got.rec, "the claim holds a row of its own")
	rec, err := claim("other")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "other", rec.Fingerprint)
}

// Two keyed writes at once: the second waits on the key insert of the first, then replays it, or runs when the first
// rolled back (§10.3 rule 4).
func TestIdempotencyASecondWriteWaitsForTheFirst(t *testing.T) {
	cases := []struct {
		name     string
		firstErr error
	}{
		{name: "the first commits and the second replays it"},
		{name: "the first rolls back and the second runs", firstErr: errPoisoned},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := tenantPool(t, postgres.RoleApp)
			runner := write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore())
			tenant := uuid.New()
			key := &write.Key{Value: "k", Fingerprint: "fp"}
			ctx, cancel := context.WithTimeout(asTenant(tenant), 30*time.Second)
			defer cancel()
			results := []idempotency.Result{{Status: 201, Type: "tender", ID: uuid.New()}, {Status: 201, Type: "tender", ID: uuid.New()}}
			backend, release := make(chan int, 1), make(chan struct{})
			type outcome struct {
				res      idempotency.Result
				replayed bool
				err      error
			}
			first, second := make(chan outcome, 1), make(chan outcome, 1)
			go func() {
				res, replayed, err := runner.Local(ctx, tenant, key, func(ctx context.Context) (idempotency.Result, error) {
					var pid int
					tx, ok := postgres.TxFrom(ctx)
					if !ok {
						return idempotency.Result{}, postgres.ErrNoTx
					}
					if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
						return idempotency.Result{}, err
					}
					backend <- pid
					select {
					case <-release:
					case <-ctx.Done():
						return idempotency.Result{}, ctx.Err()
					}
					return results[0], tc.firstErr
				})
				first <- outcome{res, replayed, err}
			}()
			var pid int
			select {
			case pid = <-backend:
			case got := <-first:
				t.Fatalf("the first write ended early: %v", got.err)
			}
			var ran atomic.Bool
			go func() {
				res, replayed, err := runner.Local(ctx, tenant, key, func(context.Context) (idempotency.Result, error) {
					ran.Store(true)
					return results[1], nil
				})
				second <- outcome{res, replayed, err}
			}()
			require.Eventually(t, func() bool {
				var waiting int
				err := admin(t).QueryRow(context.Background(),
					`SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&waiting)
				return err == nil && waiting == 1
			}, 10*time.Second, 10*time.Millisecond, "the second write waits on the first")
			assert.False(t, ran.Load())
			close(release)

			one, two := <-first, <-second
			require.ErrorIs(t, one.err, tc.firstErr)
			require.NoError(t, two.err)
			if tc.firstErr == nil {
				assert.True(t, two.replayed)
				assert.Equal(t, results[0], two.res)
				assert.False(t, ran.Load())
				return
			}
			assert.False(t, two.replayed)
			assert.Equal(t, results[1], two.res)
		})
	}
}
