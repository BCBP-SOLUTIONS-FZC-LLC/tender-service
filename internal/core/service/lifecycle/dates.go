package lifecycle

import (
	"context"
	"time"

	"github.com/google/uuid"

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
func (d *Dates) Correct(ctx context.Context, t lifecycle.Tender, kind string, at time.Time, chainSeq int64, holders []uuid.UUID) error {
	prev, changed := t.SetKeyDate(kind, at)
	if !changed {
		return nil
	}
	out, err := d.store.SetKeyDates(ctx, t)
	if err != nil {
		return err
	}
	if kind == lifecycle.DeadlineSubmission {
		if err := d.store.SetLiveStageBaseDates(ctx, out.TenantID, out.ID, at); err != nil {
			return err
		}
	}
	to, err := workingRecipients(ctx, d.store, out, holders)
	if err != nil {
		return err
	}
	moved := lifecycle.DeadlineMovedEvent(out.ID, kind, lifecycle.SourcePersonCorrection, prev, at, d.now())
	moved["recipients"] = to
	events := []port.Event{event(out, lifecycle.EventDeadlineMoved, moved)}
	if kind == lifecycle.DeadlineSubmission {
		events = append(events, event(out, lifecycle.EventDetailsChanged, lifecycle.DetailsEvent(out, chainSeq)))
	}
	return d.outbox.Enqueue(ctx, events...)
}

// Confirmed announces the submission deadline with source addendum_confirmation and moves the base date of every live
// Stage to it (§7.2.13 steps 9 and 11). The extraction copied the date without announcing it, so the date it moved
// from is not known and is sent as null.
func (d *Dates) Confirmed(ctx context.Context, t lifecycle.Tender, chainSeq int64, holders []uuid.UUID) error {
	if t.SubmissionDeadline == nil {
		return nil
	}
	at := *t.SubmissionDeadline
	if err := d.store.SetLiveStageBaseDates(ctx, t.TenantID, t.ID, at); err != nil {
		return err
	}
	to, err := workingRecipients(ctx, d.store, t, holders)
	if err != nil {
		return err
	}
	moved := lifecycle.DeadlineMovedEvent(t.ID, lifecycle.DeadlineSubmission, lifecycle.SourceAddendumConfirmation, nil, at, d.now())
	moved["recipients"] = to
	return d.outbox.Enqueue(ctx,
		event(t, lifecycle.EventDeadlineMoved, moved),
		event(t, lifecycle.EventDetailsChanged, lifecycle.DetailsEvent(t, chainSeq)))
}

func event(t lifecycle.Tender, eventType string, payload map[string]any) port.Event {
	return port.Event{Type: eventType, TenantID: t.TenantID, OrderingKey: t.ID, Subject: t.ID.String(), Payload: payload}
}

// Extracted copies an extraction's dates onto the Tender (§7.2.14 step 8). It announces no deadline move,
// because nobody has confirmed the date. A changed submission deadline enqueues TenderDetailsChanged and
// returns the version recorded as the extraction's source, to be flagged; a first one sets the base date of
// the live Stages started without one.
func (d *Dates) Extracted(ctx context.Context, t lifecycle.Tender, dates map[string]time.Time, chainSeq int64) (*uuid.UUID, error) {
	var submissionPrev *time.Time
	submissionChanged, changed := false, false
	for kind, at := range dates {
		prev, ok := t.SetKeyDate(kind, at)
		changed = changed || ok
		if ok && kind == lifecycle.DeadlineSubmission {
			submissionPrev, submissionChanged = prev, true
		}
	}
	if !changed {
		return nil, nil
	}
	out, err := d.store.SetKeyDates(ctx, t)
	if err != nil || !submissionChanged {
		return nil, err
	}
	if err := d.outbox.Enqueue(ctx, event(out, lifecycle.EventDetailsChanged, lifecycle.DetailsEvent(out, chainSeq))); err != nil {
		return nil, err
	}
	if submissionPrev == nil {
		return nil, d.store.SetUnsetLiveStageBaseDates(ctx, out.TenantID, out.ID, *out.SubmissionDeadline)
	}
	return d.store.ExtractionSource(ctx, out.TenantID, out.ID)
}
