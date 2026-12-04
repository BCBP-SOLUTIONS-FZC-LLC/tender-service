//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func TestDeadlineDailyJob(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant, thirty := uuid.New(), uuid.New()
	_, err := db.Exec(ctx, `INSERT INTO tenant_settings (tenant_id, won_review_days) VALUES ($1, 30)`, thirty)
	require.NoError(t, err)

	// A date or a state change that lies a whole number of periods plus one hour before the run puts a repeat
	// boundary an hour inside the 49-hour window.
	lapseActive := seedTender(t, db, tenant, "active", map[string]string{
		"submission_deadline": "now() - interval '14 days' - interval '1 hour'", "state_changed_at": "now() - interval '30 days'",
	})
	lapseSubmitted := seedTender(t, db, tenant, "submitted", map[string]string{
		"offer_valid_until": "now() - interval '7 days' - interval '1 hour'", "state_changed_at": "now() - interval '30 days'",
	})
	held := seedTender(t, db, tenant, "on_hold", map[string]string{
		"submission_deadline": "now() - interval '14 days' - interval '1 hour'", "state_changed_at": "now() - interval '30 days'",
	})
	between := seedTender(t, db, tenant, "active", map[string]string{
		"submission_deadline": "now() - interval '10 days'", "state_changed_at": "now() - interval '30 days'",
	})
	wonDefault := seedTender(t, db, tenant, "won", map[string]string{"state_changed_at": "now() - interval '90 days' - interval '1 hour'"})
	wonThirty := seedTender(t, db, thirty, "won", map[string]string{"state_changed_at": "now() - interval '60 days' - interval '1 hour'"})
	wonNow := seedTender(t, db, tenant, "won", nil)

	pool := tenantPool(t, postgres.RoleLoop)
	job := svclc.NewProposals(postgres.NewTransactor(pool), pglc.NewStore(pool), postgres.NewOutbox(), nopLog{}, 2).
		WithClock(func() time.Time { return dbNow(t) })
	before := dbNow(t)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	after := dbNow(t)

	one := func(id uuid.UUID) approaching {
		events := approachingEvents(t, db, id)
		require.Len(t, events, 1)
		return events[0]
	}
	proposed := func(id uuid.UUID) *time.Time {
		var at *time.Time
		require.NoError(t, db.QueryRow(ctx, `SELECT lapse_proposed_at FROM tender WHERE id = $1`, id).Scan(&at))
		return at
	}
	e := one(lapseActive)
	assert.Equal(t, "lapse_proposal", e.Kind)
	require.NotNil(t, e.Repeat)
	assert.Equal(t, 2, *e.Repeat, "two weeks after the deadline")
	assert.Equal(t, "submission_deadline", e.Basis)
	assert.Nil(t, e.WarnDays)
	require.NotNil(t, proposed(lapseActive), "a lapse proposal sets lapse_proposed_at")
	assertDBTimeBetween(t, before, after, 0, *proposed(lapseActive), "lapse_proposed_at")

	e = one(lapseSubmitted)
	assert.Equal(t, "lapse_proposal", e.Kind)
	assert.Equal(t, 1, *e.Repeat)
	assert.Equal(t, "offer_validity", e.Basis, "a Submitted Tender rests on its offer validity end")

	e = one(wonDefault)
	assert.Equal(t, "won_review", e.Kind)
	assert.Equal(t, 1, *e.Repeat)
	assert.Empty(t, e.Basis)
	assert.Nil(t, proposed(wonDefault), "a Won review is not a lapse proposal")
	assert.Equal(t, 2, *one(wonThirty).Repeat, "the tenant's own review period")

	for name, id := range map[string]uuid.UUID{"a held Tender": held, "between two repeats": between, "a Tender won this hour": wonNow} {
		assert.Empty(t, approachingEvents(t, db, id), name)
	}
	assert.Nil(t, proposed(held))

	first := *proposed(lapseActive)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	for _, id := range []uuid.UUID{lapseActive, lapseSubmitted, wonDefault, wonThirty} {
		assert.Len(t, approachingEvents(t, db, id), 1, "a repeat run publishes nothing")
	}
	assert.True(t, first.Equal(*proposed(lapseActive)), "a repeat run leaves lapse_proposed_at as it was")
}
