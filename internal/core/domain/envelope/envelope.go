// Package envelope lays document objects out as consecutive parts sealed by platform-encryption's object format v1:
// AES-256-GCM, a 12-byte nonce of four zero bytes and the big-endian part number, no associated data (LLD §7.2.19).
package envelope

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/encerr"
	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
)

// PartSize keeps every part but the last at or above the 5 MiB S3 part minimum (§7.2.19).
const PartSize = 8 << 20

const tagSize = 16

// ErrTampered is a part that fails authentication: changed, moved to another position or object, or cut short.
var ErrTampered = errors.New("envelope: authentication failed")

var errNoKey = errors.New("envelope: no data key")

// CheckKey refuses a missing key before any byte is sent. It seals nothing: a key seals each part number once, with one
// content, so a probe would spend part 1 (platform-encryption W3). A closed key fails at its first part.
func CheckKey(key *libenv.DataKey) error {
	if key == nil {
		return errNoKey
	}
	return nil
}

func SealPart(key *libenv.DataKey, part uint64, plain []byte) ([]byte, error) {
	if key == nil {
		return nil, errNoKey
	}
	return libenv.SealPart(key, part, plain)
}

func OpenPart(key *libenv.DataKey, part uint64, sealed []byte) ([]byte, error) {
	if key == nil {
		return nil, errNoKey
	}
	plain, err := libenv.OpenPart(key, part, sealed)
	if errors.Is(err, encerr.ErrTampered) {
		return nil, ErrTampered
	}
	return plain, err
}

// SealAll seals a whole object as consecutive parts of PartSize, the layout NewDecryptReader opens.
func SealAll(key *libenv.DataKey, plain []byte) ([]byte, error) {
	var out []byte
	for part := uint64(1); ; part++ {
		n := min(len(plain), PartSize)
		sealed, err := SealPart(key, part, plain[:n])
		if err != nil {
			return nil, err
		}
		out = append(out, sealed...)
		if plain = plain[n:]; len(plain) == 0 {
			return out, nil
		}
	}
}

type decryptReader struct {
	key   *libenv.DataKey
	r     io.Reader
	buf   []byte
	part  uint64
	out   []byte
	size  int64
	total int64
	done  bool
	err   error
}

// NewDecryptReader opens the parts of r until it ends. Nothing in the object format marks the last part, so an object
// cut between two parts reads as complete; size is the plain size recorded for the object, and a stream that opens to
// more or fewer bytes is ErrTampered (LLD §7.2.19).
func NewDecryptReader(key *libenv.DataKey, size int64, r io.Reader) io.Reader {
	d := &decryptReader{key: key, r: r, size: size, buf: make([]byte, PartSize+tagSize)}
	if err := CheckKey(key); err != nil {
		d.err = err
	}
	return d
}

func (d *decryptReader) Read(p []byte) (int, error) {
	for len(d.out) == 0 {
		if d.err != nil {
			return 0, d.err
		}
		if d.done {
			return 0, io.EOF
		}
		d.fill()
	}
	n := copy(p, d.out)
	d.out = d.out[n:]
	return n, nil
}

// readPart fills buf, or answers the source's own error. io.ReadFull answers io.ErrUnexpectedEOF for a short last part,
// which is also what a lost storage connection answers, so the two could not be told apart.
func readPart(r io.Reader, buf []byte) (n int, err error) {
	for n < len(buf) && err == nil {
		var k int
		k, err = r.Read(buf[n:])
		n += k
	}
	if n == len(buf) && errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}

// fill opens the next part. Only an object that ended is judged by its parts and size; a source that failed, a lost
// connection included, is a storage error and never ErrTampered (LLD §16.16 rule 5).
func (d *decryptReader) fill() {
	n, err := readPart(d.r, d.buf)
	switch {
	case err == nil:
	case errors.Is(err, io.EOF):
		d.done = true
	default:
		d.err = err
		return
	}
	if n == 0 && d.part > 0 {
		d.checkSize()
		return
	}
	d.part++
	plain, openErr := OpenPart(d.key, d.part, d.buf[:n])
	if openErr != nil {
		d.err = openErr
		return
	}
	d.total += int64(len(plain))
	if d.total > d.size {
		d.err = ErrTampered
		return
	}
	d.out = plain
	d.checkSize()
}

func (d *decryptReader) checkSize() {
	if d.done && d.total != d.size {
		d.err = ErrTampered
	}
}

var errRecordedHash = errors.New("envelope: the recorded SHA-256 is not 32 bytes of hex")

type verifiedReader struct{ *libenv.Reader }

// NewVerifiedReader opens a sealed object and holds its last part back until the whole plaintext has matched the size and
// hex SHA-256 that its row keeps (LLD §7.2.19). A mismatch is ErrTampered, a failed read of r stays r's own error. Close
// releases the reader's buffers; the key and r stay the caller's.
func NewVerifiedReader(key *libenv.DataKey, size int64, sha256Hex string, r io.Reader) (io.ReadCloser, error) {
	if err := CheckKey(key); err != nil {
		return nil, err
	}
	want := libenv.Expect{Size: size}
	sum, err := hex.DecodeString(sha256Hex)
	if err != nil || len(sum) != len(want.SHA256) {
		return nil, errRecordedHash
	}
	copy(want.SHA256[:], sum)
	reader, err := libenv.NewReader(key, r, want)
	if err != nil {
		return nil, err
	}
	return verifiedReader{reader}, nil
}

func (v verifiedReader) Read(p []byte) (int, error) {
	n, err := v.Reader.Read(p)
	if errors.Is(err, encerr.ErrTampered) {
		err = fmt.Errorf("%w: %w", ErrTampered, err)
	}
	return n, err
}

// RangeFunc reads length bytes of the sealed object from offset.
type RangeFunc func(offset, length int64) ([]byte, error)

type readerAt struct {
	key   *libenv.DataKey
	size  int64
	read  RangeFunc
	part  int64
	plain []byte
}

// NewReaderAt reads a sealed object of size plain bytes at any offset, opening one part at a time,
// so an archive's central directory is read without the whole object.
func NewReaderAt(key *libenv.DataKey, size int64, read RangeFunc) io.ReaderAt {
	return &readerAt{key: key, size: size, read: read, part: -1}
}

func (r *readerAt) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) {
		if off >= r.size {
			return n, io.EOF
		}
		part := off / PartSize
		if err := r.load(part); err != nil {
			return n, err
		}
		c := copy(p[n:], r.plain[off-part*PartSize:])
		n += c
		off += int64(c)
	}
	return n, nil
}

func (r *readerAt) load(part int64) error {
	if part == r.part {
		return nil
	}
	plainLen := min(PartSize, r.size-part*PartSize)
	sealed, err := r.read(part*(PartSize+tagSize), plainLen+tagSize)
	if err != nil {
		return err
	}
	plain, err := OpenPart(r.key, uint64(part)+1, sealed) //nolint:gosec // part is not negative
	if err != nil {
		return err
	}
	r.part, r.plain = part, plain
	return nil
}
