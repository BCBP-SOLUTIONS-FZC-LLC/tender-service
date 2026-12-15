package platformsealing

import (
	"context"
	"crypto"
	"crypto/x509"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/transit"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

var _ port.SigningKeys = (*Keys)(nil)

// Keys is the sealing key of a tenant in the key service, read and used through the library's transit client.
type Keys struct{ t *transit.Client }

func NewKeys(t *transit.Client) *Keys { return &Keys{t: t} }

func (k *Keys) Sign(ctx context.Context, tenantID uuid.UUID, keyVersion int, digest []byte) ([]byte, int, error) {
	sig, version, err := k.t.Sign(ctx, tenantID, keyVersion, digest)
	return sig, version, mapError(err)
}

func (k *Keys) LatestVersion(ctx context.Context, tenantID uuid.UUID) (int, error) {
	version, err := k.t.LatestVersion(ctx, tenantID)
	return version, mapError(err)
}

func (k *Keys) PublicKey(ctx context.Context, tenantID uuid.UUID, keyVersion int) (crypto.PublicKey, error) {
	key, err := k.t.PublicKey(ctx, tenantID, keyVersion)
	return key, mapError(err)
}

func (k *Keys) Chain(ctx context.Context, tenantID uuid.UUID, keyVersion int) ([]*x509.Certificate, error) {
	chain, err := k.t.Chain(ctx, tenantID, keyVersion)
	return chain, mapError(err)
}
