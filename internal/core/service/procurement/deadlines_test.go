package procurement

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
)

type pkOnce struct {
	r    *pkRig
	sent int
}

func (o *pkOnce) EnqueueOnce(context.Context, uuid.UUID, port.Event) (bool, error) {
	if err := o.r.step(); err != nil {
		return false, err
	}
	o.sent++
	return true, nil
}

type pkLog struct {
	port.Logger
	errors []map[string]any
}

func (l *pkLog) Error(_ string, f map[string]any) { l.errors = append(l.errors, f) }

func pkDeadlines(r *pkRig, batch int) (*Deadlines, *pkOnce, *pkLog) {
	once, log := &pkOnce{r: r}, &pkLog{}
	return NewDeadlines(r.svc, once, log, batch, time.Minute).WithClock(func() time.Time { return r.now }), once, log
}

func TestDeadlinesCloseOfAnIssuedPackagePassesOnADependencyFailure(t *testing.T) {
	cases := []struct {
		name   string
		offers int
		fault  string
	}{
		{name: "a Package with offers", offers: 2},
		{name: "a Package with offers whose configuration faults", offers: 2, fault: "profile_unresolvable"},
		{name: "a Package with no offer", offers: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var d *Deadlines
			pkSweep(t, func(t *testing.T) *pkRig {
				r := newPkRig(t)
				r.pkg.State = procurement.PackageIssued
				r.roundOffers = tc.offers
				r.plan.Fault = tc.fault
				d, _, _ = pkDeadlines(r, 10)
				return r
			}, func(r *pkRig) error {
				_, err := d.close(context.Background(), portproc.PackageRef{TenantID: r.tenant, PackageID: r.pkg.ID})
				return err
			})
		})
	}
}

func TestDeadlinesCloseOfAPackageThatIsNoLongerIssuedChangesNothing(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageUnderEvaluation
	d, _, _ := pkDeadlines(r, 10)

	closed, err := d.close(context.Background(), portproc.PackageRef{TenantID: r.tenant, PackageID: r.pkg.ID})

	require.NoError(t, err)
	assert.False(t, closed, "§7.5.8 a Package that is not issued is left as it is")
	assert.Empty(t, r.appended)
}

func TestDeadlinesRemindPassesOnADependencyFailure(t *testing.T) {
	var d *Deadlines
	pkSweep(t, func(t *testing.T) *pkRig {
		r := newPkRig(t)
		r.pkg.State = procurement.PackageIssued
		r.pkg.Outstanding = 2
		d, _, _ = pkDeadlines(r, 10)
		return r
	}, func(r *pkRig) error {
		_, err := d.remind(context.Background(), portproc.PackageRef{TenantID: r.tenant, PackageID: r.pkg.ID})
		return err
	})
}

func TestDeadlinesRemindSendsNothingForAPackageWithNoOutstandingVendor(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageIssued
	d, once, _ := pkDeadlines(r, 10)

	sent, err := d.remind(context.Background(), portproc.PackageRef{TenantID: r.tenant, PackageID: r.pkg.ID})

	require.NoError(t, err)
	assert.False(t, sent)
	assert.Zero(t, once.sent, "§7.5.9 no vendor outstanding, no reminder")
}

func TestDeadlinesEachPassesOnAClaimFailure(t *testing.T) {
	r := newPkRig(t)
	r.at = 1
	d, _, _ := pkDeadlines(r, 10)

	_, err := d.CloseDue(context.Background())
	require.ErrorIs(t, err, errPkFault, "§7.5.8 a failed claim ends the run")

	r = newPkRig(t)
	r.at = 1
	d, _, _ = pkDeadlines(r, 10)
	_, err = d.RemindDue(context.Background())
	require.ErrorIs(t, err, errPkFault, "§7.5.9 a failed claim ends the run")
}

func TestDeadlinesEachLogsAFailedPackageAndLeavesItForTheNextRun(t *testing.T) {
	r := newPkRig(t)
	ref := portproc.PackageRef{TenantID: r.tenant, PackageID: r.pkg.ID}
	r.claims = [][]portproc.PackageRef{{ref, ref}, {}}
	d, _, log := pkDeadlines(r, 2)
	r.at = 2 // the claim is call 1; the first Package's transaction is call 2
	r.pkg.State = procurement.PackageIssued

	done, err := d.CloseDue(context.Background())

	require.Error(t, err, "§7.5.8 a Package that failed is reported")
	assert.Equal(t, 1, done, "§7.5.8 the other Package of the page still closes")
	require.Len(t, log.errors, 1)
	assert.Equal(t, r.pkg.ID.String(), log.errors[0]["package_id"])
}

func TestDeadlinesSkipAPackageThatWentMissing(t *testing.T) {
	ref := func(r *pkRig) portproc.PackageRef {
		return portproc.PackageRef{TenantID: r.tenant, PackageID: r.pkg.ID}
	}
	t.Run("a close finds no Package", func(t *testing.T) {
		r := newPkRig(t)
		r.pkg.State = procurement.PackageIssued
		d, _, _ := pkDeadlines(r, 10)
		r.findErr = procurement.ErrNotFound

		closed, err := d.close(context.Background(), ref(r))

		require.NoError(t, err)
		assert.False(t, closed, "§7.5.8 a Package that no longer exists is skipped")
	})
	t.Run("a close finds the Package gone under the row lock", func(t *testing.T) {
		r := newPkRig(t)
		r.pkg.State = procurement.PackageIssued
		d, _, _ := pkDeadlines(r, 10)
		r.lockErr = procurement.ErrNotFound

		closed, err := d.close(context.Background(), ref(r))

		require.NoError(t, err)
		assert.False(t, closed, "§7.5.8 a Package gone under the lock is skipped")
	})
	t.Run("a close loses the move to another request", func(t *testing.T) {
		r := newPkRig(t)
		r.pkg.State = procurement.PackageIssued
		d, _, _ := pkDeadlines(r, 10)
		r.closeErr = procurement.ErrNotFound

		closed, err := d.close(context.Background(), ref(r))

		require.NoError(t, err)
		assert.False(t, closed, "§7.5.8 a Package that moved meanwhile is skipped")
	})
	t.Run("a reminder finds no Package", func(t *testing.T) {
		r := newPkRig(t)
		d, once, _ := pkDeadlines(r, 10)
		r.findErr = procurement.ErrNotFound

		sent, err := d.remind(context.Background(), ref(r))

		require.NoError(t, err)
		assert.False(t, sent)
		assert.Zero(t, once.sent, "§7.5.9 a Package that no longer exists gets no reminder")
	})
}
