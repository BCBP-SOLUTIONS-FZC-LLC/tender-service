//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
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
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// plstStages records the plans a package list approval asks for and the Stages it inserts.
type plstStages struct {
	planned  []portlc.ServiceStart
	inserted []portlc.ServicePlan
	fault    string
	planErr  error
}

func (s *plstStages) PlanService(_ context.Context, _ identity.Identity, _ lifecycle.Tender, start portlc.ServiceStart) (portlc.ServicePlan, error) {
	s.planned = append(s.planned, start)
	return portlc.ServicePlan{Start: start, Fault: s.fault, Plan: "lifecycle's own"}, s.planErr
}

func (s *plstStages) InsertService(_ context.Context, _ identity.Identity, _, _ uuid.UUID, p portlc.ServicePlan) error {
	s.inserted = append(s.inserted, p)
	return nil
}

func (s *plstStages) EndPackageStages(context.Context, identity.Identity, uuid.UUID, uuid.UUID, map[string]string, string) error {
	return nil
}

type plstEnv struct {
	*pkgsEnv
	list   *svcproc.Packages
	marks  *plstStages
	tx     *postgres.Transactor
	pkgs   *pgproc.Store
	lockLC svclc.Gate
}

// newPlstEnv builds a second Packages service over the Package test's Tender whose Stage starts are recorded.
func newPlstEnv(t *testing.T) *plstEnv {
	t.Helper()
	base := newPkgsEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	log := pgevidence.NewLog()
	ctrl := gomock.NewController(t)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), base.tenant).Return(access.SystemDepartments{Procurement: pkgsProcDept}, nil).AnyTimes()
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, mocks.NewMockGrants(ctrl), store), store, log, postgres.NewOutbox(), writes, openCrypto{})
	e := &plstEnv{pkgsEnv: base, marks: &plstStages{}, tx: tx, pkgs: pgproc.NewStore(pool), lockLC: svclc.NewGate(tenders)}
	e.list = svcproc.NewPackages(svcproc.PackageDeps{
		Tx: tx, Store: e.pkgs, Issues: pgseal.NewStore(pool), Tenders: e.lockLC, Stages: e.marks, Evidence: log, Writes: writes,
	})
	return e
}

// start runs the approval's insert in a transaction that holds the Tender lock, as the approval does.
func (e *plstEnv) start(t *testing.T, plan any) error {
	t.Helper()
	return e.tx.RunInTx(e.ctx, func(ctx context.Context) error {
		if _, err := e.lockLC.Lock(ctx, e.tenant, e.tender); err != nil {
			return err
		}
		return e.list.StartPackageStages(ctx, e.proc, e.tender, plan)
	})
}

func TestPackageListPlanReadsThePerPackageBinding(t *testing.T) {
	e := newPlstEnv(t)

	plan, err := e.list.PlanPackageStages(e.ctx, e.proc, e.tender)

	require.NoError(t, err)
	require.Len(t, e.marks.planned, 1)
	assert.Equal(t, portlc.ServiceStart{StageType: "subcontractor_procurement", Cause: "package_list_approved", PerPackage: true},
		e.marks.planned[0], "one plan before anything is sealed, for the per-package binding (§7.4.13 step 9)")
	assert.Equal(t, portlc.ServicePlan{Start: e.marks.planned[0], Plan: "lifecycle's own"}, plan)
}

func TestPackageListPlanAnswersAFailedRead(t *testing.T) {
	e := newPlstEnv(t)
	e.marks.planErr = errcode.New(errcode.AutomationPrincipalRevoked, "")

	_, err := e.list.PlanPackageStages(e.ctx, e.proc, e.tender)

	assert.Equal(t, "AUTOMATION_PRINCIPAL_REVOKED", codeName(t, err))
}

func TestPackageListStartInsertsAStageForEveryDraftingPackage(t *testing.T) {
	e := newPlstEnv(t)
	steel, glass, gone := e.create(t, "Steelwork"), e.create(t, "Glazing"), e.create(t, "Landscaping")
	require.NoError(t, e.tx.RunInTx(e.ctx, func(ctx context.Context) error { return e.pkgs.Abandon(ctx, e.tenant, gone.ID) }))
	plan := portlc.ServicePlan{Start: portlc.ServiceStart{StageType: "subcontractor_procurement", Cause: "package_list_approved", PerPackage: true},
		Plan: "lifecycle's own"}

	require.NoError(t, e.start(t, plan))

	require.Len(t, e.marks.inserted, 2, "the abandoned Package gets no workflow (§7.4.13 step 32)")
	got := []uuid.UUID{*e.marks.inserted[0].Start.PackageID, *e.marks.inserted[1].Start.PackageID}
	assert.ElementsMatch(t, []uuid.UUID{steel.ID, glass.ID}, got)
	for _, p := range e.marks.inserted {
		assert.Equal(t, "subcontractor_procurement", p.Start.StageType)
		assert.Equal(t, "package_list_approved", p.Start.Cause)
		assert.Equal(t, "lifecycle's own", p.Plan, "every Stage uses the one plan read before the seal")
	}
	assert.Nil(t, plan.Start.PackageID, "the caller's plan is not changed")
}

func TestPackageListStartWithNoDraftingPackage(t *testing.T) {
	t.Run("a configuration fault records one failure naming no Package", func(t *testing.T) {
		e := newPlstEnv(t)
		plan := portlc.ServicePlan{Start: portlc.ServiceStart{StageType: "subcontractor_procurement", PerPackage: true}, Fault: "STAGE_BINDING_MISSING"}

		require.NoError(t, e.start(t, plan))

		require.Len(t, e.marks.inserted, 1)
		assert.Nil(t, e.marks.inserted[0].Start.PackageID)
		assert.Equal(t, "STAGE_BINDING_MISSING", e.marks.inserted[0].Fault)
	})
	t.Run("a sound plan inserts nothing", func(t *testing.T) {
		e := newPlstEnv(t)

		require.NoError(t, e.start(t, portlc.ServicePlan{Start: portlc.ServiceStart{StageType: "subcontractor_procurement", PerPackage: true}}))

		assert.Empty(t, e.marks.inserted)
	})
}

func TestPackageListStartRefusesAPlanOfAnotherKind(t *testing.T) {
	e := newPlstEnv(t)

	err := e.start(t, "not a plan")

	assert.Equal(t, "INTERNAL_ERROR", codeName(t, err))
}

func TestPackageTakesAReplayedStageStart(t *testing.T) {
	e := newPlstEnv(t)
	drafting, abandoned, selected := e.create(t, "Steelwork"), e.create(t, "Glazing"), e.create(t, "Landscaping")
	require.NoError(t, e.tx.RunInTx(e.ctx, func(ctx context.Context) error { return e.pkgs.Abandon(ctx, e.tenant, abandoned.ID) }))
	for _, state := range []string{"issued", "offers_received", "under_evaluation", "selected"} {
		_, err := admin(t).Exec(context.Background(), `UPDATE package SET state = $2, offer_due_at = now() + interval '1 day'
			WHERE id = $1`, selected.ID, state)
		require.NoError(t, err, "the legal moves to %s", state)
	}

	for _, c := range []struct {
		name string
		id   uuid.UUID
		want bool
	}{
		{"a drafting Package", drafting.ID, true},
		{"an abandoned Package", abandoned.ID, false},
		{"a selected Package", selected.ID, false},
		{"no such Package", uuid.New(), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := e.tx.RunInTx(e.ctx, func(ctx context.Context) error {
				return e.list.TakeStage(ctx, identity.Identity{TenantID: e.tenant}, e.tender, c.id, lifecycle.StageSubcontractorProcurement, true)
			})

			if c.want {
				assert.NoError(t, err)
			} else {
				assert.Equal(t, "PACKAGE_STATE_INVALID", codeName(t, err))
			}
		})
	}
}
