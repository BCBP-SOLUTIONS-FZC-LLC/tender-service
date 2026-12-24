package envelope

import (
	"bufio"
	"errors"
	"io"
)

type primed struct {
	*bufio.Reader
	io.Closer
}

// Primed reads the first byte of body before the caller sends its headers, so a check that fails on it, as every check
// of a small or empty file does, is answered as an error and never as an empty success. A failure closes body.
func Primed(body io.ReadCloser) (io.ReadCloser, error) {
	r := bufio.NewReader(body)
	if _, err := r.Peek(1); err != nil && !errors.Is(err, io.EOF) {
		_ = body.Close()
		return nil, err
	}
	return primed{Reader: r, Closer: body}, nil
}
