package envelope

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type closeCount struct {
	io.Reader
	closed int
}

func (c *closeCount) Close() error { c.closed++; return nil }

func TestPrimed(t *testing.T) {
	for _, text := range []string{"", "the whole file"} {
		body := &closeCount{Reader: strings.NewReader(text)}

		r, err := Primed(body)

		require.NoError(t, err)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		assert.Equal(t, text, string(got))
		assert.Equal(t, 1, body.closed)
	}
	body := &closeCount{Reader: iotest.ErrReader(ErrTampered)}

	_, err := Primed(body)

	require.True(t, errors.Is(err, ErrTampered))
	assert.Equal(t, 1, body.closed)
}
