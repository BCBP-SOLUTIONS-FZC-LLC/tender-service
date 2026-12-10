package evidence

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestHeadsHashFramesEveryHeadInOrder(t *testing.T) {
	a, b := uuid.MustParse("0190a000-0000-7000-8000-00000000000a"), uuid.MustParse("0190a000-0000-7000-8000-00000000000b")
	h := NewHeadsHash()
	h.Add(a, 3, "aa")
	h.Add(b, 12, "bb")

	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:3:aa\n%s:12:bb\n", a, b)))
	assert.Equal(t, hex.EncodeToString(sum[:]), h.Sum())
	assert.Equal(t, 2, h.Count())
}

func TestHeadsHashChangesWithAnyHead(t *testing.T) {
	chain := uuid.New()
	base := NewHeadsHash()
	base.Add(chain, 1, "aa")
	for name, other := range map[string]func(*HeadsHash){
		"seq":  func(h *HeadsHash) { h.Add(chain, 2, "aa") },
		"hash": func(h *HeadsHash) { h.Add(chain, 1, "ab") },
		"key":  func(h *HeadsHash) { h.Add(uuid.New(), 1, "aa") },
	} {
		h := NewHeadsHash()
		other(h)
		assert.NotEqual(t, base.Sum(), h.Sum(), name)
	}
}

func TestHeadsHashDigestIsTheRawSum(t *testing.T) {
	h := NewHeadsHash()
	h.Add(uuid.New(), 1, "aa")
	assert.Equal(t, h.Sum(), hex.EncodeToString(h.Digest()))
}
