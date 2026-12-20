package lifecycle

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

const (
	destructionReconcilerJob = "destruction_reconciler"
	reconcilerPage           = 100
)

// DestructionReconciler checks every destroyed key of the register and deletes it again when the key store holds it, as it
// does after a restore of the key store (§20.4 rule 6). It writes nothing to the database.
type DestructionReconciler struct {
	store   portlc.DestructionStore
	keys    portlc.KeyDestroyer
	metrics portlc.DepartureMetrics
	log     port.Logger
}

func NewDestructionReconciler(store portlc.DestructionStore, keys portlc.KeyDestroyer, metrics portlc.DepartureMetrics, log port.Logger) *DestructionReconciler {
	return &DestructionReconciler{store: store, keys: keys, metrics: metrics, log: log}
}

// Run answers the number of keys it found present and deleted. A row whose destruction has not completed belongs to the
// departure job and is skipped. A key that cannot be read or deleted fails the run after the other rows are checked.
func (r *DestructionReconciler) Run(ctx context.Context) (int, error) {
	var errs []error
	found := 0
	after := uuid.Nil
	for {
		page, err := r.store.KeyDestructions(ctx, after, reconcilerPage)
		if err != nil {
			return found, fmt.Errorf("destruction register: %w", err)
		}
		confirmed := make([]lifecycle.KeyDestruction, 0, len(page))
		names := map[uuid.UUID]lifecycle.KeyDestruction{}
		for _, row := range page {
			if row.DestroyedAt != nil {
				confirmed = append(confirmed, row)
				names[row.ID] = row
			}
		}
		if len(confirmed) > 0 {
			got, err := r.keys.Reapply(ctx, confirmed)
			for _, o := range got {
				row := names[o.RowID]
				if o.FoundPresent {
					r.metrics.DestroyedKeyFound()
					r.log.Error("destroyed tenant key found present", map[string]any{"cronjob": destructionReconcilerJob, "tenant_id": row.TenantID.String(), "key_name": row.KeyName, "key_purpose": row.Purpose})
					found++
				}
				if o.Err != nil {
					errs = append(errs, fmt.Errorf("key %s: %w", row.KeyName, o.Err))
				}
			}
			if err != nil && len(got) == 0 {
				errs = append(errs, err)
			}
		}
		if len(page) < reconcilerPage {
			return found, errors.Join(errs...)
		}
		after = page[len(page)-1].ID
	}
}
