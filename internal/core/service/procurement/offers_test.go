package procurement

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
)

func TestPackagesPrepareOfferPassesOnADependencyFailure(t *testing.T) {
	cases := []struct {
		name  string
		state procurement.PackageState
		fault string
	}{
		{name: "a Package that closed without an evaluation Stage", state: procurement.PackageOffersReceived},
		{name: "a Package whose configuration faults", state: procurement.PackageOffersReceived, fault: "profile_unresolvable"},
		{name: "an issued Package", state: procurement.PackageIssued},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkSweep(t, func(t *testing.T) *pkRig {
				r := newPkRig(t)
				r.pkg.State = tc.state
				r.plan.Fault = tc.fault
				return r
			}, func(r *pkRig) error {
				step, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())
				if err != nil {
					return err
				}
				return step(context.Background(), r.now)
			})
		})
	}
}

func TestPackagesPrepareOfferStartsTheEvaluationStageOfTheFirstOffer(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageOffersReceived

	step, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())
	require.NoError(t, err)
	require.NoError(t, step(context.Background(), r.now))

	assert.Equal(t, 1, r.stageStarts, "§7.5.7 the first offer of a closed Package starts the evaluation Stage")
	assert.Contains(t, r.appended, procurement.EntryPackageMoved, "§7.5.7 the move to under_evaluation is recorded")
}

func TestPackagesApplyOfferOfAPackageThatClosedAfterTheChecksStartsTheEvaluationStage(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageIssued
	closed := r.pkg
	closed.State = procurement.PackageOffersReceived
	step, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())
	require.NoError(t, err)
	r.locked = []procurement.Package{closed}

	require.NoError(t, step(context.Background(), r.now))

	assert.Equal(t, 1, r.stageStarts, "§7.5.7 the close that committed first started no Stage, so the offer starts it")
	assert.Contains(t, r.appended, procurement.EntryPackageMoved)
}

func TestPackagesApplyOfferOfAPackageThatStaysIssuedStartsNoStage(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageIssued
	step, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())
	require.NoError(t, err)

	require.NoError(t, step(context.Background(), r.now))

	assert.Zero(t, r.stageStarts, "§7.5.7 the close job starts the evaluation of an offer it sees")
}

func TestPackagesApplyOfferLeavesAPackageThatTakesNoOffer(t *testing.T) {
	for _, state := range []procurement.PackageState{procurement.PackageDrafting, procurement.PackageSelected, procurement.PackageAbandoned} {
		t.Run(string(state), func(t *testing.T) {
			r := newPkRig(t)
			r.pkg.State = state
			step, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())
			require.NoError(t, err)
			before := r.steps

			require.NoError(t, step(context.Background(), r.now))

			assert.Equal(t, before+1, r.steps, "§7.5.7 only the Package read runs; no invitation moves")
		})
	}
}

func TestPackagesApplyOfferWithoutAMovingInvitationStartsNoStage(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageOffersReceived
	r.offerMoved = false
	step, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())
	require.NoError(t, err)

	require.NoError(t, step(context.Background(), r.now))

	assert.Zero(t, r.stageStarts, "§7.5.7 a vendor with no invitation that moves starts no Stage")
}

func TestPackagesApplyOfferWhoseEvaluationStageIsLiveStartsNoSecondStage(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageOffersReceived
	step, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())
	require.NoError(t, err)
	r.live = true

	require.NoError(t, step(context.Background(), r.now))

	assert.Zero(t, r.stageStarts, "§7.5.7 a live evaluation Stage is not started twice")
}

func TestPackagesApplyOfferOfAPackageThatWentMissingChangesNothing(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageOffersReceived
	step, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())
	require.NoError(t, err)
	r.lockErr = procurement.ErrNotFound

	require.NoError(t, step(context.Background(), r.now))

	assert.Zero(t, r.stageStarts, "§7.5.7 a Package that no longer exists takes no offer")
}
