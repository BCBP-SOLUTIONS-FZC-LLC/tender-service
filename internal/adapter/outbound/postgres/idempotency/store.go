// Package idempotency is the PostgreSQL store of the Idempotency-Key rows of LLD §10.3.
package idempotency

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency/sqlcgen"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
)

var ErrNotInFlight = errors.New("idempotency key is not in flight")

type Store struct {
	now func() time.Time
}

func NewStore() *Store {
	return &Store{now: time.Now}
}

func (s *Store) Claim(ctx context.Context, tenantID uuid.UUID, key, fingerprint string, leaseUntil *time.Time) (*idempotency.Record, error) {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return nil, postgres.ErrNoTx
	}
	q := sqlcgen.New(tx)
	// The row an insert met can be expired, or released or pruned before the locking read: the insert then runs again.
	for {
		_, err := q.InsertIdempotencyKey(ctx, sqlcgen.InsertIdempotencyKeyParams{
			TenantID: tenantID, IdempotencyKey: key, Fingerprint: fingerprint,
			LeaseUntil: timestamp(leaseUntil), ExpiresAt: s.now().Add(idempotency.TTL),
		})
		if err == nil {
			return nil, nil
		}
		if !errors.Is(err, pgcommon.ErrNoRows) {
			return nil, fmt.Errorf("insert idempotency key: %w", err)
		}
		expired, err := q.DeleteExpiredIdempotencyKey(ctx, sqlcgen.DeleteExpiredIdempotencyKeyParams{TenantID: tenantID, IdempotencyKey: key})
		if err != nil {
			return nil, fmt.Errorf("delete expired idempotency key: %w", err)
		}
		if expired > 0 {
			continue
		}
		row, err := q.GetIdempotencyKeyForUpdate(ctx, sqlcgen.GetIdempotencyKeyForUpdateParams{TenantID: tenantID, IdempotencyKey: key})
		if errors.Is(err, pgcommon.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read idempotency key: %w", err)
		}
		return record(sqlcgen.GetIdempotencyKeyRow(row)), nil
	}
}

// Lookup reads a key without claiming it; a missing key is nil.
func (s *Store) Lookup(ctx context.Context, tenantID uuid.UUID, key string) (*idempotency.Record, error) {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return nil, postgres.ErrNoTx
	}
	row, err := sqlcgen.New(tx).GetIdempotencyKey(ctx, sqlcgen.GetIdempotencyKeyParams{TenantID: tenantID, IdempotencyKey: key})
	if errors.Is(err, pgcommon.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look up idempotency key: %w", err)
	}
	return record(row), nil
}

func record(row sqlcgen.GetIdempotencyKeyRow) *idempotency.Record {
	rec := &idempotency.Record{Fingerprint: row.Fingerprint, Pending: row.PendingProtected.String}
	if row.LeaseUntil.Valid {
		lease := row.LeaseUntil.Time
		rec.LeaseUntil = &lease
	}
	if !row.ResponseStatus.Valid && row.ResultType.Valid && row.ResultID.Valid {
		rec.ActsOnType, rec.ActsOnID = row.ResultType.String, row.ResultID.Bytes
	}
	if row.ResponseStatus.Valid {
		rec.Result = &idempotency.Result{Status: int(row.ResponseStatus.Int16), Type: row.ResultType.String}
		if row.ResultID.Valid {
			rec.Result.ID = row.ResultID.Bytes
		}
		if row.ResultArtifactID.Valid {
			rec.Result.ArtifactID = row.ResultArtifactID.Bytes
		}
		if row.ResultUserID.Valid {
			rec.Result.UserID = row.ResultUserID.Bytes
		}
		rec.Result.Count = int(row.ResultCount.Int32)
	}
	return rec
}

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

func (s *Store) Complete(ctx context.Context, tenantID uuid.UUID, key string, r idempotency.Result) error {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return postgres.ErrNoTx
	}
	n, err := sqlcgen.New(tx).CompleteIdempotencyKey(ctx, sqlcgen.CompleteIdempotencyKeyParams{
		ResponseStatus:   pgtype.Int2{Int16: int16(r.Status), Valid: true}, //nolint:gosec // an HTTP status fits
		ResultType:       pgtype.Text{String: r.Type, Valid: r.Type != ""},
		ResultID:         pgtype.UUID{Bytes: r.ID, Valid: r.ID != uuid.Nil},
		ResultArtifactID: pgtype.UUID{Bytes: r.ArtifactID, Valid: r.ArtifactID != uuid.Nil},
		ResultUserID:     pgtype.UUID{Bytes: r.UserID, Valid: r.UserID != uuid.Nil},
		ResultCount:      pgtype.Int4{Int32: int32(r.Count), Valid: r.Count != 0}, //nolint:gosec // a count of one answer
		TenantID:         tenantID,
		IdempotencyKey:   key,
	})
	if err != nil {
		return fmt.Errorf("complete idempotency key: %w", err)
	}
	if n == 0 {
		return ErrNotInFlight
	}
	return nil
}

// SetPending names the row an in-flight request acts on, in the caller's transaction.
func (s *Store) SetPending(ctx context.Context, tenantID uuid.UUID, key, resultType string, resultID uuid.UUID) error {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return postgres.ErrNoTx
	}
	err := sqlcgen.New(tx).SetIdempotencyKeyPending(ctx, sqlcgen.SetIdempotencyKeyPendingParams{
		ResultType: pgtype.Text{String: resultType, Valid: true}, ResultID: pgtype.UUID{Bytes: resultID, Valid: true},
		TenantID: tenantID, IdempotencyKey: key,
	})
	if err != nil {
		return fmt.Errorf("name idempotency key row: %w", err)
	}
	return nil
}

// PendingFor reports whether a request that named the row has no response yet, in the caller's transaction.
func (s *Store) PendingFor(ctx context.Context, tenantID uuid.UUID, resultType string, resultID uuid.UUID) (bool, error) {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return false, postgres.ErrNoTx
	}
	found, err := sqlcgen.New(tx).PendingIdempotencyKeyExists(ctx, sqlcgen.PendingIdempotencyKeyExistsParams{
		TenantID: tenantID, ResultType: resultType, ResultID: resultID,
	})
	if err != nil {
		return false, fmt.Errorf("read pending idempotency key: %w", err)
	}
	return found, nil
}

// SetPendingRequest stores the request a repair needs, in the caller's transaction.
func (s *Store) SetPendingRequest(ctx context.Context, tenantID uuid.UUID, key, protected string) error {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return postgres.ErrNoTx
	}
	err := sqlcgen.New(tx).SetIdempotencyKeyPendingRequest(ctx, sqlcgen.SetIdempotencyKeyPendingRequestParams{
		PendingProtected: pgtype.Text{String: protected, Valid: true}, TenantID: tenantID, IdempotencyKey: key,
	})
	if err != nil {
		return fmt.Errorf("store idempotency key request: %w", err)
	}
	return nil
}

// Release deletes a key that has no result, in the caller's transaction.
func (s *Store) Release(ctx context.Context, tenantID uuid.UUID, key string) error {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return postgres.ErrNoTx
	}
	if err := sqlcgen.New(tx).ReleaseIdempotencyKey(ctx, sqlcgen.ReleaseIdempotencyKeyParams{TenantID: tenantID, IdempotencyKey: key}); err != nil {
		return fmt.Errorf("release idempotency key: %w", err)
	}
	return nil
}

func timestamp(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

// DeleteExpired removes up to limit expired keys in the caller's transaction (§15.2 pruning).
func (s *Store) DeleteExpired(ctx context.Context, limit int) (int64, error) {
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return 0, postgres.ErrNoTx
	}
	return sqlcgen.New(tx).DeleteExpiredIdempotencyKeys(ctx, int32(limit)) //nolint:gosec // a configured batch size
}
