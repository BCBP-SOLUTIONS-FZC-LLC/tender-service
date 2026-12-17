package platformsealing

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

func TestStampsReturnATokenAndAnAnchorWithItsSerial(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	token, at, err := f.set.Stamps.Stamp(ctx, []byte("signature"))
	require.NoError(t, err)
	assert.NotEmpty(t, token)
	assert.False(t, at.IsZero())

	digest := sha256.Sum256([]byte("heads"))
	anchor, err := f.set.Stamps.Anchor(ctx, digest[:])
	require.NoError(t, err)
	assert.NotEmpty(t, anchor.Token)
	assert.NotEmpty(t, anchor.Serial, "the token's serial number")
	assert.False(t, anchor.At.IsZero())
}

func TestStampsAnswerARefusalOrAnOutageAsTimestampUnavailable(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	digest := sha256.Sum256([]byte("heads"))

	for name, faults := range map[string]sealtest.TSAFaults{
		"an outage":                    {HTTPStatus: 503},
		"a refused request":            {RejectStatus: true},
		"a reply with another nonce":   {WrongNonce: true},
		"a reply under another policy": {WrongPolicy: "1.2.3.4"},
	} {
		t.Run(name, func(t *testing.T) {
			f.tsa.SetFaults(faults)
			_, _, err := f.set.Stamps.Stamp(ctx, []byte("signature"))
			assertCode(t, err, errcode.TimestampUnavailable)
			_, err = f.set.Stamps.Anchor(ctx, digest[:])
			assertCode(t, err, errcode.TimestampUnavailable)
		})
	}
}

func TestAnchorRefusesADigestThatIsNotASHA256Value(t *testing.T) {
	f := newFixture(t)
	_, err := f.set.Stamps.Anchor(context.Background(), []byte("short"))
	assertCode(t, err, errcode.InternalError)
	assert.Zero(t, f.tsa.Requests(), "the digest is refused before any request goes out")
}
