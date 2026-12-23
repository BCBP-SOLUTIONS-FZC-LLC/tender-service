//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement"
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
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const svcStartProfile = `{"version":"v9","required_facts":{"descriptive":[]},
	"intake_flow":{"stage_types":{"subcontractor_procurement":{"deliverables":[
		{"key":"package_scope","title":"Package scope","owning_department":"0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10",
		 "eligibility":"generatable","regimes":["public"]}]},
		"bid_preparation":{"deliverables":[
		{"key":"offer","title":"Offer","owning_department":"0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10",
		 "eligibility":"generatable","regimes":["public"]}]}}},
	"outline_skeletons":{}}`

type svcStartEnv struct {
	svc       *svclc.ServiceStages
	tx        port.Transactor
	tenders   *svclc.Tenders
	id        identity.Identity
	tenant    uuid.UUID
	tender    uuid.UUID
	pkg       uuid.UUID
	principal uuid.UUID
	workflow  uuid.UUID
	ctx       context.Context
	// published is the version the catalog answers; nil answers a workflow with no published version.
	published *uuid.UUID
	// principalErr and catalogErr make the principal or the catalog read fail.
	principalErr, catalogErr error
}

// newSvcStartEnv builds a classified Tender with one Package and the tenant's per-package binding for
// subcontractor_procurement, unless binding is false.
func newSvcStartEnv(t *testing.T, binding bool) *svcStartEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	ctx := context.Background()
	_, err := admin(t).Exec(ctx, `UPDATE tender SET regime = 'public', structure = 'design_build' WHERE id = $1`, tender)
	require.NoError(t, err)
	pkg, workflow, version := uuid.New(), uuid.New(), uuid.New()
	_, err = admin(t).Exec(ctx, `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
		VALUES ($1, $2, $3, 1, 'Steelwork', $4)`, pkg, tenant, tender, engDept)
	require.NoError(t, err)
	if binding {
		_, err = admin(t).Exec(ctx, `INSERT INTO stage_workflow_binding (id, tenant_id, workflow_id, stage_type, per_package)
			VALUES ($1, $2, $3, 'subcontractor_procurement', true)`, uuid.New(), tenant, workflow)
		require.NoError(t, err)
	}

	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:test", nil).AnyTimes()
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(access.Grant{Level: access.LevelApprove}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(),
		write.NewRunner(tx, pgidem.NewStore()), crypto)
	stages := svcauth.NewStages(pgauth.NewStore(pool), svclc.NewGate(tenders), pgevidence.NewLog(), postgres.NewOutbox())
	tenders.WithDeliverables(stages).WithPackages(svcproc.NewPackages(svcproc.PackageDeps{Store: pgproc.NewStore(pool)}))

	env := &svcStartEnv{published: &version}
	catalog := lifecyclemocks.NewMockWorkflowCatalog(ctrl)
	catalog.EXPECT().Workflow(gomock.Any(), gomock.Any(), workflow).DoAndReturn(func(context.Context, identity.Identity, uuid.UUID) (portlc.Workflow, error) {
		return portlc.Workflow{ID: workflow, PublishedVersion: env.published}, env.catalogErr
	}).AnyTimes()
	catalog.EXPECT().Nodes(gomock.Any(), gomock.Any(), workflow, version).Return([]portlc.Node{
		{Key: "Eng/Prep", DepartmentID: &engDept, Tier: "prepare"},
	}, nil).AnyTimes()
	prof, err := profile.Parse([]byte(svcStartProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(prof, nil).AnyTimes()
	principal := uuid.New()
	principals := authoringmocks.NewMockPrincipals(ctrl)
	principals.EXPECT().Principal(gomock.Any(), tenant).DoAndReturn(func(context.Context, uuid.UUID) (portauth.Principal, error) {
		return portauth.Principal{ID: principal, Status: "active"}, env.principalErr
	}).AnyTimes()
	assign := svclc.NewAssignment(tenders, store, catalog, profiles, mocks.NewMockEntitlementSource(ctrl), stages, nil, 0)

	*env = svcStartEnv{
		svc:     svclc.NewServiceStages(assign, principals, svclc.NewRecorder(store, pgevidence.NewLog(), "test")),
		tenders: tenders, tx: tx, id: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}},
		tenant: tenant, tender: tender, pkg: pkg, principal: principal, workflow: workflow, ctx: asTenant(tenant), published: &version,
	}
	return env
}

func (e *svcStartEnv) start() portlc.ServiceStart {
	return portlc.ServiceStart{StageType: lifecycle.StageSubcontractorProcurement, PackageID: &e.pkg, Cause: "package_created"}
}

func (e *svcStartEnv) tenderRow() lifecycle.Tender {
	regime, structure := "public", "design_build"
	return lifecycle.Tender{ID: e.tender, TenantID: e.tenant, Regime: &regime, Structure: &structure}
}

// run plans the start and inserts it in one tenant transaction, as a causing route does.
func (e *svcStartEnv) run(t *testing.T, stageID uuid.UUID) (portlc.ServicePlan, error) {
	t.Helper()
	p, err := e.svc.PlanService(e.ctx, e.id, e.tenderRow(), e.start())
	if err != nil {
		return p, err
	}
	return p, e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.InsertService(ctx, e.id, e.tender, stageID, p)
	})
}

func TestServiceStageStartsThePackageWorkflowUnderThePrincipal(t *testing.T) {
	e := newSvcStartEnv(t, true)
	stageID := uuid.New()

	p, err := e.run(t, stageID)

	require.NoError(t, err)
	assert.Empty(t, p.Fault)
	var pkg, startedBy uuid.UUID
	var byService bool
	var wanted string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT package_id, started_by_subject_id, started_by_service,
		engine_wanted::text FROM stage WHERE id = $1`, stageID).Scan(&pkg, &startedBy, &byService, &wanted))
	assert.Equal(t, e.pkg, pkg)
	assert.Equal(t, e.principal, startedBy, "the automation principal starts it (§7.1.22 step 6)")
	assert.True(t, byService)
	assert.Equal(t, "running", wanted)
	var deliverablePkg uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT package_id FROM deliverable WHERE stage_id = $1`, stageID).Scan(&deliverablePkg))
	assert.Equal(t, e.pkg, deliverablePkg, "a Deliverable of a package workflow carries the Package (§7.1.22 step 7)")
	assert.Equal(t, []string{"DeliverableMoved", "StageStarted"}, entryTypes(t, e.tender))
	var cause string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload->>'cause' FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'StageStarted'`, e.tender).Scan(&cause))
	assert.Equal(t, "package_created", cause)
}

func TestServiceStageStartedByAJobRecordsTheJobAsItsActor(t *testing.T) {
	e := newSvcStartEnv(t, true)
	e.id = identity.Identity{TenantID: e.tenant, System: true, RequestID: "deadline"}

	_, err := e.run(t, uuid.New())

	require.NoError(t, err)
	rows, err := admin(t).Query(context.Background(), `SELECT entry_type || ':' || actor_kind::text || ':' || coalesce(actor_sub_at_time, '')
		FROM evidence_log WHERE chain_key = $1 ORDER BY seq`, e.tender)
	require.NoError(t, err)
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	assert.Equal(t, []string{"DeliverableMoved:system:tender-service/deadline", "StageStarted:system:tender-service/deadline"}, got,
		"a job's entries name no person (§7.5.3 step 7)")
}

// revisedOffer gives the tenant a Stage-level binding for bid_preparation and the Tender an Approved offer
// Deliverable in an earlier bid preparation Stage, and answers the start a revised offer makes for it under key.
func (e *svcStartEnv) revisedOffer(t *testing.T, key string) (portlc.ServiceStart, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	_, err := admin(t).Exec(ctx, `INSERT INTO stage_workflow_binding (id, tenant_id, workflow_id, stage_type, per_package)
		VALUES ($1, $2, $3, 'bid_preparation', false)`, uuid.New(), e.tenant, e.workflow)
	require.NoError(t, err)
	old := insertStage(t, e.tenant, e.tender, "bid_preparation", false)
	offer := uuid.New()
	_, err = admin(t).Exec(ctx, `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version,
		eligibility, owning_department_id, prepare_node_key) VALUES ($1, $2, $3, $4, 'offer', 'Offer', 'v9', 'generatable', $5, 'Old/Prep')`,
		offer, e.tenant, e.tender, old, engDept)
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `UPDATE deliverable SET state = 'approved' WHERE id = $1`, offer)
	require.NoError(t, err)
	return portlc.ServiceStart{StageType: "bid_preparation", Cause: "revised_offer",
		Reopen: []portlc.Reopen{{DeliverableID: offer, Key: key}}}, offer
}

// runStart plans the start and inserts it in one tenant transaction.
func (e *svcStartEnv) runStart(t *testing.T, stageID uuid.UUID, start portlc.ServiceStart) (portlc.ServicePlan, error) {
	t.Helper()
	p, err := e.svc.PlanService(e.ctx, e.id, e.tenderRow(), start)
	if err != nil {
		return p, err
	}
	return p, e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.InsertService(ctx, e.id, e.tender, stageID, p)
	})
}

func TestServiceStageOfARevisedOfferReopensOnlyTheNamedDeliverables(t *testing.T) {
	e := newSvcStartEnv(t, false)
	start, offer := e.revisedOffer(t, "offer")
	stageID := uuid.New()

	p, err := e.runStart(t, stageID, start)

	require.NoError(t, err)
	assert.Empty(t, p.Fault)
	var stageOf uuid.UUID
	var state, prep string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT stage_id, state::text, prepare_node_key FROM deliverable WHERE id = $1`,
		offer).Scan(&stageOf, &state, &prep))
	assert.Equal(t, stageID, stageOf, "the reopened Deliverable joins the revised offer's Stage (§7.1.22 step 7)")
	assert.Equal(t, "in_preparation", state)
	assert.Equal(t, "Eng/Prep", prep, "with the node keys of the version the Stage runs")
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM deliverable WHERE stage_id = $1`, stageID).Scan(&n))
	assert.Equal(t, 1, n, "no Deliverable of the set is created")
}

func TestServiceStageOfARevisedOfferWithADeliverableOutsideTheSetIsAFault(t *testing.T) {
	e := newSvcStartEnv(t, false)
	start, offer := e.revisedOffer(t, "retired")
	stageID := uuid.New()

	p, err := e.runStart(t, stageID, start)

	require.NoError(t, err, "the decision still commits (§7.1.22 step 5)")
	assert.Equal(t, "WORKFLOW_BINDING_INVALID", p.Fault, "a reopened Deliverable with no plan in the new version is a configuration fault")
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM stage WHERE id = $1`, stageID).Scan(&n))
	assert.Zero(t, n)
	var reopen string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT inputs->'reopen'->0->>'deliverable_id' FROM terminal_failure
		WHERE tender_id = $1 AND operation = 'stage_start'`, e.tender).Scan(&reopen))
	assert.Equal(t, offer.String(), reopen, "the record names the Deliverables, so its replay reopens them")
}

func TestServiceStageOnAHeldTenderWaitsForTheResume(t *testing.T) {
	e := newSvcStartEnv(t, true)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'on_hold' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	stageID := uuid.New()

	_, err = e.run(t, stageID)

	require.NoError(t, err)
	var wanted string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT engine_wanted::text FROM stage WHERE id = $1`, stageID).Scan(&wanted))
	assert.Equal(t, "paused", wanted)
}

func TestServiceStageConfigurationFaultsCommitAFailureRecord(t *testing.T) {
	cases := []struct {
		name    string
		binding bool
		setup   func(e *svcStartEnv)
		code    string
	}{
		{name: "no package binding", binding: false, code: "STAGE_BINDING_MISSING"},
		{name: "no published version", binding: true, setup: func(e *svcStartEnv) { e.published = nil }, code: "WORKFLOW_NOT_PUBLISHED"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newSvcStartEnv(t, c.binding)
			if c.setup != nil {
				c.setup(e)
			}
			stageID := uuid.New()

			p, err := e.run(t, stageID)

			require.NoError(t, err, "the causing act still commits (§7.1.22 step 5)")
			assert.Equal(t, c.code, p.Fault)
			var stages int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM stage WHERE tender_id = $1`, e.tender).Scan(&stages))
			assert.Zero(t, stages)
			var op, code string
			var subject *uuid.UUID
			var inputs []byte
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT operation, error_code, subject_id, inputs FROM terminal_failure
				WHERE tender_id = $1`, e.tender).Scan(&op, &code, &subject, &inputs))
			assert.Equal(t, "stage_start", op)
			assert.Equal(t, c.code, code)
			assert.Nil(t, subject)
			var in map[string]any
			require.NoError(t, json.Unmarshal(inputs, &in))
			assert.Equal(t, map[string]any{"stage_type": "subcontractor_procurement", "package_id": e.pkg.String(), "cause": "package_created",
				"per_package": true}, in, "the replay reads the same binding again (§7.1.30 step 4)")
			assert.Equal(t, []string{"TenderStageStartFailed"}, outboxTypes(t, e.tender.String()))
			var payload []byte
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload::jsonb -> 'data' FROM outbox_events WHERE ordering_key = $1`,
				e.tender.String()).Scan(&payload))
			var ev map[string]any
			require.NoError(t, json.Unmarshal(payload, &ev))
			assert.NotContains(t, ev, "stage_id", "no Stage exists to name")
			assert.Equal(t, "subcontractor_procurement", ev["stage_type"])
			assert.Equal(t, c.code, ev["error_code"])
		})
	}
}

func TestServiceStagePerPackageStartWithNoPackage(t *testing.T) {
	perPackage := portlc.ServiceStart{StageType: lifecycle.StageSubcontractorProcurement, Cause: "package_list_approved", PerPackage: true}
	t.Run("plans from the per-package binding", func(t *testing.T) {
		e := newSvcStartEnv(t, true)

		p, err := e.svc.PlanService(e.ctx, e.id, e.tenderRow(), perPackage)

		require.NoError(t, err)
		assert.Empty(t, p.Fault, "the package list approval plans before it reads its Packages (§7.4.13 step 9)")
	})
	t.Run("a missing binding records a failure naming no Package", func(t *testing.T) {
		e := newSvcStartEnv(t, false)
		_, err := admin(t).Exec(context.Background(), `INSERT INTO stage_workflow_binding (id, tenant_id, workflow_id, stage_type)
			VALUES ($1, $2, $3, 'subcontractor_procurement')`, uuid.New(), e.tenant, uuid.New())
		require.NoError(t, err)

		p, err := e.svc.PlanService(e.ctx, e.id, e.tenderRow(), perPackage)
		require.NoError(t, err)
		assert.Equal(t, "STAGE_BINDING_MISSING", p.Fault, "the Stage-level binding is not a package workflow's")
		require.NoError(t, e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
			return e.svc.InsertService(ctx, e.id, e.tender, uuid.New(), p)
		}))

		var inputs []byte
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT inputs FROM terminal_failure WHERE tender_id = $1`, e.tender).Scan(&inputs))
		var in map[string]any
		require.NoError(t, json.Unmarshal(inputs, &in))
		assert.Equal(t, map[string]any{"stage_type": "subcontractor_procurement", "package_id": nil, "cause": "package_list_approved",
			"per_package": true}, in)
	})
}

func TestServiceStageStageLevelBindingDoesNotStartAPackageWorkflow(t *testing.T) {
	e := newSvcStartEnv(t, false)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO stage_workflow_binding (id, tenant_id, workflow_id, stage_type)
		VALUES ($1, $2, $3, 'subcontractor_procurement')`, uuid.New(), e.tenant, uuid.New())
	require.NoError(t, err)

	p, err := e.svc.PlanService(e.ctx, e.id, e.tenderRow(), e.start())

	require.NoError(t, err)
	assert.Equal(t, "STAGE_BINDING_MISSING", p.Fault, "a package workflow takes the package binding (§7.1.22 step 2)")
}

func TestServiceStageEndPackageStagesEndsOnlyTheNamedStagesOfThePackage(t *testing.T) {
	e := newSvcStartEnv(t, true)
	ended, other := uuid.New(), uuid.New()
	first := e.pkg
	_, err := e.run(t, ended)
	require.NoError(t, err)
	e.pkg = uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
		VALUES ($1, $2, $3, 2, 'Glazing', $4)`, e.pkg, e.tenant, e.tender, engDept)
	require.NoError(t, err)
	_, err = e.run(t, other)
	require.NoError(t, err)

	err = e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.EndPackageStages(ctx, e.id, e.tender, first, map[string]string{
			lifecycle.StageSubcontractorProcurement: "abandoned", lifecycle.StageVendorBidEvaluation: "cancelled",
		}, "package_abandoned")
	})

	require.NoError(t, err)
	var state, wanted string
	var endedAt *time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, engine_wanted::text, ended_at FROM stage WHERE id = $1`,
		ended).Scan(&state, &wanted, &endedAt))
	assert.Equal(t, "abandoned", state)
	assert.NotNil(t, endedAt)
	assert.Equal(t, "cancelled", wanted, "the retry job cancels the instance (§7.5.5 step 5)")
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, engine_wanted::text FROM stage WHERE id = $1`,
		other).Scan(&state, &wanted))
	assert.Equal(t, "in_progress", state, "another Package's Stage is left as it is")
	assert.Equal(t, "running", wanted)
	var deliverable string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE stage_id = $1`, ended).Scan(&deliverable))
	assert.Equal(t, "abandoned", deliverable, "its open Deliverables are abandoned (§7.3.31)")
	var moved int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'StageMoved'
		AND payload->>'stage_id' = $2 AND payload->>'to_state' = 'abandoned' AND payload->>'cause' = 'package_abandoned'`,
		e.tender, ended.String()).Scan(&moved))
	assert.Equal(t, 1, moved)
}

func TestServiceStageEndPackageStagesOfAJobRecordsTheSystemActor(t *testing.T) {
	e := newSvcStartEnv(t, true)
	stageID := uuid.New()
	_, err := e.run(t, stageID)
	require.NoError(t, err)
	job := identity.Identity{TenantID: e.tenant, System: true, RequestID: "deadline"}
	var before int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT max(seq) FROM evidence_log WHERE chain_key = $1`, e.tender).Scan(&before))

	err = e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.EndPackageStages(ctx, job, e.tender, e.pkg, map[string]string{lifecycle.StageSubcontractorProcurement: "offers_received"}, "package_closed")
	})

	require.NoError(t, err)
	rows, err := admin(t).Query(context.Background(), `SELECT entry_type, actor_kind::text, coalesce(actor_sub_at_time, '')
		FROM evidence_log WHERE chain_key = $1 AND entry_type IN ('StageMoved', 'DeliverableMoved') AND seq > $2 ORDER BY seq`, e.tender, before)
	require.NoError(t, err)
	defer rows.Close()
	n := 0
	for rows.Next() {
		var entry, kind, sub string
		require.NoError(t, rows.Scan(&entry, &kind, &sub))
		assert.Equal(t, "system", kind, entry)
		assert.Equal(t, "tender-service/deadline", sub, entry)
		n++
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, 2, n, "the StageMoved and the abandoned Deliverable's DeliverableMoved")
}

// packageStage inserts a Package and its live package workflow row of the type, whose engine start is accepted.
func packageStage(t *testing.T, tenant, tender uuid.UUID, stageType string, ordinal int) (stage, pkg uuid.UUID) {
	t.Helper()
	pkg = uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
		VALUES ($1, $2, $3, $4, $5, $6)`, pkg, tenant, tender, ordinal, "Package "+pkg.String(), engDept)
	require.NoError(t, err)
	stage = insertStage(t, tenant, tender, stageType, true)
	_, err = admin(t).Exec(context.Background(), `UPDATE stage SET package_id = $2 WHERE id = $1`, stage, pkg)
	require.NoError(t, err)
	return stage, pkg
}

func stageState(t *testing.T, stage uuid.UUID) string {
	t.Helper()
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM stage WHERE id = $1`, stage).Scan(&state))
	return state
}

func TestStageLevelRowCompletesWithItsLastPackageWorkflow(t *testing.T) {
	const sub, eval = lifecycle.StageSubcontractorProcurement, lifecycle.StageVendorBidEvaluation
	cases := []struct {
		name      string
		stageType string
		// end ends the package row of the Stage and Package given.
		end func(t *testing.T, e *svcStartEnv, stage, pkg uuid.UUID)
	}{
		{"the procurement module ends it", sub, func(t *testing.T, e *svcStartEnv, _, pkg uuid.UUID) {
			require.NoError(t, e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
				return e.svc.EndPackageStages(ctx, e.id, e.tender, pkg, map[string]string{sub: "offers_received"}, "package_closed")
			}))
		}},
		{"a Tender Admin cancels it", sub, func(t *testing.T, e *svcStartEnv, stage, _ uuid.UUID) {
			_, _, err := tenderService(t).CancelStage(e.ctx, e.id, &write.Key{Value: "cancel-" + stage.String(), Fingerprint: "c"},
				e.tender, stage, "no longer needed")
			require.NoError(t, err)
		}},
		{"a vendor is selected", eval, func(t *testing.T, e *svcStartEnv, _, pkg uuid.UUID) {
			setPackageState(t, e.pkg, "abandoned")
			setPackageState(t, pkg, "selected")
			e.selectVendor(t, pkg)
		}},
		{"its start is refused", sub, func(t *testing.T, e *svcStartEnv, stage, _ uuid.UUID) {
			asReplica(t, "UPDATE stage SET workflow_instance_id = NULL, engine_applied = NULL WHERE id = '"+stage.String()+"'")
			engine := &fakeEngine{started: map[uuid.UUID]uuid.UUID{},
				starts: map[uuid.UUID]error{stage: &portlc.EngineError{Kind: portlc.EngineRefused, Code: "ASSIGNEE_INELIGIBLE"}}}
			_, err := stageRetry(t, engine).RunOnce(context.Background())
			require.NoError(t, err)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newSvcStartEnv(t, false)
			whole := insertStage(t, e.tenant, e.tender, c.stageType, true)
			first, firstPkg := packageStage(t, e.tenant, e.tender, c.stageType, 2)
			last, lastPkg := packageStage(t, e.tenant, e.tender, c.stageType, 3)

			c.end(t, e, first, firstPkg)
			assert.Equal(t, "in_progress", stageState(t, whole), "a package workflow is still live")

			c.end(t, e, last, lastPkg)
			assert.Equal(t, "completed", stageState(t, whole), "every package workflow ended or was cancelled (§7.1.25 item 5)")
			var moved int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE chain_key = $1
				AND entry_type = 'StageMoved' AND payload->>'stage_id' = $2 AND payload->>'to_state' = 'completed'
				AND payload->>'cause' = 'package_workflows_ended'`, e.tender, whole.String()).Scan(&moved))
			assert.Equal(t, 1, moved)
		})
	}
}

// A Package still pursued keeps the evaluation's Stage row, though no evaluation of it ran.
func TestStageLevelRowWithNoPackageWorkflowStaysInProgress(t *testing.T) {
	e := newSvcStartEnv(t, false)
	whole := insertStage(t, e.tenant, e.tender, lifecycle.StageVendorBidEvaluation, true)
	_, pkg := packageStage(t, e.tenant, e.tender, lifecycle.StageSubcontractorProcurement, 2)

	require.NoError(t, e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.EndPackageStages(ctx, e.id, e.tender, pkg, map[string]string{
			lifecycle.StageSubcontractorProcurement: "abandoned", lifecycle.StageVendorBidEvaluation: "cancelled",
		}, "package_abandoned")
	}))

	assert.Equal(t, "in_progress", stageState(t, whole))
}

func TestServiceStageReadFailuresWriteNothing(t *testing.T) {
	cases := []struct {
		name  string
		setup func(e *svcStartEnv)
		code  string
	}{
		{name: "principal revoked", setup: func(e *svcStartEnv) {
			e.principalErr = errcode.New(errcode.AutomationPrincipalRevoked, "")
		}, code: "AUTOMATION_PRINCIPAL_REVOKED"},
		{name: "token service down", setup: func(e *svcStartEnv) {
			e.principalErr = errcode.New(errcode.AutomationPrincipalUnavailable, "")
		}, code: "AUTOMATION_PRINCIPAL_UNAVAILABLE"},
		{name: "definition service down", setup: func(e *svcStartEnv) {
			e.catalogErr = errcode.New(errcode.WorkflowEngineUnavailable, "")
		}, code: "WORKFLOW_ENGINE_UNAVAILABLE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newSvcStartEnv(t, true)
			c.setup(e)

			_, err := e.svc.PlanService(e.ctx, e.id, e.tenderRow(), e.start())

			assert.Equal(t, c.code, codeName(t, err), "the causing route refuses and writes nothing (§7.1.22 steps 3 and 4)")
		})
	}
}

func TestEvaluationStageRowWaitsForEveryPackageToBeSelectedOrAbandoned(t *testing.T) {
	const eval = lifecycle.StageVendorBidEvaluation
	cases := []struct {
		name string
		// end ends the second Package, which has no live evaluation.
		end func(t *testing.T, e *svcStartEnv, pkg uuid.UUID)
	}{
		{"the second is abandoned", func(t *testing.T, e *svcStartEnv, pkg uuid.UUID) {
			setPackageState(t, pkg, "abandoned")
			require.NoError(t, e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
				return e.svc.EndPackageStages(ctx, e.id, e.tender, pkg, map[string]string{eval: "cancelled"}, "package_abandoned")
			}))
		}},
		{"the second is selected", func(t *testing.T, e *svcStartEnv, pkg uuid.UUID) {
			setPackageState(t, pkg, "selected")
			e.selectVendor(t, pkg)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newSvcStartEnv(t, false)
			setPackageState(t, e.pkg, "selected")
			whole := insertStage(t, e.tenant, e.tender, eval, true)
			first := insertStage(t, e.tenant, e.tender, eval, true)
			_, err := admin(t).Exec(context.Background(), `UPDATE stage SET package_id = $2 WHERE id = $1`, first, e.pkg)
			require.NoError(t, err)
			open := uuid.New()
			_, err = admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key,
				title, profile_version, eligibility, owning_department_id) VALUES ($1, $2, $3, $4, 'evaluation_report', 'Report', 'v1',
				'not_generatable', $5)`, open, e.tenant, e.tender, whole, engDept)
			require.NoError(t, err)
			_, second := packageStage(t, e.tenant, e.tender, lifecycle.StageSubcontractorProcurement, 3)
			setPackageState(t, second, "issued")

			e.selectVendor(t, e.pkg)
			assert.Equal(t, "in_progress", stageState(t, whole), "the second Package is still out for offers")
			assert.Equal(t, "not_started", deliverableStateOf(t, open))

			c.end(t, e, second)
			assert.Equal(t, "completed", stageState(t, whole), "every Package is selected or abandoned")
			assert.Equal(t, "abandoned", deliverableStateOf(t, open))
		})
	}
}

func (e *svcStartEnv) selectVendor(t *testing.T, pkg uuid.UUID) {
	t.Helper()
	require.NoError(t, e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.tenders.ApplyDecision(ctx, e.id, e.tenderRow(), portlc.DecisionMove{
			DecisionID: uuid.New(), Kind: "vendor_selection", PackageID: &pkg,
		})
	}))
}

func setPackageState(t *testing.T, pkg uuid.UUID, state string) {
	t.Helper()
	reason := "NULL"
	if state == "abandoned" {
		reason = "'by_user'"
	}
	asReplica(t, "UPDATE package SET offer_due_at = now() + interval '1 day', abandon_reason = "+reason+", state = '"+state+"' WHERE id = '"+pkg.String()+"'")
}

func deliverableStateOf(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, id).Scan(&state))
	return state
}
