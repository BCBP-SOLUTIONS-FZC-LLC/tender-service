package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/inbox"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
)

// Inbox claims an inbound event once per consumer key, in the transaction that runs its handlers
// (§6.3.2 step 5). A handler error rolls back the claim with the writes.
type Inbox struct {
	stores map[string]*inbox.Store
}

// NewInbox opens one store per consumer key on the inbox pool.
func NewInbox(pool *pgcommon.Pool, consumers ...string) (*Inbox, error) {
	i := &Inbox{stores: map[string]*inbox.Store{}}
	for _, c := range consumers {
		s, err := inbox.NewStore(pool, c)
		if err != nil {
			return nil, err
		}
		i.stores[c] = s
	}
	return i, nil
}

// Process runs fn with the envelope's tenant set, when it names one, and the library's transaction in the context, so the
// stores of the handlers write through it.
func (i *Inbox) Process(ctx context.Context, consumer string, env events.Envelope[json.RawMessage], fn func(ctx context.Context) error) error {
	s, ok := i.stores[consumer]
	if !ok {
		return fmt.Errorf("inbox: no store for consumer %q", consumer)
	}
	if env.TenantID != "" {
		tenant, err := uuid.Parse(env.TenantID)
		if err != nil {
			return fmt.Errorf("inbox: tenant of %s: %w", env.ID, err)
		}
		ctx = WithTenant(ctx, tenant)
	}
	return s.Process(ctx, env, func(ctx context.Context, tx pgcommon.Tx) error {
		return fn(context.WithValue(ctx, txKey{}, tx))
	})
}

// Prune deletes the claims older than retention for every consumer key, batch rows at a time (§15.2 pruning).
func (i *Inbox) Prune(ctx context.Context, retention time.Duration, batch int) (int64, error) {
	var total int64
	for _, s := range i.stores {
		n, err := s.Prune(ctx, retention, batch)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}
