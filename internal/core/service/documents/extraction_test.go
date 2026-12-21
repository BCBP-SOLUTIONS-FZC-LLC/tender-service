package documents

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestExtractionsReportTheirItemResults(t *testing.T) {
	with := func(result string) map[string]int {
		return map[string]int{port.ItemSkipped: 0, port.ItemRetry: 0, port.ItemTerminal: 0, result: 1}
	}
	// results runs the job over one claimed Tender whose first read, the Tender lock, answers tender and lockErr.
	results := func(t *testing.T, tender lifecycle.Tender, lockErr error, setup func(requests *lifecyclemocks.MockExtractions, failures *lifecyclemocks.MockFailureRecorder)) map[string]int {
		t.Helper()
		ctrl := gomock.NewController(t)
		requests, tx, log := lifecyclemocks.NewMockExtractions(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockLogger(ctrl)
		tenders, failures := lifecyclemocks.NewMockTenderAccess(ctrl), lifecyclemocks.NewMockFailureRecorder(ctrl)
		tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
		log.EXPECT().Error("extraction call failed", gomock.Any()).AnyTimes()
		requests.EXPECT().Unanswered(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
		tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), gomock.Any()).Return(tender, lockErr)
		claim := portlc.ExtractionClaim{TenantID: uuid.New(), TenderID: uuid.New()}
		requests.EXPECT().Claim(gomock.Any(), 10, time.Minute).Return([]portlc.ExtractionClaim{claim}, nil)
		setup(requests, failures)
		cfg := ExtractionConfig{Batch: 10, Lease: time.Minute, Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 3}}
		job := NewExtractions(cfg, ExtractionDeps{Tx: tx, Tenders: tenders, Requests: requests, Failures: failures, Log: log})
		ctx, items := port.WithItemResults(context.Background())

		n, err := job.RunOnce(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		return items.Counts()
	}

	t.Run("a closed Tender is skipped", func(t *testing.T) {
		got := results(t, lifecycle.Tender{State: lifecycle.StateLost}, nil, func(requests *lifecyclemocks.MockExtractions, _ *lifecyclemocks.MockFailureRecorder) {
			requests.EXPECT().Clear(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		})
		assert.Equal(t, with(port.ItemSkipped), got)
	})
	t.Run("a failure under its bound is retry", func(t *testing.T) {
		got := results(t, lifecycle.Tender{}, assert.AnError, func(requests *lifecyclemocks.MockExtractions, _ *lifecyclemocks.MockFailureRecorder) {
			requests.EXPECT().Failed(gomock.Any(), gomock.Any(), gomock.Any(), time.Second, time.Minute).Return(1, nil)
		})
		assert.Equal(t, with(port.ItemRetry), got)
	})
	t.Run("a failure at its bound is terminal", func(t *testing.T) {
		got := results(t, lifecycle.Tender{}, assert.AnError, func(requests *lifecyclemocks.MockExtractions, failures *lifecyclemocks.MockFailureRecorder) {
			requests.EXPECT().Failed(gomock.Any(), gomock.Any(), gomock.Any(), time.Second, time.Minute).Return(3, nil)
			failures.EXPECT().Record(gomock.Any(), gomock.Any()).Return(nil)
			requests.EXPECT().Clear(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		})
		assert.Equal(t, with(port.ItemTerminal), got)
	})
}

func TestExtractionsCountEachCallByItsResult(t *testing.T) {
	prof, err := profile.Parse([]byte(`{"version":"1","extraction_schemas":{"tender_kti":{"fields":[{"field_key":"bid_bond","group":"returnables"}]}}}`))
	require.NoError(t, err)
	type rig struct {
		requests  *lifecyclemocks.MockExtractions
		failures  *lifecyclemocks.MockFailureRecorder
		tenders   *lifecyclemocks.MockTenderAccess
		keys      *docmocks.MockKeyStore
		ent       *mocks.MockEntitlementSource
		profiles  *mocks.MockProfileSource
		extractor *docmocks.MockExtractor
	}
	tests := []struct {
		name    string
		tender  lifecycle.Tender
		lockErr error
		setup   func(r rig)
		want    string
	}{
		{name: "a call the subsystem accepts", want: "extraction/accepted", setup: func(r rig) {
			r.keys.EXPECT().IndexedVersions(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			r.tenders.EXPECT().WorkingDepartments(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			r.ent.EXPECT().Get(gomock.Any(), gomock.Any()).Return(port.Entitlements{}, nil)
			r.profiles.EXPECT().Latest(gomock.Any(), gomock.Any()).Return(prof, nil)
			r.extractor.EXPECT().StartExtraction(gomock.Any(), gomock.Any()).Return(nil)
			r.requests.EXPECT().Called(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		}},
		{name: "a call skipped for a closed Tender", tender: lifecycle.Tender{State: lifecycle.StateLost}, want: "extraction/" + port.ItemSkipped,
			setup: func(r rig) { r.requests.EXPECT().Clear(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil) }},
		{name: "a failure under its bound", lockErr: assert.AnError, want: "extraction/" + port.ItemRetry, setup: func(r rig) {
			r.requests.EXPECT().Failed(gomock.Any(), gomock.Any(), gomock.Any(), time.Second, time.Minute).Return(1, nil)
		}},
		{name: "a failure at its bound", lockErr: assert.AnError, want: "extraction/" + port.ItemTerminal, setup: func(r rig) {
			r.requests.EXPECT().Failed(gomock.Any(), gomock.Any(), gomock.Any(), time.Second, time.Minute).Return(3, nil)
			r.failures.EXPECT().Record(gomock.Any(), gomock.Any()).Return(nil)
			r.requests.EXPECT().Clear(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			r := rig{lifecyclemocks.NewMockExtractions(ctrl), lifecyclemocks.NewMockFailureRecorder(ctrl), lifecyclemocks.NewMockTenderAccess(ctrl),
				docmocks.NewMockKeyStore(ctrl), mocks.NewMockEntitlementSource(ctrl), mocks.NewMockProfileSource(ctrl), docmocks.NewMockExtractor(ctrl)}
			tx, log := mocks.NewMockTransactor(ctrl), mocks.NewMockLogger(ctrl)
			tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
			log.EXPECT().Error("extraction call failed", gomock.Any()).AnyTimes()
			r.requests.EXPECT().Unanswered(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			r.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), gomock.Any()).Return(tt.tender, tt.lockErr)
			claim := portlc.ExtractionClaim{TenantID: uuid.New(), TenderID: uuid.New()}
			r.requests.EXPECT().Claim(gomock.Any(), 10, time.Minute).Return([]portlc.ExtractionClaim{claim}, nil)
			tt.setup(r)
			cfg := ExtractionConfig{Batch: 10, Lease: time.Minute, Policy: lifecycle.RetryPolicy{Base: time.Second, Cap: time.Minute, MaxTries: 3}}
			m := &metricCalls{}
			job := NewExtractions(cfg, ExtractionDeps{Tx: tx, Tenders: r.tenders, Requests: r.requests, Entitlements: r.ent, Profiles: r.profiles,
				Keys: r.keys, Extractor: r.extractor, Failures: r.failures, Log: log}).WithMetrics(m)

			_, err := job.RunOnce(context.Background())

			require.NoError(t, err)
			assert.Equal(t, []string{tt.want}, m.calls)
		})
	}
}

func TestExtractionsReportABacklogForAFullBatch(t *testing.T) {
	ctrl := gomock.NewController(t)
	requests, tx, log := lifecyclemocks.NewMockExtractions(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockLogger(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).Return(assert.AnError).AnyTimes()
	log.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	requests.EXPECT().Unanswered(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	job := NewExtractions(ExtractionConfig{Batch: 1, Lease: time.Minute}, ExtractionDeps{Tx: tx, Requests: requests, Log: log})
	raised := 0
	ctx := port.WithBacklog(context.Background(), func() { raised++ })
	claim := portlc.ExtractionClaim{TenantID: uuid.New(), TenderID: uuid.New()}

	requests.EXPECT().Claim(gomock.Any(), 1, time.Minute).Return([]portlc.ExtractionClaim{claim}, nil)
	n, err := job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 1, raised, "a claim that returned its whole batch may leave due Tenders")

	requests.EXPECT().Claim(gomock.Any(), 1, time.Minute).Return(nil, nil)
	_, err = job.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, raised, "a short claim leaves none")
}
