package authoring

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestRecordOfContentRefusesATenderClosedUnderTheLock(t *testing.T) {
	ctrl := gomock.NewController(t)
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	tender := uuid.New()
	tenders.EXPECT().Lock(gomock.Any(), id.TenantID, tender).Return(lifecycle.Tender{ID: tender, TerminalAt: &time.Time{}}, nil)
	// The strict store fails the test on any row the transaction goes on to lock or write.
	a := New(Deps{Tenders: tenders, Store: authoringmocks.NewMockStore(ctrl)})

	_, err := a.record(context.Background(), id, tender, uuid.New(), 1, prepared{}, nil)

	got, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	require.Equal(t, errcode.TenderClosed, got.Code)
}
