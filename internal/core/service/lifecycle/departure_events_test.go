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

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type depEvRig struct {
	svc     *DepartureEvents
	store   *lifecyclemocks.MockDepartureStore
	tenant  uuid.UUID
	entries []evidence.Draft
	// row is the departure row the store holds; nil is a tenant with none.
	row *lifecycle.Departure
	// moved holds the (from, to, times) of the last move and inserted the state of an insert.
	moved    []string
	inserted string
	// beforeMove runs between the read of the row and the move, where another transaction could act.
	beforeMove func()
	// moveLost makes MoveDeparture answer that the row was no longer in the state it was read in.
	moveLost bool
	// insertRaced makes another transaction's insert win: the row holds that state, not the inserted one.
	insertRaced string
	times       portlc.DepartureTimes
	noted       *time.Time
	// lockErr fails the n-th read under lock (counted from 1); insertErr and moveErr fail the write.
	lockErr            func(n int) error
	insertErr, moveErr error
	locks              int
}

func newDepEvRig(t *testing.T, state string, last *time.Time) *depEvRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &depEvRig{store: lifecyclemocks.NewMockDepartureStore(ctrl), tenant: uuid.New()}
	if state != "" {
		r.row = &lifecycle.Departure{TenantID: r.tenant, State: state, LastStateChangedAt: last}
	}
	r.store.EXPECT().LockDeparture(gomock.Any(), r.tenant).DoAndReturn(func(context.Context, uuid.UUID) (lifecycle.Departure, error) {
		r.locks++
		if r.lockErr != nil {
			if err := r.lockErr(r.locks); err != nil {
				return lifecycle.Departure{}, err
			}
		}
		if r.row == nil {
			return lifecycle.Departure{}, lifecycle.ErrNotFound
		}
		return *r.row, nil
	}).AnyTimes()
	r.store.EXPECT().InsertDeparture(gomock.Any(), r.tenant, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, state string, tm portlc.DepartureTimes) error {
			if r.insertErr != nil {
				return r.insertErr
			}
			r.inserted, r.times = state, tm
			won := state
			if r.insertRaced != "" {
				won = r.insertRaced
			}
			r.row = &lifecycle.Departure{TenantID: r.tenant, State: won}
			return nil
		}).AnyTimes()
	r.store.EXPECT().MoveDeparture(gomock.Any(), r.tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, from, to string, tm portlc.DepartureTimes) (bool, error) {
			if r.beforeMove != nil {
				r.beforeMove()
			}
			if r.moveErr != nil {
				return false, r.moveErr
			}
			r.moved, r.times = []string{from, to}, tm
			return !r.moveLost, nil
		}).AnyTimes()
	r.store.EXPECT().NoteStateChange(gomock.Any(), r.tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, at time.Time) error { r.noted = &at; return nil }).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		r.entries = append(r.entries, d)
		return evidence.Entry{Draft: d}, nil
	}).AnyTimes()
	r.svc = NewDepartureEvents(r.store, log)
	return r
}

func at(sec int) time.Time { return time.Date(2027, 1, 1, 0, 0, sec, 0, time.UTC) }

func TestDepartureEventsOpensAWindowOnCancellation(t *testing.T) {
	r := newDepEvRig(t, "", nil)
	require.NoError(t, r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantCancelled, at(5)))

	assert.Equal(t, lifecycle.DepartureWindowOpen, r.inserted, "a cancelled tenant with no record gets an open window")
	require.NotNil(t, r.times.WindowOpenedAt)
	assert.True(t, r.times.WindowOpenedAt.Equal(at(5)), "the window opens at the event time")
	require.Len(t, r.entries, 1)
	assert.Equal(t, lifecycle.EntryTenantDepartureMoved, r.entries[0].EntryType)
	assert.Equal(t, r.tenant, r.entries[0].ChainKey, "the entry sits on the tenant chain")
	assert.Equal(t, lifecycle.DepartureMovedFacts("none", lifecycle.DepartureWindowOpen, lifecycle.CauseTenantCancelled), r.entries[0].Payload)
}

func TestDepartureEventsReopensAClosedWindow(t *testing.T) {
	r := newDepEvRig(t, lifecycle.DepartureClosed, nil)
	require.NoError(t, r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantCancelled, at(5)))
	assert.Equal(t, []string{lifecycle.DepartureClosed, lifecycle.DepartureWindowOpen}, r.moved)
	require.NotNil(t, r.times.WindowOpenedAt)
}

func TestDepartureEventsClosesTheWindowOnReactivation(t *testing.T) {
	for _, status := range []string{lifecycle.TenantActive, lifecycle.TenantTrial} {
		r := newDepEvRig(t, lifecycle.DepartureExportReady, nil)
		require.NoError(t, r.svc.StateChanged(context.Background(), r.tenant, status, at(5)))
		assert.Equal(t, []string{lifecycle.DepartureExportReady, lifecycle.DepartureClosed}, r.moved, status)
		assert.Nil(t, r.times.WindowOpenedAt, "closing keeps the time the window opened")
		require.Len(t, r.entries, 1)
		assert.Equal(t, lifecycle.CauseTenantReactivate, r.entries[0].Payload["cause"])
	}
}

func TestDepartureEventsIgnoresAnOlderEventThanTheLastMove(t *testing.T) {
	last := at(10)
	r := newDepEvRig(t, lifecycle.DepartureWindowOpen, &last)
	for _, sec := range []int{9, 10} {
		require.NoError(t, r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantActive, at(sec)), "LLD §19.6 rule 2")
		assert.Nil(t, r.moved, "an event no newer than the last change moves nothing: %d", sec)
		assert.Nil(t, r.noted, sec)
		assert.Empty(t, r.entries, sec)
	}
}

func TestDepartureEventsNotesAStatusThatMovesNothing(t *testing.T) {
	r := newDepEvRig(t, lifecycle.DepartureDestroying, nil)
	require.NoError(t, r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantActive, at(5)))
	assert.Nil(t, r.moved, "a destroying tenant is not reopened")
	require.NotNil(t, r.noted)
	assert.True(t, r.noted.Equal(at(5)))
	assert.Empty(t, r.entries)
}

func TestDepartureEventsKeepTheTimeOfAStatusOfATenantThatIsNotLeaving(t *testing.T) {
	for _, status := range []string{lifecycle.TenantActive, lifecycle.TenantTrial, "suspended"} {
		r := newDepEvRig(t, "", nil)
		require.NoError(t, r.svc.StateChanged(context.Background(), r.tenant, status, at(5)), status)
		assert.Equal(t, lifecycle.DepartureClosed, r.inserted, status)
		require.NotNil(t, r.times.ChangedAt, status)
		assert.True(t, r.times.ChangedAt.Equal(at(5)), status)
		assert.Nil(t, r.times.WindowOpenedAt, "no window opened: %s", status)
		require.NotNil(t, r.noted, "a row that a concurrent event inserted keeps the later time: %s", status)
		assert.True(t, r.noted.Equal(at(5)), status)
		assert.Empty(t, r.entries, "no departure moved: %s", status)
	}
}

func TestDepartureEventsRetryAStatusWhoseFirstRowAnotherEventInserted(t *testing.T) {
	r := newDepEvRig(t, "", nil)
	r.insertRaced = lifecycle.DepartureWindowOpen
	err := r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantActive, at(5))
	require.ErrorIs(t, err, errDepartureMoved, "the event is judged again against the window, which it may close")
	assert.Nil(t, r.noted)
	assert.Empty(t, r.entries)
}

func TestDepartureEventsRecordTheFirstWindowOfATenantAsMovedFromNone(t *testing.T) {
	opened := at(1)
	for name, tc := range map[string]struct {
		windowOpenedAt *time.Time
		from           string
	}{
		"a tenant that never had a window": {nil, "none"},
		"a tenant whose window closed":     {&opened, lifecycle.DepartureClosed},
	} {
		t.Run(name, func(t *testing.T) {
			last := at(3)
			r := newDepEvRig(t, lifecycle.DepartureClosed, &last)
			r.row.WindowOpenedAt = tc.windowOpenedAt
			require.NoError(t, r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantCancelled, at(5)))
			assert.Equal(t, []string{lifecycle.DepartureClosed, lifecycle.DepartureWindowOpen}, r.moved)
			require.Len(t, r.entries, 1)
			assert.Equal(t, tc.from, r.entries[0].Payload["from_state"])
		})
	}
}

func TestDepartureEventsStartsDestructionOnPurge(t *testing.T) {
	for _, state := range []string{lifecycle.DepartureWindowOpen, lifecycle.DepartureExportReady, lifecycle.DepartureClosed} {
		r := newDepEvRig(t, state, nil)
		require.NoError(t, r.svc.MembershipsPurged(context.Background(), r.tenant, at(5), depEvPurged))
		assert.Equal(t, []string{state, lifecycle.DepartureDestroying}, r.moved, state)
		require.NotNil(t, r.times.DestructionStartedAt)
		require.NotNil(t, r.times.PurgedEventID, "the event that authorises the key destruction is kept (§19.6 step 1)")
		assert.Equal(t, depEvPurged, *r.times.PurgedEventID)
		require.Len(t, r.entries, 1)
		assert.Equal(t, lifecycle.CauseMembershipsPurge, r.entries[0].Payload["cause"])
	}
}

// depEvPurged is the envelope id of the TenantMembershipsPurged these tests deliver.
var depEvPurged = uuid.MustParse("01900000-0000-7000-8000-0000000000aa")

func TestDepartureEventsStartsDestructionForATenantWithNoRecord(t *testing.T) {
	r := newDepEvRig(t, "", nil)
	require.NoError(t, r.svc.MembershipsPurged(context.Background(), r.tenant, at(5), depEvPurged))
	assert.Equal(t, lifecycle.DepartureDestroying, r.inserted, "a purge of a tenant that never had a window still destroys")
	require.NotNil(t, r.times.PurgedEventID)
	assert.Equal(t, depEvPurged, *r.times.PurgedEventID)
	require.Len(t, r.entries, 1)
}

func TestDepartureEventsAcceptsARepeatedPurge(t *testing.T) {
	for _, state := range []string{lifecycle.DepartureDestroying, lifecycle.DepartureDestroyed} {
		r := newDepEvRig(t, state, nil)
		require.NoError(t, r.svc.MembershipsPurged(context.Background(), r.tenant, at(5), depEvPurged))
		assert.Nil(t, r.moved, state)
		assert.Empty(t, r.entries, state)
	}
}

func TestDepartureEventsDoNotLoseAMoveThatFoundItsRowMovedAway(t *testing.T) {
	r := newDepEvRig(t, lifecycle.DepartureWindowOpen, nil)
	interleaved := false
	r.beforeMove = func() { interleaved, r.moveLost = true, true }
	err := r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantActive, at(5))
	require.True(t, interleaved, "the other transaction acted between the read and the move")
	require.ErrorIs(t, err, errDepartureMoved, "the event is retried against the row as it now is, not dropped")
	assert.Empty(t, r.entries, "no entry for a move that did not happen")

	r = newDepEvRig(t, lifecycle.DepartureClosed, nil)
	r.beforeMove = func() { r.moveLost = true }
	require.ErrorIs(t, r.svc.MembershipsPurged(context.Background(), r.tenant, at(5), depEvPurged), errDepartureMoved)
	assert.Empty(t, r.entries)
}

func TestDepartureEventsDoNotLoseAFirstRowAnotherTransactionInsertedFirst(t *testing.T) {
	r := newDepEvRig(t, "", nil)
	r.insertRaced = lifecycle.DepartureDestroying
	err := r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantCancelled, at(5))
	require.ErrorIs(t, err, errDepartureMoved, "the insert did nothing, so the window did not open")
	assert.Empty(t, r.entries)
}

func TestDepartureEventsAnswerAFailedReadOrWrite(t *testing.T) {
	down := errors.New("db down")
	cases := map[string]struct {
		state string
		arm   func(r *depEvRig)
		run   func(r *depEvRig) error
	}{
		"a failed read before a status": {"window_open", func(r *depEvRig) { r.lockErr = func(int) error { return down } },
			func(r *depEvRig) error {
				return r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantActive, at(5))
			}},
		"a failed read before a purge": {"window_open", func(r *depEvRig) { r.lockErr = func(int) error { return down } },
			func(r *depEvRig) error {
				return r.svc.MembershipsPurged(context.Background(), r.tenant, at(5), depEvPurged)
			}},
		"a failed first insert": {"", func(r *depEvRig) { r.insertErr = down },
			func(r *depEvRig) error {
				return r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantCancelled, at(5))
			}},
		"a failed read after the first insert": {"", func(r *depEvRig) {
			r.lockErr = func(n int) error {
				if n == 2 {
					return down
				}
				return nil
			}
		}, func(r *depEvRig) error {
			return r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantCancelled, at(5))
		}},
		"a failed first insert of a tenant that is not leaving": {"", func(r *depEvRig) { r.insertErr = down },
			func(r *depEvRig) error {
				return r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantActive, at(5))
			}},
		"a failed read after that insert": {"", func(r *depEvRig) {
			r.lockErr = func(n int) error {
				if n == 2 {
					return down
				}
				return nil
			}
		}, func(r *depEvRig) error {
			return r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantActive, at(5))
		}},
		"a failed move": {"window_open", func(r *depEvRig) { r.moveErr = down },
			func(r *depEvRig) error {
				return r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantActive, at(5))
			}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newDepEvRig(t, tc.state, nil)
			tc.arm(r)
			assert.ErrorIs(t, tc.run(r), down)
			assert.Empty(t, r.entries, "a failed move leaves no evidence entry")
		})
	}
}

func TestDepartureEventsOnlyNoteACancellationOfATenantAlreadyLeaving(t *testing.T) {
	for _, state := range []string{lifecycle.DepartureWindowOpen, lifecycle.DepartureExportReady, lifecycle.DepartureDestroying, lifecycle.DepartureDestroyed} {
		r := newDepEvRig(t, state, nil)
		require.NoError(t, r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantCancelled, at(5)), state)
		assert.Nil(t, r.moved, state)
		require.NotNil(t, r.noted, state)
		assert.True(t, r.noted.Equal(at(5)), state)
		assert.Empty(t, r.entries, state)
	}
}

func TestDepartureEventsCountAnInsertLostToTheSameStateAsDone(t *testing.T) {
	r := newDepEvRig(t, "", nil)
	r.insertRaced = lifecycle.DepartureWindowOpen
	require.NoError(t, r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantCancelled, at(5)))
	assert.Equal(t, lifecycle.DepartureWindowOpen, r.inserted)
	require.Len(t, r.entries, 1)
}
