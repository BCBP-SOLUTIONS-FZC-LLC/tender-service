//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events/mock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

type engineRow struct {
	State, Applied string
	Status         *string
	Ended          bool
}

func engineOf(t *testing.T, stage uuid.UUID) engineRow {
	t.Helper()
	var r engineRow
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, engine_applied::text, engine_status,
		engine_ended_at IS NOT NULL FROM stage WHERE id = $1`, stage).Scan(&r.State, &r.Applied, &r.Status, &r.Ended))
	return r
}

func instanceOf(t *testing.T, stage uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&id))
	return id
}

func TestWorkflowEvents(t *testing.T) {
	e := newVersionsEnv(t)
	ctx := context.Background()
	pool := tenantPool(t, postgres.RoleLoop)
	lc := pglc.NewStore(pool)
	svc := svclc.NewWorkflowEvents(lc, lc, pgevidence.NewLog(), &unknownTypes{}, nopLog{})
	inbox, err := postgres.NewInbox(pool, "wf_workflow", "membership")
	require.NoError(t, err)
	cache := mocks.NewMockCache(gomock.NewController(t))
	var deleted []string
	cache.EXPECT().Delete(gomock.Any(), gomock.Any()).Do(func(_ context.Context, keys ...string) { deleted = append(deleted, keys...) }).AnyTimes()
	dispatch := func(key string, handlers map[string][]consumer.Handler) *mock.Consumer {
		d := consumer.NewDispatcher(consumer.Queue{Name: key + "-q", Consumer: key, Handlers: handlers}, inbox, cache, &mock.DLQPublisher{}, &unknownTypes{}, nopLog{})
		c := &mock.Consumer{}
		c.SetHandler(d.Handle)
		return c
	}
	wf, membership := dispatch("wf_workflow", consumer.WorkflowHandlers(svc)), dispatch("membership", consumer.MembershipHandlers())
	tenant := e.id.TenantID.String()
	tid := e.tender(t)
	send := func(eventType string, stage uuid.UUID, at time.Time) {
		t.Helper()
		env := envelope(tenant, eventType, map[string]any{
			"business_key": stage.String(), "subject_id": tid.String(), "workflow_instance_id": instanceOf(t, stage), "initiator": "service",
		})
		env.Timestamp = at
		require.NoError(t, wf.Inject(env))
	}

	generic := insertStage(t, e.id.TenantID, tid, lifecycle.StageGeneric, true)
	now := time.Now().UTC()
	send("WorkflowInstancePaused", generic, now)
	send("WorkflowInstanceResumed", generic, now.Add(-time.Minute))
	got := engineOf(t, generic)
	require.NotNil(t, got.Status)
	assert.Equal(t, "paused", *got.Status, "an older status changes nothing")

	_, err = admin(t).Exec(ctx, `UPDATE stage SET engine_wanted = 'paused', engine_applied = 'paused' WHERE id = $1`, generic)
	require.NoError(t, err)
	send("WorkflowInstanceResumed", generic, now.Add(time.Minute))
	got = engineOf(t, generic)
	assert.Equal(t, "running", *got.Status)
	assert.Equal(t, "running", got.Applied, "a resume the Tender does not want re-arms the pause")

	send("WorkflowInstanceFinished", generic, now.Add(2*time.Minute))
	got = engineOf(t, generic)
	assert.Equal(t, engineRow{State: "completed", Applied: "paused", Status: got.Status, Ended: true}, got)
	assert.Equal(t, []string{lifecycle.EntryStageMoved}, filter(entryTypes(t, tid), lifecycle.EntryStageMoved))
	send("WorkflowInstanceFinished", generic, now.Add(3*time.Minute))

	other := insertStage(t, e.id.TenantID, tid, "bid_preparation", true)
	send("WorkflowInstanceTerminated", other, now)
	got = engineOf(t, other)
	assert.Equal(t, "in_progress", got.State, "an instance that ends otherwise moves no Stage")
	assert.True(t, got.Ended)

	unknown := envelope(tenant, "WorkflowInstanceFinished", map[string]any{
		"business_key": uuid.NewString(), "subject_id": tid.String(), "workflow_instance_id": uuid.New(),
	})
	require.NoError(t, wf.Inject(unknown))

	assignee, from, to := uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, wf.Inject(envelope(tenant, "WorkflowTaskReassigned", map[string]any{
		"business_key": generic.String(), "subject_id": tid.String(), "assignee_user_ids": []uuid.UUID{assignee},
		"old_user_id": from, "new_user_id": to,
	})))
	revoked := uuid.New()
	require.NoError(t, membership.Inject(envelope(tenant, "MembershipRevoked", map[string]any{"tenant_id": tenant, "user_id": revoked})))
	assert.Equal(t, []string{
		svclc.DashboardKey(e.id.TenantID, assignee), svclc.DashboardKey(e.id.TenantID, from), svclc.DashboardKey(e.id.TenantID, to),
		svclc.DashboardKey(e.id.TenantID, revoked),
	}, deleted)
}
