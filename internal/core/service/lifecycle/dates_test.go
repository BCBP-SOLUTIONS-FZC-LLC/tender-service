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

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type datesRig struct {
	svc    *Dates
	store  *lifecyclemocks.MockStore
	outbox *mocks.MockOutbox
	tender lifecycle.Tender
}

func newDatesRig(t *testing.T) *datesRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &datesRig{store: lifecyclemocks.NewMockStore(ctrl), outbox: mocks.NewMockOutbox(ctrl),
		tender: lifecycle.Tender{ID: uuid.New(), TenantID: uuid.New(), State: lifecycle.StateAssessing}}
	r.svc = NewDates(r.store, r.outbox)
	return r
}

var deadline = time.Date(2027, 2, 1, 12, 0, 0, 0, time.UTC)

func TestDatesCorrectionStopsAtTheFirstFailure(t *testing.T) {
	down := errors.New("database down")

	t.Run("an unchanged date writes nothing", func(t *testing.T) {
		r := newDatesRig(t)
		r.tender.SubmissionDeadline = &deadline
		require.NoError(t, r.svc.Correct(context.Background(), r.tender, lifecycle.DeadlineSubmission, deadline, 3))
	})
	t.Run("the copy cannot be stored", func(t *testing.T) {
		r := newDatesRig(t)
		r.store.EXPECT().SetKeyDates(gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, down)
		assert.ErrorIs(t, r.svc.Correct(context.Background(), r.tender, lifecycle.DeadlineSubmission, deadline, 3), down, "no event is enqueued")
	})
	t.Run("the base date of the live Stages cannot be moved", func(t *testing.T) {
		r := newDatesRig(t)
		r.store.EXPECT().SetKeyDates(gomock.Any(), gomock.Any()).Return(r.tender, nil)
		r.store.EXPECT().SetLiveStageBaseDates(gomock.Any(), r.tender.TenantID, r.tender.ID, deadline).Return(down)
		assert.ErrorIs(t, r.svc.Correct(context.Background(), r.tender, lifecycle.DeadlineSubmission, deadline, 3), down, "no event is enqueued")
	})
	t.Run("a submission deadline announces its move and the changed details", func(t *testing.T) {
		r := newDatesRig(t)
		r.store.EXPECT().SetKeyDates(gomock.Any(), gomock.Any()).Return(r.tender, nil)
		r.store.EXPECT().SetLiveStageBaseDates(gomock.Any(), r.tender.TenantID, r.tender.ID, deadline).Return(nil)
		r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
			require.Len(t, events, 2)
			assert.Equal(t, lifecycle.EventDeadlineMoved, events[0].Type)
			assert.Equal(t, lifecycle.EventDetailsChanged, events[1].Type)
			return nil
		})
		require.NoError(t, r.svc.Correct(context.Background(), r.tender, lifecycle.DeadlineSubmission, deadline, 3))
	})
}

func TestDatesConfirmationStopsAtTheFirstFailure(t *testing.T) {
	down := errors.New("database down")

	t.Run("a Tender with no submission deadline announces nothing", func(t *testing.T) {
		r := newDatesRig(t)
		require.NoError(t, r.svc.Confirmed(context.Background(), r.tender, 3))
	})
	t.Run("the base date of the live Stages cannot be moved", func(t *testing.T) {
		r := newDatesRig(t)
		r.tender.SubmissionDeadline = &deadline
		r.store.EXPECT().SetLiveStageBaseDates(gomock.Any(), r.tender.TenantID, r.tender.ID, deadline).Return(down)
		assert.ErrorIs(t, r.svc.Confirmed(context.Background(), r.tender, 3), down, "no event is enqueued")
	})
	t.Run("the move is announced with the confirmation as its source", func(t *testing.T) {
		r := newDatesRig(t)
		r.tender.SubmissionDeadline = &deadline
		r.store.EXPECT().SetLiveStageBaseDates(gomock.Any(), r.tender.TenantID, r.tender.ID, deadline).Return(nil)
		r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
			require.Len(t, events, 2)
			assert.Equal(t, lifecycle.EventDeadlineMoved, events[0].Type)
			assert.Equal(t, lifecycle.SourceAddendumConfirmation, events[0].Payload.(map[string]any)["source"])
			return nil
		})
		require.NoError(t, r.svc.Confirmed(context.Background(), r.tender, 3))
	})
}

func TestDatesExtractionStopsAtTheFirstFailure(t *testing.T) {
	down := errors.New("database down")
	dates := map[string]time.Time{lifecycle.DeadlineSubmission: deadline}

	t.Run("dates the Tender already holds change nothing", func(t *testing.T) {
		r := newDatesRig(t)
		r.tender.SubmissionDeadline = &deadline
		source, err := r.svc.Extracted(context.Background(), r.tender, dates, 3)
		require.NoError(t, err)
		assert.Nil(t, source)
	})
	t.Run("the copy cannot be stored", func(t *testing.T) {
		r := newDatesRig(t)
		r.store.EXPECT().SetKeyDates(gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, down)
		_, err := r.svc.Extracted(context.Background(), r.tender, dates, 3)
		assert.ErrorIs(t, err, down)
	})
	t.Run("the changed details cannot be announced", func(t *testing.T) {
		r := newDatesRig(t)
		r.store.EXPECT().SetKeyDates(gomock.Any(), gomock.Any()).Return(r.tender, nil)
		r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(down)
		_, err := r.svc.Extracted(context.Background(), r.tender, dates, 3)
		assert.ErrorIs(t, err, down)
	})
	t.Run("a first deadline sets the base date of Stages started without one", func(t *testing.T) {
		r := newDatesRig(t)
		out := r.tender
		out.SubmissionDeadline = &deadline
		r.store.EXPECT().SetKeyDates(gomock.Any(), gomock.Any()).Return(out, nil)
		r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
		r.store.EXPECT().SetUnsetLiveStageBaseDates(gomock.Any(), out.TenantID, out.ID, deadline).Return(nil)
		source, err := r.svc.Extracted(context.Background(), r.tender, dates, 3)
		require.NoError(t, err)
		assert.Nil(t, source, "a first deadline has no earlier version to flag")
	})
	t.Run("a moved deadline returns the version the extraction came from", func(t *testing.T) {
		r := newDatesRig(t)
		earlier := deadline.Add(-24 * time.Hour)
		r.tender.SubmissionDeadline = &earlier
		out := r.tender
		out.SubmissionDeadline = &deadline
		version := uuid.New()
		r.store.EXPECT().SetKeyDates(gomock.Any(), gomock.Any()).Return(out, nil)
		r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
		r.store.EXPECT().ExtractionSource(gomock.Any(), out.TenantID, out.ID).Return(&version, nil)
		source, err := r.svc.Extracted(context.Background(), r.tender, dates, 3)
		require.NoError(t, err)
		require.NotNil(t, source)
		assert.Equal(t, version, *source)
	})
}
