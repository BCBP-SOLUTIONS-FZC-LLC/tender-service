package envelope

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"testing"
	"testing/iotest"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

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

func TestEncryptReaderFailures(t *testing.T) {
	_, err := io.ReadAll(NewEncryptReader(nil, bytes.NewReader([]byte("x"))))
	assert.Error(t, err, "a missing key is refused")

	key := datakey.New(t)
	boom := errors.New("boom")
	_, err = io.ReadAll(NewEncryptReader(key, iotest.ErrReader(boom)))
	assert.ErrorIs(t, err, boom, "a source error is passed on")

	got, err := io.ReadAll(iotest.OneByteReader(NewEncryptReader(key, bytes.NewReader([]byte("abc")))))
	require.NoError(t, err)
	plain, err := io.ReadAll(NewDecryptReader(key, bytes.NewReader(got)))
	require.NoError(t, err)
	assert.Equal(t, "abc", string(plain), "small reads give the same stream")
}
