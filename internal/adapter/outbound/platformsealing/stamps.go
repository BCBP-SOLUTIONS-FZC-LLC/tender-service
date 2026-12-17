package platformsealing

import (
	"context"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/tsa"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var (
	_ port.Timestamps = (*Stamps)(nil)
	_ port.Anchors    = (*Stamps)(nil)
)

// Stamps is the timestamp service, reached through the library's client.
type Stamps struct{ c *tsa.Client }

func NewStamps(c *tsa.Client) *Stamps { return &Stamps{c: c} }

// Stamp obtains a timestamp token over the SHA-256 of the signature value and returns the token and its time.
func (s *Stamps) Stamp(ctx context.Context, signature []byte) ([]byte, time.Time, error) {
	token, at, err := s.c.Stamp(ctx, signature)
	return token, at, mapError(err)
}

// Anchor obtains a timestamp token whose message imprint is the digest itself, as a tenant checkpoint's anchor needs
// (LLD §3.9).
func (s *Stamps) Anchor(ctx context.Context, digest []byte) (port.Anchor, error) {
	a, err := s.c.Anchor(ctx, digest)
	if err != nil {
		return port.Anchor{}, mapError(err)
	}
	return port.Anchor{Token: a.Token, Serial: a.Serial, At: a.At}, nil
}
