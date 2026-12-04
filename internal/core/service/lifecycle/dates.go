package lifecycle

import (
	"context"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Dates copies the key dates of Key Tender Information onto the Tender (§2.8).
type Dates struct {
	store  portlc.Store
	outbox port.Outbox
	now    func() time.Time
}

func NewDates(store portlc.Store, out port.Outbox) *Dates {
	return &Dates{store: store, outbox: out, now: time.Now}
}

// Correct applies a person's correction of a date: the Tender's copy, TenderDeadlineMoved, and for the
// submission deadline the base date of every live Stage and TenderDetailsChanged (§7.2.16 step 8).
func (d *Dates) Correct(ctx context.Context, t lifecycle.Tender, kind string, at time.Time, chainSeq int64) error {
	prev, changed := t.SetKeyDate(kind, at)
	if !changed {
		return nil
	}
	out, err := d.store.SetKeyDates(ctx, t)
	if err != nil {
		return err
	}
	events := []port.Event{event(out, lifecycle.EventDeadlineMoved,
		lifecycle.DeadlineMovedEvent(out.ID, kind, lifecycle.SourcePersonCorrection, prev, at, d.now()))}
	if kind == lifecycle.DeadlineSubmission {
		if err := d.store.SetLiveStageBaseDates(ctx, out.TenantID, out.ID, at); err != nil {
			return err
		}
		events = append(events, event(out, lifecycle.EventDetailsChanged, lifecycle.DetailsEvent(out, chainSeq)))
	}
	return d.outbox.Enqueue(ctx, events...)
}

func event(t lifecycle.Tender, eventType string, payload map[string]any) port.Event {
	return port.Event{Type: eventType, TenantID: t.TenantID, OrderingKey: t.ID, Subject: t.ID.String(), Payload: payload}
}
