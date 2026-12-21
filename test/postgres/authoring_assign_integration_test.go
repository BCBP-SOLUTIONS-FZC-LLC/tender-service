//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

func assignAPI(t *testing.T, e *reviewEnv, member bool) *httpAPI {
	t.Helper()
	members := mocks.NewMockMemberships(gomock.NewController(t))
	members.EXPECT().InAny(gomock.Any(), e.id.TenantID, gomock.Any(), gomock.Any()).Return(member, nil).AnyTimes()
	return authoringAbandonAPI(t, e, func(d *svcauth.Deps) { d.Memberships = members })
}

func assignPath(e *reviewEnv) string {
	return "/api/v1/tenders/" + e.tender.String() + "/deliverables/" + e.deliverable.String()
}

func assignLastEvent(t *testing.T, tender uuid.UUID) map[string]any {
	t.Helper()
	var raw string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (payload::jsonb -> 'data')::text FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderDeliverableChanged' ORDER BY id DESC LIMIT 1`, tender.String()).Scan(&raw))
	var data map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &data))
	return data
}

func assignLastEntry(t *testing.T, tender uuid.UUID) map[string]any {
	t.Helper()
	var payload map[string]any
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'DeliverableAssigned' ORDER BY seq DESC LIMIT 1`, tender).Scan(&payload))
	return payload
}

func TestAssignRouteSetsFiltersAndClearsTheOwnerAndDueDate(t *testing.T) {
	e := newReviewEnv(t)
	api := assignAPI(t, e, true)
	owner, rv := uuid.New(), authoringAbandonRV(t, e)

	got := api.do(e.id, http.MethodPatch, assignPath(e), map[string]any{
		"owner_user_id": owner, "due_at": "2020-03-01T12:00:00+04:00", "record_version": rv,
	}).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, owner.String(), got["owner_user_id"])
	assert.Equal(t, "2020-03-01T08:00:00Z", got["due_at"])
	assert.Equal(t, true, got["overdue"])
	assert.EqualValues(t, rv+1, got["record_version"])
	event, entry := assignLastEvent(t, e.tender), assignLastEntry(t, e.tender)
	assert.Equal(t, owner.String(), event["owner_user_id"])
	assert.Equal(t, "2020-03-01T08:00:00Z", event["due_at"])
	assert.Equal(t, owner.String(), entry["to_owner_user_id"])
	assert.Nil(t, entry["from_owner_user_id"])
	assert.Equal(t, "edited", entry["cause"])

	list := "/api/v1/tenders/" + e.tender.String() + "/deliverables?owner_user_id="
	held := api.do(e.id, http.MethodGet, list+owner.String(), nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, held, 1)
	assert.Equal(t, true, held[0]["overdue"])
	assert.Empty(t, api.do(e.id, http.MethodGet, list+uuid.NewString(), nil).ok(t, http.StatusOK).Items(t))

	before := tenantRows(t, e.id.TenantID)
	api.do(e.id, http.MethodPatch, assignPath(e), map[string]any{"owner_user_id": owner, "record_version": rv + 1}).ok(t, http.StatusOK)
	assert.Equal(t, before, tenantRows(t, e.id.TenantID), "an edit that changes nothing writes nothing")
	api.do(e.id, http.MethodPatch, assignPath(e), map[string]any{"due_at": nil, "record_version": rv}).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")

	got = api.do(e.id, http.MethodPatch, assignPath(e), map[string]any{"owner_user_id": nil, "record_version": rv + 1}).ok(t, http.StatusOK).JSON(t)
	assert.Nil(t, got["owner_user_id"])
	assert.Equal(t, "2020-03-01T08:00:00Z", got["due_at"], "a field left out keeps its value")
}

func TestAssignRouteRefusesAnOwnerWhoIsNoMember(t *testing.T) {
	e := newReviewEnv(t)
	before := tenantRows(t, e.id.TenantID)

	assignAPI(t, e, false).do(e.id, http.MethodPatch, assignPath(e), map[string]any{
		"owner_user_id": uuid.New(), "record_version": authoringAbandonRV(t, e),
	}).refused(t, http.StatusUnprocessableEntity, "DELIVERABLE_OWNER_INELIGIBLE")

	assert.Equal(t, before, tenantRows(t, e.id.TenantID))
}

func TestMembershipRevokedClearsTheOwnerOnOpenTendersOfTheTenantOnly(t *testing.T) {
	owner := uuid.New()
	own := func(e *reviewEnv) {
		authoringAbandonExec(t, `UPDATE deliverable SET owner_user_id = $2, due_at = $3 WHERE id = $1`, e.deliverable, owner,
			time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC))
	}
	revoke := func(e *reviewEnv) {
		require.NoError(t, e.deps.Tx.RunInTx(e.ctx, func(ctx context.Context) error {
			return e.svc.MembershipRevoked(ctx, e.id.TenantID, owner)
		}))
	}
	holder := func(e *reviewEnv) (id *uuid.UUID, due *time.Time) {
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT owner_user_id, due_at FROM deliverable WHERE id = $1`, e.deliverable).
			Scan(&id, &due))
		return id, due
	}
	open, closed, other := newReviewEnv(t), newReviewEnv(t), newReviewEnv(t)
	for _, e := range []*reviewEnv{open, closed, other} {
		own(e)
	}
	authoringAbandonExec(t, `UPDATE tender SET state = 'lost' WHERE id = $1`, closed.tender)

	revoke(open)
	revoke(closed)

	got, due := holder(open)
	assert.Nil(t, got)
	assert.NotNil(t, due, "the due date stays")
	entry := assignLastEntry(t, open.tender)
	assert.Equal(t, owner.String(), entry["from_owner_user_id"])
	assert.Equal(t, "membership_revoked", entry["cause"])
	assert.Nil(t, assignLastEvent(t, open.tender)["owner_user_id"])
	got, _ = holder(closed)
	assert.Equal(t, &owner, got, "a closed Tender keeps the person as its record")
	got, _ = holder(other)
	assert.Equal(t, &owner, got, "another tenant's Deliverable is untouched")

	rows := tenantRows(t, open.id.TenantID)
	revoke(open)
	assert.Equal(t, rows, tenantRows(t, open.id.TenantID), "a second delivery finds nobody to clear")
}
