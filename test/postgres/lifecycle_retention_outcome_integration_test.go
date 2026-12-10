//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
)

var outcomePaths = map[string][]string{
	"rejected": {"rejected"},
	"declined": {"assessing", "declined"},
	"lost":     {"assessing", "active", "submitted", "lost"},
}

// outcomeTender seeds a Tender in a terminal state whose terminal_at is age (a Postgres interval) before the database's now.
func outcomeTender(t *testing.T, db *pgx.Conn, tenant uuid.UUID, state, age string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	id := uuid.New()
	_, err := db.Exec(ctx, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, id, tenant)
	require.NoError(t, err)
	for _, step := range outcomePaths[state] {
		_, err = db.Exec(ctx, `UPDATE tender SET state = $2::tender_state WHERE id = $1`, id, step)
		require.NoError(t, err)
	}
	_, err = db.Exec(ctx, `UPDATE tender SET terminal_at = now() - $2::interval WHERE id = $1`, id, age)
	require.NoError(t, err)
	t.Cleanup(func() { notDue(t, id) })
	return id
}

func outcomeSettings(t *testing.T, db *pgx.Conn, tenant uuid.UUID, years int) {
	t.Helper()
	_, err := db.Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, record_retention_years) VALUES ($1, $2)`, tenant, years)
	require.NoError(t, err)
}

func outcomeDue(t *testing.T) map[uuid.UUID]bool {
	t.Helper()
	rows, err := pglc.NewStore(tenantPool(t, postgres.RolePurge)).DueForPurge(context.Background(), 1_000_000)
	require.NoError(t, err)
	out := map[uuid.UUID]bool{}
	for _, r := range rows {
		out[r.TenderID] = true
	}
	return out
}

// TestRetentionSelectsEachTenderByItsOutcomesPeriod checks that a Tender Rejected at intake falls due after 3 years whatever the
// tenant's record retention is, and every other terminal state after the tenant's years, 7 with no settings row (LLD §19.2 step 1).
func TestRetentionSelectsEachTenderByItsOutcomesPeriod(t *testing.T) {
	db := admin(t)
	noRow, short := uuid.New(), uuid.New()
	outcomeSettings(t, db, short, 1)

	cases := []struct {
		name string
		id   uuid.UUID
		due  bool
	}{
		{"rejected 4 years, default tenant", outcomeTender(t, db, noRow, "rejected", "4 years"), true},
		{"rejected 2 years, default tenant", outcomeTender(t, db, noRow, "rejected", "2 years"), false},
		{"declined 6 years, default 7", outcomeTender(t, db, noRow, "declined", "6 years"), false},
		{"declined 8 years, default 7", outcomeTender(t, db, noRow, "declined", "8 years"), true},
		{"lost 6 years, default 7", outcomeTender(t, db, noRow, "lost", "6 years"), false},
		{"lost 8 years, default 7", outcomeTender(t, db, noRow, "lost", "8 years"), true},
		{"rejected 2 years, tenant keeps 1", outcomeTender(t, db, short, "rejected", "2 years"), false},
		{"rejected 4 years, tenant keeps 1", outcomeTender(t, db, short, "rejected", "4 years"), true},
		{"lost 2 years, tenant keeps 1", outcomeTender(t, db, short, "lost", "2 years"), true},
		{"declined 2 years, tenant keeps 1", outcomeTender(t, db, short, "declined", "2 years"), true},
		{"declined 6 months, tenant keeps 1", outcomeTender(t, db, short, "declined", "6 months"), false},
	}
	due := outcomeDue(t)
	for _, c := range cases {
		assert.Equal(t, c.due, due[c.id], c.name)
	}
}

// TestRetentionAppliesAChangedRecordRetentionOnTheNextRun checks that the next selection reads the current value for a Tender that
// is already closed (LLD §2.18.13 rule 8), and that the 3 years of a Rejected Tender do not move with it.
func TestRetentionAppliesAChangedRecordRetentionOnTheNextRun(t *testing.T) {
	db := admin(t)
	tenant := uuid.New()
	outcomeSettings(t, db, tenant, 10)
	lost := outcomeTender(t, db, tenant, "lost", "8 years")
	rejected := outcomeTender(t, db, tenant, "rejected", "2 years")

	before := outcomeDue(t)
	assert.False(t, before[lost], "8 years is inside a 10 year retention")
	assert.False(t, before[rejected])

	_, err := db.Exec(context.Background(), `UPDATE tenant_settings SET record_retention_years = 5 WHERE tenant_id = $1`, tenant)
	require.NoError(t, err)
	shorter := outcomeDue(t)
	assert.True(t, shorter[lost], "a shorter period purges the Tender whose new period has already passed")
	assert.False(t, shorter[rejected], "the Rejected period is 3 years, not the setting")

	_, err = db.Exec(context.Background(), `UPDATE tenant_settings SET record_retention_years = 50 WHERE tenant_id = $1`, tenant)
	require.NoError(t, err)
	longer := outcomeDue(t)
	assert.False(t, longer[lost], "a longer period keeps the Tender again")
}

// TestRetentionPurgeTakesARejectedTenderAfterThreeYearsUnderALongerSetting checks that the purge locks the Tender the selection
// named, so a Rejected Tender 4 years old is deleted although the tenant keeps records 7 years (LLD §19.2 step 1).
func TestRetentionPurgeTakesARejectedTenderAfterThreeYearsUnderALongerSetting(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant := uuid.New()
	rejected := outcomeTender(t, db, tenant, "rejected", "4 years")
	declined := outcomeTender(t, db, tenant, "declined", "4 years")

	_, err := purgeJob(t, &purgeObjects{}, 1_000_000).RunOnce(ctx)
	require.NoError(t, err)
	assert.Zero(t, tenderRows(t, db, rejected)["tender"], "the Rejected Tender is purged")
	assert.Equal(t, 1, tenderRows(t, db, declined)["tender"], "a Declined Tender of the same age stays")
}

// TestOldestPurgeDueAgeUsesThreeYearsForARejectedTender reads the age through the system role. The query scans every tenant, so the
// test asserts a floor from its own Tender on the database's clock. A tenant keeping records 50 years makes the Tender due only
// under the 3 year period.
func TestOldestPurgeDueAgeUsesThreeYearsForARejectedTender(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant := uuid.New()
	outcomeSettings(t, db, tenant, 50)
	id := outcomeTender(t, db, tenant, "rejected", "40 years")

	var floor float64
	require.NoError(t, db.QueryRow(ctx, `SELECT extract(epoch FROM clock_timestamp() - (terminal_at + interval '3 years')) FROM tender WHERE id = $1`,
		id).Scan(&floor))
	require.Positive(t, floor)

	age, err := pglc.NewStore(tenantPool(t, postgres.RoleSystem)).OldestPurgeDueAge(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, age.Seconds(), floor, "the Rejected Tender fell due 3 years after its terminal_at")
}
