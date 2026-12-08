//go:build integration

package postgres_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

func lifecycleOperatorHeaders(e *lcHTTP) http.Header {
	h := userHeaders(e.admin)
	h.Set("x-user-id", identity.SystemUser)
	h.Set("x-tenant-roles", identity.SystemUser)
	h.Set("x-forwarded-client-cert", "By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://"+httpOperator)
	return h
}

func notificationHeaders(e *lcHTTP, principal string) http.Header {
	h := userHeaders(e.admin)
	h.Set("x-user-id", identity.NotificationSystem)
	h.Set("x-tenant-roles", identity.NotificationSystem)
	h.Set("x-forwarded-client-cert", "By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://"+principal)
	return h
}

func notificationContextPath(tenant uuid.UUID, tender string) string {
	return "/api/v1/internal/tenants/" + tenant.String() + "/tenders/" + tender + "/notification-context"
}

func TestNotificationContextRoute_UnrestrictedTender_ShowsTitleAndClientName(t *testing.T) {
	e := newLCHTTP(t)
	tenant := e.admin.TenantID
	client := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch)
		VALUES ($1, $2, 'Ministry of Works', 'owner', 1, 1)`, client, tenant)
	require.NoError(t, err)
	created := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders", map[string]any{"title": "Bridge works", "client_id": client}).ok(t, http.StatusCreated).JSON(t)
	id := created["id"].(string)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET submission_deadline = '2026-12-20T09:30:00Z' WHERE id = $1`, id)
	require.NoError(t, err)

	for _, principal := range []string{httpRouter, httpDispatcher} {
		got := e.api.send(notificationHeaders(e, principal), http.MethodGet, notificationContextPath(tenant, id), nil).ok(t, http.StatusOK).JSON(t)

		assert.Equal(t, id, got["tender_id"], principal)
		assert.Equal(t, "received", got["state"])
		assert.Equal(t, false, got["restricted"])
		assert.Equal(t, "2026-12-20T09:30:00Z", got["submission_deadline"])
		assert.Equal(t, "/tenders/"+id, got["deep_link_path"])
		assert.Equal(t, false, got["details_withheld"])
		assert.Equal(t, "Bridge works", got["title"])
		assert.Equal(t, "Ministry of Works", got["client_name"], "the name is read from the client copy")
	}
}

func TestNotificationContextRoute_RestrictedTender_ShowsDetailsOnlyToAViewGrantHolder(t *testing.T) {
	e := newLCHTTP(t)
	tenant := e.admin.TenantID
	id := e.accepted(t, "Bridge works")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, id)
	require.NoError(t, err)
	holder, stranger := uuid.New(), uuid.New()
	e.acl.grants[holder] = lifecycle.AccessGrant{UserID: holder, Level: access.LevelView}
	path := notificationContextPath(tenant, id)
	send := func(query string) map[string]any {
		return e.api.send(notificationHeaders(e, httpRouter), http.MethodGet, path+query, nil).ok(t, http.StatusOK).JSON(t)
	}

	shown := send("?user_id=" + holder.String())
	assert.Equal(t, true, shown["restricted"])
	assert.Equal(t, false, shown["details_withheld"])
	assert.Equal(t, "Bridge works", shown["title"])

	for _, c := range []struct{ name, query string }{
		{"a person without a grant", "?user_id=" + stranger.String()},
		{"no person", ""},
	} {
		got := send(c.query)
		assert.Equal(t, true, got["details_withheld"], c.name)
		assert.Contains(t, got, "title", c.name)
		assert.Nil(t, got["title"], c.name)
		assert.Nil(t, got["client_name"], c.name)
		assert.Equal(t, "/tenders/"+id, got["deep_link_path"], c.name)
	}

	refused := e.api.send(notificationHeaders(e, httpRouter), http.MethodGet, path+"?user_id=not-a-uuid", nil).ok(t, http.StatusBadRequest).JSON(t)
	assert.Equal(t, "VALIDATION_FAILED", refused["errorCode"])
}

func TestNotificationContextRoute_UnknownOrPurgedTender_IsNotFound(t *testing.T) {
	e := newLCHTTP(t)
	tenant := e.admin.TenantID
	purged := seedTender(t, admin(t), tenant, "assessing", nil)
	_, err := admin(t).Exec(context.Background(), `DELETE FROM tender WHERE id = $1`, purged)
	require.NoError(t, err)
	foreign := seedTender(t, admin(t), uuid.New(), "assessing", nil)
	h := notificationHeaders(e, httpRouter)

	for _, id := range []string{uuid.NewString(), purged.String(), foreign.String(), "not-a-uuid"} {
		e.api.send(h, http.MethodGet, notificationContextPath(tenant, id), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	}
}

func TestNotificationContextRoute_GrantCheckUnavailable_Answers503(t *testing.T) {
	e := newLCHTTP(t)
	id := e.accepted(t, "Bridge works")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, id)
	require.NoError(t, err)
	user := uuid.New()
	e.acl.unavailable[user] = true

	e.api.send(notificationHeaders(e, httpRouter), http.MethodGet, notificationContextPath(e.admin.TenantID, id)+"?user_id="+user.String(), nil).
		refused(t, http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE")
}

func TestNotificationContextRoute_Callers_AreHeldToTheNotificationIdentity(t *testing.T) {
	e := newLCHTTP(t)
	tenant := e.admin.TenantID
	id := e.accepted(t, "Bridge works")
	path := notificationContextPath(tenant, id)

	iam := lifecycleOperatorHeaders(e)
	iam.Set("x-forwarded-client-cert", "By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://"+httpRouter)
	e.api.send(iam, http.MethodGet, path, nil).refused(t, http.StatusUnauthorized, "IDENTITY_MISSING")

	for _, principal := range []string{httpDelegation, httpOperator} {
		e.api.send(notificationHeaders(e, principal), http.MethodGet, path, nil).refused(t, http.StatusForbidden, "CALLER_NOT_ADMITTED")
	}
	noRole := notificationHeaders(e, httpRouter)
	noRole.Set("x-tenant-roles", identity.SystemUser)
	e.api.send(noRole, http.MethodGet, path, nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	other := notificationHeaders(e, httpRouter)
	other.Set("x-tenant-id", uuid.NewString())
	e.api.send(other, http.MethodGet, path, nil).refused(t, http.StatusForbidden, "TENANT_PATH_MISMATCH")

	e.api.send(notificationHeaders(e, httpDelegation), http.MethodGet, "/api/v1/internal/tenants/"+tenant.String()+"/tenders/"+id+"/exists", nil).
		refused(t, http.StatusUnauthorized, "IDENTITY_MISSING")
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
