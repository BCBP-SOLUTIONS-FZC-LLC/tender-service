package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

// ErrNoTx is returned by a repository call that must join the caller's transaction.
var ErrNoTx = errors.New("postgres: no transaction in context")

// DBTX is the query surface shared by every module's sqlcgen package.
type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type txKey struct{}

// TxFrom returns the transaction ctx carries.
func TxFrom(ctx context.Context) (pgx.Tx, bool) {
	tx, ok := ctx.Value(txKey{}).(pgx.Tx)
	return tx, ok
}

// Exec runs fn on the caller's transaction, or on a pooled connection when ctx
// carries none.
func Exec(ctx context.Context, pool *pgcommon.Pool, fn func(DBTX) error) error {
	if tx, ok := TxFrom(ctx); ok {
		return fn(tx)
	}
	return pool.WithConn(ctx, func(_ context.Context, conn *pgxpool.Conn) error { //nolint:wrapcheck // the caller classifies the error
		return fn(conn)
	})
}

// retry holds the bounds of LLD §8.3 rules 4 and 5: at most five attempts with
// a backoff of 10 to 200 ms and jitter.
var retry = pgcommon.RetryOptions{
	MaxAttempts:    5,
	InitialWait:    10 * time.Millisecond,
	MaxWait:        200 * time.Millisecond,
	Multiplier:     2,
	JitterFraction: 0.25,
}

// Transactor implements port.Transactor on a pool.
type Transactor struct {
	pool *pgcommon.Pool
}

// NewTransactor returns a Transactor on pool.
func NewTransactor(pool *pgcommon.Pool) *Transactor {
	return &Transactor{pool: pool}
}

// RunInTx runs fn at READ COMMITTED, re-run whole on a deadlock or a lost
// first append to a chain (§8.3 rule 5, §10.5 rule 8).
func (t *Transactor) RunInTx(ctx context.Context, fn func(ctx context.Context) error) error {
	err := pgcommon.RunInTxWithRetryOpts(ctx, t.pool, pgx.TxOptions{}, retry, wrap(fn))
	return classify(err, false)
}

// RunSerializable runs fn at SERIALIZABLE (§8.3 rules 2 and 4).
func (t *Transactor) RunSerializable(ctx context.Context, fn func(ctx context.Context) error) error {
	opts := pgx.TxOptions{IsoLevel: pgx.Serializable}
	err := pgcommon.RunInTxWithRetryOpts(ctx, t.pool, opts, retry, wrap(fn))
	return classify(err, true)
}

func wrap(fn func(ctx context.Context) error) func(context.Context, pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error {
		return fn(context.WithValue(ctx, txKey{}, tx))
	}
}

// classify maps a transaction failure the retries did not resolve to its
// answer (§8.3 rules 4 to 6, §10.5 rule 7). Any other error passes unchanged.
func classify(err error, serializable bool) error {
	if err == nil {
		return nil
	}
	if _, ok := errcode.As(err); ok {
		return err
	}
	retryable := pgcommon.IsSerializationFailure(err) || pgcommon.IsDeadlock(err)
	switch {
	case retryable && serializable:
		return errcode.Wrap(errcode.SerializationRetryExhausted, "", err)
	case pgcommon.IsSerializationFailure(err):
		// A first append that kept losing its race is a fault (§10.5 rules 7 and 8).
		return errcode.Wrap(errcode.InternalError, "", err)
	case pgcommon.IsDeadlock(err), pgcommon.IsLockNotAvailable(err), pgcommon.IsUnavailable(err):
		return errcode.Wrap(errcode.TenderUnavailable, "", err)
	}
	return fmt.Errorf("transaction: %w", err)
}
