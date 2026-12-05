package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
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

func TestFailureGaugesKeepTheirValueWhenTheReadFails(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, gauge := lifecyclemocks.NewMockFailureGaugeStore(ctrl), lifecyclemocks.NewMockFailureGaugeMetrics(ctrl)
	store.EXPECT().OpenFailureStats(gomock.Any()).Return(nil, errors.New("db down"))
	err := NewFailureGauges(store, gauge).Refresh(context.Background())
	assert.ErrorContains(t, err, "open failure stats")
}
