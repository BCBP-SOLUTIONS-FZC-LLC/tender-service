package authoring

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestFactGaps_GapChangedBeforeItCloses_AnswersTheVersionItHoldsNow(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := authoringmocks.NewMockStore(ctrl)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	d := authoring.Deliverable{ID: uuid.New(), TenderID: uuid.New()}
	sec := authoring.Section{ID: uuid.New()}
	fact := "liquidated_damages"
	open := authoring.Gap{ID: uuid.New(), TenantID: id.TenantID, TenderID: d.TenderID, Source: authoring.GapRequiredFact,
		SubjectKey: &fact, RecordVersion: 1}
	moved := open
	moved.RecordVersion = 2
	// The strict evidence log and outbox are absent: nothing is recorded.
	gomock.InOrder(
		store.EXPECT().OpenGapsOfSection(gomock.Any(), id.TenantID, sec.ID, authoring.GapRequiredFact).Return([]authoring.Gap{open}, nil),
		store.EXPECT().CloseGap(gomock.Any(), open, authoring.ResolutionReExtracted, gomock.Nil(), gomock.Nil()).
			Return(authoring.Gap{}, authoring.ErrNotFound),
		store.EXPECT().Gap(gomock.Any(), id.TenantID, d.TenderID, open.ID).Return(moved, nil),
	)
	a := New(Deps{Store: store})

	err := a.factGaps(context.Background(), id, d, sec, "The liquidated damages are capped.", nil)

	got, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.OptimisticLockConflict, got.Code)
	assert.Equal(t, int64(2), got.Extensions["current_record_version"])
}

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
