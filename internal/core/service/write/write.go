// Package write runs the standard write transaction of LLD §7.1.0 with its
// Idempotency-Key (§10.3).
package write

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

const releaseTimeout = 2 * time.Second

type Key struct {
	Value       string
	Fingerprint string
}

type Runner struct {
	tx      port.Transactor
	keys    port.IdempotencyStore
	metrics port.Metrics
	now     func() time.Time
	wait    Waiter
}

func NewRunner(tx port.Transactor, keys port.IdempotencyStore) *Runner {
	return &Runner{tx: tx, keys: keys, metrics: port.NopMetrics{}, now: time.Now, wait: Sleep}
}

func (r *Runner) WithMetrics(m port.Metrics) *Runner {
	r.metrics = m
	return r
}

// observe counts the outcome of a keyed write (§13.4 idempotency_outcomes_total).
func (r *Runner) observe(replayed, takeover bool, err error) {
	result := "new"
	if e, ok := errcode.As(err); ok && e.Code == errcode.IdempotencyKeyReused {
		result = "reused"
	} else if ok && e.Code == errcode.IdempotencyKeyInFlight {
		result = "in_flight"
	} else if err != nil {
		return
	}
	switch {
	case result != "new":
	case replayed:
		result = "replay"
	case takeover:
		result = "takeover"
	}
	r.metrics.IdempotencyOutcome(result)
}

func (r *Runner) Local(ctx context.Context, tenantID uuid.UUID, key *Key, fn func(ctx context.Context) (idempotency.Result, error)) (res idempotency.Result, replayed bool, err error) {
	if key != nil {
		defer func() { r.observe(replayed, false, err) }()
	}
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

// Replay answers a completed key before a request's checks run, so a repeat replays its first answer whatever
// state the checks would now see (§10.3 rule 4). A key used with another body answers IDEMPOTENCY_KEY_REUSED;
// a missing or unfinished key reports false.
func (r *Runner) Replay(ctx context.Context, tenantID uuid.UUID, key *Key) (idempotency.Result, bool, error) {
	if key == nil {
		return idempotency.Result{}, false, nil
	}
	var rec *idempotency.Record
	err := r.tx.RunInTx(ctx, func(ctx context.Context) error {
		var err error
		rec, err = r.keys.Lookup(ctx, tenantID, key.Value)
		return err
	})
	switch {
	case err != nil || rec == nil:
		return idempotency.Result{}, false, err
	case idempotency.Decide(*rec, key.Fingerprint, r.now()) == idempotency.Reused:
		reused := errcode.New(errcode.IdempotencyKeyReused, "")
		r.observe(false, false, reused)
		return idempotency.Result{}, false, reused
	case rec.Result == nil:
		return idempotency.Result{}, false, nil
	}
	r.observe(true, false, nil)
	return *rec.Result, true, nil
}

// LapsedActsOn answers the id a call-then-commit request of kind named at its claim, when the key's row holds that
// request with the same body and its lease has passed with no result, so a retry can take it over (§10.3 rule 7).
func (r *Runner) LapsedActsOn(ctx context.Context, tenantID uuid.UUID, key *Key, kind string) (uuid.UUID, bool, error) {
	rec, err := r.lapsed(ctx, tenantID, key)
	if err != nil || rec == nil || rec.ActsOnType != kind || rec.ActsOnID == uuid.Nil {
		return uuid.Nil, false, err
	}
	return rec.ActsOnID, true, nil
}

// Lapsed reports whether a retry of the key would take its row over, so an earlier attempt of the same request may
// have reached the peer (§10.3 rule 7).
func (r *Runner) Lapsed(ctx context.Context, tenantID uuid.UUID, key *Key) (bool, error) {
	rec, err := r.lapsed(ctx, tenantID, key)
	return rec != nil, err
}

// lapsed reads the key's row when a retry would take it over, else nil.
func (r *Runner) lapsed(ctx context.Context, tenantID uuid.UUID, key *Key) (*idempotency.Record, error) {
	if key == nil {
		return nil, nil
	}
	var rec *idempotency.Record
	err := r.tx.RunInTx(ctx, func(ctx context.Context) error {
		var err error
		rec, err = r.keys.Lookup(ctx, tenantID, key.Value)
		return err
	})
	if err != nil || rec == nil || idempotency.Decide(*rec, key.Fingerprint, r.now()) != idempotency.TakeOver {
		return nil, err
	}
	return rec, nil
}

// Remote is the call-then-commit write (§10.3 rules 5 to 7). The key row is
// claimed with a lease in its own transaction, together with claimed when the
// key is new; the peer call runs outside any transaction; effect writes the
// result and completes the row. A row whose lease passed is taken over and the
// call runs again with repeat set, so the peer call must tolerate a repeat.
type Remote struct {
	Lease time.Duration
	// Pending names what the request acts on, so a stale-lease sweep can find it after a crash (§8.6). The claim
	// transaction records it for a new key.
	Pending *Pending
	Claimed func(ctx context.Context) error
	Call    func(ctx context.Context, repeat bool) error
	Effect  func(ctx context.Context) (idempotency.Result, error)
	// Serializable runs the effect at serializable isolation, retried on a serialization failure.
	Serializable bool
	// Release, when it holds for the effect's error, deletes the key so a retry with it runs again.
	Release func(error) bool
	// ReleaseCall is Release for the call's error. It applies to a first attempt only, because after a takeover the
	// earlier attempt's call may have taken effect.
	ReleaseCall func(error) bool
}

// Refused reports a refusal the effect transaction answered. The transaction rolled back, so the answer is final and the
// key is released for a retry (LLD §10.3). A code of 500 and above, an unclear commit and a joined error keep the key,
// because the effect may have committed.
func Refused(err error) bool {
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		return false
	}
	e, ok := errcode.As(err)
	return ok && e.Code.Status() < http.StatusInternalServerError
}

// Pending is the result type and the row id a call-then-commit request records at its claim.
type Pending struct {
	Type string
	ID   uuid.UUID
	// Protected is the request a repair needs, encrypted before the claim transaction because encryption calls a peer.
	Protected string
}

// Release deletes a key that has no result, in a transaction of its tenant, so a retry with it runs from the start. A
// repair that found the peer showing no effect calls it (§8.6 rule 2).
func (r *Runner) Release(ctx context.Context, tenantID uuid.UUID, key string) error {
	return r.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error { return r.keys.Release(ctx, tenantID, key) })
}

// Pending reads a stale row with the request its claim stored, or nil when the row is gone.
func (r *Runner) Pending(ctx context.Context, tenantID uuid.UUID, key string) (*idempotency.Record, error) {
	var rec *idempotency.Record
	err := r.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		var err error
		rec, err = r.keys.Lookup(ctx, tenantID, key)
		return err
	})
	return rec, err
}

// Repair runs a stale row's effect and completes the row in one transaction, after locking the row. An effect that
// answers no result deletes the row instead, so a retry runs from the start. It answers false when another writer
// completed the row or deleted it first (§8.6 rule 3).
func (r *Runner) Repair(ctx context.Context, tenantID uuid.UUID, key, fingerprint string,
	effect func(ctx context.Context) (*idempotency.Result, error),
) (bool, error) {
	done := true
	err := r.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		locked, err := r.keys.Claim(ctx, tenantID, key, fingerprint, nil)
		if err != nil {
			return err
		}
		switch {
		case locked == nil:
			return errRowGone
		case locked.Result != nil:
			done = false
			return nil
		}
		res, err := effect(ctx)
		if err != nil {
			return err
		}
		if res == nil {
			return r.keys.Release(ctx, tenantID, key)
		}
		return r.keys.Complete(ctx, tenantID, key, *res)
	})
	if errors.Is(err, errRowGone) {
		return false, nil
	}
	return done && err == nil, err
}

// Finish runs the effect of a call-then-commit request whose call succeeded and whose transaction failed, and completes
// the key's row with its result, in one transaction after locking the row (§7.3.26 item 8). The effect gets the result
// of a row another writer already completed, which it must not apply again, and the row then keeps that result. A key
// that names another request's body, or that no longer exists, is not completed.
func (r *Runner) Finish(ctx context.Context, tenantID uuid.UUID, key Key,
	effect func(ctx context.Context, done *idempotency.Result) (idempotency.Result, error),
) error {
	return r.tx.RunInTenantTx(ctx, tenantID, func(ctx context.Context) error {
		rec, err := r.keys.Claim(ctx, tenantID, key.Value, key.Fingerprint, nil)
		if err != nil {
			return err
		}
		var done *idempotency.Result
		if rec != nil && rec.Fingerprint == key.Fingerprint {
			done = rec.Result
		}
		res, err := effect(ctx, done)
		if err != nil || done != nil || (rec != nil && rec.Fingerprint != key.Fingerprint) {
			return err
		}
		return r.keys.Complete(ctx, tenantID, key.Value, res)
	})
}

// errRowGone rolls back the insert a claim of a deleted row made.
var errRowGone = errors.New("the idempotency row is gone")

func (r *Runner) Remote(ctx context.Context, tenantID uuid.UUID, key *Key, op Remote) (res idempotency.Result, replayed bool, err error) {
	repeat := false
	defer func() { r.observe(replayed, repeat, err) }()
	err = r.tx.RunInTx(ctx, func(ctx context.Context) error {
		replayed, repeat = false, false
		lease := r.now().Add(op.Lease)
		rec, err := r.keys.Claim(ctx, tenantID, key.Value, key.Fingerprint, &lease)
		if err != nil {
			return err
		}
		if rec == nil {
			if op.Pending != nil {
				if err := r.keys.SetPending(ctx, tenantID, key.Value, op.Pending.Type, op.Pending.ID); err != nil {
					return err
				}
				if op.Pending.Protected != "" {
					if err := r.keys.SetPendingRequest(ctx, tenantID, key.Value, op.Pending.Protected); err != nil {
						return err
					}
				}
			}
			if op.Claimed != nil {
				return op.Claimed(ctx)
			}
			return nil
		}
		switch idempotency.Decide(*rec, key.Fingerprint, r.now()) {
		case idempotency.Replay:
			res, replayed = *rec.Result, true
			return nil
		case idempotency.TakeOver:
			repeat = true
			return r.keys.TakeOver(ctx, tenantID, key.Value, lease)
		case idempotency.Reused:
			return errcode.New(errcode.IdempotencyKeyReused, "")
		case idempotency.Proceed, idempotency.InFlight:
		}
		return errcode.New(errcode.IdempotencyKeyInFlight, "")
	})
	if err != nil || replayed {
		return res, replayed, err
	}
	if err := op.Call(ctx, repeat); err != nil {
		if !repeat && op.ReleaseCall != nil && op.ReleaseCall(err) {
			return res, false, r.releaseRefused(ctx, tenantID, key.Value, err)
		}
		return res, false, err
	}
	run := r.tx.RunInTx
	if op.Serializable {
		run = r.tx.RunSerializable
	}
	err = run(ctx, func(ctx context.Context) error {
		replayed = false
		// A request that outlived its lease may find the row completed by the one that took it over.
		lease := r.now().Add(op.Lease)
		rec, err := r.keys.Claim(ctx, tenantID, key.Value, key.Fingerprint, &lease)
		if err != nil {
			return err
		}
		if rec != nil && rec.Result != nil {
			res, replayed = *rec.Result, true
			return nil
		}
		out, err := op.Effect(ctx)
		if err != nil {
			return err
		}
		res = out
		return r.keys.Complete(ctx, tenantID, key.Value, out)
	})
	if err != nil && op.Release != nil && op.Release(err) {
		return res, false, r.releaseRefused(ctx, tenantID, key.Value, err)
	}
	return res, replayed, err
}

// releaseRefused deletes the key of a refused request and answers the refusal. The caller may have gone, and a repeat
// should not wait out the lease.
func (r *Runner) releaseRefused(ctx context.Context, tenantID uuid.UUID, key string, refusal error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	if err := r.tx.RunInTx(ctx, func(ctx context.Context) error { return r.keys.Release(ctx, tenantID, key) }); err != nil {
		return errors.Join(refusal, err)
	}
	return refusal
}
