package platformsealing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/seal"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

func TestRecordGivesBackTheWholeSealTheLibraryMade(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	got, err := f.set.Records.Record(ctx, f.tenant, map[string]any{"b": "x", "a": 1, "html": "<a&b>"})
	require.NoError(t, err)
	assert.Equal(t, `{"a":1,"b":"x","html":"<a&b>"}`, string(got.Canonical), "RFC 8785 serialisation, with no HTML escaping")
	sum := sha256.Sum256(got.Canonical)
	assert.Equal(t, hex.EncodeToString(sum[:]), got.Hash)
	assert.Equal(t, 1, got.Version, "the seal format version")
	assert.Equal(t, 1, got.KeyVersion)
	assert.Equal(t, "platform", got.TSAProfile, "the timestamp authority profile that issued the token")
	assert.NotEmpty(t, got.Signature)
	assert.NotEmpty(t, got.Token)
	assert.Zero(t, got.SealedAt.Nanosecond()%int(time.Microsecond), "cut to the microseconds the database keeps")
	assert.Equal(t, time.UTC, got.SealedAt.Location())

	verifier, err := seal.NewVerifier(f.set.transit, seal.VerifyOptions{TSA: f.settings.TSATrust})
	require.NoError(t, err)
	require.NoError(t, verifier.Verify(ctx, f.tenant, seal.Seal{
		Version: got.Version, Canonical: got.Canonical, Hash: got.Hash, Signature: got.Signature, KeyVersion: got.KeyVersion,
		Token: got.Token, TSAProfile: seal.TSAProfile(got.TSAProfile), SealedAt: got.SealedAt,
	}), "the stored seal verifies as the library's own")
}

func TestRecordAnswersEachFailureWithItsCodeAndGivesNoSeal(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	f.transit.SetFaults(sealtest.TransitFaults{HTTPStatus: 503})
	got, err := f.set.Records.Record(ctx, f.tenant, map[string]any{})
	assertCode(t, err, errcode.SealingUnavailable)
	assert.Zero(t, got.Hash, "no partial seal")
	assert.Zero(t, f.tsa.Requests(), "no timestamp after a failed signature")
	f.transit.SetFaults(sealtest.TransitFaults{})

	f.tsa.SetFaults(sealtest.TSAFaults{HTTPStatus: 503})
	_, err = f.set.Records.Record(ctx, f.tenant, map[string]any{})
	assertCode(t, err, errcode.TimestampUnavailable)
	f.tsa.SetFaults(sealtest.TSAFaults{})

	_, err = f.set.Records.Record(ctx, f.tenant, func() {})
	assertCode(t, err, errcode.InternalError)
	_, err = f.set.Records.Record(ctx, f.tenant, map[string]any{"id": int64(1) << 60})
	assertCode(t, err, errcode.InternalError)
}
