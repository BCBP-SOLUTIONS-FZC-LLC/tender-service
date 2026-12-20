package port

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
)

type decryptRecorder struct {
	NopMetrics
	reasons []string
}

func (r *decryptRecorder) DecryptFailure(reason string) { r.reasons = append(r.reasons, reason) }

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

type failingReaderAt struct{ err error }

func (f failingReaderAt) ReadAt([]byte, int64) (int, error) { return 0, f.err }

func TestCountTampered(t *testing.T) {
	t.Run("a tampered error is counted once and returned unchanged", func(t *testing.T) {
		m := &decryptRecorder{}
		err := CountTampered(m, envelope.ErrTampered)
		assert.Equal(t, envelope.ErrTampered, err)
		assert.Equal(t, []string{"tampered"}, m.reasons)
	})
	t.Run("a wrapped tampered error is counted", func(t *testing.T) {
		m := &decryptRecorder{}
		require.ErrorIs(t, CountTampered(m, errors.Join(errors.New("x"), envelope.ErrTampered)), envelope.ErrTampered)
		assert.Len(t, m.reasons, 1)
	})
	t.Run("another error and no error are not counted", func(t *testing.T) {
		m := &decryptRecorder{}
		other := errors.New("other")
		assert.Equal(t, other, CountTampered(m, other))
		assert.NoError(t, CountTampered(m, nil))
		assert.Empty(t, m.reasons)
	})
	t.Run("nil metrics is safe", func(t *testing.T) {
		assert.NotPanics(t, func() { _ = CountTampered(nil, envelope.ErrTampered) })
	})
}

func TestTamperCounting(t *testing.T) {
	t.Run("repeated tampered reads count once", func(t *testing.T) {
		m := &decryptRecorder{}
		r := TamperCounting(m, failingReader{envelope.ErrTampered})
		for range 3 {
			_, err := r.Read(make([]byte, 4))
			require.ErrorIs(t, err, envelope.ErrTampered)
		}
		assert.Equal(t, []string{"tampered"}, m.reasons)
	})
	t.Run("a clean stream and another error count nothing", func(t *testing.T) {
		m := &decryptRecorder{}
		got, err := io.ReadAll(TamperCounting(m, bytes.NewReader([]byte("abc"))))
		require.NoError(t, err)
		assert.Equal(t, "abc", string(got))
		_, err = io.ReadAll(TamperCounting(m, failingReader{errors.New("other")}))
		require.Error(t, err)
		assert.Empty(t, m.reasons)
	})
	t.Run("nil metrics is safe", func(t *testing.T) {
		assert.NotPanics(t, func() { _, _ = io.ReadAll(TamperCounting(nil, failingReader{envelope.ErrTampered})) })
	})
}

func TestTamperCountingAt(t *testing.T) {
	t.Run("repeated tampered reads count once", func(t *testing.T) {
		m := &decryptRecorder{}
		r := TamperCountingAt(m, failingReaderAt{envelope.ErrTampered})
		for range 3 {
			_, err := r.ReadAt(make([]byte, 4), 0)
			require.ErrorIs(t, err, envelope.ErrTampered)
		}
		assert.Equal(t, []string{"tampered"}, m.reasons)
	})
	t.Run("a clean read and another error count nothing", func(t *testing.T) {
		m := &decryptRecorder{}
		buf := make([]byte, 3)
		n, err := TamperCountingAt(m, bytes.NewReader([]byte("abc"))).ReadAt(buf, 0)
		require.NoError(t, err)
		assert.Equal(t, 3, n)
		_, err = TamperCountingAt(m, failingReaderAt{errors.New("other")}).ReadAt(buf, 0)
		require.Error(t, err)
		assert.Empty(t, m.reasons)
	})
	t.Run("nil metrics is safe", func(t *testing.T) {
		assert.NotPanics(t, func() { _, _ = TamperCountingAt(nil, failingReaderAt{envelope.ErrTampered}).ReadAt(nil, 0) })
	})
}
