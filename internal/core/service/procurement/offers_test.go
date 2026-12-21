package procurement

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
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

func TestPackagesApplyOfferOfAnIssuedPackageWhosePlanFailedRecordsTheOfferAndTheStageFault(t *testing.T) {
	cases := []struct {
		name, code string
		planErr    error
		loadErr    error
	}{
		{name: "a peer answer", code: errcode.WorkflowNotFound.Name(), planErr: errcode.New(errcode.WorkflowNotFound, "")},
		{name: "a failure with no code", code: errcode.InternalError.Name(), planErr: errPkFault},
		{name: "the Tender read", code: errcode.InternalError.Name(), loadErr: errPkFault},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newPkRig(t)
			r.pkg.State = procurement.PackageIssued
			r.planErr, r.loadErr = tc.planErr, tc.loadErr
			closed := r.pkg
			closed.State = procurement.PackageOffersReceived

			step, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())
			require.NoError(t, err, "§7.5.7 an offer on an issued Package is recorded when planning fails")
			r.locked = []procurement.Package{closed}
			require.NoError(t, step(context.Background(), r.now))

			require.Len(t, r.inserted, 1)
			assert.Equal(t, tc.code, r.inserted[0].Fault, "§7.5.7 the stage_start record carries the planning failure")
			assert.Equal(t, &r.pkg.ID, r.inserted[0].Start.PackageID, "§7.5.7 the record names the Package")
			assert.NotContains(t, r.appended, procurement.EntryPackageMoved, "§7.5.7 no Stage starts, so the Package stays offers_received")
		})
	}
}

func TestPackagesApplyOfferOfAnIssuedPackageWhosePlanFailedStartsNothingWhileIssued(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageIssued
	r.planErr = errPkFault
	step, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())
	require.NoError(t, err)

	require.NoError(t, step(context.Background(), r.now))

	assert.Empty(t, r.inserted, "§7.5.7 an issued Package at the lock read is left to the close job")
}

func TestPackagesApplyOfferWhoseStagePlanCarriesAFaultRecordsItAndKeepsThePackage(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageOffersReceived
	r.plan.Fault = "profile_unresolvable"
	step, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())
	require.NoError(t, err)

	require.NoError(t, step(context.Background(), r.now))

	require.Len(t, r.inserted, 1, "§7.1.22 the Stage's terminal failure is recorded in the transaction")
	assert.Equal(t, "profile_unresolvable", r.inserted[0].Fault)
	assert.NotContains(t, r.appended, procurement.EntryPackageMoved, "§7.5.7 the Package stays offers_received")
}

func TestPackagesPrepareOfferRefusesAPackageThatIsNotOfTheTender(t *testing.T) {
	r := newPkRig(t)
	r.getErr = procurement.ErrNotFound

	step, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())

	assert.Nil(t, step, "no step runs in the recording transaction")
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.PackageNotFound, e.Code)
}

func TestPackagesPrepareOfferRefusesAVendorTheTenantDoesNotHold(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageOffersReceived
	r.vendorErr = errcode.New(errcode.VendorNotFound, "")

	step, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())

	assert.Nil(t, step, "no step runs in the recording transaction")
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.VendorNotFound, e.Code)
	assert.Zero(t, r.stageStarts, "a refused offer plans nothing")
}

func TestPackagesPrepareOfferReturnsThePlanFailureOfAPackageThatClosed(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageOffersReceived
	r.planErr = errPkFault

	_, err := r.svc.PrepareOffer(context.Background(), r.id, r.tender.ID, r.pkg.ID, uuid.New())

	require.ErrorIs(t, err, errPkFault, "§7.5.7 a Package already offers_received keeps the planning error")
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
