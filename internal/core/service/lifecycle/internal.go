package lifecycle

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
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
	grants port.Grants
	now    func() time.Time
}

func NewInternal(tx port.Transactor, store portlc.Store, out port.Outbox, grants port.Grants) *Internal {
	return &Internal{tx: tx, store: store, outbox: out, grants: grants, now: time.Now}
}

// NotificationContext is what the Notification Service needs to enrich a message about a Tender (§5.2.1.12.2).
type NotificationContext struct {
	TenderID           uuid.UUID
	State              lifecycle.State
	Restricted         bool
	SubmissionDeadline *time.Time
	DeepLinkPath       string
	DetailsWithheld    bool
	Title              *string
	ClientName         *string
}

// NotificationContext reads the Tender for a message to userID. A nil userID is a request that names no person.
func (s *Internal) NotificationContext(ctx context.Context, id identity.Identity, tenderID uuid.UUID, userID *uuid.UUID) (NotificationContext, error) {
	t, err := s.store.Get(ctx, id.TenantID, tenderID)
	if errors.Is(err, lifecycle.ErrNotFound) {
		return NotificationContext{}, notFound()
	}
	if err != nil {
		return NotificationContext{}, err
	}
	out := NotificationContext{
		TenderID: t.ID, State: t.State, Restricted: t.Restricted, SubmissionDeadline: t.SubmissionDeadline,
		DeepLinkPath: "/tenders/" + t.ID.String(),
	}
	if t.Restricted {
		granted, err := s.viewGranted(ctx, id.TenantID, t.ID, userID)
		if err != nil {
			return NotificationContext{}, err
		}
		out.DetailsWithheld = !granted
	}
	if out.DetailsWithheld {
		return out, nil
	}
	out.Title = &t.Title
	out.ClientName = t.ClientName
	if t.ClientID != nil && t.ClientName == nil {
		c, err := s.store.Client(ctx, id.TenantID, *t.ClientID)
		switch {
		case err == nil:
			out.ClientName = &c.Name
		case !errors.Is(err, lifecycle.ErrNotFound):
			return NotificationContext{}, err
		}
	}
	return out, nil
}

func (s *Internal) viewGranted(ctx context.Context, tenantID, tenderID uuid.UUID, userID *uuid.UUID) (bool, error) {
	if userID == nil {
		return false, nil
	}
	g, err := s.grants.Check(ctx, tenantID, tenderID, *userID, false)
	if err != nil {
		return false, err
	}
	return g.Allows(access.LevelView, s.now()), nil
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
