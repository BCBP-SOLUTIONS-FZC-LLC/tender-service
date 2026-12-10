// Package envelope seals and opens document parts with AES-256-GCM (LLD §7.2.19).
// The nonce layout and the absence of associated data are working assumptions until Ingestion confirms them (open item B12).
package envelope

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// PartSize keeps every part but the last at or above the 5 MiB S3 part minimum (§7.2.19).
const PartSize = 8 << 20

const (
	keySize   = 32
	nonceSize = 12
	tagSize   = 16
)

var ErrTampered = errors.New("envelope: authentication failed")

// CheckKey reports whether key can seal and open parts, so a wrong-length key is refused before any byte is sent.
func CheckKey(key []byte) error {
	if len(key) != keySize {
		return fmt.Errorf("envelope: key is %d bytes, want %d", len(key), keySize)
	}
	return nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if err := CheckKey(key); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// The part number in the nonce lets a later pass resume from the last stored part (§7.2.19).
func nonce(part uint64) []byte {
	n := make([]byte, nonceSize)
	binary.BigEndian.PutUint64(n[4:], part)
	return n
}

func SealPart(key []byte, part uint64, plain []byte) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	if part == 0 {
		return nil, errors.New("envelope: part numbers start at 1")
	}
	return gcm.Seal(nil, nonce(part), plain, nil), nil
}

func OpenPart(key []byte, part uint64, sealed []byte) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	if part == 0 {
		return nil, errors.New("envelope: part numbers start at 1")
	}
	plain, err := gcm.Open(nil, nonce(part), sealed, nil)
	if err != nil {
		return nil, ErrTampered
	}
	return plain, nil
}

// SealAll seals a whole object as consecutive parts of PartSize, the layout NewDecryptReader opens.
func SealAll(key, plain []byte) ([]byte, error) {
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
	key  []byte
	r    io.Reader
	buf  []byte
	part uint64
	out  []byte
	done bool
	err  error
}

func NewDecryptReader(key []byte, r io.Reader) io.Reader {
	d := &decryptReader{key: key, r: r, buf: make([]byte, PartSize+tagSize)}
	if _, err := newGCM(key); err != nil {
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

func (d *decryptReader) fill() {
	n, err := io.ReadFull(d.r, d.buf)
	switch {
	case err == nil:
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		d.done = true
	default:
		d.err = err
		return
	}
	if n == 0 && d.part > 0 {
		return
	}
	d.part++
	plain, openErr := OpenPart(d.key, d.part, d.buf[:n])
	if openErr != nil {
		d.err = openErr
		return
	}
	d.out = plain
}

// RangeFunc reads length bytes of the sealed object from offset.
type RangeFunc func(offset, length int64) ([]byte, error)

type readerAt struct {
	key   []byte
	size  int64
	read  RangeFunc
	part  int64
	plain []byte
}

// NewReaderAt reads a sealed object of size plain bytes at any offset, opening one part at a time,
// so an archive's central directory is read without the whole object.
func NewReaderAt(key []byte, size int64, read RangeFunc) io.ReaderAt {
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
