package procurement

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
)

func TestPackagesAbandonPassesOnADependencyFailure(t *testing.T) {
	pkSweep(t, func(t *testing.T) *pkRig {
		r := newPkRig(t)
		r.pkg.State = procurement.PackageIssued
		return r
	}, func(r *pkRig) error {
		_, _, err := r.svc.Abandon(context.Background(), r.id, pkKey(), r.tender.ID, r.pkg.ID, r.pkg.RecordVersion)
		return err
	})
}

func TestPackagesRetenderPassesOnADependencyFailure(t *testing.T) {
	cases := []struct {
		name  string
		state procurement.PackageState
	}{
		{name: "an offers_received Package", state: procurement.PackageOffersReceived},
		{name: "an under_evaluation Package", state: procurement.PackageUnderEvaluation},
		{name: "a selected Package", state: procurement.PackageSelected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkSweep(t, func(t *testing.T) *pkRig {
				r := newPkRig(t)
				r.pkg.State = tc.state
				if tc.state == procurement.PackageUnderEvaluation {
					r.candidates = []portproc.PackageListDeliverable{{Key: "pl", ProfileVersion: "v1"}}
				}
				return r
			}, func(r *pkRig) error {
				in := procurement.Retender{RecordVersion: r.pkg.RecordVersion}
				if tc.state == procurement.PackageSelected {
					reason := "vendor_withdrew"
					in.FallAwayReason = &reason
				}
				_, _, err := r.svc.Retender(context.Background(), r.id, pkKey(), r.tender.ID, r.pkg.ID, in)
				return err
			})
		})
	}
}

func TestPackagesRetenderStartsTheNextRoundsStageAfterThePackageListApproval(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageUnderEvaluation
	r.candidates = []portproc.PackageListDeliverable{{Key: "pl", ProfileVersion: "v1"}}
	newDue := r.now.Add(72 * time.Hour)

	_, _, err := r.svc.Retender(context.Background(), r.id, pkKey(), r.tender.ID, r.pkg.ID,
		procurement.Retender{RecordVersion: r.pkg.RecordVersion, OfferDueAt: &newDue})

	require.NoError(t, err)
	assert.Equal(t, 1, r.stageStarts, "§7.5.4 step 9 the new round starts a package workflow Stage")
	assert.Equal(t, 1, r.stageEnds, "§7.5.4 step 8 the evaluation Stage ends")
	assert.Contains(t, r.appended, procurement.EntryPackageRetendered, "§7.5.4 PackageRetendered is appended")
}

func TestPackagesRetenderGivesUpWhenThePackageListKeepsMoving(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageUnderEvaluation
	r.listMoves = true

	_, _, err := r.svc.Retender(context.Background(), r.id, pkKey(), r.tender.ID, r.pkg.ID, procurement.Retender{RecordVersion: r.pkg.RecordVersion})

	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.OptimisticLockConflict, e.Code, "the plans made again are bounded (§7.5.1 step 12)")
	assert.NotContains(t, r.appended, procurement.EntryPackageRetendered, "no new round")
}

func TestPackagesMovesRecheckThePackageUnderTheRowLock(t *testing.T) {
	stale := func(r *pkRig, state procurement.PackageState) {
		changed := r.pkg
		changed.State = state
		changed.RecordVersion++
		r.locked = []procurement.Package{changed}
	}
	t.Run("an abandon of a Package another request changed", func(t *testing.T) {
		r := newPkRig(t)
		r.pkg.State = procurement.PackageIssued
		stale(r, procurement.PackageIssued)

		_, _, err := r.svc.Abandon(context.Background(), r.id, pkKey(), r.tender.ID, r.pkg.ID, r.pkg.RecordVersion)

		e, ok := errcode.As(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, errcode.OptimisticLockConflict, e.Code, "§7.5.5 step 2 a stale version is refused under the lock")
	})
	t.Run("an abandon of a Package that went missing", func(t *testing.T) {
		r := newPkRig(t)
		r.pkg.State = procurement.PackageIssued
		r.lockErr = procurement.ErrNotFound

		_, _, err := r.svc.Abandon(context.Background(), r.id, pkKey(), r.tender.ID, r.pkg.ID, r.pkg.RecordVersion)

		e, ok := errcode.As(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, errcode.PackageNotFound, e.Code, "§10.2 the Package lock finds no row")
	})
	t.Run("an abandon of a Tender that closed under the lock", func(t *testing.T) {
		r := newPkRig(t)
		r.pkg.State = procurement.PackageIssued
		r.lockTender = &lifecycle.Tender{ID: r.tender.ID, State: lifecycle.StateLost}

		_, _, err := r.svc.Abandon(context.Background(), r.id, pkKey(), r.tender.ID, r.pkg.ID, r.pkg.RecordVersion)

		e, ok := errcode.As(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, errcode.TenderClosed, e.Code, "§10.2 the Tender is read closed under its lock")
	})
	t.Run("a re-tender of a Package another request changed", func(t *testing.T) {
		r := newPkRig(t)
		r.pkg.State = procurement.PackageUnderEvaluation
		stale(r, procurement.PackageUnderEvaluation)

		_, _, err := r.svc.Retender(context.Background(), r.id, pkKey(), r.tender.ID, r.pkg.ID, procurement.Retender{RecordVersion: r.pkg.RecordVersion})

		e, ok := errcode.As(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, errcode.OptimisticLockConflict, e.Code, "§7.5.4 step 1 a stale version is refused under the lock")
	})
}

func TestPackagesOnTenderClosedPassesOnADependencyFailure(t *testing.T) {
	pkSweep(t, func(t *testing.T) *pkRig {
		r := newPkRig(t)
		r.abandoned = []procurement.Package{r.pkg, r.pkg}
		return r
	}, func(r *pkRig) error {
		return r.svc.OnTenderClosed(context.Background(), r.tender)
	})
}

func TestPackagesOnTenderClosedWithNoOpenPackageAppendsNothing(t *testing.T) {
	r := newPkRig(t)

	require.NoError(t, r.svc.OnTenderClosed(context.Background(), r.tender))

	assert.Empty(t, r.appended, "§7.5.10 no open Package, no entry")
	assert.Zero(t, r.withdrawn, "§7.5.10 no open Package, no invitation withdrawn")
}
