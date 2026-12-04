package write

import (
	"context"
	"errors"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Sweep is the stale-lease sweep of the approval reconciler: it claims the call-then-commit rows whose lease passed with
// no response and hands each to the repair of its result type (LLD §8.6 rule 1).
type Sweep struct {
	claims  port.StaleClaimer
	repairs map[string]port.StaleRepair
}

func NewSweep(claims port.StaleClaimer) *Sweep {
	return &Sweep{claims: claims, repairs: map[string]port.StaleRepair{}}
}

// Repair registers the repair of the result types.
func (s *Sweep) Repair(r port.StaleRepair, resultTypes ...string) *Sweep {
	for _, t := range resultTypes {
		s.repairs[t] = r
	}
	return s
}

// SweepResult counts the rows of a run by what became of them.
type SweepResult struct {
	Repaired, Released, Left, Unhandled int
}

// Run repairs up to limit rows, each held for the lease. A row that fails keeps the run's error and leaves the others
// to be processed; the failed row is claimed again when its lease passes (§15.1 rule 5).
func (s *Sweep) Run(ctx context.Context, limit int, lease time.Duration) (SweepResult, error) {
	rows, err := s.claims.ClaimStale(ctx, lease, limit)
	if err != nil {
		return SweepResult{}, err
	}
	var res SweepResult
	var failed error
	for _, row := range rows {
		repair, ok := s.repairs[row.ResultType]
		if !ok {
			res.Unhandled++
			continue
		}
		out, err := repair.RepairStale(ctx, row)
		failed = errors.Join(failed, err)
		switch out {
		case port.StaleRepaired:
			res.Repaired++
		case port.StaleReleased:
			res.Released++
		case port.StaleLeft:
			res.Left++
		}
	}
	return res, failed
}
