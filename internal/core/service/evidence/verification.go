// Package evidence holds the integrity jobs of the evidence log (LLD §3.9, §15.2): chain verification, tenant
// checkpoints and partition maintenance.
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

// entriesPage is the entries one chain read returns (§15.2).
const entriesPage = 10000

// Verification recomputes chains and records one integrity_check row per chain and run (§3.9). The daily run takes
// the chains changed since a time, the full run takes every chain; both share the walk.
type Verification struct {
	tx      port.Transactor
	claims  port.IntegrityClaims
	store   port.IntegrityStore
	metrics port.Metrics
	log     port.Logger
	batch   int
	page    int
}

func NewVerification(tx port.Transactor, claims port.IntegrityClaims, store port.IntegrityStore, m port.Metrics, log port.Logger, batch int) *Verification {
	return &Verification{tx: tx, claims: claims, store: store, metrics: m, log: log, batch: batch, page: entriesPage}
}

// Report counts what one run verified.
type Report struct {
	Chains int
	Broken int
}

// Daily verifies the chains whose head changed at or after since (`claim_changed_chains`).
func (v *Verification) Daily(ctx context.Context, since time.Time) (Report, error) {
	return v.run(ctx, "daily", true, func(ctx context.Context, after *port.ChainRef) ([]port.ChainRef, error) {
		return v.claims.ClaimChangedChains(ctx, since, after, v.batch)
	})
}

// Full verifies every chain (`claim_all_chains`).
func (v *Verification) Full(ctx context.Context) (Report, error) {
	return v.run(ctx, "full", true, func(ctx context.Context, after *port.ChainRef) ([]port.ChainRef, error) {
		return v.claims.ClaimAllChains(ctx, after, v.batch)
	})
}

// Tenant verifies every chain of one tenant through the claim of every chain, starting after the tenant's first possible
// chain and stopping where the next tenant begins (§20.6). It sets no gauge: the gauge belongs to the daily and full
// runs.
func (v *Verification) Tenant(ctx context.Context, tenantID uuid.UUID) (Report, error) {
	return v.run(ctx, "tenant", false, func(ctx context.Context, after *port.ChainRef) ([]port.ChainRef, error) {
		if after == nil {
			after = &port.ChainRef{TenantID: tenantID}
		}
		chains, err := v.claims.ClaimAllChains(ctx, after, v.batch)
		own := 0
		for own < len(chains) && chains[own].TenantID == tenantID {
			own++
		}
		return chains[:own], err
	})
}

// run verifies each claimed chain. A chain it cannot read or record does not stop the others, and the run fails so
// its last-success time goes stale. A run that found breaks sets the gauge even when it failed; one that found none
// sets it only when it finished, so a failed run never pushes a zero that hides an earlier break.
func (v *Verification) run(ctx context.Context, run string, gauge bool, claim func(context.Context, *port.ChainRef) ([]port.ChainRef, error)) (Report, error) {
	var report Report
	var failures []error
	var after *port.ChainRef
	for {
		chains, err := claim(ctx, after)
		if err != nil {
			failures = append(failures, err)
			break
		}
		for _, ref := range chains {
			broken, recorded, err := v.verifyChain(ctx, ref)
			if err != nil {
				failures = append(failures, fmt.Errorf("verify chain %s: %w", ref.ChainKey, err))
				continue
			}
			if recorded {
				report.Chains++
			}
			if broken {
				report.Broken++
				v.log.Error("evidence chain is broken", map[string]any{"run": run, "tenant_id": ref.TenantID, "chain_key": ref.ChainKey})
			}
		}
		if len(chains) < v.batch {
			break
		}
		after = &chains[len(chains)-1]
	}
	if gauge && (len(failures) == 0 || report.Broken > 0) {
		v.metrics.ChainVerificationBroken(run, report.Broken)
	}
	return report, errors.Join(failures...)
}

// verifyChain reads the head, then the entries page by page, and records the verdict. A chain with no head was
// removed since the claim and writes no row.
func (v *Verification) verifyChain(ctx context.Context, ref port.ChainRef) (broken, recorded bool, err error) {
	started := time.Now()
	var head evidence.Head
	var found bool
	err = v.tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) (err error) {
		head, found, err = v.store.ChainHead(ctx, ref.TenantID, ref.ChainKey)
		return err
	})
	if err != nil || !found {
		return false, false, err
	}
	verifier := evidence.NewVerifier(ref.TenantID, ref.ChainKey, head)
	for {
		page, err := v.readPage(ctx, ref.TenantID, ref.ChainKey, verifier.LastSeq())
		if err != nil {
			return false, false, err
		}
		intact := true
		for _, e := range page {
			if intact = verifier.Add(e); !intact {
				break
			}
		}
		if !intact || len(page) < v.page {
			break
		}
	}
	verdict := verifier.Done()
	broken = verdict.Result == evidence.ResultBroken
	err = v.tx.RunInTenantTx(ctx, ref.TenantID, func(ctx context.Context) error {
		recorded = false
		// The pages were read after the head, each on its own, so a chain purged between them reads as broken.
		if broken {
			if _, found, err := v.store.ChainHead(ctx, ref.TenantID, ref.ChainKey); err != nil || !found {
				return err
			}
		}
		recorded = true
		return v.store.RecordVerification(ctx, port.Verification{ChainRef: ref, StartedAt: started, FinishedAt: time.Now(), Verdict: verdict})
	})
	if err != nil {
		return false, false, err
	}
	return broken && recorded, recorded, nil
}

func (v *Verification) readPage(ctx context.Context, tenantID, chainKey uuid.UUID, afterSeq int64) ([]evidence.Stored, error) {
	var page []evidence.Stored
	err := v.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) (err error) {
		page, err = v.store.ChainEntries(ctx, tenantID, chainKey, afterSeq, v.page)
		return err
	})
	return page, err
}
