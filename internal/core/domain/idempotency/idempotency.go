// Package idempotency decides what a request carrying an Idempotency-Key does
// when its key already exists (LLD §10.3).
package idempotency

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/google/uuid"
)

const TTL = 24 * time.Hour

// Each part is length-prefixed so no two requests share a preimage (LLD §10.3 rule 2).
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

type Result struct {
	Status int
	Type   string
	ID     uuid.UUID
	// ArtifactID is the artifact the request rendered, kept so a replay answers with it (LLD §10.3 rule 4).
	ArtifactID uuid.UUID
	// UserID is the person the request names in its answer, kept so a replay answers with it: the previous holder of an
	// assignee override (LLD §10.3 rule 8).
	UserID uuid.UUID
	// Count is a number the answer carries that a later read cannot give again: the versions a reopening restored.
	Count int
}

type Record struct {
	Fingerprint string
	Result      *Result
	LeaseUntil  *time.Time
	// Pending is the ciphertext of the request a repair needs, set at the claim of a call-then-commit request.
	Pending string
	// ActsOnType and ActsOnID name the row an unfinished call-then-commit request acts on, set at its claim.
	ActsOnType string
	ActsOnID   uuid.UUID
}

type Outcome int

const (
	Proceed Outcome = iota
	Replay
	InFlight
	Reused
	TakeOver
)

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
