package write

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func runner(t *testing.T) (*Runner, *mocks.MockIdempotencyStore) {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	return NewRunner(tx, keys), keys
}

func TestLocal(t *testing.T) {
	tenant := uuid.New()
	key := &Key{Value: "k", Fingerprint: "fp"}
	created := idempotency.Result{Status: 201, Type: "tender", ID: uuid.New()}
	ctx := context.Background()

	t.Run("new key runs the effect and completes the key", func(t *testing.T) {
		r, keys := runner(t)
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(nil, nil)
		keys.EXPECT().Complete(gomock.Any(), tenant, "k", created).Return(nil)
		res, replayed, err := r.Local(ctx, tenant, key, func(context.Context) (idempotency.Result, error) { return created, nil })
		require.NoError(t, err)
		assert.False(t, replayed)
		assert.Equal(t, created, res)
	})

	t.Run("completed key replays without running the effect", func(t *testing.T) {
		r, keys := runner(t)
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(&idempotency.Record{Fingerprint: "fp", Result: &created}, nil)
		res, replayed, err := r.Local(ctx, tenant, key, func(context.Context) (idempotency.Result, error) {
			t.Fatal("the effect must not run on a replay")
			return idempotency.Result{}, nil
		})
		require.NoError(t, err)
		assert.True(t, replayed)
		assert.Equal(t, created, res)
	})

	tests := []struct {
		name string
		rec  idempotency.Record
		want errcode.Code
	}{
		{name: "another body reuses the key", rec: idempotency.Record{Fingerprint: "other", Result: &created}, want: errcode.IdempotencyKeyReused},
		{name: "an in-flight lease", rec: idempotency.Record{Fingerprint: "fp", LeaseUntil: ptr(time.Now().Add(time.Minute))}, want: errcode.IdempotencyKeyInFlight},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, keys := runner(t)
			keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(&tt.rec, nil)
			_, _, err := r.Local(ctx, tenant, key, func(context.Context) (idempotency.Result, error) { return created, nil })
			e, ok := errcode.As(err)
			require.True(t, ok)
			assert.Equal(t, tt.want, e.Code)
		})
	}

	t.Run("no key runs the effect only", func(t *testing.T) {
		r, _ := runner(t)
		_, replayed, err := r.Local(ctx, tenant, nil, func(context.Context) (idempotency.Result, error) { return created, nil })
		require.NoError(t, err)
		assert.False(t, replayed)
	})

	t.Run("a failed effect completes no key", func(t *testing.T) {
		r, keys := runner(t)
		boom := errors.New("boom")
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(nil, nil)
		_, _, err := r.Local(ctx, tenant, key, func(context.Context) (idempotency.Result, error) { return idempotency.Result{}, boom })
		assert.ErrorIs(t, err, boom)
	})

	t.Run("a failed claim stops the write", func(t *testing.T) {
		r, keys := runner(t)
		boom := errors.New("claim")
		keys.EXPECT().Claim(gomock.Any(), tenant, "k", "fp", nil).Return(nil, boom)
		_, _, err := r.Local(ctx, tenant, key, func(context.Context) (idempotency.Result, error) { return created, nil })
		assert.ErrorIs(t, err, boom)
	})
}

func ptr[T any](v T) *T { return &v }
