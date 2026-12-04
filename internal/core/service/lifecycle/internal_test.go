package lifecycle

import (
	"context"
	"errors"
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
	store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID).Return(map[uuid.UUID]int64{high: 9, low: 4}, nil)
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
	store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID).Return(map[uuid.UUID]int64{}, nil)
	n, err := svc.Republish(context.Background(), id)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestRepublishStopsAtTheFirstFailure(t *testing.T) {
	down := errors.New("database down")
	t.Run("the list cannot be read", func(t *testing.T) {
		svc, store, _, id := internalRig(t)
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID).Return(nil, down)
		_, err := svc.Republish(context.Background(), id)
		assert.ErrorIs(t, err, down)
	})
	t.Run("a Tender cannot be locked", func(t *testing.T) {
		svc, store, _, id := internalRig(t)
		tender := uuid.New()
		store.EXPECT().RestrictedForRepublish(gomock.Any(), id.TenantID).Return(map[uuid.UUID]int64{tender: 1}, nil)
		store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tender).Return(lifecycle.Tender{}, down)
		_, err := svc.Republish(context.Background(), id)
		assert.ErrorIs(t, err, down, "no event is enqueued")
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
