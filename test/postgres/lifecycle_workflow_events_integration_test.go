//go:build integration

package postgres_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/events/mock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/consumer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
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

func TestWorkflowInstanceEventsReturnEveryStoreFailure(t *testing.T) {
	cases := []struct {
		name  string
		event string
		setup func(t *testing.T, stage uuid.UUID)
	}{
		{"a pause", "WorkflowInstancePaused", nil},
		{"a resume the Tender does not want", "WorkflowInstanceResumed", func(t *testing.T, stage uuid.UUID) {
			_, err := admin(t).Exec(context.Background(), `UPDATE stage SET engine_wanted = 'paused', engine_applied = 'paused' WHERE id = $1`, stage)
			require.NoError(t, err)
		}},
		{"a finished instance", "WorkflowInstanceFinished", nil},
		{"a failure before the start was answered", "WorkflowInstanceFailed", func(t *testing.T, stage uuid.UUID) {
			asReplica(t, "UPDATE stage SET workflow_instance_id = NULL, engine_applied = NULL, engine_start_sent_at = now() WHERE id = '"+stage.String()+"'")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
				tenant, tender := acceptedTender(t)
				stage := insertStage(t, tenant, tender, lifecycle.StageGeneric, true)
				if c.setup != nil {
					c.setup(t, stage)
				}
				lc := pglc.NewStore(tenantPool(t, postgres.RoleLoop))
				loop := tenantPool(t, postgres.RoleLoop)
				stages := svcauth.NewStages(pgauth.NewStore(loop), svclc.NewLockGate(lc), pgevidence.NewLog(), postgres.NewOutbox())
				svc := svclc.NewWorkflowEvents(wrapped[portlc.EngineStore](t, f, "Engine", lifecyclemocks.NewMockEngineStore, portlc.EngineStore(lc)), lc,
					wrapped[port.EvidenceLog](t, f, "Evidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()), &unknownTypes{}, nopLog{}).
					WithDeliverables(wrapped[portauth.StageDeliverables](t, f, "Deliverables", authoringmocks.NewMockStageDeliverables, portauth.StageDeliverables(stages)))
				instance := uuid.New()
				if c.event != "WorkflowInstanceFailed" {
					instance = instanceOf(t, stage)
				}
				return failureScenario{writes: tenderWrites(t, tender), run: func() error {
					return postgres.NewTransactor(tenantPool(t, postgres.RoleLoop)).RunInTenantTx(context.Background(), tenant, func(ctx context.Context) error {
						return svc.Instance(ctx, svclc.InstanceEvent{Type: c.event, TenantID: tenant, TenderID: tender, StageID: stage, InstanceID: instance,
							At: time.Now().UTC().Add(time.Minute)})
					})
				}}
			}, nil, nil)
		})
	}
}

func TestFinishedWorkflowAbandonsTheOpenDeliverablesOfItsStage(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, lifecycle.StageGeneric, true)
	open, approved := uuid.New(), uuid.New()
	for i, id := range []uuid.UUID{open, approved} {
		_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
			profile_version, eligibility, owning_department_id) VALUES ($1, $2, $3, $4, $5, $5, 'v1', 'not_generatable', $6)`,
			id, tenant, tender, stage, "item_"+strconv.Itoa(i), engDept)
		require.NoError(t, err)
	}
	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'approved' WHERE id = $1`, approved)
	require.NoError(t, err)
	loop := tenantPool(t, postgres.RoleLoop)
	lc := pglc.NewStore(loop)
	stages := svcauth.NewStages(pgauth.NewStore(loop), svclc.NewLockGate(lc), pgevidence.NewLog(), postgres.NewOutbox())
	svc := svclc.NewWorkflowEvents(lc, lc, pgevidence.NewLog(), &unknownTypes{}, nopLog{}).WithDeliverables(stages)

	err = postgres.NewTransactor(loop).RunInTenantTx(context.Background(), tenant, func(ctx context.Context) error {
		return svc.Instance(ctx, svclc.InstanceEvent{Type: "WorkflowInstanceFinished", TenantID: tenant, TenderID: tender, StageID: stage,
			InstanceID: instanceOf(t, stage), At: time.Now().UTC()})
	})

	require.NoError(t, err)
	assert.Equal(t, "completed", engineOf(t, stage).State)
	state := func(id uuid.UUID) (s string) {
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, id).Scan(&s))
		return s
	}
	assert.Equal(t, "abandoned", state(open), "a Stage its workflow finished abandons its open Deliverables (§7.3.31)")
	assert.Equal(t, "approved", state(approved), "an Approved Deliverable stays")
	assert.Equal(t, []string{"DeliverableMoved", "StageMoved"}, filter(entryTypes(t, tender), "DeliverableMoved", "StageMoved"))
	var cause string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload->>'cause' FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'StageMoved'`, tender).Scan(&cause))
	assert.Equal(t, lifecycle.CauseWorkflowFinished, cause)
	assert.Equal(t, []string{"TenderDeliverableAbandoned", "TenderDepartmentsChanged"}, filter(outboxTypes(t, tender.String()), "TenderDeliverableAbandoned", "TenderDepartmentsChanged"))
}

func TestWorkflowInstanceEventOfAnotherInstanceChangesNothing(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, lifecycle.StageGeneric, true)
	lc := pglc.NewStore(tenantPool(t, postgres.RoleLoop))
	svc := svclc.NewWorkflowEvents(lc, lc, pgevidence.NewLog(), &unknownTypes{}, nopLog{})
	before := engineOf(t, stage)

	err := postgres.NewTransactor(tenantPool(t, postgres.RoleLoop)).RunInTenantTx(context.Background(), tenant, func(ctx context.Context) error {
		return svc.Instance(ctx, svclc.InstanceEvent{Type: "WorkflowInstanceFinished", TenantID: tenant, TenderID: tender, StageID: stage,
			InstanceID: uuid.New(), At: time.Now().UTC()})
	})
	require.NoError(t, err)
	assert.Equal(t, before, engineOf(t, stage), "an event of an instance the Stage does not hold is counted unmatched and applies nothing")
	assert.Empty(t, filter(entryTypes(t, tender), lifecycle.EntryStageMoved))
}
