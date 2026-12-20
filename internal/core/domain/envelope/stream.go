package envelope

import (
	"errors"
	"io"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
)

// SealedSize is the stored length of plain bytes sealed as the consecutive parts SealAll writes: each part of PartSize
// plain bytes, the last one shorter, carries one tag, and an empty object is one empty part.
func SealedSize(plain int64) int64 {
	return plain + int64(Parts(plain))*tagSize
}

// PlainSize is the plain length of a stored object of sealed bytes, the inverse of SealedSize. It is the size of an
// object read whole whose record keeps no plain size; the length it gives cannot reveal lost trailing parts (§7.2.19).
func PlainSize(sealed int64) int64 {
	return max(sealed-((sealed+PartSize+tagSize-1)/(PartSize+tagSize))*tagSize, 0)
}

// Parts is the number of parts plain bytes are sealed as (§7.2.19 step 5).
func Parts(plain int64) int {
	return int(max((plain+PartSize-1)/PartSize, 1))
}

type encryptReader struct {
	key  *libenv.DataKey
	r    io.Reader
	buf  []byte
	part uint64
	out  []byte
	done bool
	err  error
}

// NewEncryptReader seals r part by part in the layout SealAll writes and NewDecryptReader opens, so an object of any size
// is sealed with one part in memory.
func NewEncryptReader(key *libenv.DataKey, r io.Reader) io.Reader {
	e := &encryptReader{key: key, r: r, buf: make([]byte, PartSize)}
	if err := CheckKey(key); err != nil {
		e.err = err
	}
	return e
}

func (e *encryptReader) Read(p []byte) (int, error) {
	for len(e.out) == 0 {
		if e.err != nil {
			return 0, e.err
		}
		if e.done {
			return 0, io.EOF
		}
		e.fill()
	}
	n := copy(p, e.out)
	e.out = e.out[n:]
	return n, nil
}

func (e *encryptReader) fill() {
	n, err := io.ReadFull(e.r, e.buf)
	switch {
	case err == nil:
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		e.done = true
	default:
		e.err = err
		return
	}
	if n == 0 && e.part > 0 {
		return
	}
	e.part++
	sealed, sealErr := SealPart(e.key, e.part, e.buf[:n])
	if sealErr != nil {
		e.err = sealErr
		return
	}
	e.out = sealed
}
