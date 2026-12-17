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

const proposalBatchSize = 500

// Proposals is the daily deadline job's lapse proposals and Won reviews (§7.1.32).
type Proposals struct {
	tx     port.Transactor
	store  portlc.DeadlineStore
	outbox port.OnceOutbox
	log    port.Logger
	batch  int
	now    func() time.Time
}

func NewProposals(tx port.Transactor, store portlc.DeadlineStore, out port.OnceOutbox, log port.Logger, batch int) *Proposals {
	if batch <= 0 {
		batch = proposalBatchSize
	}
	return &Proposals{tx: tx, store: store, outbox: out, log: log, batch: batch, now: time.Now}
}

func (p *Proposals) WithClock(now func() time.Time) *Proposals {
	p.now = now
	return p
}

// RunOnce proposes the lapses and the Won reviews whose repeat boundary fell in the 49 hours before now and returns
// how many it published. A candidate that fails is left for the next run, and the run reports the failure.
func (p *Proposals) RunOnce(ctx context.Context) (int, error) {
	until := p.now()
	since := until.Add(-lifecycle.ProposalWindow)
	published, failed := 0, 0
	each := func(key portlc.TenderKey, kind string, do func() (bool, error)) {
		ok, err := do()
		switch {
		case err != nil:
			failed++
			port.ItemResult(ctx, port.ItemRetry)
			p.log.Error("deadline proposal failed", map[string]any{
				"cronjob": deadlineDailyJob, "kind": kind, "tenant_id": key.TenantID.String(), "tender_id": key.TenderID.String(), "error": err.Error(),
			})
		case ok:
			published++
		default:
			port.ItemResult(ctx, port.ItemSkipped)
		}
	}

	var after *portlc.TenderKey
	for {
		page, err := p.store.ClaimLapseCandidates(ctx, since, until, lifecycle.LapsePeriod, after, p.batch)
		if err != nil {
			return published, err
		}
		for _, key := range page {
			each(key, lifecycle.DeadlineLapseProposal, func() (bool, error) { return p.lapse(ctx, key, since, until) })
		}
		if len(page) < p.batch {
			break
		}
		after = &page[len(page)-1]
	}

	after = nil
	for {
		page, err := p.store.ClaimWonReviews(ctx, since, until, after, p.batch)
		if err != nil {
			return published, err
		}
		for _, w := range page {
			each(w.TenderKey, lifecycle.DeadlineWonReview, func() (bool, error) { return p.wonReview(ctx, w, since, until) })
		}
		if len(page) < p.batch {
			break
		}
		after = &page[len(page)-1].TenderKey
	}
	if failed > 0 {
		return published, fmt.Errorf("%d candidates left for the next run", failed)
	}
	return published, nil
}

// lapse proposes the lapse of one Tender and records the proposal in the same transaction (§7.1.32 rules 5 to 7).
func (p *Proposals) lapse(ctx context.Context, key portlc.TenderKey, since, until time.Time) (bool, error) {
	published := false
	err := p.tx.RunInTenantTx(ctx, key.TenantID, func(ctx context.Context) error {
		published = false
		t, err := p.store.GetForUpdate(ctx, key.TenantID, key.TenderID)
		if errors.Is(err, lifecycle.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		due, basis, ok := t.LapseBasis()
		if !ok {
			return nil
		}
		base := laterOf(due, t.StateChangedAt)
		repeat, ok := lifecycle.RepeatInWindow(base, since, until, lifecycle.LapsePeriod)
		if !ok {
			return nil
		}
		published, err = p.outbox.EnqueueOnce(ctx, lifecycle.LapseEnvelopeID(t.ID, repeat, base),
			approachingEvent(t, deadlineDailyJob, lifecycle.ProposalEvent(t.ID, lifecycle.DeadlineLapseProposal, due, repeat, basis, p.now())))
		if err != nil || !published {
			return err
		}
		return p.store.MarkLapseProposed(ctx, t.TenantID, t.ID)
	})
	return published && err == nil, err
}

// wonReview proposes the review of one Won Tender. The review falls due at each whole review period after the
// win; the instant of the win itself starts the count and is no review (§7.1.32 rule 4).
func (p *Proposals) wonReview(ctx context.Context, w portlc.WonReview, since, until time.Time) (bool, error) {
	published := false
	period := time.Duration(w.Days) * 24 * time.Hour
	err := p.tx.RunInTenantTx(ctx, w.TenantID, func(ctx context.Context) error {
		published = false
		t, err := p.store.GetForUpdate(ctx, w.TenantID, w.TenderID)
		if errors.Is(err, lifecycle.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if t.State != lifecycle.StateWon {
			return nil
		}
		repeat, ok := lifecycle.RepeatInWindow(t.StateChangedAt, since, until, period)
		if !ok || repeat < 1 {
			return nil
		}
		due := t.StateChangedAt.Add(time.Duration(repeat) * period)
		published, err = p.outbox.EnqueueOnce(ctx, lifecycle.ProposalEnvelopeID(t.ID, lifecycle.DeadlineWonReview, repeat),
			approachingEvent(t, deadlineDailyJob, lifecycle.ProposalEvent(t.ID, lifecycle.DeadlineWonReview, due, repeat, "", p.now())))
		return err
	})
	return published && err == nil, err
}

func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
