package lifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestProposalsReportTheirItemResults(t *testing.T) {
	now := time.Date(2030, 3, 10, 2, 15, 0, 0, time.UTC)
	ctrl := gomock.NewController(t)
	store, tx, out := lifecyclemocks.NewMockDeadlineStore(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockOnceOutbox(ctrl)
	log, _ := recordingLog(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	candidate := func(tender lifecycle.Tender, err error) portlc.TenderKey {
		key := portlc.TenderKey{TenantID: uuid.New(), TenderID: uuid.New()}
		tender.ID, tender.TenantID = key.TenderID, key.TenantID
		store.EXPECT().GetForUpdate(gomock.Any(), key.TenantID, key.TenderID).Return(tender, err)
		return key
	}
	wonAt := now.Add(-30 * 24 * time.Hour)
	failing, gone := candidate(lifecycle.Tender{}, assert.AnError), candidate(lifecycle.Tender{}, lifecycle.ErrNotFound)
	closed := candidate(lifecycle.Tender{State: lifecycle.StateLost}, nil)
	won := candidate(lifecycle.Tender{State: lifecycle.StateWon, StateChangedAt: wonAt}, nil)
	store.EXPECT().ClaimLapseCandidates(gomock.Any(), gomock.Any(), now, lifecycle.LapsePeriod, gomock.Any(), 10).
		Return([]portlc.TenderKey{failing, gone}, nil)
	store.EXPECT().ClaimWonReviews(gomock.Any(), gomock.Any(), now, gomock.Any(), 10).
		Return([]portlc.WonReview{{TenderKey: closed, WonSince: wonAt, Days: 30}, {TenderKey: won, WonSince: wonAt, Days: 30}}, nil)
	out.EXPECT().EnqueueOnce(gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil)
	ctx, items := port.WithItemResults(context.Background())

	n, err := NewProposals(tx, store, out, log, 10).WithClock(func() time.Time { return now }).RunOnce(ctx)

	require.ErrorContains(t, err, "left for the next run")
	assert.Equal(t, 1, n, "the published Won review")
	assert.Equal(t, map[string]int{port.ItemSkipped: 2, port.ItemRetry: 1, port.ItemTerminal: 0}, items.Counts(),
		"a Tender gone or closed since its claim is skipped, and the failed one waits for the next run")
}
