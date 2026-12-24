package envelope

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"testing"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

func sealAll(t *testing.T, key *libenv.DataKey, plain []byte) []byte {
	t.Helper()
	out, err := SealAll(key, plain)
	require.NoError(t, err)
	return out
}

func TestRoundTrip(t *testing.T) {
	source := datakey.NewSource(t)
	for _, size := range []int{0, 1, PartSize, 2*PartSize + 7} {
		key := source.Key(uuid.New())
		plain := make([]byte, size)
		_, _ = rand.Read(plain)
		sealed := sealAll(t, key, plain)
		got, err := io.ReadAll(NewDecryptReader(key, int64(size), bytes.NewReader(sealed)))
		require.NoError(t, err, "size %d", size)
		assert.True(t, bytes.Equal(plain, got), "size %d", size)
	}
}

func TestTheLayoutIsTheLibrarysObjectFormat(t *testing.T) {
	key := datakey.New(t)
	plain := make([]byte, 2*PartSize+7)
	_, _ = rand.Read(plain)
	var written []byte
	w, err := libenv.NewWriter(key, func(_ uint64, sealed []byte) error { written = append(written, sealed...); return nil })
	require.NoError(t, err)
	_, err = w.Write(plain)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	assert.Equal(t, written, sealAll(t, key, plain), "the parts are the library's object format v1 (LLD §7.2.19)")
	got, err := io.ReadAll(NewDecryptReader(key, int64(len(plain)), bytes.NewReader(written)))
	require.NoError(t, err)
	assert.True(t, bytes.Equal(plain, got))
}

func TestOpenPart(t *testing.T) {
	key := datakey.New(t)
	s, err := SealPart(key, 3, []byte("hello"))
	require.NoError(t, err)
	got, err := OpenPart(key, 3, s)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(got))
	_, err = OpenPart(key, 4, s)
	assert.ErrorIs(t, err, ErrTampered)
	_, err = OpenPart(key, 0, s)
	assert.Error(t, err)
	_, err = SealPart(key, 0, nil)
	assert.Error(t, err)
	_, err = OpenPart(key, 3, s[:5])
	assert.ErrorIs(t, err, ErrTampered)
}

func TestAPartOpensOnlyUnderItsObjectsKey(t *testing.T) {
	source := datakey.NewSource(t)
	s, err := SealPart(source.Key([16]byte{1}), 1, []byte("hello"))
	require.NoError(t, err)
	_, err = OpenPart(source.Key([16]byte{2}), 1, s)
	assert.ErrorIs(t, err, ErrTampered, "parts cannot move between objects (LLD §7.2.19)")
}

func TestTamperedStreams(t *testing.T) {
	key := datakey.New(t)
	plain := make([]byte, 2*PartSize+7)
	sealed := sealAll(t, key, plain)
	whole := PartSize + tagSize

	flipped := bytes.Clone(sealed)
	flipped[100] ^= 1
	swapped := append(bytes.Clone(sealed[whole:2*whole]), sealed[:whole]...)
	swapped = append(swapped, sealed[2*whole:]...)
	extra, err := SealPart(key, 4, []byte("x"))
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
		_, err := io.ReadAll(NewDecryptReader(key, int64(len(plain)), bytes.NewReader(in)))
		assert.ErrorIs(t, err, ErrTampered, name)
	}
}

func TestTheStreamMustHoldTheExpectedPlainSize(t *testing.T) {
	key := datakey.New(t)
	plain := make([]byte, 2*PartSize+7)
	sealed := sealAll(t, key, plain)
	whole := PartSize + tagSize
	size := int64(len(plain))

	got, err := io.ReadAll(NewDecryptReader(key, size, bytes.NewReader(sealed)))
	require.NoError(t, err, "the exact size passes")
	assert.Len(t, got, len(plain))

	_, err = io.ReadAll(NewDecryptReader(key, size, bytes.NewReader(sealed[:2*whole])))
	assert.ErrorIs(t, err, ErrTampered, "an object cut between two parts reads short (LLD §7.2.19)")
	_, err = io.ReadAll(NewDecryptReader(key, size, bytes.NewReader(sealed[:whole])))
	assert.ErrorIs(t, err, ErrTampered, "two lost parts")

	_, err = io.ReadAll(NewDecryptReader(key, size-1, bytes.NewReader(sealed)))
	assert.ErrorIs(t, err, ErrTampered, "a stream longer than the size")
	_, err = io.ReadAll(NewDecryptReader(key, 2*PartSize, bytes.NewReader(sealed)))
	assert.ErrorIs(t, err, ErrTampered, "a whole extra part past the size")

	key = datakey.New(t)
	empty := sealAll(t, key, []byte{})
	got, err = io.ReadAll(NewDecryptReader(key, 0, bytes.NewReader(empty)))
	require.NoError(t, err, "an empty object is one empty sealed part")
	assert.Empty(t, got)
	_, err = io.ReadAll(NewDecryptReader(key, 1, bytes.NewReader(empty)))
	assert.ErrorIs(t, err, ErrTampered, "an empty object where bytes are expected")
}

func TestAMissingOrClosedKeyIsRefused(t *testing.T) {
	_, err := SealPart(nil, 1, nil)
	assert.Error(t, err)
	_, err = OpenPart(nil, 1, make([]byte, 16))
	assert.Error(t, err)
	_, err = io.ReadAll(NewDecryptReader(nil, 0, bytes.NewReader(nil)))
	assert.Error(t, err)
	assert.Error(t, CheckKey(nil))

	key := datakey.New(t)
	assert.NoError(t, CheckKey(key))
	key.Close()
	_, err = SealPart(key, 1, []byte("x"))
	assert.Error(t, err, "a closed key seals nothing")
}

func TestAKeySealsAPartNumberWithOneContentOnly(t *testing.T) {
	key := datakey.New(t)
	first, err := SealPart(key, 1, []byte("a"))
	require.NoError(t, err)
	again, err := SealPart(key, 1, []byte("a"))
	require.NoError(t, err, "a resumed write may seal the same part again (LLD §7.2.19)")
	assert.Equal(t, first, again)
	_, err = SealPart(key, 1, []byte("b"))
	assert.Error(t, err, "other bytes under the same nonce are refused")
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestReaderSourceError(t *testing.T) {
	_, err := io.ReadAll(NewDecryptReader(datakey.New(t), 0, failingReader{}))
	assert.ErrorIs(t, err, io.ErrClosedPipe)

	key := datakey.New(t)
	sealed := sealAll(t, key, make([]byte, PartSize+1))
	got, err := io.ReadAll(NewDecryptReader(key, PartSize+1, io.MultiReader(bytes.NewReader(sealed[:PartSize+16]), failingReader{})))
	assert.ErrorIs(t, err, io.ErrClosedPipe, "a source that fails after a part never reads as ended")
	assert.Len(t, got, PartSize)
}

// cutReader is a storage body whose connection is lost after its bytes, which net/http reports as io.ErrUnexpectedEOF.
type cutReader struct{}

func (cutReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestAConnectionCutMidObjectIsNotTampering(t *testing.T) {
	key := datakey.New(t)
	plain := make([]byte, PartSize+7)
	sealed := sealAll(t, key, plain)
	whole := PartSize + tagSize

	for name, got := range map[string]int{
		"before the first byte": 0, "inside the first part": 100, "between two parts": whole, "inside the last part": whole + 3,
	} {
		_, err := io.ReadAll(NewDecryptReader(key, int64(len(plain)), io.MultiReader(bytes.NewReader(sealed[:got]), cutReader{})))

		assert.ErrorIs(t, err, io.ErrUnexpectedEOF, name)
		assert.NotErrorIs(t, err, ErrTampered, name)
	}
}

func TestReaderSmallReads(t *testing.T) {
	key := datakey.New(t)
	sealed := sealAll(t, key, []byte("abcdef"))
	r := NewDecryptReader(key, 6, bytes.NewReader(sealed))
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

func TestTheVerifiedReaderReleasesTheLastPartOnlyForTheRowsSizeAndHash(t *testing.T) {
	source := datakey.NewSource(t)
	plain := make([]byte, PartSize+7)
	_, _ = rand.Read(plain)
	key := source.Key(uuid.New())
	sealed := sealAll(t, key, plain)
	sum := sha256.Sum256(plain)

	read := func(size int64, hash string, r io.Reader) ([]byte, error) {
		v, err := NewVerifiedReader(key, size, hash, r)
		require.NoError(t, err)
		defer func() { assert.NoError(t, v.Close()) }()
		return io.ReadAll(v)
	}
	got, err := read(int64(len(plain)), hex.EncodeToString(sum[:]), bytes.NewReader(sealed))
	require.NoError(t, err)
	assert.True(t, bytes.Equal(plain, got))

	other := sha256.Sum256([]byte("another file of the same length"))
	got, err = read(int64(len(plain)), hex.EncodeToString(other[:]), bytes.NewReader(sealed))
	require.ErrorIs(t, err, ErrTampered)
	assert.Len(t, got, PartSize, "the last part is withheld")

	_, err = read(int64(len(plain)), hex.EncodeToString(sum[:]), bytes.NewReader(sealed[:PartSize+tagSize]))
	assert.ErrorIs(t, err, ErrTampered, "a lost trailing part")
	_, err = read(int64(len(plain)), hex.EncodeToString(sum[:]), cutReader{})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.NotErrorIs(t, err, ErrTampered, "a lost connection is a storage failure")
}

func TestTheVerifiedReaderRefusesAHashOrKeyItCannotUse(t *testing.T) {
	key := datakey.New(t)
	for name, hash := range map[string]string{"not hex": "zz", "too short": "ab"} {
		_, err := NewVerifiedReader(key, 1, hash, bytes.NewReader(nil))
		assert.Error(t, err, name)
	}
	sum := sha256.Sum256(nil)
	_, err := NewVerifiedReader(nil, 0, hex.EncodeToString(sum[:]), bytes.NewReader(nil))
	assert.Error(t, err, "no key")
}

func TestReaderAt(t *testing.T) {
	key := datakey.New(t)
	plain := make([]byte, 2*PartSize+100)
	_, _ = rand.Read(plain)
	sealed := sealAll(t, key, plain)
	reads := 0
	ra := NewReaderAt(key, int64(len(plain)), func(off, n int64) ([]byte, error) {
		reads++
		return sealed[off : off+n], nil
	})
	tests := []struct {
		name     string
		off, len int64
	}{
		{"inside the first part", 10, 100},
		{"across a part boundary", PartSize - 50, 100},
		{"the short last part", 2*PartSize + 10, 90},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := make([]byte, tt.len)
			n, err := ra.ReadAt(got, tt.off)
			require.NoError(t, err)
			assert.Equal(t, int(tt.len), n)
			assert.Equal(t, plain[tt.off:tt.off+tt.len], got)
		})
	}

	got := make([]byte, 200)
	n, err := ra.ReadAt(got, int64(len(plain))-100)
	assert.ErrorIs(t, err, io.EOF)
	assert.Equal(t, 100, n, "a read past the end returns what is there")

	n, err = ra.ReadAt(got, int64(len(plain)))
	assert.ErrorIs(t, err, io.EOF)
	assert.Zero(t, n, "a read at the end holds nothing")
	_, err = NewReaderAt(key, int64(len(plain)), func(int64, int64) ([]byte, error) { return nil, io.ErrClosedPipe }).ReadAt(got, 0)
	assert.ErrorIs(t, err, io.ErrClosedPipe, "a failed range read is passed on")

	before := reads
	_, err = ra.ReadAt(make([]byte, 10), 2*PartSize+20)
	require.NoError(t, err)
	assert.Equal(t, before, reads, "the open part is kept")

	sealed[5] ^= 1
	_, err = NewReaderAt(key, int64(len(plain)), func(off, n int64) ([]byte, error) { return sealed[off : off+n], nil }).ReadAt(got, 0)
	assert.ErrorIs(t, err, ErrTampered)
}
