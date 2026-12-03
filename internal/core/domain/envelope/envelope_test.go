package envelope

import (
	"bytes"
	"crypto/rand"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testKey() []byte { return bytes.Repeat([]byte{7}, 32) }

func sealAll(t *testing.T, key, plain []byte) []byte {
	t.Helper()
	var out []byte
	part := uint64(1)
	for {
		n := min(len(plain), PartSize)
		s, err := SealPart(key, part, plain[:n])
		require.NoError(t, err)
		out = append(out, s...)
		plain = plain[n:]
		if len(plain) == 0 {
			return out
		}
		part++
	}
}

func TestRoundTrip(t *testing.T) {
	for _, size := range []int{0, 1, PartSize, 2*PartSize + 7} {
		plain := make([]byte, size)
		_, _ = rand.Read(plain)
		sealed := sealAll(t, testKey(), plain)
		got, err := io.ReadAll(NewDecryptReader(testKey(), bytes.NewReader(sealed)))
		require.NoError(t, err, "size %d", size)
		assert.True(t, bytes.Equal(plain, got), "size %d", size)
	}
}

func TestOpenPart(t *testing.T) {
	s, err := SealPart(testKey(), 3, []byte("hello"))
	require.NoError(t, err)
	got, err := OpenPart(testKey(), 3, s)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(got))
	_, err = OpenPart(testKey(), 4, s)
	assert.ErrorIs(t, err, ErrTampered)
	_, err = OpenPart(testKey(), 0, s)
	assert.Error(t, err)
	_, err = SealPart(testKey(), 0, nil)
	assert.Error(t, err)
	_, err = OpenPart(testKey(), 3, s[:5])
	assert.ErrorIs(t, err, ErrTampered)
}

func TestTamperedStreams(t *testing.T) {
	plain := make([]byte, 2*PartSize+7)
	sealed := sealAll(t, testKey(), plain)
	whole := PartSize + tagSize

	flipped := bytes.Clone(sealed)
	flipped[100] ^= 1
	swapped := append(bytes.Clone(sealed[whole:2*whole]), sealed[:whole]...)
	swapped = append(swapped, sealed[2*whole:]...)
	extra, err := SealPart(testKey(), 4, []byte("x"))
	require.NoError(t, err)

	cases := map[string][]byte{
		"flipped byte":   flipped,
		"swapped parts":  swapped,
		"truncated last": sealed[:len(sealed)-3],
		"appended part":  append(bytes.Clone(sealed), extra...),
		"empty stream":   nil,
		"short stream":   sealed[:5],
	}
	for name, in := range cases {
		_, err := io.ReadAll(NewDecryptReader(testKey(), bytes.NewReader(in)))
		assert.ErrorIs(t, err, ErrTampered, name)
	}
}

func TestKeyLength(t *testing.T) {
	_, err := SealPart([]byte("short"), 1, nil)
	assert.Error(t, err)
	_, err = OpenPart(make([]byte, 16), 1, make([]byte, 16))
	assert.Error(t, err)
	_, err = io.ReadAll(NewDecryptReader([]byte("short"), bytes.NewReader(nil)))
	assert.Error(t, err)
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestReaderSourceError(t *testing.T) {
	_, err := io.ReadAll(NewDecryptReader(testKey(), failingReader{}))
	assert.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestReaderSmallReads(t *testing.T) {
	sealed := sealAll(t, testKey(), []byte("abcdef"))
	r := NewDecryptReader(testKey(), bytes.NewReader(sealed))
	b := make([]byte, 4)
	n, err := r.Read(b)
	require.NoError(t, err)
	assert.Equal(t, "abcd", string(b[:n]))
	n, err = r.Read(b)
	require.NoError(t, err)
	assert.Equal(t, "ef", string(b[:n]))
	_, err = r.Read(b)
	assert.Equal(t, io.EOF, err)
}
