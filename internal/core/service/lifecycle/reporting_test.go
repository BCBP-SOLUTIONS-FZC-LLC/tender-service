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

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type reportingEnv struct {
	svc        *Reporting
	tenders    *lifecyclemocks.MockExportStore
	authoring  *authoringmocks.MockExportStore
	commercial *commercialmocks.MockExportStore
	// inSnapshot is true while the fake transaction runs its function.
	inSnapshot *bool
	asOf       time.Time
	id         identity.Identity
}

func newReportingEnv(t *testing.T) *reportingEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	inSnapshot := new(bool)
	tx := mocks.NewMockSnapshotRunner(ctrl)
	tx.EXPECT().RunSnapshot(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, fn func(context.Context) error) error {
		*inSnapshot = true
		defer func() { *inSnapshot = false }()
		return fn(ctx)
	}).AnyTimes()
	e := &reportingEnv{
		tenders: lifecyclemocks.NewMockExportStore(ctrl), authoring: authoringmocks.NewMockExportStore(ctrl),
		commercial: commercialmocks.NewMockExportStore(ctrl), inSnapshot: inSnapshot,
		asOf: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC),
		id:   identity.Identity{TenantID: uuid.New(), UserID: uuid.Nil, System: true},
	}
	e.svc = NewReporting(tx, e.tenders, e.authoring, e.commercial)
	e.tenders.EXPECT().SnapshotTime(gomock.Any()).DoAndReturn(func(context.Context) (time.Time, error) {
		assert.True(t, *inSnapshot, "as_of is read inside the snapshot transaction")
		return e.asOf, nil
	}).AnyTimes()
	return e
}

// sortedIDs is n ascending ids, so a page's last id is its cursor.
func sortedIDs(n int) []uuid.UUID {
	ids := make([]uuid.UUID, n)
	for i := range ids {
		ids[i] = uuid.UUID{byte(i + 1)}
	}
	return ids
}

func TestReportingPageReadsTheKindInsideOneSnapshotAndTrimsTheProbeRow(t *testing.T) {
	ids := sortedIDs(3)
	after := uuid.UUID{0xF0}
	tests := []struct {
		kind  ExportKind
		setup func(e *reportingEnv, check func() bool)
		got   func(p ExportPage) int
	}{
		{ExportTender, func(e *reportingEnv, check func() bool) {
			e.tenders.EXPECT().ExportTenders(gomock.Any(), e.id.TenantID, &after, 3).DoAndReturn(
				func(context.Context, uuid.UUID, *uuid.UUID, int) ([]portlc.ExportTender, error) {
					assert.True(t, check(), "the read runs inside the snapshot transaction")
					return []portlc.ExportTender{{ID: ids[0]}, {ID: ids[1]}, {ID: ids[2]}}, nil
				})
		}, func(p ExportPage) int { return len(p.Tenders) }},
		{ExportDeliverable, func(e *reportingEnv, check func() bool) {
			e.authoring.EXPECT().ExportDeliverables(gomock.Any(), e.id.TenantID, &after, 3).DoAndReturn(
				func(context.Context, uuid.UUID, *uuid.UUID, int) ([]portauth.ExportDeliverable, error) {
					assert.True(t, check())
					return []portauth.ExportDeliverable{{ID: ids[0]}, {ID: ids[1]}, {ID: ids[2]}}, nil
				})
		}, func(p ExportPage) int { return len(p.Deliverables) }},
		{ExportSection, func(e *reportingEnv, check func() bool) {
			e.authoring.EXPECT().ExportSections(gomock.Any(), e.id.TenantID, &after, 3).DoAndReturn(
				func(context.Context, uuid.UUID, *uuid.UUID, int) ([]portauth.ExportSection, error) {
					assert.True(t, check())
					return []portauth.ExportSection{{ID: ids[0]}, {ID: ids[1]}, {ID: ids[2]}}, nil
				})
		}, func(p ExportPage) int { return len(p.Sections) }},
		{ExportRecord, func(e *reportingEnv, check func() bool) {
			e.commercial.EXPECT().ExportRecords(gomock.Any(), e.id.TenantID, &after, 3).DoAndReturn(
				func(context.Context, uuid.UUID, *uuid.UUID, int) ([]portcomm.ExportRecord, error) {
					assert.True(t, check())
					return []portcomm.ExportRecord{{ID: ids[0]}, {ID: ids[1]}, {ID: ids[2]}}, nil
				})
		}, func(p ExportPage) int { return len(p.Records) }},
		{ExportOutcome, func(e *reportingEnv, check func() bool) {
			e.commercial.EXPECT().ExportOutcomes(gomock.Any(), e.id.TenantID, &after, 3).DoAndReturn(
				func(context.Context, uuid.UUID, *uuid.UUID, int) ([]commercial.Outcome, error) {
					assert.True(t, check())
					return []commercial.Outcome{{ID: ids[0]}, {ID: ids[1]}, {ID: ids[2]}}, nil
				})
		}, func(p ExportPage) int { return len(p.Outcomes) }},
	}
	for _, tt := range tests {
		t.Run(string(tt.kind), func(t *testing.T) {
			e := newReportingEnv(t)
			tt.setup(e, func() bool { return *e.inSnapshot })
			page, err := e.svc.Page(context.Background(), e.id, tt.kind, &after, 2)
			require.NoError(t, err)
			assert.Equal(t, tt.kind, page.Kind)
			assert.Equal(t, e.asOf, page.AsOf, "as_of is the database's time of the snapshot transaction")
			assert.Equal(t, 2, tt.got(page), "the probe row is not part of the page")
			require.NotNil(t, page.Next)
			assert.Equal(t, ids[1], *page.Next, "the next page starts after the last item of this one")
		})
	}
}

func TestReportingPageOfTheLastPageHasNoCursor(t *testing.T) {
	e := newReportingEnv(t)
	ids := sortedIDs(2)
	e.tenders.EXPECT().ExportTenders(gomock.Any(), e.id.TenantID, (*uuid.UUID)(nil), 501).
		Return([]portlc.ExportTender{{ID: ids[0]}, {ID: ids[1]}}, nil)
	page, err := e.svc.Page(context.Background(), e.id, ExportTender, nil, 500)
	require.NoError(t, err)
	assert.Len(t, page.Tenders, 2)
	assert.Nil(t, page.Next)
}

func TestReportingPageOfNoRowsIsEmptyWithNoCursor(t *testing.T) {
	e := newReportingEnv(t)
	e.commercial.EXPECT().ExportOutcomes(gomock.Any(), e.id.TenantID, (*uuid.UUID)(nil), 11).Return(nil, nil)
	page, err := e.svc.Page(context.Background(), e.id, ExportOutcome, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, page.Outcomes)
	assert.Nil(t, page.Next)
}

func TestReportingPageOfExchangeRatesIsOneItemWithNoCursor(t *testing.T) {
	e := newReportingEnv(t)
	want := portcomm.ExportExchangeRates{BaseCurrency: new("AED"), SettingsVersion: 4,
		Rates: []commercial.ExchangeRate{{Currency: "USD", Rate: "3.6725", AsOf: "2026-12-19"}}}
	e.commercial.EXPECT().ExportExchangeRates(gomock.Any(), e.id.TenantID).DoAndReturn(
		func(context.Context, uuid.UUID) (portcomm.ExportExchangeRates, error) {
			assert.True(t, *e.inSnapshot, "the settings row is read inside the snapshot transaction")
			return want, nil
		})
	after := uuid.New()
	page, err := e.svc.Page(context.Background(), e.id, ExportExchangeRates, &after, 1)
	require.NoError(t, err)
	assert.Equal(t, ExportExchangeRates, page.Kind)
	require.NotNil(t, page.ExchangeRates, "always one page of one item, whatever the cursor and limit (§7.6.13 item 2)")
	assert.Equal(t, want, *page.ExchangeRates)
	assert.Nil(t, page.Next)
	assert.Equal(t, e.asOf, page.AsOf)
}

func TestReportingPageOfExchangeRatesAnswersAStoreFailure(t *testing.T) {
	e := newReportingEnv(t)
	boom := errors.New("boom")
	e.commercial.EXPECT().ExportExchangeRates(gomock.Any(), e.id.TenantID).Return(portcomm.ExportExchangeRates{}, boom)
	_, err := e.svc.Page(context.Background(), e.id, ExportExchangeRates, nil, 10)
	require.ErrorIs(t, err, boom)
}

func TestReportingPageAnswersAStoreFailure(t *testing.T) {
	e := newReportingEnv(t)
	boom := errors.New("boom")
	e.authoring.EXPECT().ExportSections(gomock.Any(), e.id.TenantID, (*uuid.UUID)(nil), 11).Return(nil, boom)
	_, err := e.svc.Page(context.Background(), e.id, ExportSection, nil, 10)
	require.ErrorIs(t, err, boom)
}

func TestReportingPageRefusesAnUnknownKind(t *testing.T) {
	e := newReportingEnv(t)
	_, err := e.svc.Page(context.Background(), e.id, ExportKind("vendor"), nil, 10)
	coded, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.ValidationFailed, coded.Code)
}
