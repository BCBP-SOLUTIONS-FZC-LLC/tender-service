//go:build integration

package postgres_test

import (
	"context"
	"fmt"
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
	_, err := db.Exec(ctx, `INSERT INTO tenant_settings (tenant_id, won_review_days) VALUES ($1, 45)`, thirty)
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
	wonDefault := seedTender(t, db, tenant, "won", map[string]string{"state_changed_at": "now() - interval '30 days' - interval '1 hour'"})
	wonThirty := seedTender(t, db, thirty, "won", map[string]string{"state_changed_at": "now() - interval '90 days' - interval '1 hour'"})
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

func TestDeadlineDailyJobProposesAgainAfterAStateMoveInsideTheOutboxRetention(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant := uuid.New()
	dropCandidatesAtEnd(t, tenant)
	id := seedTender(t, db, tenant, "active", map[string]string{
		"submission_deadline": "now() - interval '1 hour'", "state_changed_at": "now() - interval '30 days'",
	})
	pool := tenantPool(t, postgres.RoleLoop)
	job := svclc.NewProposals(postgres.NewTransactor(pool), pglc.NewStore(pool), postgres.NewOutbox(), nopLog{}, 500).
		WithClock(func() time.Time { return dbNow(t) })
	_, err := job.RunOnce(ctx)
	require.NoError(t, err)
	require.Len(t, approachingEvents(t, db, id), 1, "the deadline itself is the first lapse proposal")

	_, err = db.Exec(ctx, `UPDATE tender SET state_changed_at = clock_timestamp() WHERE id = $1`, id)
	require.NoError(t, err)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)

	assert.Len(t, approachingEvents(t, db, id), 2, "the state move starts a new count and its first boundary is proposed")
	var confirmable bool
	require.NoError(t, db.QueryRow(ctx, `SELECT lapse_proposed_at >= state_changed_at FROM tender WHERE id = $1`, id).Scan(&confirmable))
	assert.True(t, confirmable, "the new proposal is recorded after the state move, so the lapse can be confirmed")
}

// dropCandidatesAtEnd takes the tenants' Tenders out of the daily claims when the test ends: no lapse date and a state
// change of this moment put no repeat boundary in a later pass of another test.
func dropCandidatesAtEnd(t *testing.T, tenants ...uuid.UUID) {
	t.Helper()
	t.Cleanup(func() {
		for _, tenant := range tenants {
			_, err := admin(t).Exec(context.Background(),
				`UPDATE tender SET submission_deadline = NULL, offer_valid_until = NULL, state_changed_at = now() WHERE tenant_id = $1`, tenant)
			assert.NoError(t, err)
		}
	})
}

func TestDeadlineDailyJobLeavesACandidateWhoseProposalFailsAndProposesTheOthers(t *testing.T) {
	cases := []struct {
		name  string
		state string
		dates map[string]string
		kind  string
	}{
		{"a lapse proposal", "active", map[string]string{
			"submission_deadline": "now() - interval '14 days' - interval '1 hour'", "state_changed_at": "now() - interval '30 days'",
		}, "lapse_proposal"},
		{"a Won review", "won", map[string]string{"state_changed_at": "now() - interval '30 days' - interval '1 hour'"}, "won_review"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := admin(t)
			tenant := uuid.New()
			dropCandidatesAtEnd(t, tenant)
			// The claim reads a tenant's Tenders by id, so the failing one is the first of the three and the others come after it.
			failing, rest := firstByID(seedTender(t, db, tenant, tc.state, tc.dates), seedTender(t, db, tenant, tc.state, tc.dates),
				seedTender(t, db, tenant, tc.state, tc.dates))
			before, after := rest[0], rest[1]

			pool := tenantPool(t, postgres.RoleLoop)
			store := newFaultyDeadlines(pglc.NewStore(pool))
			store.failTender[failing] = errTenderRead
			log := &errorLog{}
			job := svclc.NewProposals(postgres.NewTransactor(pool), store, postgres.NewOutbox(), log, 2).WithClock(func() time.Time { return dbNow(t) })

			n, err := job.RunOnce(ctx)
			require.Error(t, err, "the run reports the candidate it left")
			assert.ErrorContains(t, err, "left for the next run")
			assert.GreaterOrEqual(t, n, 2, "the other two candidates are proposed, and the count is the published ones")
			assert.Len(t, approachingEvents(t, db, before), 1)
			assert.Len(t, approachingEvents(t, db, after), 1)
			assert.Empty(t, approachingEvents(t, db, failing))
			logged := log.loggedFor(failing)
			require.Len(t, logged, 1, "the failure is logged with its Tender")
			assert.Equal(t, tc.kind, logged[0]["kind"])
			assert.Contains(t, logged[0]["error"], errTenderRead.Error())
			assert.Empty(t, log.loggedFor(before))

			delete(store.failTender, failing)
			_, err = job.RunOnce(ctx)
			require.NoError(t, err)
			assert.Len(t, approachingEvents(t, db, failing), 1, "the next run proposes the candidate it left")
			assert.Len(t, approachingEvents(t, db, before), 1, "and repeats nothing")
		})
	}
}

func TestDeadlineDailyJobEndsTheRunWhenAClaimFails(t *testing.T) {
	cases := []struct {
		name string
		// failing is the claim that fails from its first call; lapsePublish is whether the lapse candidate was proposed
		// before the claim failed, and reviewClaimed how many Won review claims were made.
		failing       string
		lapsePublish  bool
		reviewClaimed int
	}{
		{"the lapse claim fails", "lapses", false, 0},
		{"the Won review claim fails after the lapses were proposed", "reviews", true, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := admin(t)
			tenant := uuid.New()
			dropCandidatesAtEnd(t, tenant)
			lapse := seedTender(t, db, tenant, "active", map[string]string{
				"submission_deadline": "now() - interval '14 days' - interval '1 hour'", "state_changed_at": "now() - interval '30 days'",
			})

			pool := tenantPool(t, postgres.RoleLoop)
			store := newFaultyDeadlines(pglc.NewStore(pool))
			store.failClaim[tc.failing] = claimFault{from: 1, err: errClaimDown}
			job := svclc.NewProposals(postgres.NewTransactor(pool), store, postgres.NewOutbox(), nopLog{}, 500).WithClock(func() time.Time { return dbNow(t) })

			n, err := job.RunOnce(ctx)
			assert.ErrorIs(t, err, errClaimDown, "the claim's error is the run's")
			assert.Len(t, store.claimCalls("reviews"), tc.reviewClaimed)
			if tc.lapsePublish {
				assert.Positive(t, n, "the run answers the proposals it published before the claim failed")
				assert.Len(t, approachingEvents(t, db, lapse), 1, "the proposals published before the claim failed stay")
			} else {
				assert.Zero(t, n)
				assert.Empty(t, approachingEvents(t, db, lapse))
				assert.Zero(t, store.reads, "no candidate is read after the failed claim")
			}
		})
	}
}

func TestDeadlineDailyJobProposesNoLapseForATenderWaitingOnTheClientsAnswer(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant := uuid.New()
	dropCandidatesAtEnd(t, tenant)
	lapsed := map[string]string{"submission_deadline": "now() - interval '14 days' - interval '1 hour'", "state_changed_at": "now() - interval '30 days'"}

	// A response answers a Submission when its kind pairs with the Submission's and it was received at or after the send.
	cases := []struct {
		name  string
		state string
		sent  string
		// response is the kind of the response, none for no response, received the database time it was received at.
		response string
		received string
		proposed bool
	}{
		{"no Submission", "assessing", "", "", "", true},
		{"an unanswered prequalification", "assessing", "prequalification", "", "", false},
		{"an unanswered expression of interest", "assessing", "expression_of_interest", "", "", false},
		{"a prequalification with its result", "assessing", "prequalification", "qualification_result", "now()", true},
		{"an expression of interest with its reply", "assessing", "expression_of_interest", "eoi_reply", "now()", true},
		{"a prequalification with the reply of an expression of interest", "assessing", "prequalification", "eoi_reply", "now()", false},
		{"an expression of interest with a prequalification result", "assessing", "expression_of_interest", "qualification_result", "now()", false},
		{"a prequalification with a result from before it was sent", "assessing", "prequalification", "qualification_result", "now() - interval '2 days'", false},
		{"an unanswered clarification", "assessing", "clarification", "", "", true},
		{"an Active Tender with an unanswered prequalification", "active", "prequalification", "", "", true},
	}
	ids := make([]uuid.UUID, len(cases))
	for i, tc := range cases {
		ids[i] = seedTender(t, db, tenant, tc.state, lapsed)
		if tc.sent == "" {
			continue
		}
		_, err := db.Exec(ctx, `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at, issued_by_subject_id,
			sealed_object_key, sealed_hash, seal_key_version, sealed_at)
			VALUES ($1, $2, $3, $4::submission_kind, 'email', now() - interval '1 day', $5, $6, 'h', 1, now())`,
			uuid.New(), tenant, ids[i], tc.sent, uuid.New(), "sealed-"+ids[i].String())
		require.NoError(t, err)
		if tc.response == "" {
			continue
		}
		favourable := "NULL"
		if tc.response == "qualification_result" {
			favourable = "true"
		}
		_, err = db.Exec(ctx, fmt.Sprintf(`INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at, recorded_by_subject_id, favourable)
			VALUES ($1, $2, $3, $4::response_kind, %s, $5, %s)`, tc.received, favourable), uuid.New(), tenant, ids[i], tc.response, uuid.New())
		require.NoError(t, err)
	}

	pool := tenantPool(t, postgres.RoleLoop)
	job := svclc.NewProposals(postgres.NewTransactor(pool), pglc.NewStore(pool), postgres.NewOutbox(), nopLog{}, 500).
		WithClock(func() time.Time { return dbNow(t) })
	_, err := job.RunOnce(ctx)
	require.NoError(t, err)

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := approachingEvents(t, db, ids[i])
			if tc.proposed {
				require.Len(t, events, 1)
				assert.Equal(t, "lapse_proposal", events[0].Kind)
				return
			}
			assert.Empty(t, events, "the client's answer is outstanding, so no lapse is proposed (§7.1.32)")
		})
	}
}
