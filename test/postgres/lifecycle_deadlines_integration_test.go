//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

type approaching struct {
	Kind       string    `json:"deadline_kind"`
	DueAt      time.Time `json:"due_at"`
	WarnDays   *int      `json:"warn_days"`
	Repeat     *int      `json:"repeat_number"`
	Basis      string    `json:"proposal_basis"`
	TenderID   string    `json:"tender_id"`
	OccurredAt time.Time `json:"occurred_at"`
}

// approachingEvents reads the TenderDeadlineApproaching payloads of one Tender's outbox rows, oldest first.
func approachingEvents(t *testing.T, db *pgx.Conn, tender uuid.UUID) []approaching {
	t.Helper()
	rows, err := db.Query(context.Background(),
		`SELECT payload::jsonb -> 'data' FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDeadlineApproaching'
		 ORDER BY ordering_seq`, tender.String())
	require.NoError(t, err)
	defer rows.Close()
	var out []approaching
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		var w approaching
		require.NoError(t, json.Unmarshal(raw, &w))
		out = append(out, w)
	}
	require.NoError(t, rows.Err())
	return out
}

// tenderPaths are the legal moves from Received to each state the jobs' tests seed.
var tenderPaths = map[string][]string{
	"assessing": {"assessing"},
	"active":    {"assessing", "active"},
	"submitted": {"assessing", "active", "submitted"},
	"won":       {"assessing", "active", "submitted", "won"},
	"on_hold":   {"assessing", "active", "on_hold"},
}

// seedTender inserts a Tender and walks it to state through legal moves. Its dates are database expressions
// relative to now(), so no test depends on the host clock.
func seedTender(t *testing.T, db *pgx.Conn, tenant uuid.UUID, state string, dates map[string]string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := db.Exec(context.Background(),
		`INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, id, tenant)
	require.NoError(t, err)
	for _, step := range tenderPaths[state] {
		_, err := db.Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, id, step)
		require.NoError(t, err)
	}
	for col, expr := range dates {
		_, err := db.Exec(context.Background(), fmt.Sprintf(`UPDATE tender SET %s = %s WHERE id = $1`, col, expr), id)
		require.NoError(t, err)
	}
	return id
}

type lagRecorder struct{ lags []time.Duration }

func (l *lagRecorder) DeadlineWarningLag(_ string, d time.Duration) { l.lags = append(l.lags, d) }

func TestDeadlineJob(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant, custom := uuid.New(), uuid.New()
	_, err := db.Exec(ctx, `INSERT INTO tenant_settings (tenant_id, deadline_warning_days) VALUES ($1, '{2}')`, custom)
	require.NoError(t, err)

	// A warning is due five minutes before each pass, inside its ten-minute window.
	active := seedTender(t, db, tenant, "active", map[string]string{
		"submission_deadline":    "now() + interval '3 days' - interval '5 minutes'",
		"clarification_deadline": "now() + interval '1 day' - interval '5 minutes'",
	})
	submitted := seedTender(t, db, tenant, "submitted", map[string]string{"offer_valid_until": "now() + interval '7 days' - interval '5 minutes'"})
	held := seedTender(t, db, tenant, "on_hold", map[string]string{"submission_deadline": "now() + interval '3 days' - interval '5 minutes'"})
	passed := seedTender(t, db, tenant, "active", map[string]string{"submission_deadline": "now() - interval '1 hour'"})
	notYet := seedTender(t, db, tenant, "active", map[string]string{"submission_deadline": "now() + interval '3 days' + interval '2 hours'"})
	assessing := seedTender(t, db, custom, "assessing", map[string]string{"submission_deadline": "now() + interval '2 days' - interval '5 minutes'"})
	notAnOffset := seedTender(t, db, custom, "assessing", map[string]string{"submission_deadline": "now() + interval '3 days' - interval '5 minutes'"})

	pool := tenantPool(t, postgres.RoleLoop)
	m := &lagRecorder{}
	job := svclc.NewDeadlines(postgres.NewTransactor(pool), pglc.NewStore(pool), postgres.NewOutbox(), nopLog{}, 100).
		WithClock(func() time.Time { return dbNow(t) }).WithMetrics(m)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)

	warnings := func(id uuid.UUID) map[string]int {
		out := map[string]int{}
		for _, w := range approachingEvents(t, db, id) {
			require.NotNil(t, w.WarnDays, "a warning carries warn_days")
			assert.Nil(t, w.Repeat, "a warning carries no repeat number")
			out[w.Kind] = *w.WarnDays
		}
		return out
	}
	assert.Equal(t, map[string]int{"submission_deadline": 3, "clarification_deadline": 1}, warnings(active), "default offsets 7, 3 and 1")
	assert.Equal(t, map[string]int{"offer_validity": 7}, warnings(submitted), "a Submitted Tender warns of its offer validity end")
	assert.Empty(t, warnings(held), "a Tender on hold raises no warning")
	assert.Empty(t, warnings(passed), "a date that has passed raises no warning")
	assert.Empty(t, warnings(notYet), "a warning not yet due waits")
	assert.Equal(t, map[string]int{"submission_deadline": 2}, warnings(assessing), "the tenant's own offset")
	assert.Empty(t, warnings(notAnOffset), "three days is not one of the tenant's offsets")

	published := len(m.lags)
	assert.GreaterOrEqual(t, published, 4, "one lag observation per warning published, and other tenants' due warnings too")
	for _, lag := range m.lags {
		assert.Positive(t, lag)
		assert.Less(t, lag, time.Duration(10)*time.Minute, "within the pass window")
	}

	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Len(t, approachingEvents(t, db, active), 2, "a repeat pass publishes nothing new")
	assert.Len(t, m.lags, published, "a repeat observes no lag")

	// A moved date carries a new envelope id, so it warns again at the new date.
	_, err = db.Exec(ctx, `UPDATE tender SET submission_deadline = submission_deadline + interval '1 minute' WHERE id = $1`, active)
	require.NoError(t, err)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Len(t, approachingEvents(t, db, active), 3)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Len(t, approachingEvents(t, db, active), 3)
}
