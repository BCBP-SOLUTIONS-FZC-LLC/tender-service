package evidence

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type Result string

const (
	ResultIntact Result = "intact"
	ResultBroken Result = "broken"
)

// Stored is an evidence row as the log holds it, the input of verification.
type Stored struct {
	OccurredAt time.Time
	Seq        int64
	EntryType  string
	Actor      Actor
	Payload    json.RawMessage
	CausedBy   *uuid.UUID
	PrevHash   string
	Hash       string
}

// Verdict is the outcome of one chain verification. FirstBadSeq is set when the chain is broken.
type Verdict struct {
	Result      Result
	FirstBadSeq int64
}

// Verifier recomputes a chain in sequence order (LLD §3.9). The chain head is read before the entries, so an
// entry that follows the head is an append made after the read. The head is valid when the entry at its sequence
// carries its hash.
type Verifier struct {
	tenant, chain uuid.UUID
	head          Head
	next          int64
	prev          string
	bad           int64
}

func NewVerifier(tenant, chain uuid.UUID, head Head) *Verifier {
	return &Verifier{tenant: tenant, chain: chain, head: head, next: 1, prev: ZeroHash}
}

// LastSeq is the sequence of the last entry accepted, which is where the next page starts.
func (v *Verifier) LastSeq() int64 { return v.next - 1 }

// Add checks the next entry and reports whether the chain is still intact.
func (v *Verifier) Add(e Stored) bool {
	if v.bad != 0 {
		return false
	}
	switch {
	case e.Seq != v.next:
		v.bad = v.next
	case e.PrevHash != v.prev:
		v.bad = e.Seq
	case !v.hashes(e):
		v.bad = e.Seq
	case e.Seq == v.head.LastSeq && e.Hash != v.head.LastHash:
		v.bad = e.Seq
	}
	if v.bad != 0 {
		return false
	}
	v.prev = e.Hash
	v.next++
	return true
}

func (v *Verifier) hashes(e Stored) bool {
	dec := json.NewDecoder(bytes.NewReader(e.Payload))
	dec.UseNumber()
	var payload map[string]any
	if dec.Decode(&payload) != nil {
		return false
	}
	h, err := Entry{Draft: Draft{
		TenantID: v.tenant, ChainKey: v.chain, OccurredAt: e.OccurredAt, EntryType: e.EntryType, Actor: e.Actor,
		Payload: payload, CausedBy: e.CausedBy,
	}, Seq: e.Seq, PrevHash: e.PrevHash}.ComputeHash()
	return err == nil && h == e.Hash
}

// Done gives the verdict once every entry is added.
func (v *Verifier) Done() Verdict {
	bad := v.bad
	switch {
	case bad != 0:
	case v.LastSeq() < v.head.LastSeq:
		bad = v.LastSeq() + 1
	case v.head.LastSeq == 0 && v.head.LastHash != ZeroHash:
		bad = 1
	}
	if bad == 0 {
		return Verdict{Result: ResultIntact}
	}
	return Verdict{Result: ResultBroken, FirstBadSeq: bad}
}
