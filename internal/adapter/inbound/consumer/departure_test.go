package consumer

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	domlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func departureHandlers(t *testing.T) (map[string][]Handler, *lifecyclemocks.MockDepartureStore, *mocks.MockEvidenceLog) {
	t.Helper()
	ctrl := gomock.NewController(t)
	store, log := lifecyclemocks.NewMockDepartureStore(ctrl), mocks.NewMockEvidenceLog(ctrl)
	return DepartureHandlers(svclc.NewDepartureEvents(store, log)), store, log
}

func TestDepartureHandlersOpenAWindowOnTenantStateChanged(t *testing.T) {
	h, store, log := departureHandlers(t)
	tenant := uuid.New()
	changed := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	gomock.InOrder(
		store.EXPECT().LockDeparture(gomock.Any(), tenant).Return(domlc.Departure{}, domlc.ErrNotFound),
		store.EXPECT().LockDeparture(gomock.Any(), tenant).Return(domlc.Departure{TenantID: tenant, State: domlc.DepartureWindowOpen}, nil),
	)
	store.EXPECT().InsertDeparture(gomock.Any(), tenant, domlc.DepartureWindowOpen, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, tm portlc.DepartureTimes) error {
			require.NotNil(t, tm.WindowOpenedAt)
			assert.True(t, tm.WindowOpenedAt.Equal(changed))
			return nil
		})
	log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)

	_, err := h["TenantStateChanged"][0].Apply(context.Background(),
		testEvent("TenantStateChanged", tenant, `{"status":"cancelled","changed_at":"2027-01-02T03:04:05Z"}`), nil)
	require.NoError(t, err)
}

func TestDepartureHandlersStartDestructionOnTenantMembershipsPurged(t *testing.T) {
	h, store, log := departureHandlers(t)
	tenant := uuid.New()
	store.EXPECT().LockDeparture(gomock.Any(), tenant).Return(domlc.Departure{TenantID: tenant, State: domlc.DepartureClosed}, nil)
	purged := testEvent("TenantMembershipsPurged", tenant, `{"tenant_id":"`+tenant.String()+`","actor_id":"`+uuid.NewString()+`"}`)
	purged.Time = time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	store.EXPECT().MoveDeparture(gomock.Any(), tenant, domlc.DepartureClosed, domlc.DepartureDestroying, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _, _ string, tm portlc.DepartureTimes) (bool, error) {
			require.NotNil(t, tm.PurgedEventID)
			assert.Equal(t, purged.ID, tm.PurgedEventID.String(), "the envelope id authorises the key destruction (§19.6 step 1)")
			return true, nil
		})
	log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)

	_, err := h["TenantMembershipsPurged"][0].Apply(context.Background(), purged, nil)
	require.NoError(t, err, "the Organization Service's purge payload carries no time, so the envelope's time stands for it")
}

func TestDepartureHandlersRefuseAPurgeWhoseEnvelopeIdIsNoUUID(t *testing.T) {
	h, _, _ := departureHandlers(t)
	tenant := uuid.New()
	purged := testEvent("TenantMembershipsPurged", tenant, `{"tenant_id":"`+tenant.String()+`"}`)
	purged.Time, purged.ID = time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC), "not-a-uuid"
	_, err := h["TenantMembershipsPurged"][0].Apply(context.Background(), purged, nil)
	assert.ErrorIs(t, err, ErrPoison, "a destruction is authorised only by an event the register can name")
}

func TestDepartureHandlersRefuseWhatTheyCannotRead(t *testing.T) {
	h, _, _ := departureHandlers(t)
	tenant := uuid.New()
	nobody := testEvent("TenantMembershipsPurged", uuid.Nil, `{}`)
	nobody.Time = time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	for eventType, bad := range map[string][]Event{
		"TenantStateChanged": {
			testEvent("TenantStateChanged", tenant, `{`),
			testEvent("TenantStateChanged", uuid.Nil, `{"status":"cancelled","changed_at":"2027-01-02T03:04:05Z"}`),
			testEvent("TenantStateChanged", tenant, `{"status":"cancelled"}`),
		},
		"TenantMembershipsPurged": {testEvent("TenantMembershipsPurged", tenant, `{}`), testEvent("TenantMembershipsPurged", tenant, `{`), nobody},
	} {
		for _, ev := range bad {
			_, err := h[eventType][0].Apply(context.Background(), ev, nil)
			assert.ErrorIs(t, err, ErrPoison, eventType)
		}
	}
}
