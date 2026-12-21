package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
)

func TestClassify(t *testing.T) {
	serialization := &pgconn.PgError{Code: "40001"}
	deadlock := &pgconn.PgError{Code: "40P01"}
	lock := &pgconn.PgError{Code: "55P03"}
	coded := errcode.New(errcode.ValidationFailed, "")
	plain := errors.New("boom")
	tests := []struct {
		name         string
		err          error
		serializable bool
		want         *errcode.Code
	}{
		{name: "success", err: nil},
		{name: "serializable exhausted (§8.3 rule 4)", err: serialization, serializable: true, want: &errcode.SerializationRetryExhausted},
		{name: "serializable deadlock exhausted", err: deadlock, serializable: true, want: &errcode.SerializationRetryExhausted},
		{name: "chain race lost every attempt (§10.5 rule 8)", err: serialization, want: &errcode.InternalError},
		{name: "deadlock exhausted (§8.3 rule 5)", err: deadlock, want: &errcode.TenderUnavailable},
		{name: "lock timeout (§8.3 rule 6)", err: lock, want: &errcode.TenderUnavailable},
		{name: "statement timeout (§9.4)", err: &pgconn.PgError{Code: "57014"}, want: &errcode.TenderUnavailable},
		{name: "a coded error passes unchanged", err: coded, want: &errcode.ValidationFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classify(tt.err, tt.serializable)
			if tt.want == nil {
				assert.NoError(t, got)
				return
			}
			e, ok := errcode.As(got)
			require.True(t, ok)
			assert.Equal(t, *tt.want, e.Code)
		})
	}
	got := classify(plain, false)
	assert.ErrorIs(t, got, plain)
	_, ok := errcode.As(got)
	assert.False(t, ok)
}

func TestTxFromEmptyContext(t *testing.T) {
	_, ok := TxFrom(context.Background())
	assert.False(t, ok)
}
