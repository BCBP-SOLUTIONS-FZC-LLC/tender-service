package lifecycle

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestDeadlinesExpireHeldHandovers(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, expiry := lifecyclemocks.NewMockDeadlineStore(ctrl), lifecyclemocks.NewMockHandoverExpiry(ctrl)
	log, _ := recordingLog(ctrl)
	store.EXPECT().ClaimDateWarnings(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), 10).Return(nil, nil).Times(2)
	job := NewDeadlines(mocks.NewMockTransactor(ctrl), store, mocks.NewMockOnceOutbox(ctrl), log, 10).WithHandovers(expiry)

	expiry.EXPECT().ExpireDue(gomock.Any()).Return(2, nil)
	n, err := job.RunOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	expiry.EXPECT().ExpireDue(gomock.Any()).Return(1, assert.AnError)
	n, err = job.RunOnce(context.Background())
	require.ErrorIs(t, err, assert.AnError)
	assert.Equal(t, 1, n, "what expired before the failure is counted")
}
