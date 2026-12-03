package port

import (
	"context"

	"github.com/google/uuid"
)

// Event is one outbound event of LLD §6.2.
type Event struct {
	// Type is the wire type, such as TenderReceived.
	Type     string
	TenantID uuid.UUID
	// OrderingKey is the Tender id, so one Tender's events publish in commit
	// order (§3.9). uuid.Nil enqueues an unordered event.
	OrderingKey uuid.UUID
	// Subject is the record the event is about.
	Subject string
	Payload any
	// Job names the scheduled job that wrote the event, or is empty for a person's act (§6.1).
	Job string
}

// Outbox enqueues events in the caller's transaction (§7.1.0 step 8). Enqueue
// fails when ctx carries no transaction.
type Outbox interface {
	Enqueue(ctx context.Context, events ...Event) error
}
