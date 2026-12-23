package lifecycle

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	retentionJob       = "retention_purge"
	retentionBatchSize = 50
)

// Retention is the whole-Tender purge job (§19.2). It runs under the retention purge role, across tenants.
type Retention struct {
	tx       port.Transactor
	store    portlc.RetentionStore
	objects  port.RetentionObjects
	replica  port.RetentionObjects
	evidence port.EvidenceLog
	outbox   port.Outbox
	log      port.Logger
	batch    int
	now      func() time.Time
}

func NewRetention(tx port.Transactor, store portlc.RetentionStore, objects port.RetentionObjects, log port.EvidenceLog,
	out port.Outbox, logger port.Logger, batch int,
) *Retention {
	if batch <= 0 {
		batch = retentionBatchSize
	}
	return &Retention{tx: tx, store: store, objects: objects, evidence: log, outbox: out, log: logger, batch: batch, now: time.Now}
}

// WithReplica makes the purge delete each object in the replica buckets as well (§19.2 step 3).
func (r *Retention) WithReplica(objects port.RetentionObjects) *Retention {
	r.replica = objects
	return r
}

// RunOnce purges the due Tenders of one batch and returns how many it purged. A Tender whose objects or rows fail
// stays for the next run, and the run reports the failure.
func (r *Retention) RunOnce(ctx context.Context) (int, error) {
	if r.replica == nil {
		r.log.Info("retention purge has no replica bucket configured", map[string]any{"cronjob": retentionJob})
	}
	due, err := r.store.DueForPurge(ctx, r.batch)
	if err != nil {
		return 0, err
	}
	purged, failed := 0, 0
	for _, d := range due {
		ok, err := r.purge(ctx, d)
		if err != nil {
			failed++
			port.ItemResult(ctx, port.ItemRetry)
			r.log.Error("retention purge failed", map[string]any{
				"cronjob": retentionJob, "tenant_id": d.TenantID.String(), "tender_id": d.TenderID.String(), "error": err.Error(),
			})
		}
		if ok {
			purged++
		} else if err == nil {
			port.ItemResult(ctx, port.ItemSkipped)
		}
	}
	if failed > 0 {
		return purged, fmt.Errorf("%d Tenders left for the next run", failed)
	}
	return purged, nil
}

// purge deletes a Tender's objects, then its rows in one transaction with the TenderPurged entry and event. A sealed
// object under its lock stays and leaves the bucket's lifecycle rule to remove it (§19.2 steps 3 to 6).
func (r *Retention) purge(ctx context.Context, d portlc.PurgeDue) (bool, error) {
	objs, err := r.store.ObjectsOf(ctx, d.TenantID, d.TenderID)
	if err != nil {
		return false, err
	}
	// A deleted object cannot be brought back, so the retention is read again right before the first delete (§19.2 step 3).
	if due, err := r.store.PurgeStillDue(ctx, d.TenantID, d.TenderID); err != nil || !due {
		return false, err
	}
	buckets := []port.RetentionObjects{r.objects}
	if r.replica != nil {
		buckets = append(buckets, r.replica)
	}
	for _, objects := range buckets {
		for _, key := range objs.Documents {
			if err := objects.DeleteDocumentObject(ctx, key); err != nil {
				return false, fmt.Errorf("delete document object: %w", err)
			}
		}
		for _, key := range objs.Sealed {
			if _, err := objects.DeleteSealedObject(ctx, key); err != nil {
				return false, fmt.Errorf("delete sealed object: %w", err)
			}
		}
	}
	purged := false
	err = r.tx.RunInTenantTx(ctx, d.TenantID, func(ctx context.Context) error {
		purged = false
		counts, ok, err := r.store.Purge(ctx, d.TenantID, d.TenderID)
		if err != nil || !ok {
			return err
		}
		purged = true
		if _, err := r.evidence.Append(ctx, evidence.Draft{
			ID: uuid.Must(uuid.NewV7()), TenantID: d.TenantID, ChainKey: d.TenantID, OccurredAt: r.now(), EntryType: lifecycle.EntryTenderPurged,
			Actor: evidence.JobActor(retentionJob), Payload: lifecycle.PurgedFacts(d.TenderID, counts),
		}); err != nil {
			return err
		}
		return r.outbox.Enqueue(ctx, port.Event{
			Type: lifecycle.EventPurged, TenantID: d.TenantID, OrderingKey: d.TenderID, Subject: d.TenderID.String(),
			Payload: lifecycle.PurgedEvent(d.TenderID), Job: retentionJob,
		})
	})
	return purged && err == nil, err
}

// PurgeBacklog exports the age of the oldest Tender due for purge (§19.2 rule 9).
type PurgeBacklog struct {
	store   portlc.PurgeBacklogStore
	metrics portlc.PurgeBacklogMetrics
}

func NewPurgeBacklog(store portlc.PurgeBacklogStore, metrics portlc.PurgeBacklogMetrics) *PurgeBacklog {
	return &PurgeBacklog{store: store, metrics: metrics}
}

// Refresh reads the age with one query and sets the gauge. A failed read leaves the gauge at its last value.
func (b *PurgeBacklog) Refresh(ctx context.Context) error {
	age, err := b.store.OldestPurgeDueAge(ctx)
	if err != nil {
		return fmt.Errorf("oldest purge due age: %w", err)
	}
	b.metrics.PurgeOldestDueAge(age)
	return nil
}
