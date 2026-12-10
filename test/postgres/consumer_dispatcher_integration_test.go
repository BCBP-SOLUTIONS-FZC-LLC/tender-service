//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events/mock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

type unknownTypes struct {
	port.NopMetrics
	seen []string
}

func (u *unknownTypes) InboundUnknownType(queue, eventType string) {
	u.seen = append(u.seen, queue+"/"+eventType)
}

func envelope(tenant, eventType string, data any) events.Envelope[json.RawMessage] {
	b, _ := json.Marshal(data)
	return events.Envelope[json.RawMessage]{
		ID: uuid.NewString(), Type: eventType, Source: "test", TenantID: tenant, Timestamp: time.Now(), Payload: b,
	}
}

func TestDispatcher(t *testing.T) {
	ctx := context.Background()
	pool := tenantPool(t, postgres.RoleLoop)
	inbox, err := postgres.NewInbox(pool, "llm_document")
	require.NoError(t, err)
	cache := mocks.NewMockCache(gomock.NewController(t))
	var deleted []string
	cache.EXPECT().Delete(gomock.Any(), gomock.Any()).Do(func(_ context.Context, keys ...string) { deleted = append(deleted, keys...) }).AnyTimes()
	dlq, metrics := &mock.DLQPublisher{}, &unknownTypes{}
	tenant := uuid.New()
	tid := uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tid, tenant))

	var applied int
	fail := errors.New("handler failed")
	var failNext bool
	handler := consumer.Handler{Apply: func(ctx context.Context, ev consumer.Event, _ any) ([]string, error) {
		tx, ok := postgres.TxFrom(ctx)
		require.True(t, ok, "the handler runs in the inbox transaction")
		var title string
		require.NoError(t, tx.QueryRow(ctx, `SELECT title FROM tender WHERE id = $1`, tid).Scan(&title), "with the envelope's tenant set")
		applied++
		if failNext {
			return nil, fail
		}
		return []string{"tnd:x:" + ev.TenantID.String()}, nil
	}}
	d := consumer.NewDispatcher(consumer.Queue{Name: "llm-document-tender-q", Consumer: "llm_document",
		Handlers: map[string][]consumer.Handler{"DocumentIndexed": {handler}}}, inbox, cache, dlq, metrics, nopLog{})
	c := &mock.Consumer{QueueURL: "https://sqs.test/llm-document-tender-q"}
	c.SetHandler(d.Handle)

	env := envelope(tenant.String(), "DocumentIndexed", map[string]string{"document_version_id": uuid.NewString()})
	require.NoError(t, c.Inject(env))
	require.NoError(t, c.Inject(env))
	assert.Equal(t, 1, applied, "a repeated envelope is claimed once and applied once")
	assert.Equal(t, []string{"tnd:x:" + tenant.String()}, deleted, "keys are deleted after the commit")

	failNext = true
	failing := envelope(tenant.String(), "DocumentIndexed", map[string]string{})
	assert.ErrorIs(t, c.Inject(failing), fail)
	failNext = false
	require.NoError(t, c.Inject(failing), "a failed handler rolls back its claim, so redelivery applies it")
	assert.Equal(t, 3, applied)

	require.NoError(t, c.Inject(envelope(tenant.String(), "DocumentRenamed", map[string]string{})))
	assert.Equal(t, []string{"llm-document-tender-q/DocumentRenamed"}, metrics.seen, "an unknown type is claimed and counted")

	require.NoError(t, c.Inject(envelope("not-a-uuid", "DocumentIndexed", map[string]string{})))
	future := envelope(tenant.String(), "DocumentIndexed", map[string]string{})
	future.Timestamp = time.Now().Add(10 * time.Minute)
	require.NoError(t, c.Inject(future))
	poison := envelope(tenant.String(), "DocumentIndexed", map[string]string{})
	d2 := consumer.NewDispatcher(consumer.Queue{Name: "q", Consumer: "llm_document", Handlers: map[string][]consumer.Handler{
		"DocumentIndexed": {{Apply: func(context.Context, consumer.Event, any) ([]string, error) { return nil, consumer.ErrPoison }}},
	}}, inbox, cache, dlq, metrics, nopLog{})
	c.SetHandler(d2.Handle)
	require.NoError(t, c.Inject(poison))
	var reasons []string
	for _, m := range dlq.Sent() {
		reasons = append(reasons, m.Reason)
	}
	assert.Equal(t, []string{consumer.ReasonInvalidEnvelope, consumer.ReasonFutureTime, consumer.ReasonSchemaViolation}, reasons)
	var claimed bool
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM processed_events WHERE event_id = $1)`, poison.ID).Scan(&claimed))
	assert.False(t, claimed, "a dead-lettered event is not recorded as processed")
}

func TestAfterStepRunsOnceTheClaimCommits(t *testing.T) {
	pool := tenantPool(t, postgres.RoleLoop)
	inbox, err := postgres.NewInbox(pool, "membership")
	require.NoError(t, err)
	var order []string
	handler := consumer.Handler{
		Apply: func(context.Context, consumer.Event, any) ([]string, error) {
			order = append(order, "apply")
			return nil, nil
		},
		After: func(ctx context.Context, _ consumer.Event, _ any) error {
			_, inTx := postgres.TxFrom(ctx)
			assert.False(t, inTx, "the after step runs outside the inbox transaction")
			order = append(order, "after")
			return errors.New("peer down")
		},
	}
	readOnly := consumer.Handler{After: func(context.Context, consumer.Event, any) error {
		order = append(order, "after-only")
		return nil
	}}
	d := consumer.NewDispatcher(consumer.Queue{Name: "membership-tender-q", Consumer: "membership",
		Handlers: map[string][]consumer.Handler{"MembershipRevoked": {handler, readOnly}}},
		inbox, mocks.NewMockCache(gomock.NewController(t)), &mock.DLQPublisher{}, &unknownTypes{}, nopLog{})
	c := &mock.Consumer{QueueURL: "https://sqs.test/membership-tender-q"}
	c.SetHandler(d.Handle)

	env := envelope(uuid.NewString(), "MembershipRevoked", map[string]string{"user_id": uuid.NewString()})
	require.NoError(t, c.Inject(env), "a failed after step is logged and the message is acknowledged, since the claim stands")
	require.NoError(t, c.Inject(env))
	assert.Equal(t, []string{"apply", "after", "after-only"}, order, "a handler with no apply step runs only after; a repeat runs nothing")
}
