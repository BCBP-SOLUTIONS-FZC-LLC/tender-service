package port

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
)

type Transactor interface {
	RunInTx(ctx context.Context, fn func(ctx context.Context) error) error
	RunSerializable(ctx context.Context, fn func(ctx context.Context) error) error
	RunInTenantTx(ctx context.Context, tenantID uuid.UUID, fn func(ctx context.Context) error) error
}

// TenantScoper names the tenant of a loop item on a context that carries no request identity, for the reads that run
// outside a transaction. The Transactor of the PostgreSQL adapter implements it.
type TenantScoper interface {
	Scope(ctx context.Context, tenantID uuid.UUID) context.Context
}

// SnapshotRunner runs reads against one snapshot of the database. The Transactor of the PostgreSQL adapter implements it.
type SnapshotRunner interface {
	// RunSnapshot runs fn in one read-only repeatable-read transaction, so every read of fn sees the same snapshot.
	RunSnapshot(ctx context.Context, fn func(ctx context.Context) error) error
}

type EvidenceLog interface {
	CreateTenderChain(ctx context.Context, tenantID, tenderID uuid.UUID) error
	Append(ctx context.Context, d evidence.Draft) (evidence.Entry, error)
}

type IdempotencyStore interface {
	Claim(ctx context.Context, tenantID uuid.UUID, key, fingerprint string, leaseUntil *time.Time) (existing *idempotency.Record, err error)
	TakeOver(ctx context.Context, tenantID uuid.UUID, key string, leaseUntil time.Time) error
	Complete(ctx context.Context, tenantID uuid.UUID, key string, result idempotency.Result) error
	// Lookup reads a key without claiming it; a missing key is nil.
	Lookup(ctx context.Context, tenantID uuid.UUID, key string) (*idempotency.Record, error)
	// SetPending names the row an in-flight request acts on, so a reconciler can find it after a crash.
	SetPending(ctx context.Context, tenantID uuid.UUID, key, resultType string, resultID uuid.UUID) error
	// SetPendingRequest stores the encrypted request a repair of the row needs (§8.6).
	SetPendingRequest(ctx context.Context, tenantID uuid.UUID, key, protected string) error
	// Release deletes a key that has no result, so a retry with it runs from the start.
	Release(ctx context.Context, tenantID uuid.UUID, key string) error
	// PendingFor reports whether an unexpired key with no result names the row, in the caller's transaction.
	PendingFor(ctx context.Context, tenantID uuid.UUID, resultType string, resultID uuid.UUID) (bool, error)
}
