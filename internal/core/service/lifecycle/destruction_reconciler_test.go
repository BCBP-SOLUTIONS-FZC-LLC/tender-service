package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type drRig struct {
	svc     *DestructionReconciler
	store   *lifecyclemocks.MockDestructionStore
	keys    *lifecyclemocks.MockErasureKeys
	metrics *lifecyclemocks.MockDepartureMetrics
}

func newDRRig(t *testing.T, rows ...lifecycle.KeyDestruction) *drRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &drRig{store: lifecyclemocks.NewMockDestructionStore(ctrl), keys: lifecyclemocks.NewMockErasureKeys(ctrl), metrics: lifecyclemocks.NewMockDepartureMetrics(ctrl)}
	r.store.EXPECT().KeyDestructions(gomock.Any(), uuid.Nil, gomock.Any()).Return(rows, nil)
	log, _ := recordingLog(ctrl)
	r.svc = NewDestructionReconciler(r.store, r.keys, r.metrics, log)
	return r
}

func regRow(destroyed bool) lifecycle.KeyDestruction {
	row := lifecycle.KeyDestruction{ID: uuid.Must(uuid.NewV7()), TenantID: uuid.New(), KeyName: "erasure-x"}
	if destroyed {
		at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		row.DestroyedAt = &at
	}
	return row
}

func TestDestructionReconcilerLeavesAnAbsentKeyAlone(t *testing.T) {
	row := regRow(true)
	r := newDRRig(t, row)
	r.keys.EXPECT().Exists(gomock.Any(), row.TenantID).Return(false, nil)
	n, err := r.svc.Run(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestDestructionReconcilerDeletesAKeyFoundPresentAndCountsIt(t *testing.T) {
	row := regRow(true)
	r := newDRRig(t, row)
	r.keys.EXPECT().Exists(gomock.Any(), row.TenantID).Return(true, nil)
	r.metrics.EXPECT().DestroyedKeyFound()
	r.keys.EXPECT().Delete(gomock.Any(), row.TenantID).Return(nil)
	n, err := r.svc.Run(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

func TestDestructionReconcilerSkipsADestructionThatIsStillRunning(t *testing.T) {
	r := newDRRig(t, regRow(false))
	n, err := r.svc.Run(context.Background())
	require.NoError(t, err, "the key store is not read for a row the departure job has not finished")
	assert.Zero(t, n)
}

func TestDestructionReconcilerChecksTheOtherRowsWhenOneFails(t *testing.T) {
	bad, good := regRow(true), regRow(true)
	r := newDRRig(t, bad, good)
	r.keys.EXPECT().Exists(gomock.Any(), bad.TenantID).Return(false, errors.New("key store down"))
	r.keys.EXPECT().Exists(gomock.Any(), good.TenantID).Return(true, nil)
	r.metrics.EXPECT().DestroyedKeyFound()
	r.keys.EXPECT().Delete(gomock.Any(), good.TenantID).Return(errors.New("refused"))
	n, err := r.svc.Run(context.Background())
	require.Error(t, err)
	assert.Equal(t, 1, n)
	assert.Contains(t, err.Error(), "key store down")
	assert.Contains(t, err.Error(), "refused")
}

func TestDestructionReconcilerFailsWhenTheRegisterCannotBeRead(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := lifecyclemocks.NewMockDestructionStore(ctrl)
	store.EXPECT().KeyDestructions(gomock.Any(), uuid.Nil, gomock.Any()).Return(nil, errors.New("db down"))
	log, _ := recordingLog(ctrl)
	_, err := NewDestructionReconciler(store, nil, nil, log).Run(context.Background())
	assert.Error(t, err)
}
