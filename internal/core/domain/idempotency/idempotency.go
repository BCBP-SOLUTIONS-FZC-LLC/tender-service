// Package idempotency decides what a request carrying an Idempotency-Key does
// when its key already exists (LLD §10.3).
package idempotency

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/google/uuid"
)

// TTL is how long a key is kept (§3.9).
const TTL = 24 * time.Hour

// Fingerprint is the SHA-256 of the method, the route template, the acting
// user and the body (§10.3 rule 2). Each part is length-prefixed, so no two
// different requests share a preimage.
func Fingerprint(method, route, user string, body []byte) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(method), []byte(route), []byte(user), body} {
		var n [8]byte
		for i, l := 0, uint64(len(part)); i < 8; i++ {
			n[7-i] = byte(l >> (8 * i))
		}
		h.Write(n[:])
		h.Write(part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Result is what a completed request produced, so a replay re-reads it.
type Result struct {
	Status int
	Type   string
	ID     uuid.UUID
}

// Record is a stored key.
type Record struct {
	Fingerprint string
	// Result is nil while the request is in flight.
	Result     *Result
	LeaseUntil *time.Time
}

// Outcome is what a request does with its key.
type Outcome int

// Outcomes of a claim.
const (
	// Proceed runs the request: the key is new, or the request takes over an expired lease.
	Proceed Outcome = iota
	// Replay answers the stored result (§10.3 rule 8).
	Replay
	// InFlight answers 409 IDEMPOTENCY_KEY_IN_FLIGHT (§10.3 rule 6).
	InFlight
	// Reused answers 422 IDEMPOTENCY_KEY_REUSED (§10.3 rule 3).
	Reused
	// TakeOver runs the request again after its lease passed (§10.3 rule 7).
	TakeOver
)

// Decide returns the outcome for a request whose key already exists as rec.
// A local-write row with no lease and no result is never seen: it is inserted
// in the effect transaction, so a duplicate only reads it after the commit.
func Decide(rec Record, fingerprint string, now time.Time) Outcome {
	switch {
	case rec.Fingerprint != fingerprint:
		return Reused
	case rec.Result != nil:
		return Replay
	case rec.LeaseUntil != nil && now.Before(*rec.LeaseUntil):
		return InFlight
	default:
		return TakeOver
	}
}
