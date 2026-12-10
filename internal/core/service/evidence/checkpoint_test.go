package evidence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

type checkpointFixture struct {
	claims  *mocks.MockIntegrityClaims
	store   *mocks.MockIntegrityStore
	anchors *mocks.MockAnchors
	metrics *recorded
	svc     *Checkpoints
}

func newCheckpointFixture(t *testing.T, batch int) *checkpointFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	f := &checkpointFixture{
		claims: mocks.NewMockIntegrityClaims(ctrl), store: mocks.NewMockIntegrityStore(ctrl), anchors: mocks.NewMockAnchors(ctrl),
		metrics: &recorded{broken: map[string]int{}},
	}
	f.svc = NewCheckpoints(tx, f.claims, f.store, f.anchors, f.metrics, nopLog{}, batch)
	return f
}

var (
	tenantB = uuid.MustParse("0190a000-0000-7000-8000-00000000000b")
	headA   = port.ChainHead{ChainKey: uuid.MustParse("0190a000-0000-7000-8000-000000000001"), LastSeq: 3, LastHash: "aa"}
	headB   = port.ChainHead{ChainKey: uuid.MustParse("0190a000-0000-7000-8000-000000000002"), LastSeq: 1, LastHash: "bb"}
)

func headsHash(heads ...port.ChainHead) *evidence.HeadsHash {
	h := evidence.NewHeadsHash()
	for _, x := range heads {
		h.Add(x.ChainKey, x.LastSeq, x.LastHash)
	}
	return h
}

func TestCheckpointAnchorsTheHeadsHashThenRecordsTheRow(t *testing.T) {
	f := newCheckpointFixture(t, 10)
	f.claims.EXPECT().ClaimCheckpointTenants(gomock.Any(), nil, 10).Return([]uuid.UUID{tenantA}, nil)
	f.store.EXPECT().ChainHeads(gomock.Any(), tenantA).Return([]port.ChainHead{headA, headB}, nil)
	want := headsHash(headA, headB)
	gomock.InOrder(
		f.anchors.EXPECT().Anchor(gomock.Any(), want.Digest()).Return(port.Anchor{Token: []byte("token"), Serial: "17", At: time.Now()}, nil),
		f.store.EXPECT().RecordCheckpoint(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, c port.Checkpoint) error {
			assert.Equal(t, tenantA, c.TenantID)
			assert.Equal(t, want.Sum(), c.HeadsHash)
			assert.Equal(t, 2, c.ChainCount)
			assert.Equal(t, "17", c.AnchorRef)
			assert.Equal(t, []byte("token"), c.AnchorToken)
			assert.False(t, c.FinishedAt.Before(c.StartedAt))
			return nil
		}),
	)

	n, err := f.svc.Run(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []string{"success"}, f.metrics.anchors)
}

// A tenant with no chain left is skipped, and one whose anchor failed is left for the next run.
func TestCheckpointReportsItsItemResults(t *testing.T) {
	f := newCheckpointFixture(t, 10)
	f.claims.EXPECT().ClaimCheckpointTenants(gomock.Any(), nil, 10).Return([]uuid.UUID{tenantA, tenantB}, nil)
	f.store.EXPECT().ChainHeads(gomock.Any(), tenantA).Return(nil, nil)
	f.store.EXPECT().ChainHeads(gomock.Any(), tenantB).Return([]port.ChainHead{headA}, nil)
	f.anchors.EXPECT().Anchor(gomock.Any(), gomock.Any()).Return(port.Anchor{}, errors.New("tsa down"))
	ctx, items := port.WithItemResults(context.Background())

	n, err := f.svc.Run(ctx)
	require.Error(t, err)
	assert.Zero(t, n)
	assert.Equal(t, map[string]int{port.ItemSkipped: 1, port.ItemRetry: 1, port.ItemTerminal: 0}, items.Counts())
}

func TestCheckpointPagesTenantsByKeyset(t *testing.T) {
	f := newCheckpointFixture(t, 1)
	f.claims.EXPECT().ClaimCheckpointTenants(gomock.Any(), nil, 1).Return([]uuid.UUID{tenantA}, nil)
	f.claims.EXPECT().ClaimCheckpointTenants(gomock.Any(), &tenantA, 1).Return([]uuid.UUID{tenantB}, nil)
	f.claims.EXPECT().ClaimCheckpointTenants(gomock.Any(), &tenantB, 1).Return(nil, nil)
	f.store.EXPECT().ChainHeads(gomock.Any(), gomock.Any()).Return([]port.ChainHead{headA}, nil).Times(2)
	f.anchors.EXPECT().Anchor(gomock.Any(), gomock.Any()).Return(port.Anchor{Serial: "1"}, nil).Times(2)
	f.store.EXPECT().RecordCheckpoint(gomock.Any(), gomock.Any()).Return(nil).Times(2)

	n, err := f.svc.Run(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, n)
}

func TestCheckpointSkipsATenantWithNoChainLeft(t *testing.T) {
	f := newCheckpointFixture(t, 10)
	f.claims.EXPECT().ClaimCheckpointTenants(gomock.Any(), nil, 10).Return([]uuid.UUID{tenantA}, nil)
	f.store.EXPECT().ChainHeads(gomock.Any(), tenantA).Return(nil, nil)

	n, err := f.svc.Run(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n, "a tenant whose chains a departure removed since the claim gets no checkpoint")
	assert.Empty(t, f.metrics.anchors)
}

func TestAFailedAnchorWritesNoRowAndFailsTheRunAfterTheOtherTenants(t *testing.T) {
	f := newCheckpointFixture(t, 10)
	f.claims.EXPECT().ClaimCheckpointTenants(gomock.Any(), nil, 10).Return([]uuid.UUID{tenantA, tenantB}, nil)
	f.store.EXPECT().ChainHeads(gomock.Any(), tenantA).Return([]port.ChainHead{headA}, nil)
	f.store.EXPECT().ChainHeads(gomock.Any(), tenantB).Return([]port.ChainHead{headB}, nil)
	down := errors.New("timestamp service down")
	f.anchors.EXPECT().Anchor(gomock.Any(), headsHash(headA).Digest()).Return(port.Anchor{}, down)
	f.anchors.EXPECT().Anchor(gomock.Any(), headsHash(headB).Digest()).Return(port.Anchor{Serial: "2"}, nil)
	f.store.EXPECT().RecordCheckpoint(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, c port.Checkpoint) error {
		assert.Equal(t, tenantB, c.TenantID, "only the anchored tenant gets a row (§3.9)")
		return nil
	})

	n, err := f.svc.Run(context.Background())
	require.ErrorIs(t, err, down, "the run fails, so its last-success time goes stale")
	assert.Equal(t, 1, n)
	assert.Equal(t, []string{"error", "success"}, f.metrics.anchors)
}

func TestCheckpointReadAndRecordFailuresFailTheRun(t *testing.T) {
	boom := errors.New("db down")
	for name, setup := range map[string]func(f *checkpointFixture){
		"heads": func(f *checkpointFixture) {
			f.store.EXPECT().ChainHeads(gomock.Any(), gomock.Any()).Return(nil, boom)
		},
		"record": func(f *checkpointFixture) {
			f.store.EXPECT().ChainHeads(gomock.Any(), gomock.Any()).Return([]port.ChainHead{headA}, nil)
			f.anchors.EXPECT().Anchor(gomock.Any(), gomock.Any()).Return(port.Anchor{Serial: "1"}, nil)
			f.store.EXPECT().RecordCheckpoint(gomock.Any(), gomock.Any()).Return(boom)
		},
	} {
		f := newCheckpointFixture(t, 10)
		f.claims.EXPECT().ClaimCheckpointTenants(gomock.Any(), nil, 10).Return([]uuid.UUID{tenantA}, nil)
		setup(f)
		n, err := f.svc.Run(context.Background())
		require.ErrorIs(t, err, boom, name)
		assert.Zero(t, n, name)
	}
}

func TestCheckpointClaimFailureEndsTheRun(t *testing.T) {
	f := newCheckpointFixture(t, 10)
	boom := errors.New("claim failed")
	f.claims.EXPECT().ClaimCheckpointTenants(gomock.Any(), nil, 10).Return(nil, boom)
	_, err := f.svc.Run(context.Background())
	require.ErrorIs(t, err, boom)
}
