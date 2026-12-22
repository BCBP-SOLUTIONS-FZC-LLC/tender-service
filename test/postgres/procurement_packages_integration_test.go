//go:build integration

package postgres_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

var (
	pkgsProcDept     = uuid.MustParse("0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a20")
	pkgsOwningDept   = uuid.MustParse("0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a21")
	pkgsArchivedDept = uuid.MustParse("0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a22")
)

const pkgsProfile = `{"version":"vpl","required_facts":{"descriptive":[]},
	"intake_flow":{"stage_types":{"subcontractor_procurement":{"deliverables":[],"deliverable_roles":{"package_list":"pkg_list"}}}},
	"outline_skeletons":{}}`

// pkgsStages records the service Stage starts a creation asks for.
type pkgsStages struct {
	planned  []portlc.ServiceStart
	inserted int
	planErr  error
}

func (s *pkgsStages) PlanService(_ context.Context, _ identity.Identity, _ lifecycle.Tender, start portlc.ServiceStart) (portlc.ServicePlan, error) {
	s.planned = append(s.planned, start)
	return portlc.ServicePlan{Start: start}, s.planErr
}

func (s *pkgsStages) InsertService(context.Context, identity.Identity, uuid.UUID, uuid.UUID, portlc.ServicePlan) error {
	s.inserted++
	return nil
}

func (s *pkgsStages) EndPackageStages(context.Context, identity.Identity, uuid.UUID, uuid.UUID, map[string]string, string) error {
	return nil
}

// pkgsListHook runs after once, between the first read of the package list and what follows it.
type pkgsListHook struct {
	portproc.PackageStore
	after func()
}

func (h *pkgsListHook) ApprovedPackageListCandidates(ctx context.Context, tenantID, tenderID uuid.UUID) (
	[]portproc.PackageListDeliverable, error,
) {
	got, err := h.PackageStore.ApprovedPackageListCandidates(ctx, tenantID, tenderID)
	if after := h.after; after != nil {
		h.after = nil
		after()
	}
	return got, err
}

type pkgsEnv struct {
	list   *pkgsListHook
	svc    *svcproc.Packages
	stages *pkgsStages
	tenant uuid.UUID
	tender uuid.UUID
	ctx    context.Context
	// proc is a Procurement member with standing on the Tender; bd is a Tender/BD member.
	proc, bd identity.Identity
	keys     int
	deps     svcproc.PackageDeps
}

func newPkgsEnv(t *testing.T) *pkgsEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	bdDept := uuid.New()
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: bdDept, Procurement: pkgsProcDept}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	log := pgevidence.NewLog()
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, mocks.NewMockGrants(ctrl), store), store, log, postgres.NewOutbox(), writes, openCrypto{})
	depts := mocks.NewMockDepartmentDirectory(ctrl)
	depts.EXPECT().Active(gomock.Any(), tenant).Return(map[uuid.UUID]string{pkgsOwningDept: "Civil", pkgsProcDept: "Procurement"}, nil).AnyTimes()
	prof, err := profile.Parse([]byte(pkgsProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Pinned(gomock.Any(), tenant, "vpl").Return(prof, nil).AnyTimes()
	e := &pkgsEnv{stages: &pkgsStages{}, tenant: tenant, tender: tender, ctx: asTenant(tenant),
		list: &pkgsListHook{PackageStore: pgproc.NewStore(pool)}}
	e.deps = svcproc.PackageDeps{
		Tx: tx, Store: e.list, Issues: pgseal.NewStore(pool), Tenders: svclc.NewGate(tenders), SysDepts: sysDepts,
		Departments: depts, Profiles: profiles, Stages: e.stages, Evidence: log, Writes: writes,
	}
	e.svc = svcproc.NewPackages(e.deps)
	e.proc = identity.Identity{TenantID: tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{pkgsProcDept: identity.LevelPreparator}}
	e.bd = identity.Identity{TenantID: tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{bdDept: identity.LevelPreparator}}
	// The Procurement department has standing on the Tender through a Deliverable it owns (§7.1.0).
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, owning_department_id) VALUES ($1, $2, $3, $4, 'vendor_quotes', 'Vendor quotes', 'v1', 'not_generatable', $5)`,
		uuid.New(), tenant, tender, stage, pkgsProcDept)
	require.NoError(t, err)
	return e
}

func (e *pkgsEnv) key() *write.Key {
	e.keys++
	k := "pkg-key-" + strconv.Itoa(e.keys)
	return &write.Key{Value: k, Fingerprint: k}
}

func (e *pkgsEnv) create(t *testing.T, name string) procurement.Package {
	t.Helper()
	p, _, err := e.svc.Create(e.ctx, e.proc, e.key(), e.tender, procurement.NewPackage{Name: name, OwningDepartmentID: pkgsOwningDept})
	require.NoError(t, err)
	return p
}

// pkgsApprovePackageList gives the Tender an approved package list Deliverable of a Stage-level procurement Stage.
func (e *pkgsEnv) approvePackageList(t *testing.T, key string) {
	t.Helper()
	stage := insertStage(t, e.tenant, e.tender, "subcontractor_procurement", false)
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, owning_department_id) VALUES ($1, $2, $3, $4, $5, 'Package list', 'vpl', 'not_generatable', $6)`,
		id, e.tenant, e.tender, stage, key, pkgsProcDept)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'approved' WHERE id = $1`, id)
	require.NoError(t, err)
}

func pkgsCount(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func TestPackagesCreateTakesTheNextOrdinalAndAppendsPackageMoved(t *testing.T) {
	e := newPkgsEnv(t)
	key := e.key()

	first, replayed, err := e.svc.Create(e.ctx, e.proc, key, e.tender, procurement.NewPackage{Name: "Steelwork", OwningDepartmentID: pkgsOwningDept})
	require.NoError(t, err)
	assert.False(t, replayed)
	second := e.create(t, "Facade")

	assert.Equal(t, 1, first.Ordinal)
	assert.Equal(t, 2, second.Ordinal, "the next free position (§7.5.1 step 4)")
	assert.Equal(t, procurement.PackageDrafting, first.State)
	assert.Equal(t, 1, first.Round)
	assert.Equal(t, 2, pkgsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PackageMoved'
		AND payload->>'from_state' IS NULL AND payload->>'to_state' = 'drafting'`, e.tender))
	assert.Empty(t, e.stages.planned, "no package list is approved, so no package workflow starts")

	again, replayed, err := e.svc.Create(e.ctx, e.proc, key, e.tender, procurement.NewPackage{Name: "Steelwork", OwningDepartmentID: pkgsOwningDept})
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, first.ID, again.ID)
}

func TestPackagesCreateRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, e *pkgsEnv) (identity.Identity, procurement.NewPackage)
		code  string
	}{
		{name: "a caller outside Procurement", code: "ROLE_INSUFFICIENT", setup: func(_ *testing.T, e *pkgsEnv) (identity.Identity, procurement.NewPackage) {
			return e.bd, procurement.NewPackage{Name: "Steelwork", OwningDepartmentID: pkgsOwningDept}
		}},
		{name: "a closed Tender", code: "TENDER_CLOSED", setup: func(t *testing.T, e *pkgsEnv) (identity.Identity, procurement.NewPackage) {
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'lost' WHERE id = $1`, e.tender)
			require.NoError(t, err)
			return e.proc, procurement.NewPackage{Name: "Steelwork", OwningDepartmentID: pkgsOwningDept}
		}},
		{name: "a department that is not active", code: "PACKAGE_REFERENCE_INVALID", setup: func(_ *testing.T, e *pkgsEnv) (identity.Identity, procurement.NewPackage) {
			return e.proc, procurement.NewPackage{Name: "Steelwork", OwningDepartmentID: pkgsArchivedDept}
		}},
		{name: "a Section of no Tender of the tenant", code: "PACKAGE_REFERENCE_INVALID", setup: func(_ *testing.T, e *pkgsEnv) (identity.Identity, procurement.NewPackage) {
			other := uuid.New()
			return e.proc, procurement.NewPackage{Name: "Steelwork", OwningDepartmentID: pkgsOwningDept, SectionID: &other}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newPkgsEnv(t)
			id, in := c.setup(t, e)

			_, _, err := e.svc.Create(e.ctx, id, e.key(), e.tender, in)

			assert.Equal(t, c.code, codeName(t, err))
			assert.Zero(t, pkgsCount(t, `SELECT count(*) FROM package WHERE tender_id = $1`, e.tender))
		})
	}
}

func TestPackagesCreateRefusesThe251stPackage(t *testing.T) {
	e := newPkgsEnv(t)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
		SELECT gen_random_uuid(), $1, $2, n, 'P' || n, $3 FROM generate_series(1, 250) n`, e.tenant, e.tender, pkgsOwningDept)
	require.NoError(t, err)

	_, _, err = e.svc.Create(e.ctx, e.proc, e.key(), e.tender, procurement.NewPackage{Name: "One too many", OwningDepartmentID: pkgsOwningDept})

	assert.Equal(t, "PACKAGE_LIMIT_REACHED", codeName(t, err), "§7.5.1 step 5")
}

func TestPackagesCreateAfterThePackageListApprovalStartsThePackageWorkflow(t *testing.T) {
	e := newPkgsEnv(t)
	e.approvePackageList(t, "pkg_list")

	p := e.create(t, "Steelwork")

	require.Len(t, e.stages.planned, 1)
	assert.Equal(t, portlc.ServiceStart{StageType: "subcontractor_procurement", PackageID: &p.ID, Cause: "package_created"}, e.stages.planned[0])
	assert.Equal(t, 1, e.stages.inserted, "the Stage is inserted in the creation transaction (§7.5.1 step 12)")
}

func TestPackagesCreateDuringThePackageListApprovalStartsThePackageWorkflow(t *testing.T) {
	e := newPkgsEnv(t)
	approved := false
	e.list.after = func() {
		e.approvePackageList(t, "pkg_list")
		approved = true
	}

	p := e.create(t, "Steelwork")

	require.True(t, approved, "the approval commits between the read and the creation transaction")
	require.Len(t, e.stages.planned, 1, "the creation plans again (§7.5.1 step 12)")
	assert.Equal(t, &p.ID, e.stages.planned[0].PackageID)
	assert.Equal(t, 1, e.stages.inserted)
	assert.Equal(t, 1, pkgsCount(t, `SELECT count(*) FROM package WHERE tender_id = $1`, e.tender))
}

func TestPackagesCreateAfterAnotherApprovedDeliverableStartsNoWorkflow(t *testing.T) {
	e := newPkgsEnv(t)
	e.approvePackageList(t, "scope_notes")

	e.create(t, "Steelwork")

	assert.Empty(t, e.stages.planned, "only the Deliverable the profile names package_list counts")
}

func TestPackagesCreateAnswersAFailedStageReadAndWritesNothing(t *testing.T) {
	e := newPkgsEnv(t)
	e.approvePackageList(t, "pkg_list")
	e.stages.planErr = errcode.New(errcode.AutomationPrincipalRevoked, "")

	_, _, err := e.svc.Create(e.ctx, e.proc, e.key(), e.tender, procurement.NewPackage{Name: "Steelwork", OwningDepartmentID: pkgsOwningDept})

	assert.Equal(t, "AUTOMATION_PRINCIPAL_REVOKED", codeName(t, err))
	assert.Zero(t, pkgsCount(t, `SELECT count(*) FROM package WHERE tender_id = $1`, e.tender))
}

func TestPackagesUpdate(t *testing.T) {
	e := newPkgsEnv(t)
	p := e.create(t, "Steelwork")
	name := "Structural steel"

	got, err := e.svc.Update(e.ctx, e.proc, e.tender, p.ID, p.RecordVersion, procurement.Patch{Name: &name})

	require.NoError(t, err)
	assert.Equal(t, name, got.Name)
	assert.Equal(t, p.RecordVersion+1, got.RecordVersion)
	assert.Equal(t, 1, pkgsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PackageMoved'`, e.tender),
		"an update appends no entry (§7.5.1 step 10)")

	_, err = e.svc.Update(e.ctx, e.proc, e.tender, p.ID, p.RecordVersion, procurement.Patch{Name: &name})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
}

func TestPackagesUpdateRefusals(t *testing.T) {
	past := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	future := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		path  []string
		patch procurement.Patch
		code  string
	}{
		{name: "a selected Package", path: []string{"issued", "offers_received", "under_evaluation", "selected"},
			patch: procurement.Patch{Name: new("X")}, code: "PACKAGE_STATE_INVALID"},
		{name: "an issued Package moved to a past due date", path: []string{"issued"}, patch: procurement.Patch{OfferDueAt: &past}, code: "VALIDATION_FAILED"},
		{name: "a department that is not active", patch: procurement.Patch{OwningDepartmentID: &pkgsArchivedDept}, code: "PACKAGE_REFERENCE_INVALID"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newPkgsEnv(t)
			p := e.create(t, "Steelwork")
			_, err := admin(t).Exec(context.Background(), `UPDATE package SET offer_due_at = $2 WHERE id = $1`, p.ID, future)
			require.NoError(t, err)
			for _, state := range c.path {
				_, err = admin(t).Exec(context.Background(), `UPDATE package SET state = $2 WHERE id = $1`, p.ID, state)
				require.NoError(t, err)
			}
			var version int64
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT record_version FROM package WHERE id = $1`, p.ID).Scan(&version))

			_, err = e.svc.Update(e.ctx, e.proc, e.tender, p.ID, version, c.patch)

			assert.Equal(t, c.code, codeName(t, err))
		})
	}
}

func TestPackagesListAndGet(t *testing.T) {
	e := newPkgsEnv(t)
	first, second := e.create(t, "Steelwork"), e.create(t, "Facade")
	_, err := admin(t).Exec(context.Background(), `UPDATE package SET state = 'issued', offer_due_at = '2099-01-01' WHERE id = $1`, second.ID)
	require.NoError(t, err)
	sub := uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at,
		issued_by_subject_id, package_id, sealed_object_key, sealed_hash, seal_key_version, sealed_at)
		VALUES ($1, $2, $3, 'vendor_package', 'email', '2026-11-02T09:00:00Z', $4, $5, 'k', 'h', 1, '2026-11-02T09:00:00Z')`,
		sub, e.tenant, e.tender, e.proc.UserID, second.ID)
	require.NoError(t, err)

	page, more, err := e.svc.List(e.ctx, e.bd, e.tender, portproc.PackageFilter{Limit: 1})
	require.NoError(t, err)
	assert.True(t, more)
	require.Len(t, page, 1)
	assert.Equal(t, first.ID, page[0].ID, "package-list order")
	page, more, err = e.svc.List(e.ctx, e.bd, e.tender, portproc.PackageFilter{Limit: 1, AfterOrdinal: &page[0].Ordinal})
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, page, 1)
	assert.Equal(t, second.ID, page[0].ID)
	issued := procurement.PackageIssued
	page, _, err = e.svc.List(e.ctx, e.bd, e.tender, portproc.PackageFilter{Limit: 50, State: &issued})
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Empty(t, page[0].Issues, "issues are read on the single-record read only")

	got, err := e.svc.Get(e.ctx, e.bd, e.tender, second.ID)
	require.NoError(t, err)
	require.Len(t, got.Issues, 1)
	assert.Equal(t, sub, got.Issues[0].SubmissionID)
	assert.Equal(t, "email", got.Issues[0].Channel)

	other := newPkgsEnv(t)
	_, err = other.svc.Get(other.ctx, other.bd, other.tender, second.ID)
	assert.Equal(t, "PACKAGE_NOT_FOUND", codeName(t, err), "another Tender's Package")
}

func TestPackagesOfATenderTheCallerHasNoStandingOnAreNotFound(t *testing.T) {
	e := newPkgsEnv(t)
	p := e.create(t, "Steelwork")
	other := insertOtherTender(t, e.tenant)

	_, _, err := e.svc.List(e.ctx, e.proc, other, portproc.PackageFilter{Limit: 10})
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err), "list")
	_, err = e.svc.Get(e.ctx, e.proc, other, p.ID)
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err), "read")
	_, err = e.svc.Update(e.ctx, e.proc, other, p.ID, p.RecordVersion, procurement.Patch{})
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err), "update")
}

func TestPackagesUpdateOfAForeignReferenceOrNothing(t *testing.T) {
	e := newPkgsEnv(t)
	p := e.create(t, "Steelwork")
	foreign := uuid.New()

	_, err := e.svc.Update(e.ctx, e.proc, e.tender, p.ID, p.RecordVersion, procurement.Patch{SectionID: &foreign})
	got, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, "PACKAGE_REFERENCE_INVALID", got.Code.Name())
	require.Len(t, got.Fields, 1)
	assert.Equal(t, "section_id", got.Fields[0].Field)

	_, err = e.svc.Update(e.ctx, e.proc, e.tender, uuid.New(), p.RecordVersion, procurement.Patch{})
	assert.Equal(t, "PACKAGE_NOT_FOUND", codeName(t, err))

	same, err := e.svc.Update(e.ctx, e.proc, e.tender, p.ID, p.RecordVersion, procurement.Patch{})
	require.NoError(t, err)
	assert.Equal(t, p, same, "record_version alone changes nothing (§5.2.5.1.4)")
}

func TestPackagesCreateWithAFailedEntryLeavesNoPackageAndNoKey(t *testing.T) {
	e := newPkgsEnv(t)
	deps := e.deps
	deps.Evidence = lifecycleFailingEvidence{}

	_, _, err := svcproc.NewPackages(deps).Create(e.ctx, e.proc, e.key(), e.tender,
		procurement.NewPackage{Name: "Steelwork", OwningDepartmentID: pkgsOwningDept})

	require.Error(t, err)
	assert.Zero(t, pkgsCount(t, `SELECT count(*) FROM package WHERE tender_id = $1`, e.tender))
	assert.Zero(t, pkgsCount(t, `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1`, e.tenant))
}

func TestPackagesTwoCreationsAtOnceTakeTwoPositions(t *testing.T) {
	e := newPkgsEnv(t)
	got := make([]procurement.Package, 2)
	calls := make([]func() error, 2)
	for i := range calls {
		key, name := e.key(), "Package "+strconv.Itoa(i)
		calls[i] = func() error {
			p, _, err := e.svc.Create(e.ctx, e.proc, key, e.tender, procurement.NewPackage{Name: name, OwningDepartmentID: pkgsOwningDept})
			got[i] = p
			return err
		}
	}

	for _, err := range holdRow(t, `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE`, e.tender, "", calls...) {
		require.NoError(t, err)
	}

	assert.ElementsMatch(t, []int{1, 2}, []int{got[0].Ordinal, got[1].Ordinal})
}

func TestPackageStoreLiveStageIsTheUnendedOneOfTheTypeAndThereIsOnlyOne(t *testing.T) {
	e := newPkgsEnv(t)
	p := e.create(t, "Steelwork")
	live := func() bool {
		var got bool
		require.NoError(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)).RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
			var err error
			got, err = e.list.PackageStore.HasLiveStage(ctx, e.tenant, p.ID, "vendor_bid_evaluation")
			return err
		}))
		return got
	}
	insert := func(stageType string) error {
		_, err := admin(t).Exec(context.Background(), `INSERT INTO stage (id, tenant_id, tender_id, package_id, stage_type, workflow_id,
			workflow_version_id, started_by_subject_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			uuid.New(), e.tenant, e.tender, p.ID, stageType, uuid.New(), uuid.New(), uuid.New())
		return err
	}
	require.NoError(t, insert("subcontractor_procurement"))
	assert.False(t, live(), "a Stage of another type")

	require.NoError(t, insert("vendor_bid_evaluation"))
	assert.True(t, live())
	var refused *pgconn.PgError
	require.ErrorAs(t, insert("vendor_bid_evaluation"), &refused)
	assert.Equal(t, "stage_live_package_uq", refused.ConstraintName)

	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET ended_at = now() WHERE package_id = $1`, p.ID)
	require.NoError(t, err)
	assert.False(t, live(), "an ended Stage")
}
