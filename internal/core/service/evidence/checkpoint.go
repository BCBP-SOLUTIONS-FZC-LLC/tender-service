package evidence

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Checkpoints is the tenant checkpoint job (LLD §3.9, §15.2): the hash of a tenant's chain heads, anchored by an
// RFC 3161 token, and a row written only after the anchor succeeds.
type Checkpoints struct {
	tx      port.Transactor
	claims  port.IntegrityClaims
	store   port.IntegrityStore
	anchors port.Anchors
	metrics port.Metrics
	log     port.Logger
	batch   int
}

func NewCheckpoints(tx port.Transactor, claims port.IntegrityClaims, store port.IntegrityStore, anchors port.Anchors,
	m port.Metrics, log port.Logger, batch int,
) *Checkpoints {
	return &Checkpoints{tx: tx, claims: claims, store: store, anchors: anchors, metrics: m, log: log, batch: batch}
}

// Run checkpoints each tenant that has a chain, one tenant at a time, and returns how many it checkpointed. A tenant
// whose anchor or write fails does not stop the others, and the run fails so its last-success time goes stale.
func (c *Checkpoints) Run(ctx context.Context) (int, error) {
	var done int
	var failures []error
	var after *uuid.UUID
	for {
		tenants, err := c.claims.ClaimCheckpointTenants(ctx, after, c.batch)
		if err != nil {
			failures = append(failures, err)
			break
		}
		for _, tenantID := range tenants {
			ok, err := c.checkpoint(ctx, tenantID)
			switch {
			case err != nil:
				failures = append(failures, fmt.Errorf("checkpoint tenant %s: %w", tenantID, err))
				port.ItemResult(ctx, port.ItemRetry)
			case ok:
				done++
			default:
				port.ItemResult(ctx, port.ItemSkipped)
			}
		}
		if len(tenants) < c.batch {
			break
		}
		after = &tenants[len(tenants)-1]
	}
	return done, errors.Join(failures...)
}

// checkpoint reads the heads in one transaction, anchors their hash outside any transaction, and writes the row in
// another. A tenant with no chain left, removed by a departure since the claim, gets none.
func (c *Checkpoints) checkpoint(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	started := time.Now()
	var heads []port.ChainHead
	err := c.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) (err error) {
		heads, err = c.store.ChainHeads(ctx, tenantID)
		return err
	})
	if err != nil || len(heads) == 0 {
		return false, err
	}
	hash := evidence.NewHeadsHash()
	for _, h := range heads {
		hash.Add(h.ChainKey, h.LastSeq, h.LastHash)
	}
	anchor, err := c.anchors.Anchor(ctx, hash.Digest())
	if err != nil {
		c.metrics.CheckpointAnchor("error")
		return false, err
	}
	c.metrics.CheckpointAnchor("success")
	err = c.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		return c.store.RecordCheckpoint(ctx, port.Checkpoint{
			TenantID: tenantID, StartedAt: started, FinishedAt: time.Now(), HeadsHash: hash.Sum(), ChainCount: hash.Count(),
			AnchorRef: anchor.Serial, AnchorToken: anchor.Token,
		})
	})
	return err == nil, err
}
