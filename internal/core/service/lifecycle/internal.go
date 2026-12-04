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

// Republish enqueues TenderRestricted again for every restricted Tender of the
// tenant, each with a new envelope id. No fact changed, so no entry is written.
func (s *Internal) Republish(ctx context.Context, id identity.Identity) (int, error) {
	var n int
	err := s.tx.RunInTx(ctx, func(ctx context.Context) error {
		tenders, err := s.store.RestrictedForRepublish(ctx, id.TenantID)
		if err != nil {
			return err
		}
		ids := make([]uuid.UUID, 0, len(tenders))
		for tid := range tenders {
			ids = append(ids, tid)
		}
		slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		events := make([]port.Event, 0, len(ids))
		for _, tid := range ids {
			if err := lockTender(ctx, s.store, id.TenantID, tid); err != nil {
				return err
			}
			seq := tenders[tid]
			events = append(events, port.Event{
				Type: lifecycle.EventRestricted, TenantID: id.TenantID, OrderingKey: tid, Subject: tid.String(),
				Payload: map[string]any{"tender_id": tid, "chain_seq": seq},
			})
		}
		n = len(events)
		if n == 0 {
			return nil
		}
		return s.outbox.Enqueue(ctx, events...)
	})
	return n, err
}
