package commercial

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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type sdOnce struct {
	ids     []uuid.UUID
	events  []port.Event
	fresh   bool
	failure error
}

func (o *sdOnce) EnqueueOnce(_ context.Context, id uuid.UUID, ev port.Event) (bool, error) {
	if o.failure != nil {
		return false, o.failure
	}
	o.ids = append(o.ids, id)
	o.events = append(o.events, ev)
	return o.fresh, nil
}

type sdLog struct {
	port.Logger
	errors []map[string]any
}

func (l *sdLog) Error(_ string, f map[string]any) { l.errors = append(l.errors, f) }

type sdRig struct {
	job       *SecurityDeadlines
	store     *commercialmocks.MockSecurityStore
	deadlines *commercialmocks.MockSecurityDeadlineStore
	tenders   *lifecyclemocks.MockTenderAccess
	once      *sdOnce
	log       *sdLog
	entries   []evidence.Draft
	tenant    uuid.UUID
	tender    uuid.UUID
	sec       uuid.UUID
	now       time.Time
}

func newSdRig(t *testing.T, batch int) *sdRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &sdRig{
		store: commercialmocks.NewMockSecurityStore(ctrl), deadlines: commercialmocks.NewMockSecurityDeadlineStore(ctrl),
		tenders: lifecyclemocks.NewMockTenderAccess(ctrl), once: &sdOnce{fresh: true}, log: &sdLog{},
		tenant: uuid.New(), tender: uuid.New(), sec: uuid.New(), now: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC),
	}
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		r.entries = append(r.entries, d)
		return evidence.Entry{}, nil
	}).AnyTimes()
	r.job = NewSecurityDeadlines(SecurityDeadlineDeps{
		Tx: tx, Store: r.store, Deadlines: r.deadlines, Tenders: r.tenders, Evidence: log, Outbox: r.once, Log: r.log, Batch: batch,
		Lease: time.Minute,
	}).WithClock(func() time.Time { return r.now })
	r.job.newID = uuid.New
	return r
}

func (r *sdRig) ref() portcomm.SecurityRef {
	return portcomm.SecurityRef{TenantID: r.tenant, SecurityID: r.sec}
}

func (r *sdRig) record(status commercial.SecurityStatus, validUntil string) commercial.Security {
	return commercial.Security{ID: r.sec, TenantID: r.tenant, TenderID: r.tender, Kind: commercial.SecurityBidBond, Status: status, ValidUntil: &validUntil}
}

func (r *sdRig) tenderRow(restricted bool) lifecycle.Tender {
	return lifecycle.Tender{ID: r.tender, TenantID: r.tenant, State: lifecycle.StateSubmitted, Restricted: restricted}
}

// reads expects the two reads of an item: the security by id, then the Tender lock.
func (r *sdRig) reads(sec commercial.Security, t lifecycle.Tender, times int) {
	r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, r.sec).Return(sec, nil).Times(times)
	r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(t, nil).Times(times)
}

func TestNewSecurityDeadlinesDefaults(t *testing.T) {
	j := NewSecurityDeadlines(SecurityDeadlineDeps{})
	assert.NotEqual(t, j.newID(), j.newID())
	assert.False(t, j.now().IsZero())
}

func TestSecurityEnvelopeIDs(t *testing.T) {
	sec := uuid.New()
	assert.Equal(t, securityWarningID(sec, 3, "2027-03-01"), securityWarningID(sec, 3, "2027-03-01"))
	assert.NotEqual(t, securityWarningID(sec, 3, "2027-03-01"), securityWarningID(sec, 1, "2027-03-01"), "each offset has its own warning")
	assert.NotEqual(t, securityWarningID(sec, 3, "2027-03-01"), securityWarningID(sec, 3, "2027-03-08"), "a moved validity end gets its own warnings")
	assert.NotEqual(t, securityWarningID(sec, 3, "2027-03-01"), securityWarningID(uuid.New(), 3, "2027-03-01"))
	assert.Equal(t, securityGapID(sec, "2026-12-14"), securityGapID(sec, "2026-12-14"))
	assert.NotEqual(t, securityGapID(sec, "2026-12-14"), securityGapID(sec, "2026-12-15"), "a gap is announced once a day")
	assert.NotEqual(t, securityGapID(sec, "2026-12-14"), securityWarningID(sec, 0, "2026-12-14"), "the two kinds never share an id")
}

func TestWarnValidityPublishesToTheWorkingDepartments(t *testing.T) {
	r := newSdRig(t, 10)
	dept := uuid.New()
	r.passDue(3)
	since, until := r.now.Add(-lifecycle.WarningWindow), r.now
	r.deadlines.EXPECT().ClaimWarnings(gomock.Any(), since, until, nil, 10).Return([]portcomm.SecurityWarning{{SecurityRef: r.ref(), WarnDays: 3}}, nil)
	r.reads(r.record(commercial.SecurityReceived, "2027-03-01"), r.tenderRow(false), 2)
	r.tenders.EXPECT().WorkingDepartments(gomock.Any(), r.tenant, r.tender).Return([]uuid.UUID{dept}, nil)

	n, err := r.job.WarnValidity(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.Len(t, r.once.events, 1)
	assert.Equal(t, securityWarningID(r.sec, 3, "2027-03-01"), r.once.ids[0])
	ev := r.once.events[0]
	assert.Equal(t, lifecycle.EventDeadlineApproaching, ev.Type)
	assert.Equal(t, r.tender, ev.OrderingKey)
	assert.Equal(t, "deadline", ev.Job)
	p := ev.Payload.(map[string]any)
	assert.Equal(t, "security_validity", p["deadline_kind"])
	assert.Equal(t, r.sec, p["subject_id"])
	assert.Equal(t, r.tender, p["tender_id"])
	assert.Equal(t, 3, p["warn_days"])
	assert.Equal(t, time.Date(2027, 3, 1, 23, 59, 59, 0, time.UTC), p["due_at"])
	assert.Equal(t, r.now, p["occurred_at"])
	assert.Equal(t, []map[string]any{{"kind": "department", "id": dept.String()}}, p["recipients"])
}

func TestWarnValidityOfARestrictedTenderNamesTheGrantHolders(t *testing.T) {
	r := newSdRig(t, 10)
	holder := uuid.New()
	r.passDue(1)
	r.deadlines.EXPECT().ClaimWarnings(gomock.Any(), gomock.Any(), gomock.Any(), nil, 10).Return([]portcomm.SecurityWarning{{SecurityRef: r.ref(), WarnDays: 1}}, nil)
	restricted := r.tenderRow(true)
	r.reads(r.record(commercial.SecurityExtended, "2027-03-01"), restricted, 2)
	r.tenders.EXPECT().Holders(gomock.Any(), restricted, uuid.Nil).Return([]uuid.UUID{holder})

	n, err := r.job.WarnValidity(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []map[string]any{{"kind": "user", "id": holder.String()}}, r.once.events[0].Payload.(map[string]any)["recipients"])
}

func TestWarnValidityNeverSendsAnEmptyRecipientList(t *testing.T) {
	r := newSdRig(t, 10)
	r.passDue(7)
	r.deadlines.EXPECT().ClaimWarnings(gomock.Any(), gomock.Any(), gomock.Any(), nil, 10).Return([]portcomm.SecurityWarning{{SecurityRef: r.ref(), WarnDays: 7}}, nil)
	restricted := r.tenderRow(true)
	r.reads(r.record(commercial.SecurityReceived, "2027-03-01"), restricted, 2)
	r.tenders.EXPECT().Holders(gomock.Any(), restricted, uuid.Nil).Return(nil)

	n, err := r.job.WarnValidity(context.Background())

	require.Error(t, err, "the run reports the item it left")
	assert.Zero(t, n)
	assert.Empty(t, r.once.events)
	require.Len(t, r.log.errors, 1)
	assert.Equal(t, r.sec.String(), r.log.errors[0]["security_id"])
	assert.Equal(t, r.tenant.String(), r.log.errors[0]["tenant_id"])
}

func TestWarnValiditySkipsASecurityThatChangedSinceTheClaim(t *testing.T) {
	cases := map[string]func(r *sdRig) commercial.Security{
		"released": func(r *sdRig) commercial.Security { return r.record(commercial.SecurityReleased, "2027-03-01") },
		"requested": func(r *sdRig) commercial.Security {
			return commercial.Security{ID: r.sec, TenantID: r.tenant, TenderID: r.tender, Status: commercial.SecurityRequested}
		},
		"expired": func(r *sdRig) commercial.Security { return r.record(commercial.SecurityExpired, "2026-12-01") },
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			r := newSdRig(t, 10)
			r.passDue(1)
			r.deadlines.EXPECT().ClaimWarnings(gomock.Any(), gomock.Any(), gomock.Any(), nil, 10).Return([]portcomm.SecurityWarning{{SecurityRef: r.ref(), WarnDays: 1}}, nil)
			r.reads(build(r), r.tenderRow(false), 2)

			n, err := r.job.WarnValidity(context.Background())

			require.NoError(t, err)
			assert.Zero(t, n)
			assert.Empty(t, r.once.events)
		})
	}
}

// passDue sets the clock just after the warning of the offset for a validity end of 2027-03-01 falls due.
func (r *sdRig) passDue(offsetDays int) {
	r.now = time.Date(2027, 3, 1-offsetDays, 0, 5, 0, 0, time.UTC)
}

func TestWarnValidityJudgesAnAmendedValidityEndAgainstThePassWindow(t *testing.T) {
	r := newSdRig(t, 10)
	r.passDue(1)
	r.deadlines.EXPECT().ClaimWarnings(gomock.Any(), gomock.Any(), gomock.Any(), nil, 10).Return([]portcomm.SecurityWarning{{SecurityRef: r.ref(), WarnDays: 1}}, nil)
	r.reads(r.record(commercial.SecurityExtended, "2027-04-01"), r.tenderRow(false), 2)

	n, err := r.job.WarnValidity(context.Background())

	require.NoError(t, err)
	assert.Zero(t, n, "the new end's warning is not due, so its id is left for the pass that owes it (§7.6.4 steps 2 and 9)")
	assert.Empty(t, r.once.events)
}

func TestWarnValidityCountsARepeatedEnvelopeAsAlreadyPublished(t *testing.T) {
	r := newSdRig(t, 10)
	r.once.fresh = false
	r.passDue(1)
	r.deadlines.EXPECT().ClaimWarnings(gomock.Any(), gomock.Any(), gomock.Any(), nil, 10).Return([]portcomm.SecurityWarning{{SecurityRef: r.ref(), WarnDays: 1}}, nil)
	r.reads(r.record(commercial.SecurityReceived, "2027-03-01"), r.tenderRow(false), 2)
	r.tenders.EXPECT().WorkingDepartments(gomock.Any(), r.tenant, r.tender).Return([]uuid.UUID{uuid.New()}, nil)

	n, err := r.job.WarnValidity(context.Background())

	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Len(t, r.once.ids, 1, "the enqueue was tried and answered already published")
}

func TestWarnValidityPagesByKeyset(t *testing.T) {
	r := newSdRig(t, 1)
	other := portcomm.SecurityRef{TenantID: r.tenant, SecurityID: uuid.New()}
	first := portcomm.SecurityWarning{SecurityRef: other, WarnDays: 1}
	gomock.InOrder(
		r.deadlines.EXPECT().ClaimWarnings(gomock.Any(), gomock.Any(), gomock.Any(), nil, 1).Return([]portcomm.SecurityWarning{first}, nil),
		r.deadlines.EXPECT().ClaimWarnings(gomock.Any(), gomock.Any(), gomock.Any(), &other, 1).Return(nil, nil),
	)
	r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, other.SecurityID).Return(commercial.Security{}, commercial.ErrNotFound)

	n, err := r.job.WarnValidity(context.Background())

	require.NoError(t, err, "a security deleted since the claim is skipped")
	assert.Zero(t, n)
}

func TestWarnValidityReturnsAClaimFailure(t *testing.T) {
	r := newSdRig(t, 10)
	down := errors.New("database down")
	r.deadlines.EXPECT().ClaimWarnings(gomock.Any(), gomock.Any(), gomock.Any(), nil, 10).Return(nil, down)

	_, err := r.job.WarnValidity(context.Background())

	assert.ErrorIs(t, err, down)
}

func TestWarnCoverageGapsPublishesOncePerDay(t *testing.T) {
	r := newSdRig(t, 10)
	dept := uuid.New()
	offer := time.Date(2027, 6, 30, 23, 59, 59, 0, time.UTC)
	tender := r.tenderRow(false)
	tender.OfferValidUntil = &offer
	r.deadlines.EXPECT().ClaimCoverageGaps(gomock.Any(), nil, 10).Return([]portcomm.SecurityRef{r.ref()}, nil)
	r.reads(r.record(commercial.SecuritySubmitted, "2027-03-01"), tender, 2)
	r.tenders.EXPECT().WorkingDepartments(gomock.Any(), r.tenant, r.tender).Return([]uuid.UUID{dept}, nil)

	n, err := r.job.WarnCoverageGaps(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, securityGapID(r.sec, "2026-12-14"), r.once.ids[0])
	p := r.once.events[0].Payload.(map[string]any)
	assert.Equal(t, "security_coverage_gap", p["deadline_kind"])
	assert.Equal(t, r.sec, p["subject_id"])
	assert.Equal(t, time.Date(2027, 3, 1, 23, 59, 59, 0, time.UTC), p["due_at"])
	assert.NotContains(t, p, "warn_days")
	assert.Equal(t, []map[string]any{{"kind": "department", "id": dept.String()}}, p["recipients"])
}

func TestWarnCoverageGapsSkipsWhatNoLongerHasAGap(t *testing.T) {
	offer := time.Date(2027, 6, 30, 23, 59, 59, 0, time.UTC)
	closed := lifecycle.StateLost
	cases := map[string]func(r *sdRig) (commercial.Security, lifecycle.Tender){
		"extended past the offer validity": func(r *sdRig) (commercial.Security, lifecycle.Tender) {
			tn := r.tenderRow(false)
			tn.OfferValidUntil = &offer
			return r.record(commercial.SecurityExtended, "2027-06-30"), tn
		},
		"released since the claim": func(r *sdRig) (commercial.Security, lifecycle.Tender) {
			tn := r.tenderRow(false)
			tn.OfferValidUntil = &offer
			return r.record(commercial.SecurityReleased, "2027-03-01"), tn
		},
		"Tender closed since the claim": func(r *sdRig) (commercial.Security, lifecycle.Tender) {
			tn := r.tenderRow(false)
			tn.OfferValidUntil, tn.State = &offer, closed
			return r.record(commercial.SecurityReceived, "2027-03-01"), tn
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			r := newSdRig(t, 10)
			r.deadlines.EXPECT().ClaimCoverageGaps(gomock.Any(), nil, 10).Return([]portcomm.SecurityRef{r.ref()}, nil)
			sec, tn := build(r)
			r.reads(sec, tn, 2)

			n, err := r.job.WarnCoverageGaps(context.Background())

			require.NoError(t, err)
			assert.Zero(t, n)
			assert.Empty(t, r.once.events)
		})
	}
}

func TestExpireMovesTheSecurityUnderTheTenderLock(t *testing.T) {
	r := newSdRig(t, 10)
	cur := r.record(commercial.SecuritySubmitted, "2026-12-13")
	r.deadlines.EXPECT().ClaimExpiries(gomock.Any(), 10, time.Minute).Return([]portcomm.SecurityRef{r.ref()}, nil)
	gomock.InOrder(
		r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, r.sec).Return(cur, nil),
		r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(r.tenderRow(false), nil),
		r.store.EXPECT().LockSecurity(gomock.Any(), r.tenant, r.sec).Return(cur, nil),
		r.deadlines.EXPECT().Expire(gomock.Any(), r.tenant, r.sec, "2026-12-14").Return(true, nil),
	)

	n, err := r.job.Expire(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.Len(t, r.entries, 1)
	e := r.entries[0]
	assert.Equal(t, commercial.EntrySecurityRecordMoved, e.EntryType)
	assert.Equal(t, r.tender, e.ChainKey)
	assert.Equal(t, evidence.JobActor("deadline"), e.Actor)
	assert.Equal(t, commercial.SecurityMovedFacts(cur, commercial.SecuritySubmitted, commercial.SecurityExpired), e.Payload)
}

func TestExpireCountsOnlyTheSecuritiesItMoves(t *testing.T) {
	r := newSdRig(t, 10)
	metrics := mocks.NewMockMetrics(gomock.NewController(t))
	r.job.WithMetrics(metrics)
	moved, left, failed := r.record(commercial.SecuritySubmitted, "2026-12-13"), r.record(commercial.SecuritySubmitted, "2026-12-13"), r.record(commercial.SecuritySubmitted, "2026-12-13")
	movedID, leftID, failedID := uuid.New(), uuid.New(), uuid.New()
	moved.ID, left.ID, failed.ID = movedID, leftID, failedID
	refs := []portcomm.SecurityRef{{TenantID: r.tenant, SecurityID: movedID}, {TenantID: r.tenant, SecurityID: leftID}, {TenantID: r.tenant, SecurityID: failedID}}
	r.deadlines.EXPECT().ClaimExpiries(gomock.Any(), 10, time.Minute).Return(refs, nil)
	for _, s := range []commercial.Security{moved, left, failed} {
		r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, s.ID).Return(s, nil)
		r.store.EXPECT().LockSecurity(gomock.Any(), r.tenant, s.ID).Return(s, nil)
	}
	r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(r.tenderRow(false), nil).Times(3)
	r.deadlines.EXPECT().Expire(gomock.Any(), r.tenant, movedID, "2026-12-14").Return(true, nil)
	r.deadlines.EXPECT().Expire(gomock.Any(), r.tenant, leftID, "2026-12-14").Return(false, nil)
	r.deadlines.EXPECT().Expire(gomock.Any(), r.tenant, failedID, "2026-12-14").Return(false, errors.New("database down"))
	metrics.EXPECT().SecurityExpired().Times(1)

	n, err := r.job.Expire(context.Background())

	require.Error(t, err)
	assert.Equal(t, 1, n)
}

func TestExpireLeavesASecurityThatIsAlreadyMoved(t *testing.T) {
	cases := map[string]commercial.SecurityStatus{
		"released since the claim":  commercial.SecurityReleased,
		"already expired":           commercial.SecurityExpired,
		"cancelled since the claim": commercial.SecurityCancelled,
		"not matched by the update": commercial.SecurityReceived,
	}
	for name, status := range cases {
		t.Run(name, func(t *testing.T) {
			r := newSdRig(t, 10)
			cur := r.record(status, "2026-12-13")
			r.deadlines.EXPECT().ClaimExpiries(gomock.Any(), 10, time.Minute).Return([]portcomm.SecurityRef{r.ref()}, nil)
			r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, r.sec).Return(cur, nil)
			r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(r.tenderRow(false), nil)
			r.store.EXPECT().LockSecurity(gomock.Any(), r.tenant, r.sec).Return(cur, nil)
			if cur.Status.Expirable() {
				r.deadlines.EXPECT().Expire(gomock.Any(), r.tenant, r.sec, "2026-12-14").Return(false, nil)
			}

			n, err := r.job.Expire(context.Background())

			require.NoError(t, err)
			assert.Zero(t, n)
			assert.Empty(t, r.entries, "a security that did not move gets no entry")
		})
	}
}

func TestExpireReportsTheSecurityItLeaves(t *testing.T) {
	r := newSdRig(t, 10)
	down := errors.New("database down")
	r.deadlines.EXPECT().ClaimExpiries(gomock.Any(), 10, time.Minute).Return([]portcomm.SecurityRef{r.ref()}, nil)
	r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, r.sec).Return(r.record(commercial.SecurityReceived, "2026-12-13"), nil)
	r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(lifecycle.Tender{}, down)

	n, err := r.job.Expire(context.Background())

	require.Error(t, err)
	assert.Zero(t, n)
	require.Len(t, r.log.errors, 1)
	assert.Equal(t, down.Error(), r.log.errors[0]["error"])
}

func TestWarnCoverageGapsPagesByKeyset(t *testing.T) {
	r := newSdRig(t, 1)
	gomock.InOrder(
		r.deadlines.EXPECT().ClaimCoverageGaps(gomock.Any(), nil, 1).Return([]portcomm.SecurityRef{r.ref()}, nil),
		r.deadlines.EXPECT().ClaimCoverageGaps(gomock.Any(), gomock.Eq(func() *portcomm.SecurityRef { x := r.ref(); return &x }()), 1).Return(nil, nil),
	)
	r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, r.sec).Return(commercial.Security{}, commercial.ErrNotFound)

	n, err := r.job.WarnCoverageGaps(context.Background())

	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestClaimFailuresEndThePass(t *testing.T) {
	down := errors.New("database down")
	r := newSdRig(t, 10)
	r.deadlines.EXPECT().ClaimCoverageGaps(gomock.Any(), nil, 10).Return(nil, down)
	r.deadlines.EXPECT().ClaimExpiries(gomock.Any(), 10, time.Minute).Return(nil, down)

	_, err := r.job.WarnCoverageGaps(context.Background())
	assert.ErrorIs(t, err, down)
	_, err = r.job.Expire(context.Background())
	assert.ErrorIs(t, err, down)
}

// TestWarnLeavesTheItemWhenAStepFails runs a validity warning with the nth step failing, in the order of the two
// transactions, and checks the item is reported and nothing is sent.
func TestWarnLeavesTheItemWhenAStepFails(t *testing.T) {
	down := errors.New("dependency down")
	names := []string{"read", "first lock", "second lock", "second read", "departments", "enqueue"}
	for i, step := range names {
		t.Run(step, func(t *testing.T) {
			r := newSdRig(t, 10)
			r.passDue(1)
			sec := r.record(commercial.SecurityReceived, "2027-03-01")
			r.deadlines.EXPECT().ClaimWarnings(gomock.Any(), gomock.Any(), gomock.Any(), nil, 10).Return([]portcomm.SecurityWarning{{SecurityRef: r.ref(), WarnDays: 1}}, nil)
			calls := []func(err error) *gomock.Call{
				func(err error) *gomock.Call {
					return r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, r.sec).Return(sec, err)
				},
				func(err error) *gomock.Call {
					return r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(r.tenderRow(false), err)
				},
				func(err error) *gomock.Call {
					return r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(r.tenderRow(false), err)
				},
				func(err error) *gomock.Call {
					return r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, r.sec).Return(sec, err)
				},
				func(err error) *gomock.Call {
					return r.tenders.EXPECT().WorkingDepartments(gomock.Any(), r.tenant, r.tender).Return([]uuid.UUID{uuid.New()}, err)
				},
				func(err error) *gomock.Call { r.once.failure = err; return nil },
			}
			var ordered []any
			for n, call := range calls[:i+1] {
				var err error
				if n == i {
					err = down
				}
				if c := call(err); c != nil {
					ordered = append(ordered, c)
				}
			}
			gomock.InOrder(ordered...)

			n, err := r.job.WarnValidity(context.Background())

			require.Error(t, err)
			assert.Zero(t, n)
			assert.Empty(t, r.once.events)
			require.Len(t, r.log.errors, 1)
		})
	}
}

func TestWarnLeavesASecurityWhoseValidityEndIsNotADate(t *testing.T) {
	r := newSdRig(t, 10)
	r.deadlines.EXPECT().ClaimWarnings(gomock.Any(), gomock.Any(), gomock.Any(), nil, 10).Return([]portcomm.SecurityWarning{{SecurityRef: r.ref(), WarnDays: 1}}, nil)
	r.reads(r.record(commercial.SecurityReceived, "soon"), r.tenderRow(false), 2)
	r.tenders.EXPECT().WorkingDepartments(gomock.Any(), r.tenant, r.tender).Return([]uuid.UUID{uuid.New()}, nil)

	_, err := r.job.WarnValidity(context.Background())

	require.Error(t, err)
	assert.Empty(t, r.once.events)
}

func TestWarnSkipsASecurityDeletedBetweenItsTwoReads(t *testing.T) {
	r := newSdRig(t, 10)
	r.passDue(1)
	r.deadlines.EXPECT().ClaimWarnings(gomock.Any(), gomock.Any(), gomock.Any(), nil, 10).Return([]portcomm.SecurityWarning{{SecurityRef: r.ref(), WarnDays: 1}}, nil)
	gomock.InOrder(
		r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, r.sec).Return(r.record(commercial.SecurityReceived, "2027-03-01"), nil),
		r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(r.tenderRow(false), nil),
		r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(r.tenderRow(false), nil),
		r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, r.sec).Return(commercial.Security{}, commercial.ErrNotFound),
	)

	n, err := r.job.WarnValidity(context.Background())

	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestExpireLeavesTheItemWhenAStepFails(t *testing.T) {
	down := errors.New("dependency down")
	names := []string{"read", "tender lock", "security lock", "update", "entry"}
	for i, step := range names {
		t.Run(step, func(t *testing.T) {
			r := newSdRig(t, 10)
			cur := r.record(commercial.SecurityReceived, "2026-12-13")
			r.deadlines.EXPECT().ClaimExpiries(gomock.Any(), 10, time.Minute).Return([]portcomm.SecurityRef{r.ref()}, nil)
			calls := []func(err error) *gomock.Call{
				func(err error) *gomock.Call {
					return r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, r.sec).Return(cur, err)
				},
				func(err error) *gomock.Call {
					return r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(r.tenderRow(false), err)
				},
				func(err error) *gomock.Call {
					return r.store.EXPECT().LockSecurity(gomock.Any(), r.tenant, r.sec).Return(cur, err)
				},
				func(err error) *gomock.Call {
					return r.deadlines.EXPECT().Expire(gomock.Any(), r.tenant, r.sec, "2026-12-14").Return(true, err)
				},
				func(err error) *gomock.Call {
					log := mocks.NewMockEvidenceLog(gomock.NewController(t))
					r.job.d.Evidence = log
					return log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, err)
				},
			}
			var ordered []any
			for n, call := range calls[:i+1] {
				var err error
				if n == i {
					err = down
				}
				ordered = append(ordered, call(err))
			}
			gomock.InOrder(ordered...)

			n, err := r.job.Expire(context.Background())

			require.Error(t, err)
			assert.Zero(t, n)
			require.Len(t, r.log.errors, 1)
		})
	}
}

func TestExpireSkipsASecurityDeletedBeforeItsLock(t *testing.T) {
	r := newSdRig(t, 10)
	r.deadlines.EXPECT().ClaimExpiries(gomock.Any(), 10, time.Minute).Return([]portcomm.SecurityRef{r.ref()}, nil)
	r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, r.sec).Return(r.record(commercial.SecurityReceived, "2026-12-13"), nil)
	r.tenders.EXPECT().Lock(gomock.Any(), r.tenant, r.tender).Return(r.tenderRow(false), nil)
	r.store.EXPECT().LockSecurity(gomock.Any(), r.tenant, r.sec).Return(commercial.Security{}, commercial.ErrNotFound)

	n, err := r.job.Expire(context.Background())

	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestExpireClaimsAgainUntilAShortPage(t *testing.T) {
	r := newSdRig(t, 1)
	gomock.InOrder(
		r.deadlines.EXPECT().ClaimExpiries(gomock.Any(), 1, time.Minute).Return([]portcomm.SecurityRef{r.ref()}, nil),
		r.deadlines.EXPECT().ClaimExpiries(gomock.Any(), 1, time.Minute).Return(nil, nil),
	)
	r.store.EXPECT().GetSecurity(gomock.Any(), r.tenant, r.sec).Return(commercial.Security{}, commercial.ErrNotFound)

	n, err := r.job.Expire(context.Background())

	require.NoError(t, err)
	assert.Zero(t, n)
}
