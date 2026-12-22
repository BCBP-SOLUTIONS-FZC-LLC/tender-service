//go:build integration

package postgres_test

import (
	"context"
	"net/http"
	"sync"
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
	// beforeStart runs between a Stage's insert and its inline start.
	beforeStart func(stageID uuid.UUID)
}

type hookedStarter struct {
	svclc.InlineStarter
	env *assignEnv
}

func (s hookedStarter) StartInline(ctx context.Context, tenantID, tenderID, stageID uuid.UUID, timeout time.Duration) string {
	if s.env.beforeStart != nil {
		s.env.beforeStart(stageID)
	}
	return s.InlineStarter.StartInline(ctx, tenantID, tenderID, stageID, timeout)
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
	// An explicit grant admits the caller to a Tender a test restricts.
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(access.Grant{Level: access.LevelApprove}, nil).AnyTimes()
	acc := svclc.NewAccess(sysDepts, grants, wrapped[portlc.Store](t, f, "Store", lifecyclemocks.NewMockStore, portlc.Store(store)))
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
			wrapped[portauth.StageDeliverables](t, f, "Stages", authoringmocks.NewMockStageDeliverables, portauth.StageDeliverables(stages)), hookedStarter{retry, env}, 10*time.Second),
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

func TestAssignWorkflowReplayOfACompletedKeyIgnoresTheChecksOfTheWorldNow(t *testing.T) {
	cases := []struct {
		name  string
		start error
		want  string
	}{
		{name: "an accepted start", want: ""},
		{name: "a refused start", start: &portlc.EngineError{Kind: portlc.EngineRefused, Code: "ASSIGNEE_INELIGIBLE"}, want: "ASSIGNEE_INELIGIBLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAssignEnv(t)
			e.engine.every = &tc.start
			first, _, err := e.run("assign-1")
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.Equal(t, tc.want, codeName(t, err))
			}

			e.inactive, e.unpublished = true, true
			_, err = admin(t).Exec(context.Background(), `DELETE FROM stage_workflow_binding WHERE workflow_id = $1`, e.workflow)
			require.NoError(t, err)
			_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = 'on_hold', held_from_state = 'assessing' WHERE id = $1`, e.tender)
			require.NoError(t, err)

			got, replayed, err := e.run("assign-1")
			assert.True(t, replayed, "the stored answer is replayed, not the refusal of today's checks")
			if tc.want == "" {
				require.NoError(t, err)
				assert.Equal(t, first.Stage.ID, got.Stage.ID)
				assert.Equal(t, first.Accepted, got.Accepted)
				return
			}
			assert.Equal(t, tc.want, codeName(t, err))
		})
	}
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

	announced := len(lifecycleEvents(t, e.tender.String(), "TenderDepartmentsChanged"))

	_, _, err = e.tenders.CancelStage(e.ctx, e.id, &write.Key{Value: "cancel", Fingerprint: "c"}, e.tender, got.Stage.ID, "wrong workflow")
	require.NoError(t, err)
	changed := lifecycleEvents(t, e.tender.String(), "TenderDepartmentsChanged")
	require.Len(t, changed, announced+1)
	assert.EqualValues(t, 2, changed[announced]["version"])
	assert.NotZero(t, changed[announced]["chain_seq"])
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

func TestAssignWorkflowOfAStageCancelledByAPersonAnswersTheStage(t *testing.T) {
	e := newAssignEnv(t)
	e.beforeStart = func(stageID uuid.UUID) {
		_, _, err := e.tenders.CancelStage(e.ctx, e.id, &write.Key{Value: "cancel", Fingerprint: "c"}, e.tender, stageID, "wrong workflow")
		require.NoError(t, err)
	}

	got, _, err := e.run("assign-1")

	require.NoError(t, err, "only a Stage cancelled with cause start_refused is a refused start (§7.1.21 step 16)")
	assert.Equal(t, "cancelled", got.Stage.State)
	assert.False(t, got.Accepted)
}

func TestAssignWorkflowRefusesAnUnknownOverrideBeforeTheDeliverableSet(t *testing.T) {
	e := newAssignEnv(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET regime = NULL, structure = NULL WHERE id = $1`, e.tender)
	require.NoError(t, err)

	_, _, err = e.assign.Assign(e.ctx, e.id, &write.Key{Value: "a", Fingerprint: "a"}, e.tender,
		svclc.AssignInput{WorkflowID: e.workflow, AssigneeOverrides: map[string]uuid.UUID{"No/Such": uuid.New()}})

	assert.Equal(t, "OVERRIDE_MAP_INVALID", codeName(t, err), "the overrides are checked first (§7.1.21 steps 5 and 6)")
}

func TestStrategyAssignmentSupersedesTheApprovedStrategy(t *testing.T) {
	e := newAssignEnvFor(t, "tender_strategy")
	old := insertStage(t, e.id.TenantID, e.tender, "tender_strategy", false)
	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET state = 'approved' WHERE id = $1`, old)
	require.NoError(t, err)
	open := uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, owning_department_id, prepare_node_key)
		VALUES ($1, $2, $3, $4, 'risks', 'Risks', 'v9', 'generatable', $5, 'Old/Prep')`, open, e.id.TenantID, e.tender, old, engDept)
	require.NoError(t, err)

	_, _, err = e.run("assign-1")
	require.NoError(t, err)
	assert.Equal(t, "superseded", readStage(t, old).state, "a new strategy workflow starts the strategy revision (§7.1.21 step 9)")
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, open).Scan(&state))
	assert.Equal(t, "abandoned", state, "the superseded Stage's open Deliverables are abandoned (§7.1.23 step 9)")
	assert.Equal(t, []string{"StageMoved", "DeliverableMoved", "StageStarted"}, entryTypes(t, e.tender)[:3])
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
	t.Run("an override value is no UUID", func(t *testing.T) {
		e := newAssignEnv(t)
		_, _, err := e.assign.Assign(e.ctx, e.id, &write.Key{Value: "a", Fingerprint: "a"}, e.tender,
			svclc.AssignInput{WorkflowID: e.workflow, InvalidOverrides: []string{"No/Such"}})
		assert.Equal(t, "OVERRIDE_MAP_INVALID", codeName(t, err))
		ce, ok := errcode.As(err)
		require.True(t, ok)
		assert.Equal(t, "No/Such", ce.Extensions["node_key"])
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
	named, err := e.assign.PlanGeneric(e.ctx, e.id, tender, &e.workflow)
	require.NoError(t, err, "the named one of several is chosen")
	namedID := uuid.New()
	require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTx(e.ctx, func(ctx context.Context) error {
		return e.assign.InsertGeneric(ctx, e.id, e.tender, namedID, named)
	}))
	var workflow uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_id FROM stage WHERE id = $1`, namedID).Scan(&workflow))
	assert.Equal(t, e.workflow, workflow)
	unclassified := tender
	unclassified.Regime = nil
	_, err = e.assign.PlanGeneric(e.ctx, e.id, unclassified, &e.workflow)
	assert.Equal(t, "CLASSIFICATION_REQUIRED", codeName(t, err))
	tender.State = lifecycle.StateOnHold
	_, err = e.assign.PlanGeneric(e.ctx, e.id, tender, nil)
	assert.Equal(t, "TENDER_ON_HOLD", codeName(t, err))
}

func lifecycleAssignPath(tender string) string { return "/api/v1/tenders/" + tender + "/workflows" }

func lifecycleAssignStages(t *testing.T, tender string) (states []string) {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT state::text FROM stage WHERE tender_id = $1 ORDER BY id`, tender)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		states = append(states, s)
	}
	require.NoError(t, rows.Err())
	return states
}

// lifecycleAssignKey is the stored status of a key, or -1 when the tenant holds no row for it.
func lifecycleAssignKey(t *testing.T, tenant uuid.UUID, key string) int {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT coalesce(response_status, 0) FROM idempotency_key
		WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key)
	require.NoError(t, err)
	defer rows.Close()
	if !rows.Next() {
		require.NoError(t, rows.Err())
		return -1
	}
	var status int16
	require.NoError(t, rows.Scan(&status))
	return int(status)
}

func TestAssignWorkflowRoute_RestrictedTenderGrantBelowEdit_Returns403(t *testing.T) {
	cases := []struct {
		name   string
		level  access.Level
		status int
		code   string
		stages int
	}{
		{name: "a view grant only", level: access.LevelView, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT", stages: 0},
		{name: "an edit grant", level: access.LevelEdit, status: http.StatusCreated, stages: 1},
		{name: "no grant", level: access.LevelNone, status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLCHTTP(t)
			id := e.accepted(t, "Culvert")
			e.classified(t, id)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, id)
			require.NoError(t, err)
			e.acl.grants[e.admin.UserID] = lifecycle.AccessGrant{UserID: e.admin.UserID, Level: tc.level}

			got := e.api.keyed(e.admin, http.MethodPost, lifecycleAssignPath(id), map[string]any{"workflow_id": e.workflow})

			if tc.code == "" {
				got.ok(t, tc.status)
			} else {
				got.refused(t, tc.status, tc.code)
			}
			assert.Len(t, lifecycleAssignStages(t, id), tc.stages)
		})
	}
	t.Run("an admin of another tenant", func(t *testing.T) {
		e, other := newLCHTTP(t), newLCHTTP(t)
		id := e.accepted(t, "Culvert")
		e.classified(t, id)

		e.api.keyed(other.admin, http.MethodPost, lifecycleAssignPath(id), map[string]any{"workflow_id": e.workflow}).
			refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

		assert.Empty(t, lifecycleAssignStages(t, id))
	})
}

func TestAssignWorkflowRoute_EngineRefusesTheStart_AnswersTheMappedRefusalAndEndsTheStage(t *testing.T) {
	cases := []struct {
		name       string
		engineCode string
		nodeKeys   []string
		status     int
		code       string
	}{
		{name: "assignees the engine finds ineligible", engineCode: "ASSIGNEE_INELIGIBLE", nodeKeys: []string{"review", "approve"}, status: http.StatusUnprocessableEntity, code: "ASSIGNEE_INELIGIBLE"},
		{name: "an override map the engine rejects", engineCode: "OVERRIDE_MAP_INVALID", status: http.StatusUnprocessableEntity, code: "OVERRIDE_MAP_INVALID"},
		{name: "a version the engine cannot find", engineCode: "VERSION_NOT_FOUND", status: http.StatusNotFound, code: "WORKFLOW_NOT_FOUND"},
		{name: "a version the engine finds invalid", engineCode: "VERSION_INVALID", status: http.StatusUnprocessableEntity, code: "WORKFLOW_BINDING_INVALID"},
		{name: "a version that is not published", engineCode: "VERSION_NOT_PUBLISHED", status: http.StatusConflict, code: "WORKFLOW_NOT_PUBLISHED"},
		{name: "a code the map does not list", engineCode: "SOMETHING_NEW", status: http.StatusUnprocessableEntity, code: "WORKFLOW_BINDING_INVALID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLCHTTP(t)
			id := e.accepted(t, "Culvert")
			e.classified(t, id)
			refused := error(&portlc.EngineError{Kind: portlc.EngineRefused, Code: tc.engineCode, NodeKeys: tc.nodeKeys})
			e.engine.every = &refused
			key := uuid.NewString()
			send := func() *apiResponse {
				return e.api.do(e.admin, http.MethodPost, lifecycleAssignPath(id), map[string]any{"workflow_id": e.workflow}, "Idempotency-Key", key)
			}
			wantNodes := func(r *apiResponse) {
				if tc.nodeKeys == nil {
					assert.NotContains(t, r.JSON(t), "node_keys")
					return
				}
				assert.Equal(t, []any{"review", "approve"}, r.JSON(t)["node_keys"])
			}

			first := send()
			first.refused(t, tc.status, tc.code)
			assert.Equal(t, tc.engineCode, first.JSON(t)["engine_code"])
			wantNodes(first)
			assert.Equal(t, []string{"cancelled"}, lifecycleAssignStages(t, id))
			assert.Equal(t, http.StatusUnprocessableEntity, lifecycleAssignKey(t, e.admin.TenantID, key), "the key stores the refusal as 422, whatever the mapped status")

			replay := send()
			replay.refused(t, tc.status, tc.code)
			assert.Equal(t, tc.engineCode, replay.JSON(t)["engine_code"])
			wantNodes(replay)
			assert.Len(t, lifecycleAssignStages(t, id), 1, "a replay starts nothing")
		})
	}
}

func TestAssignWorkflowRoute_ReplayOfA202AfterTheJobStartedTheStage_Answers202Pending(t *testing.T) {
	e := newLCHTTP(t)
	id := e.accepted(t, "Culvert")
	e.classified(t, id)
	down := error(&portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"})
	e.engine.every = &down
	key := uuid.NewString()
	send := func() *apiResponse {
		return e.api.do(e.admin, http.MethodPost, lifecycleAssignPath(id), map[string]any{"workflow_id": e.workflow}, "Idempotency-Key", key)
	}

	first := send().ok(t, http.StatusAccepted).JSON(t)
	stage := uuid.MustParse(first["stage"].(map[string]any)["id"].(string))
	instance := uuid.New()
	require.NoError(t, e.store.RecordStartAccepted(asTenant(e.admin.TenantID), e.admin.TenantID, stage, instance, nil))

	replay := send().ok(t, http.StatusAccepted).JSON(t)
	assert.Equal(t, "pending", replay["engine_start"], "a replay answers the stored status, not the Stage's live one")
	assert.Equal(t, instance.String(), replay["stage"].(map[string]any)["workflow_instance_id"], "the Stage in the body is read again")
}

// lifecycleJobFirst takes the start claim the way the Stage retry job does, just before the inline start asks for it.
type lifecycleJobFirst struct {
	real    svclc.InlineStarter
	store   *pglc.Store
	lease   time.Duration
	claimed bool
	err     error
}

func (s *lifecycleJobFirst) StartInline(ctx context.Context, tenantID, tenderID, stageID uuid.UUID, timeout time.Duration) string {
	s.claimed, s.err = s.store.ClaimStageStart(ctx, tenantID, stageID, s.lease)
	return s.real.StartInline(ctx, tenantID, tenderID, stageID, timeout)
}

func TestAssignWorkflow_RetryJobHoldsTheStartClaim_SkipsTheInlineStartAndAnswersPending(t *testing.T) {
	e := newAssignEnv(t)
	var ok error
	e.engine.every = &ok
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	tx := postgres.NewTransactor(pool)
	stages := svcauth.NewStages(pgauth.NewStore(pool), svclc.NewGate(e.tenders), pgevidence.NewLog(), postgres.NewOutbox())
	logger := mocks.NewMockLogger(ctrl)
	logger.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	retry := svclc.NewStageRetry(svclc.StageRetryConfig{
		Policy: lifecycle.RetryPolicy{Base: 15 * time.Second, Cap: 15 * time.Minute, Jitter: 0.2, MaxTries: 24},
		Lease:  2 * time.Minute, Batch: 50,
	}, tx, store, e.engine, pgevidence.NewLog(), postgres.NewOutbox(), logger).WithDeliverables(stages)
	starter := &lifecycleJobFirst{real: retry, store: store, lease: 2 * time.Minute}
	prof, err := profile.Parse([]byte(assignmentProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), e.id.TenantID).Return(prof, nil).AnyTimes()
	ents := mocks.NewMockEntitlementSource(ctrl)
	ents.EXPECT().Get(gomock.Any(), e.id.TenantID).Return(port.Entitlements{State: "active"}, nil).AnyTimes()
	catalog := httpCatalog{published: e.workflow, draft: uuid.New(), version: uuid.New()}
	assign := svclc.NewAssignment(e.tenders, store, catalog, profiles, ents, stages, starter, 10*time.Second)

	got, _, err := assign.Assign(e.ctx, e.id, &write.Key{Value: "assign-1", Fingerprint: "assign-1"}, e.tender, svclc.AssignInput{WorkflowID: e.workflow})

	require.NoError(t, err)
	require.NoError(t, starter.err)
	require.True(t, starter.claimed, "the job held the claim when the inline start asked for it")
	assert.False(t, got.Accepted, "the request answers 202 and leaves the start to the job")
	assert.Nil(t, got.Stage.InstanceID)
	assert.Empty(t, e.engine.started, "the inline start made no engine call")
}

func TestAssignWorkflowRoute_RefusedUnderTheTenderLock_LeavesNoKeyRowAndTheSameKeyStartsAfterResume(t *testing.T) {
	e := newLCHTTP(t)
	id := e.accepted(t, "Culvert")
	e.classified(t, id)
	e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/hold", map[string]any{"reason": "client asked"}).ok(t, http.StatusOK)
	key := uuid.NewString()
	send := func() *apiResponse {
		return e.api.do(e.admin, http.MethodPost, lifecycleAssignPath(id), map[string]any{"workflow_id": e.workflow}, "Idempotency-Key", key)
	}

	send().refused(t, http.StatusConflict, "TENDER_ON_HOLD")
	assert.Equal(t, -1, lifecycleAssignKey(t, e.admin.TenantID, key), "the refusal rolled back the key claim")
	assert.Empty(t, lifecycleAssignStages(t, id))

	e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/resume", map[string]any{"reason": "client is back"}).ok(t, http.StatusOK)
	send().ok(t, http.StatusCreated)
	assert.Equal(t, http.StatusCreated, lifecycleAssignKey(t, e.admin.TenantID, key))
	assert.Len(t, lifecycleAssignStages(t, id), 1)
}

func TestAssignWorkflowRoute_TwoStartsAtOnceForOneStageType_OneCreatedAndTheOtherConflicts(t *testing.T) {
	e := newLCHTTP(t)
	id := e.accepted(t, "Culvert")
	e.classified(t, id)
	ctx := context.Background()
	holder, err := admin(t).Begin(ctx)
	require.NoError(t, err)
	var holderPID int32
	require.NoError(t, holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID))
	_, err = holder.Exec(ctx, `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE`, id)
	require.NoError(t, err)

	var wg sync.WaitGroup
	answers := make([]*apiResponse, 2)
	defer func() {
		_ = holder.Rollback(ctx)
		wg.Wait()
	}()
	for i := range answers {
		wg.Go(func() {
			answers[i] = e.api.keyed(e.admin, http.MethodPost, lifecycleAssignPath(id), map[string]any{"workflow_id": e.workflow})
		})
	}
	watcher := admin(t)
	require.Eventually(t, func() bool {
		var waiting int
		err := watcher.QueryRow(ctx, `WITH RECURSIVE waiting(pid) AS (
				SELECT pid FROM pg_stat_activity WHERE $1::int = ANY (pg_blocking_pids(pid))
				UNION
				SELECT a.pid FROM pg_stat_activity a JOIN waiting w ON w.pid = ANY (pg_blocking_pids(a.pid)))
			SELECT count(*) FROM waiting`, holderPID).Scan(&waiting)
		return err == nil && waiting == 2
	}, 30*time.Second, 20*time.Millisecond, "both starts wait for the Tender row lock")
	require.NoError(t, holder.Rollback(ctx))
	wg.Wait()

	byStatus := map[int]*apiResponse{}
	for _, a := range answers {
		byStatus[a.Status] = a
	}
	require.Len(t, byStatus, 2, "one answer each: %s / %s", answers[0].Body, answers[1].Body)
	require.Contains(t, byStatus, http.StatusCreated)
	require.Contains(t, byStatus, http.StatusConflict)
	assert.Equal(t, "STAGE_ALREADY_LIVE", byStatus[http.StatusConflict].Code())
	assert.Len(t, lifecycleAssignStages(t, id), 1)
}

func TestAssignWorkflowRoute_BodyThatIsNotAValidRequest_Returns400NamingTheField(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		field string
	}{
		{name: "a workflow_id that is a JSON number", body: `{"workflow_id":5}`, field: "workflow_id"},
		{name: "a workflow_id that is not a UUID", body: `{"workflow_id":"not-a-uuid"}`, field: "workflow_id"},
		{name: "assignee_overrides given as an array", body: `{"workflow_id":"` + uuid.NewString() + `","assignee_overrides":[]}`, field: "assignee_overrides"},
		{name: "invalid JSON", body: `{`},
		{name: "an empty body", body: ``},
		{name: "two JSON values", body: `{}{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLCHTTP(t)
			id := e.accepted(t, "Culvert")
			key := uuid.NewString()

			got := e.api.do(e.admin, http.MethodPost, lifecycleAssignPath(id), tc.body, "Idempotency-Key", key)

			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			problems, _ := got.JSON(t)["validationErrors"].([]any)
			require.NotEmpty(t, problems, "body: %s", got.Body)
			first, _ := problems[0].(map[string]any)
			assert.Equal(t, tc.field, first["field"])
			assert.Equal(t, -1, lifecycleAssignKey(t, e.admin.TenantID, key), "nothing was claimed")
		})
	}
}

func TestAssignWorkflowRoute_AssigneeOverrideThatIsNoUUID_Returns422NamingTheNode(t *testing.T) {
	e := newLCHTTP(t)
	id := e.accepted(t, "Culvert")
	e.classified(t, id)

	got := e.api.keyed(e.admin, http.MethodPost, lifecycleAssignPath(id),
		map[string]any{"workflow_id": e.workflow, "assignee_overrides": map[string]any{"No/Such": "not-a-uuid"}})

	got.refused(t, http.StatusUnprocessableEntity, "OVERRIDE_MAP_INVALID")
	assert.Equal(t, "No/Such", got.JSON(t)["node_key"])
	assert.Empty(t, lifecycleAssignStages(t, id), "nothing was started")
}
