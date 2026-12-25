package documents

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const purgeJob = "document_purge"

// Purge is the document purge job (§7.2.9). It runs under the retention purge role, across tenants.
type Purge struct {
	tx       port.Transactor
	store    portdoc.PurgeStore
	objects  port.ObjectStore
	evidence port.EvidenceLog
	outbox   port.Outbox
	log      port.Logger
	batch    int
	now      func() time.Time
	text     portlc.HandoverTextPurger
}

// WithHandoverText names the clearing of decided handovers' text (§7.2.9 step 7).
func (p *Purge) WithHandoverText(t portlc.HandoverTextPurger) *Purge {
	p.text = t
	return p
}

func (p *Purge) clearText(ctx context.Context) error {
	return p.tx.RunInTx(ctx, func(ctx context.Context) error {
		ready, err := p.text.ReadyToClear(ctx, p.batch)
		if err != nil {
			return err
		}
		for _, h := range ready {
			if err := p.text.ClearText(ctx, h.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

func NewPurge(tx port.Transactor, store portdoc.PurgeStore, objects port.ObjectStore, log port.EvidenceLog, out port.Outbox,
	logger port.Logger, batch int,
) *Purge {
	return &Purge{tx: tx, store: store, objects: objects, evidence: log, outbox: out, log: logger, batch: batch, now: time.Now}
}

// RunOnce deletes the unnamed tenant-level versions, then purges one batch of due versions. A version that
// fails is left for the next run.
func (p *Purge) RunOnce(ctx context.Context) (int, error) {
	if err := p.deleteUnnamed(ctx); err != nil {
		return 0, err
	}
	var due []documents.Version
	err := p.tx.RunInTx(ctx, func(ctx context.Context) error {
		var err error
		due, err = p.store.DuePurges(ctx, p.batch)
		return err
	})
	if err != nil {
		return 0, err
	}
	purged := 0
	for _, v := range due {
		done, err := p.purge(ctx, v)
		switch {
		case err != nil:
			port.ItemResult(ctx, port.ItemRetry)
			p.log.Error("document purge failed", map[string]any{
				"cronjob": purgeJob, "tenant_id": v.TenantID.String(), "document_version_id": v.ID.String(), "error": err.Error(),
			})
		case done:
			purged++
		default:
			port.ItemResult(ctx, port.ItemSkipped)
		}
	}
	if p.text != nil {
		if err := p.clearText(ctx); err != nil {
			p.log.Error("document purge failed", map[string]any{"cronjob": purgeJob, "error": err.Error()})
		}
	}
	// A request left behind is removed by the next run, so the failure does not fail the purges already done.
	if err := p.tx.RunInTx(ctx, func(ctx context.Context) error {
		_, err := p.store.DeleteOrphanScanRequests(ctx, p.batch)
		return err
	}); err != nil {
		p.log.Error("document purge failed", map[string]any{"cronjob": purgeJob, "error": err.Error()})
	}
	return purged, nil
}

func (p *Purge) deleteUnnamed(ctx context.Context) error {
	return p.tx.RunInTx(ctx, func(ctx context.Context) error {
		deleted, err := p.store.DeleteUnnamed(ctx, p.batch)
		if err != nil {
			return err
		}
		for _, v := range deleted {
			if err := p.append(ctx, v, v.TenantID, documents.EntryDeleted, documents.DeletedFacts(v)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (p *Purge) purge(ctx context.Context, v documents.Version) (bool, error) {
	if err := removeObject(ctx, p.objects, p.store.ObjectSharers, v); err != nil {
		return false, err
	}
	done := false
	err := p.tx.RunInTenantTx(ctx, v.TenantID, func(ctx context.Context) error {
		purged, err := p.store.Purge(ctx, v.TenantID, v.ID)
		if errors.Is(err, documents.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if purged.Encrypted() && !v.Encrypted() {
			return errEncryptedMeanwhile
		}
		done = true
		chain := purged.TenantID
		if purged.TenderID != nil {
			chain = *purged.TenderID
		}
		if err := p.append(ctx, purged, chain, documents.EntryPurged, documents.PurgedFacts(purged)); err != nil {
			return err
		}
		// A tenant-level library_item version handed to ingestion also announces its purge (§7.2.9 step 6).
		if purged.TenderID == nil && !purged.HandedToIngestion() {
			return nil
		}
		return p.outbox.Enqueue(ctx, port.Event{
			Type: documents.EventDocumentPurged, TenantID: purged.TenantID, OrderingKey: chain, Subject: chain.String(),
			Payload: documents.PurgedEvent(purged),
		})
	})
	return done && err == nil, err
}

func (p *Purge) append(ctx context.Context, v documents.Version, chain uuid.UUID, entry string, facts map[string]any) error {
	_, err := p.evidence.Append(ctx, evidence.Draft{
		ID: uuid.Must(uuid.NewV7()), TenantID: v.TenantID, ChainKey: chain, OccurredAt: p.now(), EntryType: entry,
		Actor: evidence.JobActor(purgeJob), Payload: facts,
	})
	return err
}
