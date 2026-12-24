package evidence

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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

type nopLog struct{}

func (nopLog) Debug(string, map[string]any) {}
func (nopLog) Info(string, map[string]any)  {}
func (nopLog) Warn(string, map[string]any)  {}
func (nopLog) Error(string, map[string]any) {}

// recorded collects the metrics a job sets.
type recorded struct {
	port.NopMetrics
	broken  map[string]int
	anchors []string
	rows    []int
}

func (r *recorded) ChainVerificationBroken(run string, n int) { r.broken[run] = n }
func (r *recorded) CheckpointAnchor(outcome string)           { r.anchors = append(r.anchors, outcome) }
func (r *recorded) EvidenceDefaultPartitionRows(n int)        { r.rows = append(r.rows, n) }

type verifyFixture struct {
	claims  *mocks.MockIntegrityClaims
	store   *mocks.MockIntegrityStore
	metrics *recorded
	svc     *Verification
}

func newVerifyFixture(t *testing.T, batch int) *verifyFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	f := &verifyFixture{
		claims: mocks.NewMockIntegrityClaims(ctrl), store: mocks.NewMockIntegrityStore(ctrl),
		metrics: &recorded{broken: map[string]int{}},
	}
	f.svc = NewVerification(tx, f.claims, f.store, f.metrics, nopLog{}, batch)
	return f
}

var (
	tenantA = uuid.MustParse("0190a000-0000-7000-8000-00000000000a")
	chain1  = port.ChainRef{TenantID: tenantA, ChainKey: uuid.MustParse("0190a000-0000-7000-8000-000000000001")}
	chain2  = port.ChainRef{TenantID: tenantA, ChainKey: uuid.MustParse("0190a000-0000-7000-8000-000000000002")}
)

// rows seals n entries of a chain and returns them with the head after the last.
func rows(t *testing.T, ref port.ChainRef, n int) ([]evidence.Stored, evidence.Head) {
	t.Helper()
	head := evidence.Head{LastHash: evidence.ZeroHash}
	var out []evidence.Stored
	for i := range n {
		e, err := evidence.Seal(evidence.Draft{
			ID: uuid.New(), TenantID: ref.TenantID, ChainKey: ref.ChainKey, OccurredAt: time.Date(2026, 12, 3, 10, 0, i, 0, time.UTC),
			EntryType: "GapMoved", Actor: evidence.Actor{Kind: evidence.ActorSystem, SubjectID: uuid.New()},
			Payload: map[string]any{"gap_id": uuid.New(), "from_state": "open", "to_state": "answered", "actor_id": uuid.New()},
		}, head)
		require.NoError(t, err)
		payload := `{"gap_id":"` + e.Payload["gap_id"].(uuid.UUID).String() + `","from_state":"open","to_state":"answered","actor_id":"` +
			e.Payload["actor_id"].(uuid.UUID).String() + `"}`
		out = append(out, evidence.Stored{
			OccurredAt: e.OccurredAt, Seq: e.Seq, EntryType: e.EntryType, Actor: e.Actor, Payload: []byte(payload),
			PrevHash: e.PrevHash, Hash: e.Hash,
		})
		head = evidence.Head{LastSeq: e.Seq, LastHash: e.Hash}
	}
	return out, head
}

func TestDailyVerifiesTheChainsChangedSinceAndPagesThemByKeyset(t *testing.T) {
	f := newVerifyFixture(t, 1)
	since := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	f.claims.EXPECT().ClaimChangedChains(gomock.Any(), since, nil, 1).Return([]port.ChainRef{chain1}, nil)
	f.claims.EXPECT().ClaimChangedChains(gomock.Any(), since, &chain1, 1).Return([]port.ChainRef{chain2}, nil)
	f.claims.EXPECT().ClaimChangedChains(gomock.Any(), since, &chain2, 1).Return(nil, nil)
	var written []port.Verification
	for _, ref := range []port.ChainRef{chain1, chain2} {
		entries, head := rows(t, ref, 2)
		f.store.EXPECT().ChainHead(gomock.Any(), ref.TenantID, ref.ChainKey).Return(head, true, nil)
		f.store.EXPECT().ChainEntries(gomock.Any(), ref.TenantID, ref.ChainKey, int64(0), entriesPage).Return(entries, nil)
	}
	f.store.EXPECT().RecordVerification(gomock.Any(), gomock.Any()).Do(func(_ context.Context, v port.Verification) {
		written = append(written, v)
	}).Times(2)

	report, err := f.svc.Daily(context.Background(), since)
	require.NoError(t, err)
	assert.Equal(t, Report{Chains: 2}, report)
	require.Len(t, written, 2)
	for _, v := range written {
		assert.Equal(t, evidence.Verdict{Result: evidence.ResultIntact}, v.Verdict)
		assert.False(t, v.FinishedAt.Before(v.StartedAt))
	}
	assert.Equal(t, map[string]int{"daily": 0}, f.metrics.broken, "a run with no break sets the gauge to zero, so a finished break clears")
}

func TestFullVerifiesEveryChainAndCountsTheBrokenOnes(t *testing.T) {
	f := newVerifyFixture(t, 10)
	f.claims.EXPECT().ClaimAllChains(gomock.Any(), nil, 10).Return([]port.ChainRef{chain1, chain2}, nil)
	good, goodHead := rows(t, chain1, 2)
	bad, badHead := rows(t, chain2, 3)
	bad[1].Hash = evidence.ZeroHash
	f.store.EXPECT().ChainHead(gomock.Any(), chain1.TenantID, chain1.ChainKey).Return(goodHead, true, nil)
	f.store.EXPECT().ChainEntries(gomock.Any(), chain1.TenantID, chain1.ChainKey, int64(0), entriesPage).Return(good, nil)
	f.store.EXPECT().ChainHead(gomock.Any(), chain2.TenantID, chain2.ChainKey).Return(badHead, true, nil).Times(2)
	f.store.EXPECT().ChainEntries(gomock.Any(), chain2.TenantID, chain2.ChainKey, int64(0), entriesPage).Return(bad, nil)
	got := map[uuid.UUID]evidence.Verdict{}
	f.store.EXPECT().RecordVerification(gomock.Any(), gomock.Any()).Do(func(_ context.Context, v port.Verification) {
		got[v.ChainKey] = v.Verdict
	}).Times(2)

	report, err := f.svc.Full(context.Background())
	require.NoError(t, err)
	assert.Equal(t, Report{Chains: 2, Broken: 1}, report)
	assert.Equal(t, evidence.Verdict{Result: evidence.ResultBroken, FirstBadSeq: 2}, got[chain2.ChainKey])
	assert.Equal(t, evidence.Verdict{Result: evidence.ResultIntact}, got[chain1.ChainKey])
	assert.Equal(t, map[string]int{"full": 1}, f.metrics.broken)
}

func TestTenantVerifiesOnlyItsOwnChainsAndSetsNoGauge(t *testing.T) {
	f := newVerifyFixture(t, 2)
	other := port.ChainRef{TenantID: uuid.MustParse("0190a000-0000-7000-8000-0000000000bb"), ChainKey: uuid.MustParse("0190a000-0000-7000-8000-000000000009")}
	start := port.ChainRef{TenantID: tenantA}
	f.claims.EXPECT().ClaimAllChains(gomock.Any(), &start, 2).Return([]port.ChainRef{chain1, chain2}, nil)
	f.claims.EXPECT().ClaimAllChains(gomock.Any(), &chain2, 2).Return([]port.ChainRef{other}, nil)
	for _, ref := range []port.ChainRef{chain1, chain2} {
		entries, head := rows(t, ref, 1)
		reads := 1
		if ref == chain2 {
			entries[0].Hash, reads = evidence.ZeroHash, 2
		}
		f.store.EXPECT().ChainHead(gomock.Any(), ref.TenantID, ref.ChainKey).Return(head, true, nil).Times(reads)
		f.store.EXPECT().ChainEntries(gomock.Any(), ref.TenantID, ref.ChainKey, int64(0), entriesPage).Return(entries, nil)
	}
	f.store.EXPECT().RecordVerification(gomock.Any(), gomock.Any()).Times(2)

	report, err := f.svc.Tenant(context.Background(), tenantA)
	require.NoError(t, err)
	assert.Equal(t, Report{Chains: 2, Broken: 1}, report, "the other tenant's chain is neither read nor counted")
	assert.Empty(t, f.metrics.broken, "a tenant run leaves the gauge to the daily and full runs")
}

func TestVerificationReadsALongChainInPages(t *testing.T) {
	f := newVerifyFixture(t, 10)
	f.claims.EXPECT().ClaimAllChains(gomock.Any(), nil, 10).Return([]port.ChainRef{chain1}, nil)
	entries, head := rows(t, chain1, 3)
	first := append([]evidence.Stored(nil), entries[:2]...)
	f.svc.page = 2
	f.store.EXPECT().ChainHead(gomock.Any(), chain1.TenantID, chain1.ChainKey).Return(head, true, nil)
	f.store.EXPECT().ChainEntries(gomock.Any(), chain1.TenantID, chain1.ChainKey, int64(0), 2).Return(first, nil)
	f.store.EXPECT().ChainEntries(gomock.Any(), chain1.TenantID, chain1.ChainKey, int64(2), 2).Return(entries[2:], nil)
	f.store.EXPECT().RecordVerification(gomock.Any(), gomock.Any()).Do(func(_ context.Context, v port.Verification) {
		assert.Equal(t, evidence.ResultIntact, v.Verdict.Result)
	})

	report, err := f.svc.Full(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, report.Chains)
}

func TestVerificationStopsReadingAtTheFirstBreak(t *testing.T) {
	f := newVerifyFixture(t, 10)
	f.claims.EXPECT().ClaimAllChains(gomock.Any(), nil, 10).Return([]port.ChainRef{chain1}, nil)
	entries, head := rows(t, chain1, 4)
	entries[0].Hash = evidence.ZeroHash
	f.svc.page = 2
	f.store.EXPECT().ChainHead(gomock.Any(), chain1.TenantID, chain1.ChainKey).Return(head, true, nil).Times(2)
	f.store.EXPECT().ChainEntries(gomock.Any(), chain1.TenantID, chain1.ChainKey, int64(0), 2).Return(entries[:2], nil)
	f.store.EXPECT().RecordVerification(gomock.Any(), gomock.Any()).Do(func(_ context.Context, v port.Verification) {
		assert.Equal(t, evidence.Verdict{Result: evidence.ResultBroken, FirstBadSeq: 1}, v.Verdict)
	})

	report, err := f.svc.Full(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, report.Broken)
}

func TestAChainWithNoHeadIsSkipped(t *testing.T) {
	f := newVerifyFixture(t, 10)
	f.claims.EXPECT().ClaimAllChains(gomock.Any(), nil, 10).Return([]port.ChainRef{chain1}, nil)
	f.store.EXPECT().ChainHead(gomock.Any(), chain1.TenantID, chain1.ChainKey).Return(evidence.Head{}, false, nil)

	report, err := f.svc.Full(context.Background())
	require.NoError(t, err)
	assert.Equal(t, Report{}, report, "a chain removed by a departure since the claim writes no row")
}

// The head and the pages are read in separate transactions, so a purge between them reads as a break.
func TestAChainPurgedWhileItWasReadRecordsNoBreak(t *testing.T) {
	f := newVerifyFixture(t, 10)
	f.claims.EXPECT().ClaimAllChains(gomock.Any(), nil, 10).Return([]port.ChainRef{chain1}, nil)
	_, head := rows(t, chain1, 2)
	gomock.InOrder(
		f.store.EXPECT().ChainHead(gomock.Any(), chain1.TenantID, chain1.ChainKey).Return(head, true, nil),
		f.store.EXPECT().ChainEntries(gomock.Any(), chain1.TenantID, chain1.ChainKey, int64(0), entriesPage).Return(nil, nil),
		f.store.EXPECT().ChainHead(gomock.Any(), chain1.TenantID, chain1.ChainKey).Return(evidence.Head{}, false, nil),
	)

	report, err := f.svc.Full(context.Background())

	require.NoError(t, err)
	assert.Equal(t, Report{}, report)
}

func TestAFailedChainDoesNotStopTheOthersAndFailsTheRun(t *testing.T) {
	f := newVerifyFixture(t, 10)
	f.claims.EXPECT().ClaimAllChains(gomock.Any(), nil, 10).Return([]port.ChainRef{chain1, chain2}, nil)
	boom := errors.New("read failed")
	f.store.EXPECT().ChainHead(gomock.Any(), chain1.TenantID, chain1.ChainKey).Return(evidence.Head{}, false, boom)
	entries, head := rows(t, chain2, 1)
	f.store.EXPECT().ChainHead(gomock.Any(), chain2.TenantID, chain2.ChainKey).Return(head, true, nil)
	f.store.EXPECT().ChainEntries(gomock.Any(), chain2.TenantID, chain2.ChainKey, int64(0), entriesPage).Return(entries, nil)
	f.store.EXPECT().RecordVerification(gomock.Any(), gomock.Any())

	report, err := f.svc.Full(context.Background())
	require.ErrorIs(t, err, boom)
	assert.Equal(t, 1, report.Chains)
	assert.Empty(t, f.metrics.broken, "a run that failed and found no break pushes no false zero")
}

func TestAFailedRunStillReportsTheBreaksItFound(t *testing.T) {
	f := newVerifyFixture(t, 10)
	f.claims.EXPECT().ClaimAllChains(gomock.Any(), nil, 10).Return([]port.ChainRef{chain1, chain2}, nil)
	entries, head := rows(t, chain1, 2)
	entries[1].Hash = evidence.ZeroHash
	f.store.EXPECT().ChainHead(gomock.Any(), chain1.TenantID, chain1.ChainKey).Return(head, true, nil).Times(2)
	f.store.EXPECT().ChainEntries(gomock.Any(), chain1.TenantID, chain1.ChainKey, int64(0), entriesPage).Return(entries, nil)
	f.store.EXPECT().RecordVerification(gomock.Any(), gomock.Any())
	f.store.EXPECT().ChainHead(gomock.Any(), chain2.TenantID, chain2.ChainKey).Return(evidence.Head{}, false, errors.New("read failed"))

	_, err := f.svc.Full(context.Background())
	require.Error(t, err)
	assert.Equal(t, map[string]int{"full": 1}, f.metrics.broken)
}

func TestEntryReadAndRecordFailuresFailTheRun(t *testing.T) {
	boom := errors.New("db down")
	for name, setup := range map[string]func(f *verifyFixture){
		"entries": func(f *verifyFixture) {
			_, head := rows(t, chain1, 1)
			f.store.EXPECT().ChainHead(gomock.Any(), gomock.Any(), gomock.Any()).Return(head, true, nil)
			f.store.EXPECT().ChainEntries(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, boom)
		},
		"record": func(f *verifyFixture) {
			entries, head := rows(t, chain1, 1)
			f.store.EXPECT().ChainHead(gomock.Any(), gomock.Any(), gomock.Any()).Return(head, true, nil)
			f.store.EXPECT().ChainEntries(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(entries, nil)
			f.store.EXPECT().RecordVerification(gomock.Any(), gomock.Any()).Return(boom)
		},
	} {
		f := newVerifyFixture(t, 10)
		f.claims.EXPECT().ClaimAllChains(gomock.Any(), nil, 10).Return([]port.ChainRef{chain1}, nil)
		setup(f)
		report, err := f.svc.Full(context.Background())
		require.ErrorIs(t, err, boom, name)
		assert.Zero(t, report.Chains, name)
	}
}

func TestAFailedClaimEndsTheRun(t *testing.T) {
	f := newVerifyFixture(t, 10)
	boom := errors.New("claim failed")
	f.claims.EXPECT().ClaimChangedChains(gomock.Any(), gomock.Any(), nil, 10).Return(nil, boom)
	_, err := f.svc.Daily(context.Background(), time.Now())
	require.ErrorIs(t, err, boom)
}
