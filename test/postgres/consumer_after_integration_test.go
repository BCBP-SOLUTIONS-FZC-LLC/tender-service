//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events/mock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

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
