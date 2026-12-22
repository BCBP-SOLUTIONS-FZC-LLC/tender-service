package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	pgdomain "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/domain"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

var ErrNoTx = errors.New("postgres: no transaction in context")

type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type txKey struct{}

func TxFrom(ctx context.Context) (pgx.Tx, bool) {
	tx, ok := ctx.Value(txKey{}).(pgx.Tx)
	return tx, ok
}

// Exec runs fn in the transaction of the context, which classifies its error, or on a pooled connection.
func Exec(ctx context.Context, pool *pgcommon.Pool, fn func(DBTX) error) error {
	if tx, ok := TxFrom(ctx); ok {
		return fn(tx)
	}
	err := pool.WithConn(ctx, func(_ context.Context, conn *pgxpool.Conn) error { return fn(conn) })
	if _, coded := errcode.As(err); !coded && isUnavailable(err) {
		return errcode.Wrap(errcode.TenderUnavailable, "", err)
	}
	return err //nolint:wrapcheck // the caller names the operation
}

func isUnavailable(err error) bool {
	return pgcommon.IsDeadlock(err) || pgcommon.IsLockNotAvailable(err) || pgcommon.IsQueryCanceled(err) || pgcommon.IsUnavailable(err)
}

// LLD §8.3 rules 4 and 5.
var retry = pgcommon.RetryOptions{
	MaxAttempts:    5,
	InitialWait:    10 * time.Millisecond,
	MaxWait:        200 * time.Millisecond,
	Multiplier:     2,
	JitterFraction: 0.25,
}

type Transactor struct {
	pool *pgcommon.Pool
}

func NewTransactor(pool *pgcommon.Pool) *Transactor {
	return &Transactor{pool: pool}
}

func (t *Transactor) RunInTx(ctx context.Context, fn func(ctx context.Context) error) error {
	err := pgcommon.RunInTxWithRetryOpts(ctx, t.pool, pgx.TxOptions{}, retry, wrap(fn))
	return classify(err, false)
}

func (t *Transactor) RunSerializable(ctx context.Context, fn func(ctx context.Context) error) error {
	opts := pgx.TxOptions{IsoLevel: pgx.Serializable}
	err := pgcommon.RunInTxWithRetryOpts(ctx, t.pool, opts, retry, wrap(fn))
	return classify(err, true)
}

func (t *Transactor) RunSnapshot(ctx context.Context, fn func(ctx context.Context) error) error {
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgcommon.RunInTxWithRetryOpts(ctx, t.pool, opts, retry, wrap(fn))
	return classify(err, false)
}

func wrap(fn func(ctx context.Context) error) func(context.Context, pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error {
		return fn(context.WithValue(ctx, txKey{}, tx))
	}
}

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
	case isUnavailable(err):
		return errcode.Wrap(errcode.TenderUnavailable, "", err)
	}
	return fmt.Errorf("transaction: %w", err)
}

// WithTenant sets the tenant of a loop item, whose context carries no request identity.
func WithTenant(ctx context.Context, tenantID uuid.UUID) context.Context {
	if g, ok := pgcommon.GUCSetFromContext(ctx); ok && g.TenantID == tenantID.String() {
		return ctx
	}
	return pgcommon.WithGUCSet(ctx, pgdomain.GUCSet{TenantID: tenantID.String()})
}

// Scope is WithTenant for a service that holds the Transactor.
func (t *Transactor) Scope(ctx context.Context, tenantID uuid.UUID) context.Context {
	return WithTenant(ctx, tenantID)
}

func (t *Transactor) RunInTenantTx(ctx context.Context, tenantID uuid.UUID, fn func(ctx context.Context) error) error {
	return t.RunInTx(WithTenant(ctx, tenantID), fn)
}
