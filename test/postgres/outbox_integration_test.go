//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events/mock"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/outbox"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func TestRelayPublishesInCommitOrderPerTender(t *testing.T) {
	ctx := context.Background()
	_, err := admin(t).Exec(ctx, `GRANT SELECT, INSERT, UPDATE, DELETE ON outbox_events, outbox_dead_letters TO tender_relay`)
	require.NoError(t, err)

	tenant, tender := uuid.New(), uuid.New()
	app := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
	out := postgres.NewOutbox()
	for _, eventType := range []string{"TenderReceived", "TenderAccepted", "TenderHeld"} {
		require.NoError(t, app.RunInTenantTx(ctx, tenant, func(ctx context.Context) error {
			return out.Enqueue(ctx, port.Event{Type: eventType, TenantID: tenant, OrderingKey: tender, Subject: tender.String(),
				Payload: map[string]any{"tender_id": tender}})
		}))
	}

	relayPool, err := pgcommon.NewPool(ctx, pgcommon.Config{DSN: roleDSN("tender_relay", "tender"), PoolName: "relay", MaxConns: 2})
	require.NoError(t, err)
	t.Cleanup(relayPool.Close)
	pub := &mock.Publisher{}
	runner, err := outbox.NewRunner(outbox.Config{Pool: relayPool, Publisher: pub, Logger: nopLog{}, PollInterval: 20 * time.Millisecond, BatchSize: 50})
	require.NoError(t, err)
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- runner.Start(runCtx) }()
	mine := func() []string {
		var types []string
		for _, env := range pub.Published() {
			if env.Subject == tender.String() {
				types = append(types, env.Type)
			}
		}
		return types
	}
	assert.Eventually(t, func() bool { return len(mine()) == 3 }, 30*time.Second, 20*time.Millisecond)
	cancel()
	assert.NoError(t, ignoreCancel(<-done))

	types := mine()
	for _, env := range pub.Published() {
		if env.Subject != tender.String() {
			continue
		}
		assert.Equal(t, tenant.String(), env.TenantID)
		assert.Equal(t, "1", env.SchemaVersion)
	}
	assert.Equal(t, []string{"TenderReceived", "TenderAccepted", "TenderHeld"}, types, "one Tender's events publish in commit order")
	var pending int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND published_at IS NULL`,
		tender.String()).Scan(&pending))
	assert.Zero(t, pending)
}

func TestOutboxEnqueuesWithoutAnOrderingKeyAndRefusesWhatItCannotEncode(t *testing.T) {
	ctx := context.Background()
	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
	out := postgres.NewOutbox()
	tenant, subject := uuid.New(), uuid.NewString()
	rowsOf := func(subject string) (rows int, ordered int) {
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*), count(ordering_key) FROM outbox_events WHERE payload::jsonb ->> 'subject' = $1`,
			subject).Scan(&rows, &ordered))
		return rows, ordered
	}

	require.NoError(t, tx.RunInTenantTx(ctx, tenant, func(ctx context.Context) error {
		return out.Enqueue(ctx, port.Event{Type: "TenderReceived", TenantID: tenant, Subject: subject, Payload: map[string]any{"n": 1}})
	}))
	rows, ordered := rowsOf(subject)
	assert.Equal(t, 1, rows)
	assert.Zero(t, ordered, "an event with no ordering key is queued unordered")

	assert.ErrorIs(t, out.Enqueue(ctx, port.Event{Type: "TenderReceived", TenantID: tenant, Subject: subject}), postgres.ErrNoTx)
	keyed := uuid.NewString()
	require.NoError(t, tx.RunInTenantTx(ctx, tenant, func(ctx context.Context) error {
		return out.Enqueue(ctx, port.Event{Type: "TenderReceived", TenantID: tenant, Subject: keyed, OrderingKey: tenant, Payload: map[string]any{}})
	}))
	rows, ordered = rowsOf(keyed)
	assert.Equal(t, []int{1, 1}, []int{rows, ordered}, "an event with an ordering key is queued ordered")

	unencodable := port.Event{Type: "TenderReceived", TenantID: tenant, Subject: "unencodable-" + subject, Payload: func() {}}
	err := tx.RunInTenantTx(ctx, tenant, func(ctx context.Context) error { return out.Enqueue(ctx, unencodable) })
	assert.ErrorContains(t, err, "encode TenderReceived")
	err = tx.RunInTenantTx(ctx, tenant, func(ctx context.Context) error {
		_, e := out.EnqueueOnce(ctx, uuid.New(), unencodable)
		return e
	})
	assert.ErrorContains(t, err, "encode TenderReceived")
	rows, _ = rowsOf(unencodable.Subject)
	assert.Zero(t, rows, "nothing is queued for a payload that cannot be encoded")
}

func TestOutboxEnqueueOnceIsIdempotentPerEnvelopeID(t *testing.T) {
	ctx := context.Background()
	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
	out := postgres.NewOutbox()
	tenant, subject, id := uuid.New(), uuid.NewString(), uuid.New()
	ev := port.Event{Type: "TenderDeadlineApproaching", TenantID: tenant, Subject: subject, Payload: map[string]any{"n": 1}}

	var first, second bool
	require.NoError(t, tx.RunInTenantTx(ctx, tenant, func(ctx context.Context) error {
		var err error
		first, err = out.EnqueueOnce(ctx, id, ev)
		return err
	}))
	require.NoError(t, tx.RunInTenantTx(ctx, tenant, func(ctx context.Context) error {
		var err error
		second, err = out.EnqueueOnce(ctx, id, ev)
		return err
	}))
	assert.True(t, first, "the first call queues the event")
	assert.False(t, second, "a second call under the same envelope id queues nothing (§8.4 rule 7)")
	var rows int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE payload::jsonb ->> 'subject' = $1`, subject).Scan(&rows))
	assert.Equal(t, 1, rows)
}

func TestOutboxNamesTheStatementThatFailed(t *testing.T) {
	tx := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
	out := postgres.NewOutbox()
	tenant := uuid.New()
	ev := port.Event{Type: "TenderReceived", TenantID: tenant, OrderingKey: uuid.New(), Payload: map[string]any{"n": 1}}
	var enqueue, once error
	err := tx.RunInTenantTx(context.Background(), tenant, func(ctx context.Context) error {
		poisonTx(t, ctx)
		enqueue = out.Enqueue(ctx, ev)
		_, once = out.EnqueueOnce(ctx, uuid.New(), ev)
		return errPoisoned
	})
	require.ErrorIs(t, err, errPoisoned)
	assert.ErrorContains(t, enqueue, "enqueue TenderReceived")
	assert.ErrorContains(t, once, "savepoint", "a failed transaction refuses the savepoint")
}

func ignoreCancel(err error) error {
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
