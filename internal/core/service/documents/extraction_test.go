package documents

import (
	"context"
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

func TestExtractionsReportABacklogForAFullBatch(t *testing.T) {
	ctrl := gomock.NewController(t)
	requests, tx, log := lifecyclemocks.NewMockExtractions(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockLogger(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).Return(assert.AnError).AnyTimes()
	log.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	requests.EXPECT().Unanswered(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	job := NewExtractions(ExtractionConfig{Batch: 1, Lease: time.Minute}, ExtractionDeps{Tx: tx, Requests: requests, Log: log})
	raised := 0
	ctx := port.WithBacklog(context.Background(), func() { raised++ })
	claim := portlc.ExtractionClaim{TenantID: uuid.New(), TenderID: uuid.New()}

	requests.EXPECT().Claim(gomock.Any(), 1, time.Minute).Return([]portlc.ExtractionClaim{claim}, nil)
	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 1, raised, "a claim that returned its whole batch may leave due Tenders")

	requests.EXPECT().Claim(gomock.Any(), 1, time.Minute).Return(nil, nil)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, raised, "a short claim leaves none")
}
