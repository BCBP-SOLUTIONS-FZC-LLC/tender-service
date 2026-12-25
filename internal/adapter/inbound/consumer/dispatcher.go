// Package consumer dispatches the events of the inbound queues to the modules' handlers (§6.3).
package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// QueueKeys maps each inbound queue's variable to its consumer key (§6.3.1).
var QueueKeys = map[string]string{
	"QUEUE_URL_WF_WORKFLOW":    "wf_workflow",
	"QUEUE_URL_MEMBERSHIP":     "membership",
	"QUEUE_URL_LLM_DOCUMENT":   "llm_document",
	"QUEUE_URL_LLM_GENERATION": "llm_generation",
	"QUEUE_URL_ENTITLEMENTS":   "entitlements",
	"QUEUE_URL_SERVICEACCOUNT": "iam_serviceaccount",
	"QUEUE_URL_DOMAINPROFILE":  "domainprofile",
	"QUEUE_URL_COMPANYRECORDS": "companyrecords",
	"QUEUE_URL_DOCUMENTSCAN":   "documentscan",
}

// futureLimit is how far ahead of now an envelope time may be (§6.3.2 step 2).
const futureLimit = 300 * time.Second

// Reasons a message is dead-lettered by the dispatcher (§6.3.2 step 2).
const (
	ReasonInvalidEnvelope = "invalid_envelope"
	ReasonFutureTime      = "future_time_clamp"
	ReasonSchemaViolation = "schema_violation"
)

// ErrPoison marks a payload no redelivery can process; the dispatcher dead-letters it.
var ErrPoison = errors.New("consumer: payload cannot be processed")

// Event is an inbound envelope as the handlers see it.
type Event struct {
	ID   string
	Type string
	// TenantID is uuid.Nil for an event about every tenant.
	TenantID uuid.UUID
	Time     time.Time
	Subject  string
	Data     json.RawMessage
}

// Handler handles one event type for one module. Prepare runs before the transaction and makes the peer
// reads; Apply runs in the transaction and names the cache keys to delete after the commit. After runs once a new
// claim has committed, never for a repeated envelope, for a peer read and a write of its own; its failure is logged,
// since the claim stands.
type Handler struct {
	Prepare func(ctx context.Context, ev Event) (any, error)
	Apply   func(ctx context.Context, ev Event, prepared any) (cacheKeys []string, err error)
	After   func(ctx context.Context, ev Event, prepared any) error
}

// Claimer runs fn once per envelope and consumer key, with the claim in fn's transaction.
type Claimer interface {
	Process(ctx context.Context, consumer string, env events.Envelope[json.RawMessage], fn func(ctx context.Context) error) error
}

// Queue is one inbound queue with its consumer key and its handlers by type, in module order.
type Queue struct {
	Name     string
	URL      string
	Consumer string
	Handlers map[string][]Handler
}

type Dispatcher struct {
	queue   Queue
	inbox   Claimer
	cache   port.Cache
	dlq     events.DLQPublisher
	metrics port.Metrics
	log     port.Logger
	now     func() time.Time
}

func NewDispatcher(q Queue, inbox Claimer, cache port.Cache, dlq events.DLQPublisher, m port.Metrics, log port.Logger) *Dispatcher {
	return &Dispatcher{queue: q, inbox: inbox, cache: cache, dlq: dlq, metrics: m, log: log, now: time.Now}
}

// Handle is the consumer's handler. A returned error leaves the message on the queue for redelivery.
func (d *Dispatcher) Handle(ctx context.Context, env events.Envelope[json.RawMessage]) error {
	var tenant uuid.UUID
	var err error
	if env.TenantID != "" {
		tenant, err = uuid.Parse(env.TenantID)
	}
	if err != nil || env.ID == "" {
		return d.deadLetter(ctx, env, ReasonInvalidEnvelope)
	}
	if env.Timestamp.After(d.now().Add(futureLimit)) {
		return d.deadLetter(ctx, env, ReasonFutureTime)
	}
	ev := Event{ID: env.ID, Type: env.Type, TenantID: tenant, Time: env.Timestamp, Subject: env.Subject, Data: env.Payload}
	handlers := d.queue.Handlers[env.Type]
	prepared := make([]any, len(handlers))
	for i, h := range handlers {
		if h.Prepare == nil {
			continue
		}
		if prepared[i], err = h.Prepare(ctx, ev); err != nil {
			return d.failed(ctx, env, err)
		}
	}
	var keys []string
	claimed := false
	err = d.inbox.Process(ctx, d.queue.Consumer, env, func(ctx context.Context) error {
		keys, claimed = keys[:0], true
		if len(handlers) == 0 {
			d.metrics.InboundUnknownType(d.queue.Name, env.Type)
			d.log.Warn("inbound event of an unknown type", map[string]any{"queue": d.queue.Name, "type": env.Type, "event_id": env.ID})
			return nil
		}
		for i, h := range handlers {
			if h.Apply == nil {
				continue
			}
			k, err := h.Apply(ctx, ev, prepared[i])
			if err != nil {
				return err
			}
			keys = append(keys, k...)
		}
		return nil
	})
	if err != nil {
		return d.failed(ctx, env, err)
	}
	if len(keys) > 0 {
		d.cache.Delete(ctx, keys...)
	}
	for i, h := range handlers {
		if h.After == nil || !claimed {
			continue
		}
		if err := h.After(ctx, ev, prepared[i]); err != nil {
			d.metrics.ConsumerAfterStepFailure(env.Type)
			d.log.Warn("after-commit step of an inbound event failed", map[string]any{
				"queue": d.queue.Name, "type": env.Type, "event_id": env.ID, "error": err.Error(),
			})
		}
	}
	return nil
}

// failed dead-letters a poison payload and returns any other error for redelivery.
func (d *Dispatcher) failed(ctx context.Context, env events.Envelope[json.RawMessage], err error) error {
	if errors.Is(err, ErrPoison) {
		return d.deadLetter(ctx, env, ReasonSchemaViolation)
	}
	return err
}

// deadLetter forwards the original transport message to the queue's DLQ; the consumer then deletes it.
func (d *Dispatcher) deadLetter(ctx context.Context, env events.Envelope[json.RawMessage], reason string) error {
	d.log.Warn("inbound event dead-lettered", map[string]any{"queue": d.queue.Name, "type": env.Type, "event_id": env.ID, "reason": reason})
	src, ok := events.SourceMessageFromContext(ctx)
	if !ok {
		return errors.New("consumer: no source message to dead-letter")
	}
	return d.dlq.SendToDLQ(ctx, src.QueueURL, src.Body, src.Attributes, reason)
}

// Decode reads an event's payload; a payload that does not decode is poison.
func Decode[T any](ev Event) (T, error) {
	var v T
	if err := json.Unmarshal(ev.Data, &v); err != nil {
		return v, errors.Join(ErrPoison, err)
	}
	return v, nil
}
