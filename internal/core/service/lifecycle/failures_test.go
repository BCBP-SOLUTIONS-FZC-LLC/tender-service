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

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestFailureGaugesSetFromOneQuery(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, gauge := lifecyclemocks.NewMockFailureGaugeStore(ctrl), lifecyclemocks.NewMockFailureGaugeMetrics(ctrl)
	stats := []portlc.FailureStat{{Operation: "stage_start", Open: 2, OldestAge: time.Hour}}
	store.EXPECT().OpenFailureStats(gomock.Any()).Return(stats, nil)
	gauge.EXPECT().OpenFailures(stats)
	require.NoError(t, NewFailureGauges(store, gauge).Refresh(context.Background()))
}

func TestFailureListStopsAfterThreeRoundsAndNamesTheLastRowExamined(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, grants := lifecyclemocks.NewMockFailureStore(ctrl), mocks.NewMockGrants(ctrl)
	svc := NewFailures(NewAccess(nil, grants, nil), store, nil, nil, nil)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	var lastExamined lifecycle.Failure
	store.EXPECT().Failures(gomock.Any(), id.TenantID, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, lifecycle.FailureFilter) ([]lifecycle.Failure, error) {
			a, b := uuid.New(), uuid.New()
			lastExamined = lifecycle.Failure{ID: uuid.New(), TenderID: &b, CreatedAt: time.Now()}
			return []lifecycle.Failure{{ID: uuid.New(), TenderID: &a, CreatedAt: time.Now()}, lastExamined}, nil
		}).Times(3)
	store.EXPECT().RestrictedTenders(gomock.Any(), id.TenantID, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) { return ids, nil }).Times(3)
	grants.EXPECT().BatchCheck(gomock.Any(), id.TenantID, gomock.Len(2)).Return([]access.Grant{{}, {}}, nil).Times(3)

	page, err := svc.List(context.Background(), id, lifecycle.FailureFilter{Limit: 1})
	require.NoError(t, err)
	assert.Empty(t, page.Items, "every failure of the three rounds is hidden")
	require.NotNil(t, page.Next, "a short page still names where to read on")
	assert.Equal(t, lastExamined.ID, page.Next.ID, "the cursor holds the last row examined")
}

func TestFailureGaugesKeepTheirValueWhenTheReadFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, gauge := lifecyclemocks.NewMockFailureGaugeStore(ctrl), lifecyclemocks.NewMockFailureGaugeMetrics(ctrl)
	store.EXPECT().OpenFailureStats(gomock.Any()).Return(nil, errors.New("db down"))
	err := NewFailureGauges(store, gauge).Refresh(context.Background())
	assert.ErrorContains(t, err, "open failure stats")
}
