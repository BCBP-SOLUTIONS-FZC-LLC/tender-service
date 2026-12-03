// Package idempotency is the PostgreSQL store of the Idempotency-Key rows of LLD §10.3.
package idempotency

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
)

// ErrNotInFlight is returned when a completion or takeover finds no in-flight row.
var ErrNotInFlight = errors.New("idempotency key is not in flight")

// Store implements port.IdempotencyStore. Every call joins the caller's transaction.
type Store struct {
	now func() time.Time
}

// NewStore returns the store.
func NewStore() *Store {
	return &Store{now: time.Now}
}

// Claim inserts the key, or returns the existing row locked for update. A
// concurrent duplicate waits on the primary key until the first request commits
// (§10.3 rule 4).
func (s *Store) Claim(ctx context.Context, tenantID uuid.UUID, key, fingerprint string, leaseUntil *time.Time) (*idempotency.Record, error) {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return nil, postgres.ErrNoTx
	}
	q := sqlcgen.New(tx)
	_, err := q.InsertIdempotencyKey(ctx, sqlcgen.InsertIdempotencyKeyParams{
		TenantID: tenantID, IdempotencyKey: key, Fingerprint: fingerprint,
		LeaseUntil: timestamp(leaseUntil), ExpiresAt: s.now().Add(idempotency.TTL),
	})
	if err == nil {
		return nil, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("insert idempotency key: %w", err)
	}
	row, err := q.GetIdempotencyKeyForUpdate(ctx, sqlcgen.GetIdempotencyKeyForUpdateParams{TenantID: tenantID, IdempotencyKey: key})
	if err != nil {
		return nil, fmt.Errorf("read idempotency key: %w", err)
	}
	rec := &idempotency.Record{Fingerprint: row.Fingerprint}
	if row.LeaseUntil.Valid {
		lease := row.LeaseUntil.Time
		rec.LeaseUntil = &lease
	}
	if row.ResponseStatus.Valid {
		rec.Result = &idempotency.Result{Status: int(row.ResponseStatus.Int16), Type: row.ResultType.String}
		if row.ResultID.Valid {
			rec.Result.ID = row.ResultID.Bytes
		}
	}
	return rec, nil
}

// TakeOver sets a new lease on an in-flight key whose lease passed (§10.3 rule 7).
func (s *Store) TakeOver(ctx context.Context, tenantID uuid.UUID, key string, leaseUntil time.Time) error {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return postgres.ErrNoTx
	}
	err := sqlcgen.New(tx).TakeOverIdempotencyKey(ctx, sqlcgen.TakeOverIdempotencyKeyParams{
		LeaseUntil: timestamp(&leaseUntil), TenantID: tenantID, IdempotencyKey: key,
	})
	if err != nil {
		return fmt.Errorf("take over idempotency key: %w", err)
	}
	return nil
}

// Complete stores the result of the request in its effect transaction.
func (s *Store) Complete(ctx context.Context, tenantID uuid.UUID, key string, r idempotency.Result) error {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return postgres.ErrNoTx
	}
	n, err := sqlcgen.New(tx).CompleteIdempotencyKey(ctx, sqlcgen.CompleteIdempotencyKeyParams{
		ResponseStatus: pgtype.Int2{Int16: int16(r.Status), Valid: true}, //nolint:gosec // an HTTP status fits
		ResultType:     pgtype.Text{String: r.Type, Valid: r.Type != ""},
		ResultID:       pgtype.UUID{Bytes: r.ID, Valid: r.ID != uuid.Nil},
		TenantID:       tenantID,
		IdempotencyKey: key,
	})
	if err != nil {
		return fmt.Errorf("complete idempotency key: %w", err)
	}
	if n == 0 {
		return ErrNotInFlight
	}
	return nil
}

func timestamp(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}
