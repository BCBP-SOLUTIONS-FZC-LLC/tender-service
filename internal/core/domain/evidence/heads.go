package evidence

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"

	"github.com/google/uuid"
)

// HeadsHash is the hash of a tenant checkpoint (LLD §3.9): SHA-256 over one line per chain head,
// "chain_key:last_seq:last_hash" and a newline, added in chain_key order.
type HeadsHash struct {
	h     hash.Hash
	count int
}

func NewHeadsHash() *HeadsHash { return &HeadsHash{h: sha256.New()} }

func (h *HeadsHash) Add(chainKey uuid.UUID, lastSeq int64, lastHash string) {
	_, _ = fmt.Fprintf(h.h, "%s:%d:%s\n", chainKey, lastSeq, lastHash)
	h.count++
}

// Count is the number of heads hashed.
func (h *HeadsHash) Count() int { return h.count }

// Digest is the raw hash, the message imprint of the timestamp token.
func (h *HeadsHash) Digest() []byte { return h.h.Sum(nil) }

// Sum is the hash in hex, as the checkpoint row stores it.
func (h *HeadsHash) Sum() string { return hex.EncodeToString(h.Digest()) }
