package port

import (
	"context"

	"github.com/google/uuid"
)

// OnceOutbox enqueues an event under an envelope id the caller derived from the fact, so a repeat of the fact
// publishes nothing (LLD §8.4 rule 7).
type OnceOutbox interface {
	// EnqueueOnce runs the enqueue in a savepoint. A repeat whose id exists in the outbox answers false and leaves
	// the caller's transaction usable.
	EnqueueOnce(ctx context.Context, id uuid.UUID, ev Event) (bool, error)
}
