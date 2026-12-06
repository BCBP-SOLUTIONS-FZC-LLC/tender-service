//go:build integration

package postgres_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
)

func lifecycleOperatorHeaders(e *lcHTTP) http.Header {
	h := userHeaders(e.admin)
	h.Set("x-user-id", identity.SystemUser)
	h.Set("x-tenant-roles", identity.SystemUser)
	h.Set("x-forwarded-client-cert", "By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://"+httpOperator)
	return h
}

func lifecycleRestrictedEvents(t *testing.T, tenant uuid.UUID) (count int, orderingKeys []string) {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT ordering_key FROM outbox_events
		WHERE tenant_id::text = $1::text AND event_type = 'TenderRestricted' ORDER BY ordering_key`, tenant)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var key string
		require.NoError(t, rows.Scan(&key))
		orderingKeys = append(orderingKeys, key)
	}
	require.NoError(t, rows.Err())
	return len(orderingKeys), orderingKeys
}

func TestRestrictionRepublishRoute_RestrictedTenderWithoutChainHead_IsSkippedAndNotCounted(t *testing.T) {
	e := newLCHTTP(t)
	tenant := e.admin.TenantID
	chained := e.accepted(t, "Bridge works")
	unchained := seedTender(t, admin(t), tenant, "assessing", nil)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE tenant_id = $1 AND id = ANY($2::uuid[])`,
		tenant, []uuid.UUID{uuid.MustParse(chained), unchained})
	require.NoError(t, err)

	var heads int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM chain_head WHERE tenant_id = $1 AND chain_key = $2`,
		tenant, unchained).Scan(&heads))
	require.Zero(t, heads, "the seeded Tender has no chain head")

	got := e.api.send(lifecycleOperatorHeaders(e), http.MethodPost,
		"/api/v1/internal/tenants/"+tenant.String()+"/restrictions:republish", nil).ok(t, http.StatusAccepted).JSON(t)

	assert.EqualValues(t, 1, got["tender_count"], "the Tender without a chain head is not counted")
	count, keys := lifecycleRestrictedEvents(t, tenant)
	assert.Equal(t, 1, count)
	assert.Equal(t, []string{chained}, keys, "only the Tender with a chain head is announced")
}

func TestRestrictionRepublishRoute_CalledTwice_AnnouncesTheSameTendersAgain(t *testing.T) {
	e := newLCHTTP(t)
	tenant := e.admin.TenantID
	first, second := e.accepted(t, "Bridge works"), e.accepted(t, "Tunnel works")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE tenant_id = $1`, tenant)
	require.NoError(t, err)
	path := "/api/v1/internal/tenants/" + tenant.String() + "/restrictions:republish"

	one := e.api.send(lifecycleOperatorHeaders(e), http.MethodPost, path, nil).ok(t, http.StatusAccepted).JSON(t)
	afterOne, _ := lifecycleRestrictedEvents(t, tenant)
	two := e.api.send(lifecycleOperatorHeaders(e), http.MethodPost, path, nil).ok(t, http.StatusAccepted).JSON(t)
	afterTwo, keys := lifecycleRestrictedEvents(t, tenant)

	assert.EqualValues(t, 2, one["tender_count"])
	assert.Equal(t, one["tender_count"], two["tender_count"], "the second call counts the same Tenders")
	assert.Equal(t, 2, afterOne)
	assert.Equal(t, 4, afterTwo, "the second call enqueues a second set of events")
	assert.ElementsMatch(t, []string{first, first, second, second}, keys)
}
