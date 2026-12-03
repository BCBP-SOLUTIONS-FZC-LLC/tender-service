package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/outbox"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Source is the envelope source of every Tender event (§6.1).
const Source = "tender-service"

// Outbox implements port.Outbox on the platform events library.
type Outbox struct{}

// NewOutbox returns the outbox.
func NewOutbox() *Outbox { return &Outbox{} }

// Enqueue writes each event to outbox_events in the caller's transaction. An
// event with an ordering key is enqueued ordered by it, after the caller has
// locked that Tender's row (§7.1.0 step 5).
func (o *Outbox) Enqueue(ctx context.Context, evs ...port.Event) error {
	tx, ok := TxFrom(ctx)
	if !ok {
		return ErrNoTx
	}
	for _, ev := range evs {
		env, err := envelope(ctx, ev)
		if err != nil {
			return err
		}
		if ev.OrderingKey == uuid.Nil {
			err = outbox.Enqueue(ctx, tx, env)
		} else {
			err = outbox.EnqueueOrdered(ctx, tx, env, ev.OrderingKey.String())
		}
		if err != nil {
			return fmt.Errorf("enqueue %s: %w", ev.Type, err)
		}
	}
	return nil
}

func envelope(ctx context.Context, ev port.Event) (events.Envelope[json.RawMessage], error) {
	payload, err := json.Marshal(ev.Payload)
	if err != nil {
		return events.Envelope[json.RawMessage]{}, fmt.Errorf("encode %s: %w", ev.Type, err)
	}
	opts := []events.EnvelopeOpt{events.WithTenantID(ev.TenantID.String())}
	if trace := events.TraceIDFromContext(ctx); trace != "" {
		opts = append(opts, events.WithTraceID(trace))
	}
	if ev.Subject != "" {
		opts = append(opts, events.WithSubject(ev.Subject))
	}
	id, _ := identity.From(ctx)
	if id.CorrelationID != "" {
		opts = append(opts, events.WithCorrelationID(id.CorrelationID))
	}
	switch {
	case ev.Job != "":
		opts = append(opts, events.WithIPAddress("system"), events.WithUserAgent(Source+"/"+ev.Job))
	case id.System:
		opts = append(opts, events.WithActor(identity.SystemUser))
	case id.UserID != uuid.Nil:
		opts = append(opts, events.WithActor(id.UserID.String()))
	}
	return events.NewEnvelope(ev.Type, Source, json.RawMessage(payload), opts...), nil
}
