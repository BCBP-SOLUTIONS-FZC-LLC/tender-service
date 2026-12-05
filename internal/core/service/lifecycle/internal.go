package lifecycle

import (
	"context"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Internal answers the internal routes of the module (§7.1.31).
type Internal struct {
	tx     port.Transactor
	store  portlc.Store
	outbox port.Outbox
}

func NewInternal(tx port.Transactor, store portlc.Store, out port.Outbox) *Internal {
	return &Internal{tx: tx, store: store, outbox: out}
}

func (s *Internal) Exists(ctx context.Context, id identity.Identity, tenderID uuid.UUID) (exists, live bool, err error) {
	return s.store.Exists(ctx, id.TenantID, tenderID)
}

const republishBatch = 200

// Republish enqueues TenderRestricted again for every restricted Tender of the
// tenant, each with a new envelope id. No fact changed, so no entry is written.
// Each batch of Tenders is locked and enqueued in its own transaction, so no
// transaction holds more than republishBatch Tender locks. A failed run leaves
// the earlier batches announced; the route is safe to call again.
func (s *Internal) Republish(ctx context.Context, id identity.Identity) (int, error) {
	var n int
	after := uuid.Nil
	for {
		var count int
		err := s.tx.RunInTx(ctx, func(ctx context.Context) error {
			tenders, err := s.store.RestrictedForRepublish(ctx, id.TenantID, after, republishBatch)
			if err != nil {
				return err
			}
			count = len(tenders)
			if count == 0 {
				return nil
			}
			ids := make([]uuid.UUID, 0, count)
			for tid := range tenders {
				ids = append(ids, tid)
			}
			slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
			events := make([]port.Event, 0, count)
			for _, tid := range ids {
				if err := lockTender(ctx, s.store, id.TenantID, tid); err != nil {
					return err
				}
				events = append(events, port.Event{
					Type: lifecycle.EventRestricted, TenantID: id.TenantID, OrderingKey: tid, Subject: tid.String(),
					Payload: map[string]any{"tender_id": tid, "chain_seq": tenders[tid]},
				})
			}
			after = ids[count-1]
			return s.outbox.Enqueue(ctx, events...)
		})
		if err != nil {
			return n, err
		}
		n += count
		if count < republishBatch {
			return n, nil
		}
	}
}
