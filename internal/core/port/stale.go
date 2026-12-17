package port

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// StaleRow is a call-then-commit idempotency row whose lease passed with no response, with the result type and row id
// its request recorded when it claimed the key (LLD §7.4.14 step 8, §8.6).
type StaleRow struct {
	TenantID   uuid.UUID
	Key        string
	ResultType string
	ResultID   uuid.UUID
}

// StaleOutcome says what a repair did with a stale row.
type StaleOutcome int

const (
	// StaleLeft means the peer shows no outcome yet, or another writer completed the row: nothing was written.
	StaleLeft StaleOutcome = iota
	// StaleRepaired means the repair wrote the missing transaction and completed the row.
	StaleRepaired
	// StaleReleased means the peer shows no effect and the row was deleted, so a retry runs from the start.
	StaleReleased
)

// StaleRepair repairs the stale rows of the result types one module owns (§8.6).
type StaleRepair interface {
	RepairStale(ctx context.Context, row StaleRow) (StaleOutcome, error)
}

// StaleClaimer takes the stale rows across tenants and holds each for the lease (§4.4.6).
type StaleClaimer interface {
	ClaimStale(ctx context.Context, lease time.Duration, limit int) ([]StaleRow, error)
}

// ConnectorRow is a connector Submission record row the decision step job claimed. Attempts counts the claim itself
// (§7.4.17 step 9).
type ConnectorRow struct {
	TenantID uuid.UUID
	Key      string
	Attempts int
}

// ConnectorClaimer takes the connector Submission rows whose lease passed with no response, across tenants, and holds
// each for the lease (§7.4.17 step 7).
type ConnectorClaimer interface {
	ClaimConnector(ctx context.Context, lease time.Duration, limit int) ([]ConnectorRow, error)
}
