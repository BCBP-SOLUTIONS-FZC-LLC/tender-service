package procurement

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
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

func TestPackagesTakeStagePassesOnADependencyFailure(t *testing.T) {
	pkSweep(t, func(t *testing.T) *pkRig {
		r := newPkRig(t)
		r.pkg.State = procurement.PackageOffersReceived
		return r
	}, func(r *pkRig) error {
		return r.svc.TakeStage(context.Background(), r.id, r.tender.ID, r.pkg.ID, lifecycle.StageVendorBidEvaluation, true)
	})
}

func TestPackagesTakeStageByStageTypeAndState(t *testing.T) {
	const eval, work, other = lifecycle.StageVendorBidEvaluation, lifecycle.StageSubcontractorProcurement, "another_stage"
	cases := []struct {
		stage string
		state procurement.PackageState
		live  bool
		takes bool
	}{
		{stage: eval, state: procurement.PackageOffersReceived, takes: true},
		{stage: eval, state: procurement.PackageOffersReceived, live: true},
		{stage: eval, state: procurement.PackageDrafting},
		{stage: eval, state: procurement.PackageUnderEvaluation},
		{stage: work, state: procurement.PackageDrafting, takes: true},
		{stage: work, state: procurement.PackageDrafting, live: true},
		{stage: work, state: procurement.PackageIssued},
		{stage: other, state: procurement.PackageUnderEvaluation, takes: true},
		{stage: other, state: procurement.PackageSelected},
		{stage: other, state: procurement.PackageAbandoned},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s of a %s Package, live %t", c.stage, c.state, c.live), func(t *testing.T) {
			r := newPkRig(t)
			r.pkg.State, r.live = c.state, c.live

			err := r.svc.TakeStage(context.Background(), r.id, r.tender.ID, r.pkg.ID, c.stage, false)

			if c.takes {
				require.NoError(t, err)
			} else {
				e, ok := errcode.As(err)
				require.True(t, ok, "%v", err)
				assert.Equal(t, errcode.PackageStateInvalid, e.Code, "§7.1.30 step 4")
			}
			assert.Empty(t, r.appended, "a replay that only records the fault again moves nothing")
		})
	}
}
