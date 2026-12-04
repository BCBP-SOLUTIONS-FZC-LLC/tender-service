package postgres

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func TestEnvelope(t *testing.T) {
	tenant, user := uuid.New(), uuid.New()
	ctx := identity.With(context.Background(), identity.Identity{TenantID: tenant, UserID: user, CorrelationID: "cor-1"})
	tests := []struct {
		name      string
		ctx       context.Context
		ev        port.Event
		actor     string
		userAgent string
	}{
		{name: "a person's act carries the person (§6.1)", ctx: ctx, ev: port.Event{Type: "TenderReceived", TenantID: tenant, Subject: "t", Payload: map[string]int{"chain_seq": 1}}, actor: user.String()},
		{name: "a scheduled job's event", ctx: context.Background(), ev: port.Event{Type: "TenderLapsed", TenantID: tenant, Job: "deadline"}, userAgent: "tender-service/deadline"},
		{name: "a service caller", ctx: identity.With(context.Background(), identity.Identity{System: true}), ev: port.Event{Type: "TenderRestricted", TenantID: tenant}, actor: "iam-system"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, err := envelope(tt.ctx, tt.ev)
			require.NoError(t, err)
			assert.Equal(t, tt.ev.Type, env.Type)
			assert.Equal(t, Source, env.Source)
			assert.Equal(t, tenant.String(), env.TenantID)
			assert.Equal(t, tt.actor, env.Actor)
			assert.Equal(t, tt.userAgent, env.UserAgent)
			assert.NotEmpty(t, env.ID)
		})
	}
	env, err := envelope(ctx, port.Event{Type: "X", Payload: map[string]int{"a": 1}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"a":1}`, string(env.Payload))
	assert.Equal(t, "cor-1", env.CorrelationID)
	assert.Equal(t, "1", env.SchemaVersion, "specversion stays 1 (§6.1)")

	_, err = envelope(ctx, port.Event{Type: "X", Payload: func() {}})
	assert.ErrorContains(t, err, "encode X")
	assert.ErrorIs(t, NewOutbox().Enqueue(ctx, port.Event{}), ErrNoTx)
}
