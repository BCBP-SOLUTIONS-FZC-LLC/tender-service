package documents

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

// encryptionResults runs the job over one claimed version that the store returns as v, and gives the items it
// reported as skipped, retry or terminal.
func encryptionResults(t *testing.T, v documents.Version, getErr error, setup func(keys *mocks.MockKeyService, store *docmocks.MockEncryptionStore, failures *lifecyclemocks.MockFailureRecorder)) map[string]int {
	t.Helper()
	ctrl := gomock.NewController(t)
	store, tx, keys := docmocks.NewMockEncryptionStore(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockKeyService(ctrl)
	failures, log := lifecyclemocks.NewMockFailureRecorder(ctrl), mocks.NewMockLogger(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	log.EXPECT().Error("document encryption failed", gomock.Any()).AnyTimes()
	ref := portdoc.VersionRef{TenantID: uuid.New(), VersionID: uuid.New()}
	store.EXPECT().ClaimEncryptions(gomock.Any(), 10, time.Minute).Return([]portdoc.VersionRef{ref}, nil)
	store.EXPECT().Get(gomock.Any(), ref.TenantID, ref.VersionID).Return(v, getErr)
	if setup != nil {
		setup(keys, store, failures)
	}
	cfg := EncryptionConfig{Batch: 10, Lease: time.Minute, Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 3}}
	job := NewEncryption(cfg, tx, store, nil, nil, keys, nil, failures, log)
	ctx, items := port.WithItemResults(context.Background())

	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	return items.Counts()
}

func TestEncryptionReportsItsItemResults(t *testing.T) {
	with := func(result string) map[string]int {
		return map[string]int{port.ItemSkipped: 0, port.ItemRetry: 0, port.ItemTerminal: 0, result: 1}
	}
	purged := time.Now()
	unencrypted := documents.Version{ID: uuid.New(), TenantID: uuid.New()}
	failDataKey := func(keys *mocks.MockKeyService, _ *docmocks.MockEncryptionStore, _ *lifecyclemocks.MockFailureRecorder) {
		keys.EXPECT().DataKey(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, "", 0, assert.AnError)
	}

	t.Run("a version that is gone is skipped", func(t *testing.T) {
		assert.Equal(t, with(port.ItemSkipped), encryptionResults(t, documents.Version{}, documents.ErrNotFound, nil))
	})
	t.Run("a purged version is skipped", func(t *testing.T) {
		assert.Equal(t, with(port.ItemSkipped), encryptionResults(t, documents.Version{PurgedAt: &purged}, nil, nil))
	})
	t.Run("a failed read is retry", func(t *testing.T) {
		assert.Equal(t, with(port.ItemRetry), encryptionResults(t, documents.Version{}, assert.AnError, nil))
	})
	t.Run("a failure under its bound is retry", func(t *testing.T) {
		assert.Equal(t, with(port.ItemRetry), encryptionResults(t, unencrypted, nil,
			func(keys *mocks.MockKeyService, store *docmocks.MockEncryptionStore, failures *lifecyclemocks.MockFailureRecorder) {
				failDataKey(keys, store, failures)
				store.EXPECT().FailEncryption(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(1, nil)
			}))
	})
	t.Run("a failure at its bound is terminal", func(t *testing.T) {
		assert.Equal(t, with(port.ItemTerminal), encryptionResults(t, unencrypted, nil,
			func(keys *mocks.MockKeyService, store *docmocks.MockEncryptionStore, failures *lifecyclemocks.MockFailureRecorder) {
				failDataKey(keys, store, failures)
				store.EXPECT().FailEncryption(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(3, nil)
				failures.EXPECT().Record(gomock.Any(), gomock.Any()).Return(nil)
			}))
	})
}

func TestEncryptionReportsABacklogForAFullBatch(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, tx := docmocks.NewMockEncryptionStore(ctrl), mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	store.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(documents.Version{}, documents.ErrNotFound).AnyTimes()
	job := NewEncryption(EncryptionConfig{Batch: 1, Lease: time.Minute}, tx, store, nil, nil, nil, nil, nil, mocks.NewMockLogger(ctrl))
	raised := 0
	ctx := port.WithBacklog(context.Background(), func() { raised++ })
	ref := portdoc.VersionRef{TenantID: uuid.New(), VersionID: uuid.New()}

	store.EXPECT().ClaimEncryptions(gomock.Any(), 1, time.Minute).Return([]portdoc.VersionRef{ref}, nil)
	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 1, raised, "a claim that returned its whole batch may leave due versions")

	store.EXPECT().ClaimEncryptions(gomock.Any(), 1, time.Minute).Return(nil, nil)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, raised, "a short claim leaves none")
}
