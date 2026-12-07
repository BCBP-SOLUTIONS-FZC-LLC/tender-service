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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
)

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
