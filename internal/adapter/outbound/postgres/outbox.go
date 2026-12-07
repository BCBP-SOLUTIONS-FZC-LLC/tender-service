package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/outbox"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

const Source = "tender-service"

type Outbox struct{}

func NewOutbox() *Outbox { return &Outbox{} }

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

// schemaVersion is the envelope's specversion; the payload schema's version rides dataschema (§6.1).
const schemaVersion = "1"

func envelope(ctx context.Context, ev port.Event) (events.Envelope[json.RawMessage], error) {
	payload, err := json.Marshal(ev.Payload)
	if err != nil {
		return events.Envelope[json.RawMessage]{}, fmt.Errorf("encode %s: %w", ev.Type, err)
	}
	opts := []events.EnvelopeOpt{events.WithTenantID(ev.TenantID.String()), events.WithSchemaVersion(schemaVersion)}
	trace := events.TraceIDFromContext(ctx)
	if trace == "" {
		trace = gincommon.SpanTraceID(ctx)
	}
	if trace != "" {
		opts = append(opts, events.WithTraceID(trace))
	}
	if ev.Subject != "" {
		opts = append(opts, events.WithSubject(ev.Subject))
	}
	id, _ := identity.From(ctx)
	switch {
	case id.CorrelationID != "":
		opts = append(opts, events.WithCorrelationID(id.CorrelationID))
	case identity.RunID(ctx) != "":
		opts = append(opts, events.WithCorrelationID(identity.RunID(ctx)))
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
