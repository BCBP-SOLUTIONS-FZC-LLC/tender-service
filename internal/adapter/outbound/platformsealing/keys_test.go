package platformsealing

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

func TestKeysSignReadAndChainThroughTheKeyService(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	digest := sha256.Sum256([]byte("canonical record"))

	latest, err := f.set.Keys.LatestVersion(ctx, f.tenant)
	require.NoError(t, err)
	assert.Equal(t, 1, latest)

	sig, version, err := f.set.Keys.Sign(ctx, f.tenant, 0, digest[:])
	require.NoError(t, err)
	assert.Equal(t, 1, version, "a key version of 0 signs with the current one and answers the version that signed")

	pub, err := f.set.Keys.PublicKey(ctx, f.tenant, version)
	require.NoError(t, err)
	assert.True(t, ecdsa.VerifyASN1(pub.(*ecdsa.PublicKey), digest[:], sig), "the signature verifies under the version's public key")

	chain, err := f.set.Keys.Chain(ctx, f.tenant, version)
	require.NoError(t, err)
	require.NotEmpty(t, chain)
	assert.Equal(t, pub, chain[0].PublicKey, "the chain is leaf first and certifies the key")
}

func TestKeysAnswerAnOutageOfTheKeyServiceAsSealingUnavailable(t *testing.T) {
	f := newFixture(t)
	f.transit.SetFaults(sealtest.TransitFaults{HTTPStatus: 503})
	ctx := context.Background()
	digest := sha256.Sum256([]byte("x"))

	_, _, err := f.set.Keys.Sign(ctx, f.tenant, 0, digest[:])
	assertCode(t, err, errcode.SealingUnavailable)
	_, err = f.set.Keys.LatestVersion(ctx, f.tenant)
	assertCode(t, err, errcode.SealingUnavailable)
	_, err = f.set.Keys.PublicKey(ctx, f.tenant, 1)
	assertCode(t, err, errcode.SealingUnavailable)
	_, err = f.set.Keys.Chain(ctx, f.tenant, 1)
	assertCode(t, err, errcode.SealingUnavailable)
}

func assertCode(t *testing.T, err error, want errcode.Code) {
	t.Helper()
	require.Error(t, err)
	e, ok := errcode.As(err)
	require.True(t, ok, "the error carries a code: %v", err)
	assert.Equal(t, want, e.Code)
}
