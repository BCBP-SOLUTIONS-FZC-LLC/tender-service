package evidence

import (
	"context"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Partitions is the partition maintenance job (LLD §3.9, §15.2): it creates the evidence log's monthly partitions
// ahead of time and reports the rows that landed in the default partition instead.
type Partitions struct {
	store   port.EvidencePartitions
	metrics port.Metrics
	log     port.Logger
	ahead   int
}

func NewPartitions(store port.EvidencePartitions, m port.Metrics, log port.Logger, monthsAhead int) *Partitions {
	return &Partitions{store: store, metrics: m, log: log, ahead: monthsAhead}
}

// Run creates the absent partitions and returns how many it made.
func (p *Partitions) Run(ctx context.Context) (int, error) {
	made, err := p.store.Create(ctx, p.ahead)
	if err != nil {
		return 0, err
	}
	rows, err := p.store.DefaultRows(ctx)
	if err != nil {
		return made, err
	}
	p.metrics.EvidenceDefaultPartitionRows(int(rows))
	if rows > 0 {
		p.log.Error("rows sit in the default partition of the evidence log", map[string]any{"rows": rows})
	}
	return made, nil
}
