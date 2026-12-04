package evidence

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func newPartitions(t *testing.T) (*Partitions, *mocks.MockEvidencePartitions, *recorded) {
	t.Helper()
	store := mocks.NewMockEvidencePartitions(gomock.NewController(t))
	m := &recorded{broken: map[string]int{}}
	return NewPartitions(store, m, nopLog{}, 3), store, m
}

func TestPartitionMaintenanceCreatesThreeMonthsAheadAndReportsTheDefaultPartition(t *testing.T) {
	svc, store, m := newPartitions(t)
	gomock.InOrder(
		store.EXPECT().Create(gomock.Any(), 3).Return(2, nil),
		store.EXPECT().DefaultRows(gomock.Any()).Return(int64(4), nil),
	)
	made, err := svc.Run(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, made)
	assert.Equal(t, []int{4}, m.rows, "a row in the default partition is reported so the alert fires (§3.9)")
}

func TestPartitionMaintenanceReportsAnEmptyDefaultPartition(t *testing.T) {
	svc, store, m := newPartitions(t)
	store.EXPECT().Create(gomock.Any(), 3).Return(0, nil)
	store.EXPECT().DefaultRows(gomock.Any()).Return(int64(0), nil)
	made, err := svc.Run(context.Background())
	require.NoError(t, err)
	assert.Zero(t, made)
	assert.Equal(t, []int{0}, m.rows, "a clean run sets the gauge to zero, which clears an earlier alert")
}

func TestPartitionMaintenanceFailures(t *testing.T) {
	boom := errors.New("db down")

	svc, store, m := newPartitions(t)
	store.EXPECT().Create(gomock.Any(), 3).Return(0, boom)
	_, err := svc.Run(context.Background())
	require.ErrorIs(t, err, boom)
	assert.Empty(t, m.rows)

	svc, store, m = newPartitions(t)
	store.EXPECT().Create(gomock.Any(), 3).Return(1, nil)
	store.EXPECT().DefaultRows(gomock.Any()).Return(int64(0), boom)
	made, err := svc.Run(context.Background())
	require.ErrorIs(t, err, boom)
	assert.Equal(t, 1, made)
	assert.Empty(t, m.rows)
}
