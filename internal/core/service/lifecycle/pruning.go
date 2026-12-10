package lifecycle

import (
	"context"
	"fmt"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// PruneStep deletes up to limit rows of one table and returns how many it deleted.
type PruneStep struct {
	Name string
	Run  func(ctx context.Context, limit int) (int64, error)
	// InTx runs the step in its own transaction per batch; the library prunes of the outbox and inbox
	// open their own.
	InTx bool
}

// Pruning is the pruning job (§15.2): each step deletes in batches until a batch comes back short.
type Pruning struct {
	tx    port.Transactor
	steps []PruneStep
	batch int
}

func NewPruning(tx port.Transactor, batch int, steps ...PruneStep) *Pruning {
	return &Pruning{tx: tx, steps: steps, batch: batch}
}

func (p *Pruning) RunOnce(ctx context.Context) (int, error) {
	total := 0
	for _, s := range p.steps {
		for {
			n, err := p.run(ctx, s)
			total += int(n)
			if err != nil {
				return total, fmt.Errorf("prune %s: %w", s.Name, err)
			}
			if n < int64(p.batch) {
				break
			}
		}
	}
	return total, nil
}

func (p *Pruning) run(ctx context.Context, s PruneStep) (int64, error) {
	if !s.InTx {
		return s.Run(ctx, p.batch)
	}
	var n int64
	err := p.tx.RunInTx(ctx, func(ctx context.Context) error {
		var err error
		n, err = s.Run(ctx, p.batch)
		return err
	})
	return n, err
}
