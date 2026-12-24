package envelope

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"testing"
	"testing/iotest"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/enctest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

// The part count and sealed length agree with the library's v1 known-answer objects (LLD §7.2.19 object format).
func TestPartsAndSealedSizeMatchTheLibrarysGoldenObjects(t *testing.T) {
	raw, err := fs.ReadFile(enctest.GoldenFS(), "objects.json")
	require.NoError(t, err)
	var golden struct {
		PartSize int64 `json:"part_size"`
		Vectors  []struct {
			Name          string `json:"name"`
			PlaintextSize int64  `json:"plaintext_size"`
			PartCount     int    `json:"part_count"`
			Parts         []struct {
				SealedLen int64 `json:"sealed_len"`
			} `json:"parts"`
		} `json:"vectors"`
	}
	require.NoError(t, json.Unmarshal(raw, &golden))
	require.Equal(t, int64(PartSize), golden.PartSize)
	require.NotEmpty(t, golden.Vectors)
	for _, v := range golden.Vectors {
		var sealed int64
		for _, p := range v.Parts {
			sealed += p.SealedLen
		}
		assert.Equal(t, v.PartCount, Parts(v.PlaintextSize), v.Name)
		assert.Equal(t, sealed, SealedSize(v.PlaintextSize), v.Name)
	}
}

func TestEncryptReaderMatchesSealAll(t *testing.T) {
	source := datakey.NewSource(t)
	for _, size := range []int{0, 1, PartSize - 1, PartSize, PartSize + 1, 2*PartSize + 7} {
		key := source.Key(uuid.New())
		plain := make([]byte, size)
		_, _ = rand.Read(plain)
		got, err := io.ReadAll(NewEncryptReader(key, bytes.NewReader(plain)))
		require.NoError(t, err, "size %d", size)
		assert.True(t, bytes.Equal(sealAll(t, key, plain), got), "the stream is the layout SealAll writes, size %d", size)
		assert.EqualValues(t, len(got), SealedSize(int64(size)), "size %d", size)
	}
}

func TestPartsCountsOneEmptyPartForAnEmptyObject(t *testing.T) {
	tests := []struct {
		size  int64
		parts int
	}{{0, 1}, {1, 1}, {PartSize, 1}, {PartSize + 1, 2}, {3 * PartSize, 3}}
	for _, tt := range tests {
		assert.Equal(t, tt.parts, Parts(tt.size), "parts of %d bytes", tt.size)
		assert.Equal(t, tt.size+int64(tt.parts)*tagSize, SealedSize(tt.size), "each part carries one tag")
	}
}

func TestPlainSizeOfASealedLength(t *testing.T) {
	for _, plain := range []int64{0, 1, PartSize - 1, PartSize, PartSize + 1, 3*PartSize + 9} {
		assert.Equal(t, plain, PlainSize(SealedSize(plain)), "plain size %d", plain)
	}
	assert.Equal(t, int64(0), PlainSize(3), "a length shorter than one tag has no plain bytes")
}

func TestEncryptReaderFailures(t *testing.T) {
	_, err := io.ReadAll(NewEncryptReader(nil, bytes.NewReader([]byte("x"))))
	assert.Error(t, err, "a missing key is refused")

	key := datakey.New(t)
	boom := errors.New("boom")
	_, err = io.ReadAll(NewEncryptReader(key, iotest.ErrReader(boom)))
	assert.ErrorIs(t, err, boom, "a source error is passed on")

	sealed, err := io.ReadAll(NewEncryptReader(datakey.New(t), io.MultiReader(bytes.NewReader(make([]byte, PartSize)), iotest.ErrReader(boom))))
	assert.ErrorIs(t, err, boom, "a source that fails after a part")
	assert.Len(t, sealed, PartSize+16, "and no byte follows the parts already sealed")

	got, err := io.ReadAll(iotest.OneByteReader(NewEncryptReader(key, bytes.NewReader([]byte("abc")))))
	require.NoError(t, err)
	plain, err := io.ReadAll(NewDecryptReader(key, 3, bytes.NewReader(got)))
	require.NoError(t, err)
	assert.Equal(t, "abc", string(plain), "small reads give the same stream")
}
