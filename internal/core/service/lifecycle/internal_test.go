package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func internalRig(t *testing.T) (*Internal, *lifecyclemocks.MockStore, *mocks.MockOutbox, identity.Identity) {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	store, out := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockOutbox(ctrl)
	return NewInternal(tx, store, out), store, out, identity.Identity{TenantID: uuid.New(), System: true}
}

func TestRepublishAnnouncesEveryRestrictedTenderInIDOrder(t *testing.T) {
	svc, store, out, id := internalRig(t)
	low, high := uuid.MustParse("00000000-0000-0000-0000-000000000001"), uuid.MustParse("ffffffff-0000-0000-0000-000000000001")
	store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, uuid.Nil, republishBatch).Return(map[uuid.UUID]int64{high: 9, low: 4}, nil)
	store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, low).Return(lifecycle.Tender{}, nil)
	store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, high).Return(lifecycle.Tender{}, nil)
	out.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
		require.Len(t, events, 2)
		assert.Equal(t, low, events[0].OrderingKey, "ordered by Tender id so two runs lock in one order")
		assert.Equal(t, int64(4), events[0].Payload.(map[string]any)["chain_seq"])
		assert.Equal(t, high, events[1].OrderingKey)
		return nil
	})
	n, err := svc.Republish(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
}

func TestRepublishWithNoRestrictedTenderEnqueuesNothing(t *testing.T) {
	svc, store, _, id := internalRig(t)
	store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, uuid.Nil, republishBatch).Return(map[uuid.UUID]int64{}, nil)
	n, err := svc.Republish(context.Background(), id)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestRepublishLocksAndEnqueuesOneBatchPerTransaction(t *testing.T) {
	ctrl := gomock.NewController(t)
	transactions := 0
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { transactions++; return fn(ctx) }).AnyTimes()
	store, out := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockOutbox(ctrl)
	svc := NewInternal(tx, store, out)
	id := identity.Identity{TenantID: uuid.New(), System: true}

	page := func(from, to int) map[uuid.UUID]int64 {
		m := make(map[uuid.UUID]int64, to-from)
		for i := from; i < to; i++ {
			m[uuid.MustParse(fmt.Sprintf("00000000-0000-0000-0000-%012d", i))] = int64(i)
		}
		return m
	}
	last := func(i int) uuid.UUID { return uuid.MustParse(fmt.Sprintf("00000000-0000-0000-0000-%012d", i)) }
	gomock.InOrder(
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, uuid.Nil, republishBatch).Return(page(1, republishBatch+1), nil),
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, last(republishBatch), republishBatch).Return(page(republishBatch+1, 2*republishBatch+1), nil),
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, last(2*republishBatch), republishBatch).Return(page(2*republishBatch+1, 2*republishBatch+51), nil),
	)
	store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, gomock.Any()).Return(lifecycle.Tender{}, nil).Times(2*republishBatch + 50)
	var sizes []int
	out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
		sizes = append(sizes, len(events))
		return nil
	}).AnyTimes()

	n, err := svc.Republish(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, 2*republishBatch+50, n)
	assert.Equal(t, []int{republishBatch, republishBatch, 50}, sizes, "each batch is enqueued on its own")
	assert.Equal(t, 3, transactions, "each batch holds its Tender locks in its own transaction")
}

func TestRepublishStopsAtTheFirstFailure(t *testing.T) {
	down := errors.New("database down")
	t.Run("the list cannot be read", func(t *testing.T) {
		svc, store, _, id := internalRig(t)
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, uuid.Nil, republishBatch).Return(nil, down)
		_, err := svc.Republish(context.Background(), id)
		assert.ErrorIs(t, err, down)
	})
	t.Run("a Tender cannot be locked", func(t *testing.T) {
		svc, store, _, id := internalRig(t)
		tender := uuid.New()
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, uuid.Nil, republishBatch).Return(map[uuid.UUID]int64{tender: 1}, nil)
		store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tender).Return(lifecycle.Tender{}, down)
		_, err := svc.Republish(context.Background(), id)
		assert.ErrorIs(t, err, down, "no event is enqueued")
	})
	t.Run("the outbox refuses the batch", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		var rolledBack error
		tx := mocks.NewMockTransactor(ctrl)
		tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
			func(ctx context.Context, fn func(context.Context) error) error {
				rolledBack = fn(ctx)
				return rolledBack
			})
		store, out := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockOutbox(ctrl)
		svc := NewInternal(tx, store, out)
		id := identity.Identity{TenantID: uuid.New(), System: true}
		tender := uuid.New()
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID, uuid.Nil, republishBatch).Return(map[uuid.UUID]int64{tender: 1}, nil)
		store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tender).Return(lifecycle.Tender{}, nil)
		out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(down)

		n, err := svc.Republish(context.Background(), id)
		assert.ErrorIs(t, err, down)
		assert.ErrorIs(t, rolledBack, down, "the transaction function fails, so the batch rolls back")
		assert.Zero(t, n, "no Tender is counted as announced")
	})
}

func TestExistsAnswersFromTheStore(t *testing.T) {
	svc, store, _, id := internalRig(t)
	tender := uuid.New()
	store.EXPECT().Exists(gomock.Any(), id.TenantID, tender).Return(true, false, nil)
	exists, live, err := svc.Exists(context.Background(), id, tender)
	require.NoError(t, err)
	assert.True(t, exists)
	assert.False(t, live)
}
