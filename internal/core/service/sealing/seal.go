package sealing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

// Sealer signs and timestamps the canonical record of a decision or a Submission record (§7.4.1 steps 1 to 4).
type Sealer struct {
	keys   port.SigningKeys
	stamps port.Timestamps
	now    func() time.Time
}

// micro is t in UTC at the precision the database keeps, so that a time a seal covers equals the time read back from its row.
func micro(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

func NewSealer(keys port.SigningKeys, stamps port.Timestamps) *Sealer {
	return &Sealer{keys: keys, stamps: stamps, now: time.Now}
}

// Record serialises v canonically, signs its SHA-256 with the tenant's sealing key and timestamps the signature.
func (s *Sealer) Record(ctx context.Context, tenantID uuid.UUID, v any) (sealing.Seal, error) {
	canonical, err := sealing.Canonical(v)
	if err != nil {
		return sealing.Seal{}, err
	}
	digest := sha256.Sum256(canonical)
	at := s.now()
	sig, version, err := s.keys.Sign(ctx, tenantID, 0, digest[:])
	if err != nil {
		return sealing.Seal{}, err
	}
	token, _, err := s.stamps.Stamp(ctx, sig)
	if err != nil {
		return sealing.Seal{}, err
	}
	return sealing.Seal{Version: 1, Canonical: canonical, Hash: hex.EncodeToString(digest[:]), Signature: sig, KeyVersion: version, Token: token,
		TSAProfile: "platform", SealedAt: at}, nil
}
