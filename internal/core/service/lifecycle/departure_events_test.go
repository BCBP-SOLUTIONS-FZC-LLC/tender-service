package lifecycle

import (
	"context"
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
	times    portlc.DepartureTimes
	noted    *time.Time
}

func newDepEvRig(t *testing.T, state string, last *time.Time) *depEvRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &depEvRig{store: lifecyclemocks.NewMockDepartureStore(ctrl), tenant: uuid.New()}
	if state != "" {
		r.row = &lifecycle.Departure{TenantID: r.tenant, State: state, LastStateChangedAt: last}
	}
	r.store.EXPECT().Departure(gomock.Any(), r.tenant).DoAndReturn(func(context.Context, uuid.UUID) (lifecycle.Departure, error) {
		if r.row == nil {
			return lifecycle.Departure{}, lifecycle.ErrNotFound
		}
		return *r.row, nil
	}).AnyTimes()
	r.store.EXPECT().InsertDeparture(gomock.Any(), r.tenant, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, state string, tm portlc.DepartureTimes) error {
			r.inserted, r.times = state, tm
			return nil
		}).AnyTimes()
	r.store.EXPECT().MoveDeparture(gomock.Any(), r.tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, from, to string, tm portlc.DepartureTimes) (bool, error) {
			r.moved, r.times = []string{from, to}, tm
			return true, nil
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
	require.NoError(t, r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantActive, at(9)), "LLD §19.6 rule 2")
	assert.Nil(t, r.moved, "an older event moves nothing")
	assert.Empty(t, r.entries)
}

func TestDepartureEventsNotesAStatusThatMovesNothing(t *testing.T) {
	r := newDepEvRig(t, lifecycle.DepartureDestroying, nil)
	require.NoError(t, r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantActive, at(5)))
	assert.Nil(t, r.moved, "a destroying tenant is not reopened")
	require.NotNil(t, r.noted)
	assert.True(t, r.noted.Equal(at(5)))
	assert.Empty(t, r.entries)
}

func TestDepartureEventsIgnoresAStatusWithoutARecord(t *testing.T) {
	r := newDepEvRig(t, "", nil)
	require.NoError(t, r.svc.StateChanged(context.Background(), r.tenant, lifecycle.TenantActive, at(5)))
	assert.Empty(t, r.inserted)
	assert.Nil(t, r.noted, "there is no row to note on")
}

func TestDepartureEventsStartsDestructionOnPurge(t *testing.T) {
	for _, state := range []string{lifecycle.DepartureWindowOpen, lifecycle.DepartureExportReady, lifecycle.DepartureClosed} {
		r := newDepEvRig(t, state, nil)
		require.NoError(t, r.svc.MembershipsPurged(context.Background(), r.tenant, at(5)))
		assert.Equal(t, []string{state, lifecycle.DepartureDestroying}, r.moved, state)
		require.NotNil(t, r.times.DestructionStartedAt)
		require.Len(t, r.entries, 1)
		assert.Equal(t, lifecycle.CauseMembershipsPurge, r.entries[0].Payload["cause"])
	}
}

func TestDepartureEventsStartsDestructionForATenantWithNoRecord(t *testing.T) {
	r := newDepEvRig(t, "", nil)
	require.NoError(t, r.svc.MembershipsPurged(context.Background(), r.tenant, at(5)))
	assert.Equal(t, lifecycle.DepartureDestroying, r.inserted, "a purge of a tenant that never had a window still destroys")
	require.Len(t, r.entries, 1)
}

func TestDepartureEventsAcceptsARepeatedPurge(t *testing.T) {
	for _, state := range []string{lifecycle.DepartureDestroying, lifecycle.DepartureDestroyed} {
		r := newDepEvRig(t, state, nil)
		require.NoError(t, r.svc.MembershipsPurged(context.Background(), r.tenant, at(5)))
		assert.Nil(t, r.moved, state)
		assert.Empty(t, r.entries, state)
	}
}
