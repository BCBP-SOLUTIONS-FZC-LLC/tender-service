package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	deadlineJob       = "deadline"
	deadlineDailyJob  = "deadline_daily"
	deadlineBatchSize = 100
)

// Deadlines is the 5-minute deadline job's date warnings (§7.1.33) and held handover expiry (§7.1.19). The Package
// and security passes of the same job live in their own modules.
type Deadlines struct {
	handovers portlc.HandoverExpiry
	tx        port.Transactor
	store     portlc.DeadlineStore
	outbox    port.OnceOutbox
	log       port.Logger
	batch     int
	now       func() time.Time
	metrics   portlc.DeadlineMetrics
}

type noDeadlineMetrics struct{}

func (noDeadlineMetrics) DeadlineWarningLag(string, time.Duration) {}

func NewDeadlines(tx port.Transactor, store portlc.DeadlineStore, out port.OnceOutbox, log port.Logger, batch int) *Deadlines {
	if batch <= 0 {
		batch = deadlineBatchSize
	}
	return &Deadlines{tx: tx, store: store, outbox: out, log: log, batch: batch, now: time.Now, metrics: noDeadlineMetrics{}}
}

func (d *Deadlines) WithClock(now func() time.Time) *Deadlines {
	d.now = now
	return d
}

func (d *Deadlines) WithMetrics(m portlc.DeadlineMetrics) *Deadlines {
	d.metrics = m
	return d
}

// WithHandovers names the expiry of held mail.
func (d *Deadlines) WithHandovers(h portlc.HandoverExpiry) *Deadlines {
	d.handovers = h
	return d
}

// RunOnce publishes the due warnings and expires the held handovers past their hold time, and returns how many of
// both it did. Neither part stops the other.
func (d *Deadlines) RunOnce(ctx context.Context) (int, error) {
	n, err := d.warnDue(ctx)
	if d.handovers == nil {
		return n, err
	}
	expired, xerr := d.handovers.ExpireDue(ctx)
	return n + expired, errors.Join(err, xerr)
}

// warnDue publishes the warnings due in the 10 minutes before now, a page of Tenders at a time. A Tender that fails
// is left for the next run, and the run reports the failure.
func (d *Deadlines) warnDue(ctx context.Context) (int, error) {
	until := d.now()
	since := until.Add(-lifecycle.WarningWindow)
	var after *portlc.TenderKey
	published, failed := 0, 0
	for {
		page, err := d.store.ClaimDateWarnings(ctx, since, until, after, d.batch)
		if err != nil {
			return published, err
		}
		tenders := 0
		for i := 0; i < len(page); {
			j := i
			for j < len(page) && page[j].TenderKey == page[i].TenderKey {
				j++
			}
			tenders++
			n, err := d.warn(ctx, page[i:j])
			published += n
			if err != nil {
				failed++
				d.log.Error("deadline warning failed", map[string]any{
					"cronjob": deadlineJob, "tenant_id": page[i].TenantID.String(), "tender_id": page[i].TenderID.String(), "error": err.Error(),
				})
			}
			i = j
		}
		if tenders < d.batch {
			break
		}
		after = &page[len(page)-1].TenderKey
	}
	if failed > 0 {
		return published, fmt.Errorf("%d Tenders left for the next run", failed)
	}
	return published, nil
}

// warn publishes one Tender's due warnings in one transaction that takes the Tender lock first (§7.1.33 rule 9).
func (d *Deadlines) warn(ctx context.Context, due []portlc.DateWarning) (int, error) {
	key := due[0].TenderKey
	var fresh []portlc.DateWarning
	err := d.tx.RunInTenantTx(ctx, key.TenantID, func(ctx context.Context) error {
		fresh = fresh[:0]
		t, err := d.store.GetForUpdate(ctx, key.TenantID, key.TenderID)
		if errors.Is(err, lifecycle.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, w := range due {
			if !t.WarnsFor(w.Kind, w.DueAt) {
				continue
			}
			id := lifecycle.WarningEnvelopeID(t.ID, w.Kind, w.WarnDays, w.DueAt)
			ok, err := d.outbox.EnqueueOnce(ctx, id, approachingEvent(t, deadlineJob,
				lifecycle.WarningEvent(t.ID, w.Kind, w.DueAt, w.WarnDays, d.now())))
			if err != nil {
				return err
			}
			if ok {
				fresh = append(fresh, w)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, w := range fresh {
		d.metrics.DeadlineWarningLag(w.Kind, d.now().Sub(w.DueAt.Add(-time.Duration(w.WarnDays)*24*time.Hour)))
	}
	return len(fresh), nil
}

func approachingEvent(t lifecycle.Tender, job string, payload map[string]any) port.Event {
	return port.Event{
		Type: lifecycle.EventDeadlineApproaching, TenantID: t.TenantID, OrderingKey: t.ID, Subject: t.ID.String(), Payload: payload, Job: job,
	}
}
