package procurement

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
)

const deadlineJob = "deadline"

var closedStages = map[string]string{lifecycle.StageSubcontractorProcurement: string(procurement.PackageOffersReceived)}

type Deadlines struct {
	p     *Packages
	out   port.OnceOutbox
	log   port.Logger
	batch int
	lease time.Duration

	metrics port.Metrics
}

func NewDeadlines(p *Packages, out port.OnceOutbox, log port.Logger, batch int, lease time.Duration) *Deadlines {
	return &Deadlines{p: p, out: out, log: log, batch: batch, lease: lease, metrics: port.NopMetrics{}}
}

// WithMetrics sets where the job counts the Packages it closes (§13.4).
func (d *Deadlines) WithMetrics(m port.Metrics) *Deadlines {
	d.metrics = m
	return d
}

func (d *Deadlines) WithClock(now func() time.Time) *Deadlines {
	d.p.now = now
	return d
}

func (d *Deadlines) CloseDue(ctx context.Context) (int, error) {
	return d.each(ctx, "package close failed", func(ctx context.Context) ([]portproc.PackageRef, error) {
		return d.p.d.Store.ClaimCloses(ctx, d.batch, d.lease)
	}, d.close)
}

func (d *Deadlines) RemindDue(ctx context.Context) (int, error) {
	until := d.p.now()
	since := until.Add(-lifecycle.WarningWindow)
	return d.each(ctx, "package reminder failed", func(ctx context.Context) ([]portproc.PackageRef, error) {
		return d.p.d.Store.ClaimReminders(ctx, since, until, d.batch, d.lease)
	}, d.remind)
}

func (d *Deadlines) each(ctx context.Context, failure string, claim func(context.Context) ([]portproc.PackageRef, error),
	run func(context.Context, portproc.PackageRef) (bool, error),
) (int, error) {
	done, failed := 0, 0
	for {
		page, err := claim(ctx)
		if err != nil {
			return done, err
		}
		for _, ref := range page {
			ok, err := run(ctx, ref)
			if err != nil {
				failed++
				d.log.Error(failure, map[string]any{
					"cronjob": deadlineJob, "tenant_id": ref.TenantID.String(), "package_id": ref.PackageID.String(), "error": err.Error(),
				})
				continue
			}
			if ok {
				done++
			}
		}
		if len(page) < d.batch {
			break
		}
	}
	if failed > 0 {
		return done, fmt.Errorf("%d Packages left for the next run", failed)
	}
	return done, nil
}

func jobIdentity(tenantID uuid.UUID) identity.Identity {
	return identity.Identity{TenantID: tenantID, System: true, RequestID: deadlineJob}
}

// errOffersArrived is an offer counted under the Package lock that the plan made before the lock did not see.
var errOffersArrived = errors.New("an offer arrived after the evaluation plan")

// close runs the close once more when an offer arrived between its two transactions, so the second pass plans the
// evaluation Stage; a Package whose offers keep arriving is left for the next run.
func (d *Deadlines) close(ctx context.Context, ref portproc.PackageRef) (bool, error) {
	closed, err := d.closeOnce(ctx, ref)
	if errors.Is(err, errOffersArrived) {
		return d.closeOnce(ctx, ref)
	}
	return closed, err
}

func (d *Deadlines) closeOnce(ctx context.Context, ref portproc.PackageRef) (bool, error) {
	sys := jobIdentity(ref.TenantID)
	var (
		cur    procurement.Package
		t      lifecycle.Tender
		offers int
	)
	err := d.p.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		var err error
		if cur, err = d.p.d.Store.Find(ctx, ref.TenantID, ref.PackageID); err != nil {
			return err
		}
		if t, err = d.p.d.Tenders.Lock(ctx, ref.TenantID, cur.TenderID); err != nil {
			return err
		}
		offers, err = d.p.d.Invitations.RoundOffers(ctx, ref.TenantID, ref.PackageID, cur.Round)
		return err
	})
	if errors.Is(err, procurement.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var plan *portlc.ServicePlan
	if offers > 0 {
		p, err := d.p.d.Stages.PlanService(ctx, sys, t, portlc.ServiceStart{
			StageType: lifecycle.StageVendorBidEvaluation, PackageID: &cur.ID, Cause: procurement.CausePackageClosed,
		})
		if err != nil {
			return false, err
		}
		plan = &p
	}
	closed := false
	result := string(procurement.PackageOffersReceived)
	err = d.p.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		closed = false
		result = string(procurement.PackageOffersReceived)
		if _, err := d.p.d.Tenders.Lock(ctx, ref.TenantID, cur.TenderID); err != nil {
			return err
		}
		row, err := d.p.d.Store.GetForUpdate(ctx, ref.TenantID, cur.TenderID, ref.PackageID)
		if errors.Is(err, procurement.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.State != procurement.PackageIssued {
			return nil
		}
		if plan == nil {
			n, err := d.p.d.Invitations.RoundOffers(ctx, ref.TenantID, ref.PackageID, row.Round)
			if err != nil {
				return err
			}
			if n > 0 {
				return errOffersArrived
			}
		}
		if err := d.p.d.Store.Close(ctx, ref.TenantID, ref.PackageID); errors.Is(err, procurement.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		actor := evidence.JobActor(deadlineJob)
		if err := d.appendMoved(ctx, actor, row, procurement.PackageIssued, procurement.PackageOffersReceived); err != nil {
			return err
		}
		if err := d.p.d.Invitations.CloseRound(ctx, actor, ref.TenantID, row.TenderID, row.ID, row.Round); err != nil {
			return err
		}
		if err := d.p.d.Stages.EndPackageStages(ctx, sys, row.TenderID, row.ID, closedStages, procurement.CausePackageClosed); err != nil {
			return err
		}
		closed = true
		if plan == nil {
			return nil
		}
		if err := d.p.d.Stages.InsertService(ctx, sys, row.TenderID, d.p.newID(), *plan); err != nil {
			return err
		}
		if plan.Fault != "" {
			return nil
		}
		if err := d.p.d.Store.MoveToEvaluation(ctx, ref.TenantID, row.ID); err != nil {
			return err
		}
		result = string(procurement.PackageUnderEvaluation)
		return d.appendMoved(ctx, actor, row, procurement.PackageOffersReceived, procurement.PackageUnderEvaluation)
	})
	if err == nil && closed {
		d.metrics.PackageClosed(result)
	}
	return closed, err
}

func (d *Deadlines) appendMoved(ctx context.Context, actor evidence.Actor, p procurement.Package, from, to procurement.PackageState) error {
	_, err := d.p.d.Evidence.Append(ctx, evidence.Draft{
		ID: d.p.newID(), TenantID: p.TenantID, ChainKey: p.TenderID, OccurredAt: d.p.now(), EntryType: procurement.EntryPackageMoved,
		Actor: actor, Payload: procurement.MovedFacts(p, from, to),
	})
	return err
}

func (d *Deadlines) remind(ctx context.Context, ref portproc.PackageRef) (bool, error) {
	sent := false
	err := d.p.d.Tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		row, err := d.p.d.Store.Find(ctx, ref.TenantID, ref.PackageID)
		if errors.Is(err, procurement.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		p, err := d.p.d.Store.Get(ctx, ref.TenantID, row.TenderID, ref.PackageID)
		if err != nil {
			return err
		}
		if p.State != procurement.PackageIssued || p.OfferDueAt == nil || p.Outstanding == 0 {
			return nil
		}
		sent, err = d.out.EnqueueOnce(ctx, procurement.ReminderEnvelopeID(p.ID, p.Round, *p.OfferDueAt), port.Event{
			Type: lifecycle.EventDeadlineApproaching, TenantID: p.TenantID, OrderingKey: p.TenderID, Subject: p.TenderID.String(),
			Payload: procurement.ReminderEvent(p, p.Outstanding, d.p.now()), Job: deadlineJob,
		})
		return err
	})
	return sent, err
}
