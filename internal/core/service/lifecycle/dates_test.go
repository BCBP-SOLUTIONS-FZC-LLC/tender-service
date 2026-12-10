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
		require.NoError(t, r.svc.Correct(context.Background(), r.tender, lifecycle.DeadlineSubmission, deadline, 3, nil))
	})
	t.Run("the copy cannot be stored", func(t *testing.T) {
		r := newDatesRig(t)
		r.store.EXPECT().SetKeyDates(gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, down)
		assert.ErrorIs(t, r.svc.Correct(context.Background(), r.tender, lifecycle.DeadlineSubmission, deadline, 3, nil), down, "no event is enqueued")
	})
	t.Run("the base date of the live Stages cannot be moved", func(t *testing.T) {
		r := newDatesRig(t)
		r.store.EXPECT().SetKeyDates(gomock.Any(), gomock.Any()).Return(r.tender, nil)
		r.store.EXPECT().SetLiveStageBaseDates(gomock.Any(), r.tender.TenantID, r.tender.ID, deadline).Return(down)
		assert.ErrorIs(t, r.svc.Correct(context.Background(), r.tender, lifecycle.DeadlineSubmission, deadline, 3, nil), down, "no event is enqueued")
	})
	t.Run("a submission deadline announces its move and the changed details", func(t *testing.T) {
		r := newDatesRig(t)
		r.store.EXPECT().SetKeyDates(gomock.Any(), gomock.Any()).Return(r.tender, nil)
		r.store.EXPECT().SetLiveStageBaseDates(gomock.Any(), r.tender.TenantID, r.tender.ID, deadline).Return(nil)
		r.store.EXPECT().WorkingDepartments(gomock.Any(), r.tender.TenantID, r.tender.ID).Return(nil, nil)
		r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
			require.Len(t, events, 2)
			assert.Equal(t, lifecycle.EventDeadlineMoved, events[0].Type)
			assert.Equal(t, lifecycle.EventDetailsChanged, events[1].Type)
			return nil
		})
		require.NoError(t, r.svc.Correct(context.Background(), r.tender, lifecycle.DeadlineSubmission, deadline, 3, nil))
	})
}

func TestDatesConfirmationStopsAtTheFirstFailure(t *testing.T) {
	down := errors.New("database down")

	t.Run("a Tender with no submission deadline announces nothing", func(t *testing.T) {
		r := newDatesRig(t)
		require.NoError(t, r.svc.Confirmed(context.Background(), r.tender, 3, nil))
	})
	t.Run("the base date of the live Stages cannot be moved", func(t *testing.T) {
		r := newDatesRig(t)
		r.tender.SubmissionDeadline = &deadline
		r.store.EXPECT().SetLiveStageBaseDates(gomock.Any(), r.tender.TenantID, r.tender.ID, deadline).Return(down)
		assert.ErrorIs(t, r.svc.Confirmed(context.Background(), r.tender, 3, nil), down, "no event is enqueued")
	})
	t.Run("the move is announced with the confirmation as its source", func(t *testing.T) {
		r := newDatesRig(t)
		r.tender.SubmissionDeadline = &deadline
		r.store.EXPECT().SetLiveStageBaseDates(gomock.Any(), r.tender.TenantID, r.tender.ID, deadline).Return(nil)
		r.store.EXPECT().WorkingDepartments(gomock.Any(), r.tender.TenantID, r.tender.ID).Return(nil, nil)
		r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
			require.Len(t, events, 2)
			assert.Equal(t, lifecycle.EventDeadlineMoved, events[0].Type)
			assert.Equal(t, lifecycle.SourceAddendumConfirmation, events[0].Payload.(map[string]any)["source"])
			return nil
		})
		require.NoError(t, r.svc.Confirmed(context.Background(), r.tender, 3, nil))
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

// movedRecipients runs the date write named by move and returns the recipients of the TenderDeadlineMoved it enqueues.
func movedRecipients(t *testing.T, r *datesRig, move func(*Dates) error) any {
	t.Helper()
	var got any
	r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
		require.Equal(t, lifecycle.EventDeadlineMoved, events[0].Type)
		got = events[0].Payload.(map[string]any)["recipients"]
		return nil
	})
	require.NoError(t, move(r.svc))
	return got
}

func TestDatesDeadlineMovedNamesItsRecipients(t *testing.T) {
	d1, d2, u1, u2 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	corrected := func(r *datesRig, holders []uuid.UUID) func(*Dates) error {
		r.store.EXPECT().SetKeyDates(gomock.Any(), gomock.Any()).Return(r.tender, nil)
		r.store.EXPECT().SetLiveStageBaseDates(gomock.Any(), r.tender.TenantID, r.tender.ID, deadline).Return(nil)
		return func(d *Dates) error {
			return d.Correct(context.Background(), r.tender, lifecycle.DeadlineSubmission, deadline, 3, holders)
		}
	}
	confirmed := func(r *datesRig, holders []uuid.UUID) func(*Dates) error {
		r.tender.SubmissionDeadline = &deadline
		r.store.EXPECT().SetLiveStageBaseDates(gomock.Any(), r.tender.TenantID, r.tender.ID, deadline).Return(nil)
		return func(d *Dates) error { return d.Confirmed(context.Background(), r.tender, 3, holders) }
	}
	writes := []struct {
		name  string
		write func(*datesRig, []uuid.UUID) func(*Dates) error
	}{{"a correction", corrected}, {"a confirmation", confirmed}}

	for _, w := range writes {
		name, write := w.name, w.write
		t.Run(name+" on an ordinary Tender names the working departments", func(t *testing.T) {
			r := newDatesRig(t)
			move := write(r, []uuid.UUID{u1})
			r.store.EXPECT().WorkingDepartments(gomock.Any(), r.tender.TenantID, r.tender.ID).Return([]uuid.UUID{d1, d2}, nil)
			assert.Equal(t, []map[string]any{{"kind": "department", "id": d1.String()}, {"kind": "department", "id": d2.String()}},
				movedRecipients(t, r, move))
		})
		t.Run(name+" on an ordinary Tender with no working department names no one", func(t *testing.T) {
			r := newDatesRig(t)
			move := write(r, nil)
			r.store.EXPECT().WorkingDepartments(gomock.Any(), r.tender.TenantID, r.tender.ID).Return(nil, nil)
			assert.Equal(t, []map[string]any{}, movedRecipients(t, r, move), "an empty list, never null")
		})
		t.Run(name+" on a restricted Tender names the grant holders and reads no department", func(t *testing.T) {
			r := newDatesRig(t)
			r.tender.Restricted = true
			move := write(r, []uuid.UUID{u1, u2})
			assert.Equal(t, []map[string]any{{"kind": "user", "id": u1.String()}, {"kind": "user", "id": u2.String()}}, movedRecipients(t, r, move))
		})
		t.Run(name+" on a restricted Tender with no confirmed holder names no one", func(t *testing.T) {
			r := newDatesRig(t)
			r.tender.Restricted = true
			move := write(r, nil)
			assert.Equal(t, []map[string]any{}, movedRecipients(t, r, move))
		})
		t.Run(name+" stops when the working departments cannot be read", func(t *testing.T) {
			r := newDatesRig(t)
			move := write(r, nil)
			down := errors.New("database down")
			r.store.EXPECT().WorkingDepartments(gomock.Any(), r.tender.TenantID, r.tender.ID).Return(nil, down)
			assert.ErrorIs(t, move(r.svc), down, "no event is enqueued")
		})
	}
}
