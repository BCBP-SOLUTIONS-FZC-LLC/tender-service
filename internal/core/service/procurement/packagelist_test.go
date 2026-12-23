package procurement

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
)

func TestPackagesPlanPackageStagesPassesOnADependencyFailure(t *testing.T) {
	pkSweep(t, newPkRig, func(r *pkRig) error {
		_, err := r.svc.PlanPackageStages(context.Background(), r.id, r.tender.ID)
		return err
	})
}

func TestPackagesStartPackageStagesPassesOnADependencyFailure(t *testing.T) {
	pkSweep(t, func(t *testing.T) *pkRig {
		r := newPkRig(t)
		r.list = []procurement.Package{r.pkg, r.pkg}
		return r
	}, func(r *pkRig) error {
		return r.svc.StartPackageStages(context.Background(), r.id, r.tender.ID, r.plan)
	})
	pkSweep(t, func(t *testing.T) *pkRig {
		r := newPkRig(t)
		r.plan.Fault = "profile_unresolvable"
		return r
	}, func(r *pkRig) error {
		return r.svc.StartPackageStages(context.Background(), r.id, r.tender.ID, r.plan)
	})
}

func TestPackagesStartPackageStagesStartsOneStagePerDraftingPackage(t *testing.T) {
	r := newPkRig(t)
	r.list = []procurement.Package{r.pkg, r.pkg, r.pkg}

	require.NoError(t, r.svc.StartPackageStages(context.Background(), r.id, r.tender.ID, r.plan))

	assert.Equal(t, 3, r.stageStarts, "§7.4.13 step 32 one Stage for every drafting Package")
}

func TestPackagesStartPackageStagesSkipsAPackageWithALiveStage(t *testing.T) {
	r := newPkRig(t)
	r.list = []procurement.Package{r.pkg}
	r.live = true

	require.NoError(t, r.svc.StartPackageStages(context.Background(), r.id, r.tender.ID, r.plan))

	assert.Zero(t, r.stageStarts, "§7.5.4 step 8 a Package approved again keeps the Stage it has")
}

func TestPackagesStartPackageStagesWithAFaultAndNoPackageRecordsOneFailure(t *testing.T) {
	r := newPkRig(t)
	r.plan.Fault = "profile_unresolvable"

	require.NoError(t, r.svc.StartPackageStages(context.Background(), r.id, r.tender.ID, r.plan))

	assert.Equal(t, 1, r.stageStarts, "§7.4.13 step 32 a fault with no Package still records one failure")
}

func TestPackagesStartPackageStagesRefusesAPlanOfAnotherKind(t *testing.T) {
	r := newPkRig(t)

	err := r.svc.StartPackageStages(context.Background(), r.id, r.tender.ID, "not a plan")

	require.Error(t, err)
	assert.Zero(t, r.steps, "§7.4.13 a plan of another kind reads nothing")
}

func TestPackagesPackageOpenPassesOnADependencyFailure(t *testing.T) {
	pkSweep(t, newPkRig, func(r *pkRig) error {
		_, err := r.svc.PackageOpen(context.Background(), r.tenant, r.pkg.ID)
		return err
	})
}

func TestPackagesPackageOpenByState(t *testing.T) {
	cases := map[procurement.PackageState]bool{
		procurement.PackageDrafting: true, procurement.PackageUnderEvaluation: true,
		procurement.PackageSelected: false, procurement.PackageAbandoned: false,
	}
	for state, want := range cases {
		t.Run(string(state), func(t *testing.T) {
			r := newPkRig(t)
			r.pkg.State = state

			got, err := r.svc.PackageOpen(context.Background(), r.tenant, uuid.New())

			require.NoError(t, err)
			assert.Equal(t, want, got, "§7.1.30 step 4 a selected or abandoned Package takes no service Stage")
		})
	}
}
