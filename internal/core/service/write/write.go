// Package write runs the standard write transaction of LLD §7.1.0 with its
// Idempotency-Key (§10.3).
package write

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

type Key struct {
	Value       string
	Fingerprint string
}

type Runner struct {
	tx   port.Transactor
	keys port.IdempotencyStore
	now  func() time.Time
}

func NewRunner(tx port.Transactor, keys port.IdempotencyStore) *Runner {
	return &Runner{tx: tx, keys: keys, now: time.Now}
}

func (r *Runner) Local(ctx context.Context, tenantID uuid.UUID, key *Key, fn func(ctx context.Context) (idempotency.Result, error)) (res idempotency.Result, replayed bool, err error) {
	err = r.tx.RunInTx(ctx, func(ctx context.Context) error {
		replayed = false
		if key != nil {
			rec, err := r.keys.Claim(ctx, tenantID, key.Value, key.Fingerprint, nil)
			if err != nil {
				return err
			}
			if rec != nil {
				out, err := decide(*rec, key.Fingerprint, r.now())
				if err != nil {
					return err
				}
				res, replayed = out, true
				return nil
			}
		}
		out, err := fn(ctx)
		if err != nil {
			return err
		}
		res = out
		if key != nil {
			return r.keys.Complete(ctx, tenantID, key.Value, out)
		}
		return nil
	})
	return res, replayed, err
}

func decide(rec idempotency.Record, fingerprint string, now time.Time) (idempotency.Result, error) {
	switch idempotency.Decide(rec, fingerprint, now) {
	case idempotency.Replay:
		return *rec.Result, nil
	case idempotency.Reused:
		return idempotency.Result{}, errcode.New(errcode.IdempotencyKeyReused, "")
	case idempotency.Proceed, idempotency.InFlight, idempotency.TakeOver:
		return idempotency.Result{}, errcode.New(errcode.IdempotencyKeyInFlight, "")
	}
	return idempotency.Result{}, errcode.New(errcode.IdempotencyKeyInFlight, "")
}
