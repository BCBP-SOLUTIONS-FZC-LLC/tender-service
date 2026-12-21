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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type drRig struct {
	svc     *DestructionReconciler
	store   *lifecyclemocks.MockDestructionStore
	keys    *lifecyclemocks.MockKeyDestroyer
	metrics *lifecyclemocks.MockDepartureMetrics
	logged  *[]map[string]any
}

// newDRRig serves the rows as the register's only page.
func newDRRig(t *testing.T, rows ...lifecycle.KeyDestruction) *drRig {
	t.Helper()
	r := newDRRigWithoutPage(t)
	r.store.EXPECT().KeyDestructions(gomock.Any(), uuid.Nil, gomock.Any()).Return(rows, nil)
	return r
}

func newDRRigWithoutPage(t *testing.T) *drRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &drRig{store: lifecyclemocks.NewMockDestructionStore(ctrl), keys: lifecyclemocks.NewMockKeyDestroyer(ctrl), metrics: lifecyclemocks.NewMockDepartureMetrics(ctrl)}
	log := mocks.NewMockLogger(ctrl)
	var logged []map[string]any
	r.logged = &logged
	log.EXPECT().Error(gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, fields map[string]any) { logged = append(logged, fields) }).AnyTimes()
	r.svc = NewDestructionReconciler(r.store, r.keys, r.metrics, log)
	return r
}

func regRow(destroyed bool) lifecycle.KeyDestruction {
	row := lifecycle.KeyDestruction{ID: uuid.Must(uuid.NewV7()), TenantID: uuid.New(), Purpose: lifecycle.KeyPurposeRecords, KeyName: "erasure-x"}
	if destroyed {
		at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		row.DestroyedAt = &at
	}
	return row
}

func TestDestructionReconcilerLeavesAbsentKeysAlone(t *testing.T) {
	a, b := regRow(true), regRow(true)
	r := newDRRig(t, a, b)
	r.keys.EXPECT().Reapply(gomock.Any(), []lifecycle.KeyDestruction{a, b}).Return([]lifecycle.KeyOutcome{{RowID: a.ID, AlreadyAbsent: true}, {RowID: b.ID, AlreadyAbsent: true}}, nil)
	n, err := r.svc.Run(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Empty(t, *r.logged)
}

func TestDestructionReconcilerCountsAndLogsAKeyFoundPresent(t *testing.T) {
	row := regRow(true)
	r := newDRRig(t, row)
	r.keys.EXPECT().Reapply(gomock.Any(), []lifecycle.KeyDestruction{row}).Return([]lifecycle.KeyOutcome{{RowID: row.ID, FoundPresent: true}}, nil)
	r.metrics.EXPECT().DestroyedKeyFound()
	n, err := r.svc.Run(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.Len(t, *r.logged, 1)
	assert.Equal(t, map[string]any{
		"cronjob": destructionReconcilerJob, "tenant_id": row.TenantID.String(), "key_name": "erasure-x", "key_purpose": lifecycle.KeyPurposeRecords,
	}, (*r.logged)[0])
}

func TestDestructionReconcilerSendsOnlyConfirmedRowsToReapply(t *testing.T) {
	running, done := regRow(false), regRow(true)
	r := newDRRig(t, running, done)
	r.keys.EXPECT().Reapply(gomock.Any(), []lifecycle.KeyDestruction{done}).Return([]lifecycle.KeyOutcome{{RowID: done.ID, AlreadyAbsent: true}}, nil)
	n, err := r.svc.Run(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestDestructionReconcilerSkipsADestructionThatIsStillRunning(t *testing.T) {
	r := newDRRig(t, regRow(false))
	n, err := r.svc.Run(context.Background())
	require.NoError(t, err, "the key store is not read for a row the departure job has not finished")
	assert.Zero(t, n)
}

func TestDestructionReconcilerReturnsEachKeysErrorAfterTheOthersAreChecked(t *testing.T) {
	bad, good := regRow(true), regRow(true)
	bad.KeyName, good.KeyName = "erasure-bad", "document-good"
	r := newDRRig(t, bad, good)
	r.keys.EXPECT().Reapply(gomock.Any(), gomock.Any()).Return([]lifecycle.KeyOutcome{
		{RowID: bad.ID, Err: errors.New("key store down")},
		{RowID: good.ID, FoundPresent: true, Err: errors.New("refused")},
	}, errors.New("batch failed"))
	r.metrics.EXPECT().DestroyedKeyFound()
	n, err := r.svc.Run(context.Background())
	require.Error(t, err)
	assert.Equal(t, 1, n, "a key found present counts even when its re-deletion failed")
	assert.Contains(t, err.Error(), "key erasure-bad: key store down")
	assert.Contains(t, err.Error(), "key document-good: refused")
	assert.NotContains(t, err.Error(), "batch failed", "the call's own error is kept only when it carried no outcome")
}

func TestDestructionReconcilerReturnsAReapplyErrorThatCarriesNoOutcome(t *testing.T) {
	row := regRow(true)
	r := newDRRig(t, row)
	down := errors.New("register refused")
	r.keys.EXPECT().Reapply(gomock.Any(), gomock.Any()).Return(nil, down)
	_, err := r.svc.Run(context.Background())
	require.ErrorIs(t, err, down)
}

func TestDestructionReconcilerReadsTheNextPageAfterAFullOne(t *testing.T) {
	r := newDRRigWithoutPage(t)
	full := make([]lifecycle.KeyDestruction, reconcilerPage)
	for i := range full {
		full[i] = regRow(false)
	}
	last := regRow(true)
	r.store.EXPECT().KeyDestructions(gomock.Any(), uuid.Nil, reconcilerPage).Return(full, nil)
	r.store.EXPECT().KeyDestructions(gomock.Any(), full[len(full)-1].ID, reconcilerPage).Return([]lifecycle.KeyDestruction{last}, nil)
	r.keys.EXPECT().Reapply(gomock.Any(), []lifecycle.KeyDestruction{last}).Return([]lifecycle.KeyOutcome{{RowID: last.ID, AlreadyAbsent: true}}, nil)
	n, err := r.svc.Run(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestDestructionReconcilerFailsWhenTheRegisterCannotBeRead(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := lifecyclemocks.NewMockDestructionStore(ctrl)
	store.EXPECT().KeyDestructions(gomock.Any(), uuid.Nil, gomock.Any()).Return(nil, errors.New("db down"))
	log, _ := recordingLog(ctrl)
	_, err := NewDestructionReconciler(store, nil, nil, log).Run(context.Background())
	assert.Error(t, err)
}
