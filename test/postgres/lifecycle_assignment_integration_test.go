//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

var (
	engDept = uuid.MustParse("0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10")
	finDept = uuid.MustParse("0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a11")
)

const assignmentProfile = `{"version":"v7","required_facts":{"descriptive":["liquidated_damages"]},
	"intake_flow":{"stage_types":{"bid_preparation":{"deliverables":[
		{"key":"offer","title":"Technical offer","owning_department":"0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10",
		 "contributing_departments":["0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a11"],"eligibility":"generatable","regimes":["public"],
		 "skeletons":{"design_build":"offer_db"}},
		{"key":"hse","title":"HSE plan","owning_department":"0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a11","eligibility":"generatable",
		 "regimes":["public"],"ask_participation":true}]}}},
	"outline_skeletons":{"offer_db":{"entries":[
		{"entry_key":"scope","title":"Scope","position":1,"section_type":"descriptive","tiers":["prepare","review"],"mandatory":true},
		{"entry_key":"method","title":"Method","position":2,"section_type":"procedural","tiers":["prepare"],"mandatory":false,"dependencies":["scope"]}]}}}`

type assignEnv struct {
	assign   *svclc.Assignment
	tenders  *svclc.Tenders
	engine   *fakeEngine
	id       identity.Identity
	tender   uuid.UUID
	workflow uuid.UUID
	ctx      context.Context
	// inactive makes the tenant's entitlements answer a state that starts no workflow; unpublished makes the catalog
	// answer a workflow with no published version.
	inactive, unpublished bool
}

func newAssignEnv(t *testing.T) *assignEnv {
	t.Helper()
	return newAssignEnvFor(t, "bid_preparation")
}

func newAssignEnvFor(t *testing.T, stageType string) *assignEnv {
	t.Helper()
	return newAssignEnvWith(t, stageType, nil)
}

// newAssignEnvWith builds the service with every port it depends on wrapped by f, when f is set.
func newAssignEnvWith(t *testing.T, stageType string, f *faults) *assignEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET regime = 'public', structure = 'design_build' WHERE id = $1`, tender)
	require.NoError(t, err)
	workflow, version := uuid.New(), uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO stage_workflow_binding (id, tenant_id, workflow_id, stage_type)
		VALUES ($1, $2, $3, $4)`, uuid.New(), tenant, workflow, stageType)
	require.NoError(t, err)

	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:test", nil).AnyTimes()
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	acc := svclc.NewAccess(sysDepts, mocks.NewMockGrants(ctrl), wrapped[portlc.Store](t, f, "Store", lifecyclemocks.NewMockStore, portlc.Store(store)))
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, wrapped[port.IdempotencyStore](t, f, "Idem", mocks.NewMockIdempotencyStore, pgidem.NewStore()))
	tenders := svclc.NewTenders(acc, wrapped[portlc.Store](t, f, "Store", lifecyclemocks.NewMockStore, portlc.Store(store)),
		wrapped[port.EvidenceLog](t, f, "Evidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()),
		wrapped[port.Outbox](t, f, "Outbox", mocks.NewMockOutbox, postgres.NewOutbox()), writes, crypto)
	stages := svcauth.NewStages(pgauth.NewStore(pool), svclc.NewGate(tenders), pgevidence.NewLog(), postgres.NewOutbox())
	tenders.WithDeliverables(stages)

	catalog := lifecyclemocks.NewMockWorkflowCatalog(ctrl)
	env := &assignEnv{}
	catalog.EXPECT().Workflow(gomock.Any(), gomock.Any(), workflow).DoAndReturn(func(context.Context, identity.Identity, uuid.UUID) (portlc.Workflow, error) {
		if env.unpublished {
			return portlc.Workflow{ID: workflow}, nil
		}
		return portlc.Workflow{ID: workflow, PublishedVersion: &version}, nil
	}).AnyTimes()
	catalog.EXPECT().Nodes(gomock.Any(), gomock.Any(), workflow, version).Return([]portlc.Node{
		{Key: "Eng/Prep", DepartmentID: &engDept, Tier: "prepare"},
		{Key: "Eng/Review", DepartmentID: &engDept, Tier: "review"},
		{Key: "Fin/Ask", DepartmentID: &finDept, Tier: "participation"},
	}, nil).AnyTimes()
	prof, err := profile.Parse([]byte(assignmentProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(prof, nil).AnyTimes()
	ents := mocks.NewMockEntitlementSource(ctrl)
	ents.EXPECT().Get(gomock.Any(), tenant).DoAndReturn(func(context.Context, uuid.UUID) (port.Entitlements, error) {
		if env.inactive {
			return port.Entitlements{State: "suspended"}, nil
		}
		return port.Entitlements{State: "active"}, nil
	}).AnyTimes()

	engine := &fakeEngine{starts: map[uuid.UUID]error{}, started: map[uuid.UUID]uuid.UUID{}}
	logger := mocks.NewMockLogger(ctrl)
	logger.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	retry := svclc.NewStageRetry(svclc.StageRetryConfig{
		Policy: lifecycle.RetryPolicy{Base: 15 * time.Second, Cap: 15 * time.Minute, Jitter: 0.2, MaxTries: 24},
		Lease:  2 * time.Minute, Batch: 50,
	}, tx, store, engine, pgevidence.NewLog(), postgres.NewOutbox(), logger).WithDeliverables(stages)

	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	*env = assignEnv{
		assign: svclc.NewAssignment(tenders, wrapped[portlc.BindingStore](t, f, "Bindings", lifecyclemocks.NewMockBindingStore, portlc.BindingStore(store)),
			wrapped[portlc.WorkflowCatalog](t, f, "Catalog", lifecyclemocks.NewMockWorkflowCatalog, portlc.WorkflowCatalog(catalog)),
			wrapped[port.ProfileSource](t, f, "Profiles", mocks.NewMockProfileSource, port.ProfileSource(profiles)),
			wrapped[port.EntitlementSource](t, f, "Ents", mocks.NewMockEntitlementSource, port.EntitlementSource(ents)),
			wrapped[portauth.StageDeliverables](t, f, "Stages", authoringmocks.NewMockStageDeliverables, portauth.StageDeliverables(stages)), retry, 10*time.Second),
		tenders: tenders, engine: engine, id: id, tender: tender, workflow: workflow, ctx: asTenant(tenant),
	}
	return env
}

func (e *assignEnv) run(key string) (svclc.Assigned, bool, error) {
	return e.assign.Assign(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, svclc.AssignInput{WorkflowID: e.workflow})
}

func TestAssignWorkflowCreatesTheStageAndItsDeliverables(t *testing.T) {
	e := newAssignEnv(t)
	var ok error
	e.engine.every = &ok

	got, replayed, err := e.run("assign-1")
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.True(t, got.Accepted, "the engine accepted the start inline (§7.1.21 step 13)")
	require.NotNil(t, got.Stage.InstanceID)
	assert.Equal(t, "bid_preparation", got.Stage.Type)

	ctx := context.Background()
	var deliverable, owning uuid.UUID
	var contributing []uuid.UUID
	var state, review string
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT id, owning_department_id, contributing_department_ids, state::text, review_node_key
		FROM deliverable WHERE stage_id = $1`, got.Stage.ID).Scan(&deliverable, &owning, &contributing, &state, &review))
	assert.Equal(t, engDept, owning)
	assert.Equal(t, []uuid.UUID{finDept}, contributing)
	assert.Equal(t, "not_started", state)
	assert.Equal(t, "Eng/Review", review)

	var scope, method uuid.UUID
	var deps []uuid.UUID
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT id FROM section WHERE deliverable_id = $1 AND skeleton_entry_key = 'scope'`, deliverable).Scan(&scope))
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT id, depends_on_section_ids FROM section WHERE deliverable_id = $1 AND skeleton_entry_key = 'method'`,
		deliverable).Scan(&method, &deps))
	assert.Equal(t, []uuid.UUID{scope}, deps, "a dependency names the Section of its entry key")

	var questions int
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT count(*) FROM participation_question WHERE stage_id = $1 AND node_key = 'Fin/Ask'`,
		got.Stage.ID).Scan(&questions))
	assert.Equal(t, 1, questions, "the HSE plan waits for its department's answer (§7.3.29 step 1)")

	var version int64
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT departments_version FROM tender WHERE id = $1`, e.tender).Scan(&version))
	assert.Equal(t, int64(1), version)
	assert.Equal(t, []string{"DeliverableMoved", "StageStarted"}, entryTypes(t, e.tender))
	assert.Equal(t, []string{"TenderDeliverableChanged", "TenderDepartmentsChanged"}, outboxTypes(t, e.tender.String()))

	_, replayed, err = e.run("assign-1")
	require.NoError(t, err)
	assert.True(t, replayed, "the same key replays the Stage")

	_, _, err = e.run("assign-2")
	assert.Equal(t, "STAGE_ALREADY_LIVE", codeName(t, err))
}

func TestAssignWorkflowWithTheEngineDownLeavesTheStartPending(t *testing.T) {
	e := newAssignEnv(t)
	got, _, err := e.run("assign-1")
	require.NoError(t, err)
	assert.False(t, got.Accepted, "a timeout or 503 answers 202 and the job finishes the start (§7.1.21 step 14)")
	assert.Nil(t, got.Stage.InstanceID)
}

func TestAssignWorkflowRefusedEndsTheStageAndItsDeliverables(t *testing.T) {
	e := newAssignEnv(t)
	refused := error(&portlc.EngineError{Kind: portlc.EngineRefused, Code: "ASSIGNEE_INELIGIBLE"})
	e.engine.every = &refused

	_, _, err := e.run("assign-1")
	assert.Equal(t, "ASSIGNEE_INELIGIBLE", codeName(t, err), "a person's start ends at once (§7.1.21 step 15)")
	var stageState, deliverableState string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT s.state::text, d.state::text FROM stage s
		JOIN deliverable d ON d.stage_id = s.id WHERE s.tender_id = $1`, e.tender).Scan(&stageState, &deliverableState))
	assert.Equal(t, "cancelled", stageState)
	assert.Equal(t, "abandoned", deliverableState, "a Stage ended by a refused start abandons its Deliverables (§7.3.31)")
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderDeliverableAbandoned")

	_, replayed, err := e.run("assign-1")
	assert.True(t, replayed)
	assert.Equal(t, "ASSIGNEE_INELIGIBLE", codeName(t, err), "a replay answers the stored refusal (§7.1.21 step 16)")
}

func TestAssignWorkflowNeedsAClassifiedTender(t *testing.T) {
	e := newAssignEnv(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET regime = NULL WHERE id = $1`, e.tender)
	require.NoError(t, err)
	_, _, err = e.run("assign-1")
	assert.Equal(t, "CLASSIFICATION_REQUIRED", codeName(t, err))
}

func TestCancelledStageAbandonsItsOpenDeliverables(t *testing.T) {
	e := newAssignEnv(t)
	got, _, err := e.run("assign-1")
	require.NoError(t, err)

	_, _, err = e.tenders.CancelStage(e.ctx, e.id, &write.Key{Value: "cancel", Fingerprint: "c"}, e.tender, got.Stage.ID, "wrong workflow")
	require.NoError(t, err)
	var state string
	var version int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT d.state::text, t.departments_version FROM deliverable d
		JOIN tender t ON t.id = d.tender_id WHERE d.stage_id = $1`, got.Stage.ID).Scan(&state, &version))
	assert.Equal(t, "abandoned", state, "a Tender Admin's cancellation abandons the open Deliverables (§7.3.31)")
	assert.Equal(t, int64(2), version, "the abandon announces the working departments again")
	var sections int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM section s JOIN deliverable d ON d.id = s.deliverable_id
		WHERE d.stage_id = $1 AND s.state <> 'abandoned'`, got.Stage.ID).Scan(&sections))
	assert.Zero(t, sections)
	assert.Equal(t, []string{"DeliverableMoved", "StageStarted", "DeliverableMoved", "StageCancelled"}, entryTypes(t, e.tender))
}

func TestStrategyAssignmentSupersedesTheApprovedStrategy(t *testing.T) {
	e := newAssignEnvFor(t, "tender_strategy")
	old := insertStage(t, e.id.TenantID, e.tender, "tender_strategy", false)
	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET state = 'approved' WHERE id = $1`, old)
	require.NoError(t, err)

	_, _, err = e.run("assign-1")
	require.NoError(t, err)
	assert.Equal(t, "superseded", readStage(t, old).state, "a new strategy workflow starts the strategy revision (§7.1.21 step 9)")
	assert.Equal(t, []string{"StageMoved", "StageStarted"}, entryTypes(t, e.tender))
}

func TestAssigningAWorkflowReturnsEveryStoreAndPeerFailure(t *testing.T) {
	t.Run("a start the engine accepts", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newAssignEnvWith(t, "bid_preparation", f)
			var ok error
			e.engine.every = &ok
			return failureScenario{writes: tenderWrites(t, e.tender), steps: true, run: func() error {
				_, _, err := e.run("assign")
				return err
			}}
		}, nil, nil)
	})
	t.Run("a start the engine refuses", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newAssignEnvWith(t, "bid_preparation", f)
			refused := error(&portlc.EngineError{Kind: portlc.EngineRefused, Code: "ASSIGNEE_INELIGIBLE"})
			e.engine.every = &refused
			return failureScenario{writes: tenderWrites(t, e.tender), steps: true, run: func() error {
				_, _, err := e.run("assign")
				if c, ok := errcode.As(err); ok && c.Code.Name() == "ASSIGNEE_INELIGIBLE" {
					return nil
				}
				return err
			}}
		}, map[string]string{
			"Store.RaiseDepartmentsVersion#2": "the refusal is the answer; the ended Stage's departments announcement is repaired by the retry job",
			"Store.WorkingDepartments#2":      "the refusal is the answer; the ended Stage's departments announcement is repaired by the retry job",
		}, nil)
	})
	t.Run("a strategy that supersedes the approved one", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newAssignEnvWith(t, "tender_strategy", f)
			old := insertStage(t, e.id.TenantID, e.tender, "tender_strategy", false)
			_, err := admin(t).Exec(context.Background(), `UPDATE stage SET state = 'approved' WHERE id = $1`, old)
			require.NoError(t, err)
			return failureScenario{writes: tenderWrites(t, e.tender), steps: true, run: func() error {
				_, _, err := e.run("assign")
				return err
			}}
		}, nil, nil)
	})
	t.Run("the generic Stage of a confirmed addendum", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newAssignEnvWith(t, "generic", f)
			tender, err := svclc.NewGate(e.tenders).Load(e.ctx, e.id, e.tender, 0, false)
			require.NoError(t, err)
			tx := postgres.NewTransactor(tenantPool(t, postgres.RoleApp))
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				plan, err := e.assign.PlanGeneric(e.ctx, e.id, tender, nil)
				if err != nil {
					return err
				}
				return tx.RunInTx(e.ctx, func(ctx context.Context) error {
					return e.assign.InsertGeneric(ctx, e.id, e.tender, uuid.New(), plan)
				})
			}}
		}, nil, nil)
	})
}

func TestAssignWorkflowRefusals(t *testing.T) {
	t.Run("the caller is not a Tender Admin", func(t *testing.T) {
		e := newAssignEnv(t)
		e.id.Roles = []string{"tender_member"}
		_, _, err := e.run("a")
		assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))
	})
	t.Run("the tenant is not active", func(t *testing.T) {
		e := newAssignEnv(t)
		e.inactive = true
		_, _, err := e.run("a")
		assert.Equal(t, "TENANT_NOT_ACTIVE", codeName(t, err))
		assert.Empty(t, outboxTypes(t, e.tender.String()))
	})
	t.Run("the workflow is not bound", func(t *testing.T) {
		e := newAssignEnv(t)
		_, _, err := e.assign.Assign(e.ctx, e.id, &write.Key{Value: "a", Fingerprint: "a"}, e.tender, svclc.AssignInput{WorkflowID: uuid.New()})
		assert.Equal(t, "WORKFLOW_NOT_BOUND", codeName(t, err))
	})
	t.Run("the workflow is bound per Package", func(t *testing.T) {
		e := newAssignEnvFor(t, "subcontractor_procurement")
		_, err := admin(t).Exec(context.Background(), `UPDATE stage_workflow_binding SET per_package = true WHERE workflow_id = $1`, e.workflow)
		require.NoError(t, err)
		_, _, err = e.run("a")
		assert.Equal(t, "WORKFLOW_BINDING_INVALID", codeName(t, err), "a package workflow is started by the service")
	})
	t.Run("the workflow has no published version", func(t *testing.T) {
		e := newAssignEnv(t)
		e.unpublished = true
		_, _, err := e.run("a")
		assert.Equal(t, "WORKFLOW_NOT_PUBLISHED", codeName(t, err))
	})
	t.Run("an override names a node the workflow lacks", func(t *testing.T) {
		e := newAssignEnv(t)
		_, _, err := e.assign.Assign(e.ctx, e.id, &write.Key{Value: "a", Fingerprint: "a"}, e.tender,
			svclc.AssignInput{WorkflowID: e.workflow, AssigneeOverrides: map[string]uuid.UUID{"No/Such": uuid.New()}})
		assert.Equal(t, "OVERRIDE_MAP_INVALID", codeName(t, err))
	})
	t.Run("the Tender is on hold, closed or not yet accepted", func(t *testing.T) {
		for state, code := range map[string]string{"on_hold": "TENDER_ON_HOLD", "received": "TENDER_STATE_CONFLICT"} {
			e := newAssignEnv(t)
			if state == "on_hold" {
				asReplica(t, "UPDATE tender SET state = 'on_hold', held_from_state = 'assessing' WHERE id = '"+e.tender.String()+"'")
			} else {
				asReplica(t, "UPDATE tender SET state = 'received' WHERE id = '"+e.tender.String()+"'")
			}
			_, _, err := e.run("a")
			assert.Equal(t, code, codeName(t, err), state)
		}
		e := newAssignEnv(t)
		closeTender(t, e.tender)
		_, _, err := e.run("a")
		assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
	})
	t.Run("a generic Stage of a closed Tender or an inactive tenant", func(t *testing.T) {
		e := newAssignEnv(t)
		tender, err := svclc.NewGate(e.tenders).Load(e.ctx, e.id, e.tender, 0, false)
		require.NoError(t, err)
		e.inactive = true
		_, err = e.assign.PlanGeneric(e.ctx, e.id, tender, nil)
		assert.Equal(t, "TENANT_NOT_ACTIVE", codeName(t, err))
		e.inactive = false
		tender.State = lifecycle.StateWithdrawn
		_, err = e.assign.PlanGeneric(e.ctx, e.id, tender, nil)
		assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
	})
}

func TestGenericStageOfAConfirmedAddendum(t *testing.T) {
	e := newAssignEnv(t)
	tender, err := svclc.NewGate(e.tenders).Load(e.ctx, e.id, e.tender, 0, false)
	require.NoError(t, err)
	_, err = e.assign.PlanGeneric(e.ctx, e.id, tender, nil)
	assert.Equal(t, "STAGE_BINDING_MISSING", codeName(t, err), "a tenant that binds no generic workflow (§7.2.13 step 7)")

	_, err = admin(t).Exec(context.Background(), `UPDATE stage_workflow_binding SET stage_type = 'generic' WHERE workflow_id = $1`, e.workflow)
	require.NoError(t, err)
	other := uuid.New()
	_, err = e.assign.PlanGeneric(e.ctx, e.id, tender, &other)
	assert.Equal(t, "WORKFLOW_BINDING_INVALID", codeName(t, err), "a named workflow the tenant does not bind as generic")
	plan, err := e.assign.PlanGeneric(e.ctx, e.id, tender, nil)
	require.NoError(t, err, "the tenant's only generic workflow is chosen")

	stageID := uuid.New()
	require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(e.ctx, func(ctx context.Context) error {
		return e.assign.InsertGeneric(ctx, e.id, e.tender, stageID, plan)
	}))
	var stageType, cause string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT stage_type FROM stage WHERE id = $1`, stageID).Scan(&stageType))
	assert.Equal(t, lifecycle.StageGeneric, stageType)
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload ->> 'cause' FROM evidence_log WHERE chain_key = $1
		AND entry_type = 'StageStarted' AND payload ->> 'stage_id' = $2`, e.tender, stageID.String()).Scan(&cause))
	assert.Equal(t, lifecycle.CauseAddendumConfirmation, cause, "the confirming person's start (§7.2.13 step 6)")

	_, err = admin(t).Exec(context.Background(), `INSERT INTO stage_workflow_binding (id, tenant_id, workflow_id, stage_type)
		VALUES ($1, $2, $3, 'generic')`, uuid.New(), e.id.TenantID, uuid.New())
	require.NoError(t, err)
	_, err = e.assign.PlanGeneric(e.ctx, e.id, tender, nil)
	assert.Equal(t, "WORKFLOW_REQUIRED", codeName(t, err), "several bound generic workflows with none named")
	tender.State = lifecycle.StateOnHold
	_, err = e.assign.PlanGeneric(e.ctx, e.id, tender, nil)
	assert.Equal(t, "TENDER_ON_HOLD", codeName(t, err))
}
