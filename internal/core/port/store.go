package port

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
)

// Transactor runs a function in one database transaction (LLD §8.1). The
// repositories called inside fn join that transaction through ctx. A deadlock
// re-runs fn whole, at most five attempts (§8.3 rule 5), so fn makes no peer call.
type Transactor interface {
	RunInTx(ctx context.Context, fn func(ctx context.Context) error) error
	// RunSerializable runs fn at SERIALIZABLE isolation, re-run on a
	// serialization failure or a deadlock (§8.3 rules 2 and 4).
	RunSerializable(ctx context.Context, fn func(ctx context.Context) error) error
}

// EvidenceLog appends to the evidence log of LLD §3.9. Both calls run inside
// the caller's transaction and fail when ctx carries none.
type EvidenceLog interface {
	// CreateTenderChain inserts the head of a new Tender's chain (§10.5 rule 2).
	CreateTenderChain(ctx context.Context, tenantID, tenderID uuid.UUID) error
	// Append locks the chain head, seals the draft after it and inserts the
	// entry and its text row (§10.5 rule 4).
	Append(ctx context.Context, d evidence.Draft) (evidence.Entry, error)
}

// IdempotencyStore keeps the Idempotency-Key rows of LLD §10.3.
type IdempotencyStore interface {
	// Claim inserts the key, or returns the existing row locked for update.
	// leaseUntil is nil for a key written in the effect transaction.
	Claim(ctx context.Context, tenantID uuid.UUID, key, fingerprint string, leaseUntil *time.Time) (existing *idempotency.Record, err error)
	// TakeOver sets a new lease on an in-flight key whose lease passed.
	TakeOver(ctx context.Context, tenantID uuid.UUID, key string, leaseUntil time.Time) error
	// Complete stores the result of the request.
	Complete(ctx context.Context, tenantID uuid.UUID, key string, result idempotency.Result) error
}
