package postgres

import (
	"context"
	"fmt"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/outbox"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var _ port.OnceOutbox = (*Outbox)(nil)

// EnqueueOnce enqueues the event with the envelope id the caller derived. The insert runs in a savepoint, so a
// unique violation on the id rolls back that insert only (LLD §8.4 rule 7).
func (o *Outbox) EnqueueOnce(ctx context.Context, id uuid.UUID, ev port.Event) (bool, error) {
	tx, ok := TxFrom(ctx)
	if !ok {
		return false, ErrNoTx
	}
	env, err := envelope(ctx, ev)
	if err != nil {
		return false, err
	}
	env.ID = id.String()
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("savepoint: %w", err)
	}
	if ev.OrderingKey == uuid.Nil {
		err = outbox.Enqueue(ctx, sp, env)
	} else {
		err = outbox.EnqueueOrdered(ctx, sp, env, ev.OrderingKey.String())
	}
	if err != nil {
		_ = sp.Rollback(ctx)
		if pgcommon.IsUniqueViolation(err) {
			return false, nil
		}
		return false, fmt.Errorf("enqueue %s: %w", ev.Type, err)
	}
	if err := sp.Commit(ctx); err != nil {
		return false, fmt.Errorf("release savepoint: %w", err)
	}
	return true, nil
}
