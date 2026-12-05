//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// grantsFor allows the users it holds and no one else.
type grantsFor map[uuid.UUID]bool

func (g grantsFor) Check(_ context.Context, _, _, userID uuid.UUID, _ bool) (access.Grant, error) {
	if g[userID] {
		return access.Grant{Level: access.LevelEdit}, nil
	}
	return access.Grant{}, nil
}

func (g grantsFor) BatchCheck(context.Context, uuid.UUID, []port.GrantPair) ([]access.Grant, error) {
	return nil, nil
}

func TestGrantChecksAfterReassignAndRevoke(t *testing.T) {
	e := newVersionsEnv(t)
	tid := e.tender(t)
	stage := insertStage(t, e.id.TenantID, tid, "bid_preparation", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
	allowed, lacking := uuid.New(), uuid.New()
	step := uuid.New()
	engine := &fakeEngine{steps: []portlc.Step{{ID: step, InstanceID: instance, NodeKey: "Eng/Prep", Status: "READY", Holders: []uuid.UUID{lacking}}}}
	pool := tenantPool(t, postgres.RoleApp)
	checks := svclc.NewGrantChecks(postgres.NewTransactor(pool), pglc.NewStore(pool), grantsFor{allowed: true}, engine, postgres.NewOutbox())
	ctx := context.Background()

	require.NoError(t, checks.Reassigned(ctx, e.id.TenantID, tid, stage, step, lacking))
	assert.NotContains(t, outboxTypes(t, tid.String()), "TenderGrantRequired", "an ordinary Tender needs no grant check")
	_, err := admin(t).Exec(ctx, `UPDATE tender SET restricted = true WHERE id = $1`, tid)
	require.NoError(t, err)
	require.NoError(t, checks.Reassigned(ctx, e.id.TenantID, tid, stage, step, allowed))
	assert.NotContains(t, outboxTypes(t, tid.String()), "TenderGrantRequired", "an assignee with a grant at the step's level")
	require.NoError(t, checks.Reassigned(ctx, e.id.TenantID, tid, stage, step, lacking))
	require.NoError(t, checks.MembershipRevoked(ctx, e.id.TenantID, lacking))
	rows, err := admin(t).Query(ctx, `SELECT payload::jsonb -> 'data' ->> 'reason' FROM outbox_events WHERE ordering_key = $1
		AND event_type = 'TenderGrantRequired' ORDER BY id`, tid.String())
	require.NoError(t, err)
	defer rows.Close()
	var reasons []string
	for rows.Next() {
		var r string
		require.NoError(t, rows.Scan(&r))
		reasons = append(reasons, r)
	}
	assert.ElementsMatch(t, []string{"reassigned_without_grant", "membership_revoked"}, reasons, "§6.2.1.30, §6.2.1.32")
}
