//go:build integration

package postgres_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const wrdClaimSQL = `SELECT tender_id, won_review_days FROM claim_won_review_candidates(
	now() - interval '49 hours', now(), NULL, NULL, 100000) WHERE tenant_id = $1`

func wrdClaims(t *testing.T, tenant uuid.UUID) map[uuid.UUID]int {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), wrdClaimSQL, tenant)
	require.NoError(t, err)
	defer rows.Close()
	out := map[uuid.UUID]int{}
	for rows.Next() {
		var id uuid.UUID
		var days int
		require.NoError(t, rows.Scan(&id, &days))
		out[id] = days
	}
	require.NoError(t, rows.Err())
	return out
}

func TestWonReviewDaysDefaultsToThirtyOnANewSettingsRow(t *testing.T) {
	db := admin(t)
	tenant := uuid.New()
	_, err := db.Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id) VALUES ($1)`, tenant)
	require.NoError(t, err)
	var days int
	require.NoError(t, db.QueryRow(context.Background(),
		`SELECT won_review_days FROM tenant_settings WHERE tenant_id = $1`, tenant).Scan(&days))
	assert.Equal(t, 30, days)
}

func TestWonReviewDaysCheckRefusesValuesOutsideOneToThreeThousandSixHundredFifty(t *testing.T) {
	db := admin(t)
	for name, tc := range map[string]struct {
		days int
		ok   bool
	}{"zero": {0, false}, "negative": {-1, false}, "one": {1, true},
		"top of the range": {3650, true}, "above the range": {3651, false}} {
		_, err := db.Exec(context.Background(),
			`INSERT INTO tenant_settings (tenant_id, won_review_days) VALUES ($1, $2)`, uuid.New(), tc.days)
		if tc.ok {
			require.NoError(t, err, name)
			continue
		}
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "won_review_days", name)
	}
}

func TestWonReviewUsesThirtyDaysForATenantWithNoSettingsRow(t *testing.T) {
	db := admin(t)
	tenant := uuid.New()
	due := seedTender(t, db, tenant, "won", map[string]string{"state_changed_at": "now() - interval '30 days' - interval '1 hour'"})
	notDue := seedTender(t, db, tenant, "won", map[string]string{"state_changed_at": "now() - interval '29 days'"})
	got := wrdClaims(t, tenant)
	assert.Equal(t, map[uuid.UUID]int{due: 30}, got, "only the Tender past 30 days is claimed, and with 30 days")
	assert.NotContains(t, got, notDue)
}

func TestWonReviewUsesTheTenantsOwnPeriodNotThirty(t *testing.T) {
	db := admin(t)
	tenant := uuid.New()
	_, err := db.Exec(context.Background(),
		`INSERT INTO tenant_settings (tenant_id, won_review_days) VALUES ($1, 45)`, tenant)
	require.NoError(t, err)
	atFortyFive := seedTender(t, db, tenant, "won", map[string]string{"state_changed_at": "now() - interval '45 days' - interval '1 hour'"})
	atThirty := seedTender(t, db, tenant, "won", map[string]string{"state_changed_at": "now() - interval '30 days' - interval '1 hour'"})
	got := wrdClaims(t, tenant)
	assert.Equal(t, map[uuid.UUID]int{atFortyFive: 45}, got)
	assert.NotContains(t, got, atThirty, "30 days no longer ends the review")
}

func TestTenantSettingsUpdateRefusesWonReviewDaysOutsideTheRange(t *testing.T) {
	e := newSettingsHTTP(t)
	const path = "/api/v1/tenant-settings"
	e.api.do(e.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK)
	for _, days := range []int{0, 3651} {
		e.api.do(e.tenantAdmin, http.MethodPatch, path, map[string]any{"record_version": 1, "won_review_days": days}).
			refused(t, http.StatusUnprocessableEntity, "SETTING_OUT_OF_RANGE")
	}
	assert.Empty(t, e.changes(t), "a refusal appends nothing")
}
