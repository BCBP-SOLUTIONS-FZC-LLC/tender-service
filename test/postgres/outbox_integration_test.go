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

func ignoreCancel(err error) error {
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
