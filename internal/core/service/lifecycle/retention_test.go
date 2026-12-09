package lifecycle

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

// recordingLog keeps the messages a job logs at info level.
func recordingLog(ctrl *gomock.Controller) (*mocks.MockLogger, *[]string) {
	log := mocks.NewMockLogger(ctrl)
	var info []string
	log.EXPECT().Info(gomock.Any(), gomock.Any()).DoAndReturn(func(msg string, _ map[string]any) { info = append(info, msg) }).AnyTimes()
	log.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	return log, &info
}

// purgeRig holds the mocks of a purge of due Tenders whose rows are already gone, so the run ends after the objects.
func purgeRig(t *testing.T, due int) (*Retention, *mocks.MockRetentionObjects, *[]string) {
	t.Helper()
	ctrl := gomock.NewController(t)
	store, primary := lifecyclemocks.NewMockRetentionStore(ctrl), mocks.NewMockRetentionObjects(ctrl)
	tx := mocks.NewMockTransactor(ctrl)
	log, info := recordingLog(ctrl)
	var list []portlc.PurgeDue
	for range due {
		list = append(list, portlc.PurgeDue{TenantID: uuid.New(), TenderID: uuid.New()})
	}
	store.EXPECT().DueForPurge(gomock.Any(), gomock.Any()).Return(list, nil)
	store.EXPECT().ObjectsOf(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.PurgeObjects{Documents: []string{"doc"}, Sealed: []string{"sealed"}}, nil).AnyTimes()
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error {
		return fn(ctx)
	}).AnyTimes()
	store.EXPECT().Purge(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, false, nil).AnyTimes()
	return NewRetention(tx, store, primary, mocks.NewMockEvidenceLog(ctrl), mocks.NewMockOutbox(ctrl), log, 10), primary, info
}

func TestRetentionDeletesEachObjectInTheReplicaToo(t *testing.T) {
	r, primary, _ := purgeRig(t, 1)
	replica := mocks.NewMockRetentionObjects(gomock.NewController(t))
	primary.EXPECT().DeleteDocumentObject(gomock.Any(), "doc").Return(nil)
	primary.EXPECT().DeleteSealedObject(gomock.Any(), "sealed").Return(false, nil)
	replica.EXPECT().DeleteDocumentObject(gomock.Any(), "doc").Return(nil)
	replica.EXPECT().DeleteSealedObject(gomock.Any(), "sealed").Return(true, nil)

	_, err := r.WithReplica(replica).RunOnce(context.Background())
	require.NoError(t, err, "a sealed object the replica keeps under its lock is not a failure")
}

func TestRetentionLeavesTheTenderWhenTheReplicaDeleteFails(t *testing.T) {
	r, primary, _ := purgeRig(t, 1)
	replica := mocks.NewMockRetentionObjects(gomock.NewController(t))
	primary.EXPECT().DeleteDocumentObject(gomock.Any(), "doc").Return(nil)
	primary.EXPECT().DeleteSealedObject(gomock.Any(), "sealed").Return(false, nil)
	replica.EXPECT().DeleteDocumentObject(gomock.Any(), "doc").Return(errors.New("replica region unavailable"))

	n, err := r.WithReplica(replica).RunOnce(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "left for the next run")
	assert.Zero(t, n)
}

func TestRetentionReportsATenderItLeftAsRetryAndOneAlreadyGoneAsSkipped(t *testing.T) {
	r, primary, _ := purgeRig(t, 1)
	replica := mocks.NewMockRetentionObjects(gomock.NewController(t))
	primary.EXPECT().DeleteDocumentObject(gomock.Any(), "doc").Return(nil)
	primary.EXPECT().DeleteSealedObject(gomock.Any(), "sealed").Return(false, nil)
	replica.EXPECT().DeleteDocumentObject(gomock.Any(), "doc").Return(errors.New("replica region unavailable"))
	ctx, items := port.WithItemResults(context.Background())
	_, err := r.WithReplica(replica).RunOnce(ctx)
	require.Error(t, err)
	assert.Equal(t, map[string]int{port.ItemSkipped: 0, port.ItemRetry: 1, port.ItemTerminal: 0}, items.Counts(), "a Tender left for the next run")

	r, primary, _ = purgeRig(t, 2)
	primary.EXPECT().DeleteDocumentObject(gomock.Any(), "doc").Return(nil).Times(2)
	primary.EXPECT().DeleteSealedObject(gomock.Any(), "sealed").Return(false, nil).Times(2)
	ctx, items = port.WithItemResults(context.Background())
	_, err = r.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]int{port.ItemSkipped: 2, port.ItemRetry: 0, port.ItemTerminal: 0}, items.Counts(), "the rows were gone, so nothing was purged")
}

func TestRetentionLogsOncePerRunThatNoReplicaIsConfigured(t *testing.T) {
	r, primary, info := purgeRig(t, 2)
	primary.EXPECT().DeleteDocumentObject(gomock.Any(), "doc").Return(nil).Times(2)
	primary.EXPECT().DeleteSealedObject(gomock.Any(), "sealed").Return(false, nil).Times(2)

	_, err := r.RunOnce(context.Background())
	require.NoError(t, err)
	noReplica := 0
	for _, msg := range *info {
		if strings.Contains(msg, "no replica") {
			noReplica++
		}
	}
	assert.Equal(t, 1, noReplica, "one line for the run, not one per Tender: %v", *info)
}

func TestPurgeBacklogSetsTheGaugeFromOneQuery(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, gauge := lifecyclemocks.NewMockPurgeBacklogStore(ctrl), lifecyclemocks.NewMockPurgeBacklogMetrics(ctrl)
	store.EXPECT().OldestPurgeDueAge(gomock.Any()).Return(36*time.Hour, nil)
	gauge.EXPECT().PurgeOldestDueAge(36 * time.Hour)
	require.NoError(t, NewPurgeBacklog(store, gauge).Refresh(context.Background()))
}

func TestPurgeBacklogKeepsTheGaugeWhenTheReadFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, gauge := lifecyclemocks.NewMockPurgeBacklogStore(ctrl), lifecyclemocks.NewMockPurgeBacklogMetrics(ctrl)
	down := errors.New("database down")
	store.EXPECT().OldestPurgeDueAge(gomock.Any()).Return(time.Duration(0), down)
	err := NewPurgeBacklog(store, gauge).Refresh(context.Background())
	require.ErrorIs(t, err, down, "the gauge is not set, so gomock fails the test if it is")
}
