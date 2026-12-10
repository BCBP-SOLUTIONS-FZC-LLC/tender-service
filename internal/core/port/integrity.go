package port

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

// ChainRef names one chain of one tenant.
type ChainRef struct {
	TenantID uuid.UUID
	ChainKey uuid.UUID
}

type ChainHead struct {
	ChainKey uuid.UUID
	LastSeq  int64
	LastHash string
}

// Verification is the result of one chain verification (LLD §3.9), the row of kind `chain_verification`.
type Verification struct {
	ChainRef
	StartedAt  time.Time
	FinishedAt time.Time
	Verdict    evidence.Verdict
}

// Checkpoint is a tenant checkpoint, the row of kind `tenant_checkpoint`, written after its anchor (LLD §3.9).
type Checkpoint struct {
	TenantID    uuid.UUID
	StartedAt   time.Time
	FinishedAt  time.Time
	HeadsHash   string
	ChainCount  int
	AnchorRef   string
	AnchorToken []byte
}

// IntegrityClaims lists the chains and tenants a job takes, across tenants, through the claim functions of
// LLD §10.9. Each pages by keyset and holds no lock.
type IntegrityClaims interface {
	// ClaimChangedChains lists the chains whose head changed at or after since (`claim_changed_chains`).
	ClaimChangedChains(ctx context.Context, since time.Time, after *ChainRef, limit int) ([]ChainRef, error)
	// ClaimAllChains lists every chain (`claim_all_chains`).
	ClaimAllChains(ctx context.Context, after *ChainRef, limit int) ([]ChainRef, error)
	// ClaimCheckpointTenants lists the tenants that have a chain (`claim_checkpoint_tenants`).
	ClaimCheckpointTenants(ctx context.Context, after *uuid.UUID, limit int) ([]uuid.UUID, error)
}

// IntegrityStore reads chains and writes integrity rows in the caller's tenant transaction.
type IntegrityStore interface {
	// ChainHead reads a chain's head; ok is false when the chain has none.
	ChainHead(ctx context.Context, tenantID, chainKey uuid.UUID) (head evidence.Head, ok bool, err error)
	// ChainEntries reads up to limit entries with a sequence above afterSeq, in sequence order.
	ChainEntries(ctx context.Context, tenantID, chainKey uuid.UUID, afterSeq int64, limit int) ([]evidence.Stored, error)
	// ChainHeads reads every chain head of the tenant in chain_key order.
	ChainHeads(ctx context.Context, tenantID uuid.UUID) ([]ChainHead, error)
	RecordVerification(ctx context.Context, v Verification) error
	RecordCheckpoint(ctx context.Context, c Checkpoint) error
}

// Anchor is an RFC 3161 timestamp token over a digest, with the token's serial number.
type Anchor struct {
	Token  []byte
	Serial string
	At     time.Time
}

// Anchors obtains an RFC 3161 token over a SHA-256 digest from the timestamp service, refusing a reply that is not
// granted, whose imprint or nonce differs from the request, or that does not chain to the trust bundle (LLD §16.17).
type Anchors interface {
	Anchor(ctx context.Context, digest []byte) (Anchor, error)
}

// EvidencePartitions maintains the monthly partitions of the evidence log (LLD §3.9, §15.2).
type EvidencePartitions interface {
	// Create makes the current month's partition and the next months ahead when absent, and returns how many it made.
	Create(ctx context.Context, monthsAhead int) (int, error)
	// DefaultRows counts the rows in the default partition, which stays empty.
	DefaultRows(ctx context.Context) (int64, error)
}
