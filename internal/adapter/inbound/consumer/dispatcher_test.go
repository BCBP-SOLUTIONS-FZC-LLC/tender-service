package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events/mock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

type nopLogger struct{}

func (nopLogger) Debug(string, map[string]any) {}
func (nopLogger) Info(string, map[string]any)  {}
func (nopLogger) Warn(string, map[string]any)  {}
func (nopLogger) Error(string, map[string]any) {}

// countingClaimer runs the handlers' transaction function once, as the inbox does for a first delivery.
type countingClaimer struct{ calls int }

func (c *countingClaimer) Process(ctx context.Context, _ string, _ events.Envelope[json.RawMessage], fn func(context.Context) error) error {
	c.calls++
	return fn(ctx)
}

// testEvent is an event of the type for the tenant with the raw payload.
func testEvent(eventType string, tenant uuid.UUID, data string) Event {
	return Event{ID: uuid.NewString(), Type: eventType, TenantID: tenant, Data: json.RawMessage(data)}
}

func envelopeOf(tenant uuid.UUID, eventType string) events.Envelope[json.RawMessage] {
	return events.Envelope[json.RawMessage]{
		ID: uuid.NewString(), Type: eventType, Source: "test", TenantID: tenant.String(),
		Timestamp: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC), Payload: json.RawMessage(`{}`),
	}
}

func TestPrepareFailureLeavesTheMessageUnclaimed(t *testing.T) {
	peerDown := errors.New("engine unreachable")
	prepareErr := peerDown
	claimer, dlq := &countingClaimer{}, &mock.DLQPublisher{}
	applied := 0
	d := NewDispatcher(Queue{Name: "q", Consumer: "wf_workflow", Handlers: map[string][]Handler{"T": {{
		Prepare: func(context.Context, Event) (any, error) { return nil, prepareErr },
		Apply:   func(context.Context, Event, any) ([]string, error) { applied++; return nil, nil },
	}}}}, claimer, nil, dlq, port.NopMetrics{}, nopLogger{})
	d.now = func() time.Time { return time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC) }
	c := &mock.Consumer{QueueURL: "https://sqs.test/q"}
	c.SetHandler(d.Handle)

	assert.ErrorIs(t, c.Inject(envelopeOf(uuid.New(), "T")), peerDown, "a failed peer read returns the error so the queue redelivers")
	assert.Zero(t, claimer.calls, "no claim is taken before the reads succeed")
	assert.Zero(t, applied)
	assert.Empty(t, dlq.Sent())

	prepareErr = ErrPoison
	require.NoError(t, c.Inject(envelopeOf(uuid.New(), "T")), "a poison prepare is dead-lettered and acknowledged")
	sent := dlq.Sent()
	require.Len(t, sent, 1)
	assert.Equal(t, "schema_violation", sent[0].Reason, "the DLQReason the LLD names (§6.3.2 step 2)")
	assert.Zero(t, claimer.calls)
}

func TestDeadLetterWithoutTheSourceMessageFails(t *testing.T) {
	dlq := &mock.DLQPublisher{}
	d := NewDispatcher(Queue{Name: "q", Consumer: "wf_workflow"}, &countingClaimer{}, nil, dlq, port.NopMetrics{}, nopLogger{})

	err := d.Handle(context.Background(), events.Envelope[json.RawMessage]{ID: "e-1", Type: "T", TenantID: "not-a-uuid"})
	require.Error(t, err, "an envelope that cannot be forwarded is returned for redelivery, not dropped")
	assert.NotErrorIs(t, err, ErrPoison)
	assert.Empty(t, dlq.Sent())
}

type afterStepSpy struct {
	port.NopMetrics
	failed []string
}

func (s *afterStepSpy) ConsumerAfterStepFailure(eventType string) {
	s.failed = append(s.failed, eventType)
}

func TestFailedAfterStepIsCountedAndAcknowledged(t *testing.T) {
	spy, dlq := &afterStepSpy{}, &mock.DLQPublisher{}
	d := NewDispatcher(Queue{Name: "q", Consumer: "membership", Handlers: map[string][]Handler{
		"Failing": {{After: func(context.Context, Event, any) error { return errors.New("acl down") }}},
		"Fine":    {{After: func(context.Context, Event, any) error { return nil }}},
	}}, &countingClaimer{}, nil, dlq, spy, nopLogger{})
	d.now = func() time.Time { return time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC) }
	c := &mock.Consumer{QueueURL: "https://sqs.test/q"}
	c.SetHandler(d.Handle)

	require.NoError(t, c.Inject(envelopeOf(uuid.New(), "Fine")))
	assert.Empty(t, spy.failed)

	require.NoError(t, c.Inject(envelopeOf(uuid.New(), "Failing")), "the message is acknowledged")
	assert.Equal(t, []string{"Failing"}, spy.failed)
	assert.Empty(t, dlq.Sent())
}

// rerunClaimer runs the transaction function twice, as a deadlock does: the first run is rolled back.
type rerunClaimer struct{}

func (rerunClaimer) Process(ctx context.Context, _ string, _ events.Envelope[json.RawMessage], fn func(context.Context) error) error {
	if err := fn(ctx); err != nil {
		return err
	}
	return fn(ctx)
}

func TestAFailedHandlerStopsTheRestAndDeletesNoKey(t *testing.T) {
	down := errors.New("database down")
	var applied []string
	apply := func(name string, err error) Handler {
		return Handler{Apply: func(context.Context, Event, any) ([]string, error) {
			applied = append(applied, name)
			return []string{"key-" + name}, err
		}}
	}
	after := Handler{After: func(context.Context, Event, any) error { applied = append(applied, "after"); return nil }}
	// The strict cache mock expects no call, so a deleted key fails the test.
	cache := mocks.NewMockCache(gomock.NewController(t))
	d := NewDispatcher(Queue{Name: "q", Consumer: "membership", Handlers: map[string][]Handler{
		"T": {apply("first", nil), apply("second", down), apply("third", nil), after},
	}}, &countingClaimer{}, cache, &mock.DLQPublisher{}, port.NopMetrics{}, nopLogger{})
	d.now = func() time.Time { return time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC) }

	err := d.Handle(context.Background(), envelopeOf(uuid.New(), "T"))

	require.ErrorIs(t, err, down, "the queue delivers the event again")
	assert.Equal(t, []string{"first", "second"}, applied)
}

func TestARerunTransactionDeletesTheKeysOfItsLastRunOnly(t *testing.T) {
	run := 0
	cache := mocks.NewMockCache(gomock.NewController(t))
	cache.EXPECT().Delete(gomock.Any(), "run-2").Times(1)
	d := NewDispatcher(Queue{Name: "q", Consumer: "membership", Handlers: map[string][]Handler{"T": {{
		Apply: func(context.Context, Event, any) ([]string, error) {
			run++
			return []string{"run-" + strconv.Itoa(run)}, nil
		},
	}}}}, rerunClaimer{}, cache, &mock.DLQPublisher{}, port.NopMetrics{}, nopLogger{})
	d.now = func() time.Time { return time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC) }

	require.NoError(t, d.Handle(context.Background(), envelopeOf(uuid.New(), "T")))

	assert.Equal(t, 2, run, "the transaction did run twice")
}

func TestEnvelopeChecksBeforeAnyHandlerRuns(t *testing.T) {
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		mutate func(*events.Envelope[json.RawMessage])
		reason string // empty when the event is processed
	}{
		{name: "an event about every tenant", mutate: func(e *events.Envelope[json.RawMessage]) { e.TenantID = "" }},
		{name: "exactly 300 seconds ahead", mutate: func(e *events.Envelope[json.RawMessage]) { e.Timestamp = now.Add(300 * time.Second) }},
		{name: "a nanosecond more", reason: ReasonFutureTime,
			mutate: func(e *events.Envelope[json.RawMessage]) { e.Timestamp = now.Add(300*time.Second + time.Nanosecond) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claimer, dlq := &countingClaimer{}, &mock.DLQPublisher{}
			var seen []uuid.UUID
			d := NewDispatcher(Queue{Name: "q", Consumer: "wf_workflow", Handlers: map[string][]Handler{"T": {{
				Apply: func(_ context.Context, ev Event, _ any) ([]string, error) {
					seen = append(seen, ev.TenantID)
					return nil, nil
				},
			}}}}, claimer, nil, dlq, port.NopMetrics{}, nopLogger{})
			d.now = func() time.Time { return now }
			c := &mock.Consumer{QueueURL: "https://sqs.test/q"}
			c.SetHandler(d.Handle)
			env := envelopeOf(uuid.New(), "T")
			tc.mutate(&env)

			require.NoError(t, c.Inject(env))

			if tc.reason == "" {
				assert.Len(t, seen, 1)
				assert.Empty(t, dlq.Sent())
				if env.TenantID == "" {
					assert.Equal(t, uuid.Nil, seen[0])
				}
				return
			}
			assert.Empty(t, seen)
			assert.Zero(t, claimer.calls, "no claim is made")
			require.Len(t, dlq.Sent(), 1)
			assert.Equal(t, tc.reason, dlq.Sent()[0].Reason)
		})
	}
}
