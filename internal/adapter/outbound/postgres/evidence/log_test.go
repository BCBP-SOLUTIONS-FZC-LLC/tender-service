package evidence

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

func TestRefused(t *testing.T) {
	e := evidence.Entry{Draft: evidence.Draft{ChainKey: uuid.New()}, Seq: 4}
	tests := []struct {
		name  string
		err   error
		fault bool
	}{
		{name: "fork or gap is the fault of §10.5 rule 7", err: &pgconn.PgError{Code: "P0001"}, fault: true},
		{name: "lost first-append race is left for the retry", err: &pgconn.PgError{Code: "40001"}},
		{name: "other errors pass through", err: errors.New("boom")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := refused(tt.err, e)
			assert.ErrorIs(t, got, tt.err)
			ec, ok := errcode.As(got)
			require.Equal(t, tt.fault, ok)
			if tt.fault {
				assert.Equal(t, errcode.InternalError, ec.Code)
				assert.Equal(t, e.ChainKey.String(), ec.Extensions["chain_key"])
				assert.Equal(t, int64(4), ec.Extensions["seq"])
			}
		})
	}
}

type refusalCounter struct {
	port.NopMetrics
	refusals int
}

func (r *refusalCounter) ChainAppendRefused() { r.refusals++ }

func TestCountRefusal(t *testing.T) {
	e := evidence.Entry{Draft: evidence.Draft{ChainKey: uuid.New()}, Seq: 4}
	tests := []struct {
		name string
		err  error
		want int
	}{
		{name: "a fork or gap is counted", err: &pgconn.PgError{Code: "P0001"}, want: 1},
		{name: "a lost first-append race is retried, not counted", err: &pgconn.PgError{Code: "40001"}},
		{name: "another error is not counted", err: errors.New("boom")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &refusalCounter{}
			NewLog().WithMetrics(m).countRefusal(refused(tt.err, e))
			assert.Equal(t, tt.want, m.refusals)
		})
	}
}

func TestColumnHelpers(t *testing.T) {
	assert.False(t, text("").Valid)
	assert.True(t, text("x").Valid)
	assert.False(t, optionalUUID(nil).Valid)
	id := uuid.New()
	assert.Equal(t, [16]byte(id), optionalUUID(&id).Bytes)
}
