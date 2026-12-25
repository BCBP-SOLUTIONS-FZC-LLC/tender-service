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

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

var moveKey = &write.Key{Value: "k", Fingerprint: "fp"}

type moveCase struct {
	f   *fixture
	id  identity.Identity
	tid uuid.UUID
}

// prepare expects the read, the key claim, the text encryption and the row lock of a move.
func newMoveCase(t *testing.T, cur lifecycle.Tender, withText bool) *moveCase {
	t.Helper()
	c := &moveCase{f: newFixture(t), id: admin(), tid: uuid.New()}
	cur.ID, cur.TenantID = c.tid, c.id.TenantID
	c.f.store.EXPECT().Get(gomock.Any(), c.id.TenantID, c.tid).Return(cur, nil).AnyTimes()
	if withText {
		c.f.crypto.EXPECT().Encrypt(gomock.Any(), c.id.TenantID, "evidence_entry_text", gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
	}
	c.f.keys.EXPECT().Claim(gomock.Any(), c.id.TenantID, "k", "fp", nil).Return(nil, nil)
	c.f.store.EXPECT().GetForUpdate(gomock.Any(), c.id.TenantID, c.tid).Return(cur, nil)
	return c
}

func (c *moveCase) succeeds(t *testing.T, to lifecycle.State, event string) *port.Event {
	t.Helper()
	c.f.store.EXPECT().Move(gomock.Any(), c.id.TenantID, c.tid, gomock.Any(), to).DoAndReturn(
		func(_ context.Context, tenant, tid uuid.UUID, _, to lifecycle.State) (lifecycle.Tender, error) {
			return lifecycle.Tender{ID: tid, TenantID: tenant, State: to}, nil
		})
	var moved evidence.Draft
	c.f.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		if d.EntryType == lifecycle.EntryTenderMoved {
			moved = d
		}
		require.NoError(t, evidence.Validate(d), "the payload fits its shape")
		return evidence.Entry{Draft: d, Seq: 9}, nil
	}).MinTimes(1)
	var got port.Event
	c.f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
		got = evs[0]
		return nil
	})
	c.f.keys.EXPECT().Complete(gomock.Any(), c.id.TenantID, "k", gomock.Any()).Return(nil)
	c.f.store.EXPECT().PendingEngineCalls(gomock.Any(), c.id.TenantID, c.tid).Return(2, nil)
	t.Cleanup(func() {
		if !t.Failed() {
			assert.Equal(t, event, got.Type)
			assert.Equal(t, int64(9), got.Payload.(map[string]any)["chain_seq"])
			assert.NotNil(t, moved.Payload)
		}
	})
	return &got
}

func (c *moveCase) succeedsContracted(t *testing.T) {
	t.Helper()
	c.f.store.EXPECT().MoveToContracted(gomock.Any(), c.id.TenantID, c.tid, lifecycle.StateWon, "2026-12-01").Return(
		lifecycle.Tender{ID: c.tid, TenantID: c.id.TenantID, State: lifecycle.StateContracted}, nil)
	c.f.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 9}, nil).MinTimes(1)
	c.f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
	c.f.keys.EXPECT().Complete(gomock.Any(), c.id.TenantID, "k", gomock.Any()).Return(nil)
	c.f.store.EXPECT().PendingEngineCalls(gomock.Any(), c.id.TenantID, c.tid).Return(0, nil)
}

func (c *moveCase) closes(cancelled ...lifecycle.LiveStage) {
	c.f.store.EXPECT().LockLiveStages(gomock.Any(), c.id.TenantID, c.tid).Return(cancelled, nil)
	for _, st := range cancelled {
		c.f.store.EXPECT().MoveStage(gomock.Any(), c.id.TenantID, st.ID, st.State, gomock.Any()).Return(nil).MaxTimes(1)
	}
	c.f.store.EXPECT().CancelInstancesOfEndedStages(gomock.Any(), c.id.TenantID, c.tid).Return(nil)
}

type settler struct{ tenders []uuid.UUID }

func (s *settler) Settle(_ context.Context, _, tenderID uuid.UUID, each, budget time.Duration) {
	if each == 2*time.Second && budget == 4*time.Second {
		s.tenders = append(s.tenders, tenderID)
	}
}

func TestHold(t *testing.T) {
	c := newMoveCase(t, lifecycle.Tender{State: lifecycle.StateActive}, true)
	ev := c.succeeds(t, lifecycle.StateOnHold, "TenderHeld")
	c.f.store.EXPECT().SetStagesWanted(gomock.Any(), c.id.TenantID, c.tid, lifecycle.PosturePaused).Return(nil)
	inline := &settler{}
	c.f.svc.WithEngine(inline)
	res, _, err := c.f.svc.Hold(context.Background(), c.id, moveKey, c.tid, Hold{Reason: "client asked", AtCounterpartyRequest: true})
	require.NoError(t, err)
	assert.Equal(t, 2, res.EngineCallsPending)
	assert.Equal(t, "active", ev.Payload.(map[string]any)["held_from_state"])
	assert.Equal(t, []uuid.UUID{c.tid}, inline.tenders, "pause calls inline after the commit, 2 s each within 4 s (§7.1.8 step 7)")
}

func TestHoldCountsTheMoveToTheStateReached(t *testing.T) {
	c := &moveCase{f: newFixture(t), id: admin(), tid: uuid.New()}
	active := lifecycle.Tender{ID: c.tid, TenantID: c.id.TenantID, State: lifecycle.StateActive}
	held := lifecycle.Tender{ID: c.tid, TenantID: c.id.TenantID, State: lifecycle.StateOnHold}
	c.f.store.EXPECT().Get(gomock.Any(), c.id.TenantID, c.tid).Return(active, nil)
	c.f.store.EXPECT().Get(gomock.Any(), c.id.TenantID, c.tid).Return(held, nil)
	c.f.crypto.EXPECT().Encrypt(gomock.Any(), c.id.TenantID, "evidence_entry_text", gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
	c.f.keys.EXPECT().Claim(gomock.Any(), c.id.TenantID, "k", "fp", nil).Return(nil, nil)
	c.f.store.EXPECT().GetForUpdate(gomock.Any(), c.id.TenantID, c.tid).Return(active, nil)
	c.succeeds(t, lifecycle.StateOnHold, "TenderHeld")
	c.f.store.EXPECT().SetStagesWanted(gomock.Any(), c.id.TenantID, c.tid, lifecycle.PosturePaused).Return(nil)
	metrics := &movedMetrics{}
	c.f.svc.WithMetrics(metrics)

	_, _, err := c.f.svc.Hold(context.Background(), c.id, moveKey, c.tid, Hold{Reason: "client asked"})

	require.NoError(t, err)
	assert.Equal(t, []string{string(lifecycle.StateOnHold)}, metrics.states, "§13.4 one move is counted once, by the state it reached")
}

func TestResume(t *testing.T) {
	held := lifecycle.StateSubmitted
	c := newMoveCase(t, lifecycle.Tender{State: lifecycle.StateOnHold, HeldFromState: &held}, true)
	ev := c.succeeds(t, lifecycle.StateSubmitted, "TenderResumed")
	c.f.store.EXPECT().SetStagesWanted(gomock.Any(), c.id.TenantID, c.tid, lifecycle.PostureRunning).Return(nil)
	inline := &settler{}
	c.f.svc.WithEngine(inline)
	_, _, err := c.f.svc.Resume(context.Background(), c.id, moveKey, c.tid, "client back")
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{c.tid}, inline.tenders, "resume calls inline after the commit (§7.1.9 step 7)")
	assert.Equal(t, "submitted", ev.Payload.(map[string]any)["resumed_to_state"], "back to the state the hold left")
}

func TestCounterpartyWithdrawalCancelsLiveStages(t *testing.T) {
	c := newMoveCase(t, lifecycle.Tender{State: lifecycle.StateOnHold}, true)
	ev := c.succeeds(t, lifecycle.StateWithdrawn, "TenderWithdrawn")
	stage := lifecycle.LiveStage{ID: uuid.New(), TenderID: c.tid, Type: "bid_preparation", State: "in_progress"}
	c.closes(stage)
	_, _, err := c.f.svc.CounterpartyWithdrawal(context.Background(), c.id, moveKey, c.tid, Withdrawal{Party: "Client", Reason: "budget"})
	require.NoError(t, err)
	assert.Equal(t, "counterparty", ev.Payload.(map[string]any)["party_kind"])
}

func TestConfirmLapse(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)
	tender := lifecycle.Tender{State: lifecycle.StateAssessing, StateChangedAt: now.Add(-48 * time.Hour), LapseProposedAt: &past, SubmissionDeadline: &past}
	c := newMoveCase(t, tender, false)
	ev := c.succeeds(t, lifecycle.StateLapsed, "TenderLapsed")
	eoi := lifecycle.LiveStage{ID: uuid.New(), TenderID: c.tid, Type: "expression_of_interest", State: "in_progress"}
	c.closes(eoi)
	_, _, err := c.f.svc.ConfirmLapse(context.Background(), c.id, moveKey, c.tid, Lapse{})
	require.NoError(t, err)
	assert.Equal(t, "submission_deadline", ev.Payload.(map[string]any)["basis"])
}

func TestContractExecutionMovesThePostBidStageToContracted(t *testing.T) {
	for _, tc := range []struct {
		state string
		moved bool
	}{{"awarded", true}, {"in_progress", true}, {"contracted", false}} {
		t.Run(tc.state, func(t *testing.T) {
			c := newMoveCase(t, lifecycle.Tender{State: lifecycle.StateWon}, false)
			c.succeedsContracted(t)
			doc := uuid.New()
			c.cites(t, nil).EXPECT().LockCitable(gomock.Any(), c.id.TenantID, []uuid.UUID{doc}).Return(nil)
			c.f.store.EXPECT().IsLiveDocumentVersion(gomock.Any(), c.id.TenantID, c.tid, doc).Return(true, nil).Times(2)
			postBid := lifecycle.LiveStage{ID: uuid.New(), Type: "post_bid_award", State: tc.state}
			c.f.store.EXPECT().LockLiveStages(gomock.Any(), c.id.TenantID, c.tid).Return([]lifecycle.LiveStage{postBid}, nil)
			if tc.moved {
				c.f.store.EXPECT().MoveStage(gomock.Any(), c.id.TenantID, postBid.ID, tc.state, "contracted").Return(nil)
			}
			c.f.store.EXPECT().CancelInstancesOfEndedStages(gomock.Any(), c.id.TenantID, c.tid).Return(nil)
			_, _, err := c.f.svc.RecordContractExecution(context.Background(), c.id, moveKey, c.tid, ContractExecution{ExecutedOn: "2026-12-01", DocumentVersionID: &doc})
			require.NoError(t, err, "the post-bid Stage moves to Contracted from Awarded or In progress and is never cancelled (§7.1.12 steps 5 and 7)")
		})
	}
}

// cites wires the clean-files check of a move whose key holds no stored result; its first read answers first.
func (c *moveCase) cites(t *testing.T, first error) *lifecyclemocks.MockCitations {
	t.Helper()
	m := lifecyclemocks.NewMockCitations(gomock.NewController(t))
	c.f.keys.EXPECT().Lookup(gomock.Any(), c.id.TenantID, "k").Return(nil, nil)
	m.EXPECT().CheckCitable(gomock.Any(), c.id.TenantID, gomock.Any()).Return(first)
	c.f.svc.WithCitations(m)
	return m
}

// §7.2.22 step 18: nothing is sealed or locked for a contract copy the scan has not cleared.
func TestContractExecutionRefusesAnUncleanCopyBeforeItWrites(t *testing.T) {
	down := errors.New("database down")
	for name, tc := range map[string]struct {
		lookup, live, scan error
		missing            bool
		want               errcode.Code
	}{
		"still being scanned":    {scan: errcode.New(errcode.DocumentScanPending, ""), want: errcode.DocumentScanPending},
		"no such version":        {missing: true, want: errcode.DocumentVersionNotFound},
		"the key read fails":     {lookup: down},
		"the version read fails": {live: down},
	} {
		t.Run(name, func(t *testing.T) {
			f, id, tid := newFixture(t), admin(), uuid.New()
			f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateWon}, nil).AnyTimes()
			f.keys.EXPECT().Lookup(gomock.Any(), id.TenantID, "k").Return(nil, tc.lookup)
			f.store.EXPECT().IsLiveDocumentVersion(gomock.Any(), id.TenantID, tid, gomock.Any()).Return(!tc.missing, tc.live).MaxTimes(1)
			m := lifecyclemocks.NewMockCitations(gomock.NewController(t))
			m.EXPECT().CheckCitable(gomock.Any(), id.TenantID, gomock.Any()).Return(tc.scan).MaxTimes(1)
			doc, note := uuid.New(), "Signed."

			_, _, err := f.svc.WithCitations(m).RecordContractExecution(context.Background(), id, moveKey, tid,
				ContractExecution{ExecutedOn: "2026-12-01", DocumentVersionID: &doc, Note: &note})

			if tc.want == (errcode.Code{}) {
				assert.ErrorIs(t, err, down)
				return
			}
			assert.Equal(t, tc.want, codeOf(t, err))
		})
	}
}

func TestMoveRefusals(t *testing.T) {
	now := time.Now()
	future, past := now.Add(time.Hour), now.Add(-time.Hour)
	tests := []struct {
		name   string
		tender lifecycle.Tender
		text   bool
		run    func(*Tenders, context.Context, identity.Identity, uuid.UUID) error
		setup  func(*moveCase)
		want   errcode.Code
	}{
		{name: "hold a closed Tender", tender: lifecycle.Tender{State: lifecycle.StateLost}, text: true,
			run: func(s *Tenders, ctx context.Context, id identity.Identity, tid uuid.UUID) error {
				_, _, err := s.Hold(ctx, id, moveKey, tid, Hold{Reason: "x"})
				return err
			}, want: errcode.TenderClosed},
		{name: "hold a held Tender", tender: lifecycle.Tender{State: lifecycle.StateOnHold}, text: true,
			run: func(s *Tenders, ctx context.Context, id identity.Identity, tid uuid.UUID) error {
				_, _, err := s.Hold(ctx, id, moveKey, tid, Hold{Reason: "x"})
				return err
			}, want: errcode.TenderStateConflict},
		{name: "resume a Tender not held", tender: lifecycle.Tender{State: lifecycle.StateActive}, text: true,
			run: func(s *Tenders, ctx context.Context, id identity.Identity, tid uuid.UUID) error {
				_, _, err := s.Resume(ctx, id, moveKey, tid, "x")
				return err
			}, want: errcode.TenderStateConflict},
		{name: "lapse without a proposal", tender: lifecycle.Tender{State: lifecycle.StateActive},
			run: func(s *Tenders, ctx context.Context, id identity.Identity, tid uuid.UUID) error {
				_, _, err := s.ConfirmLapse(ctx, id, moveKey, tid, Lapse{})
				return err
			}, want: errcode.LapseNotProposed},
		{name: "lapse proposed in an earlier state", tender: lifecycle.Tender{State: lifecycle.StateActive, LapseProposedAt: &past, StateChangedAt: now},
			run: func(s *Tenders, ctx context.Context, id identity.Identity, tid uuid.UUID) error {
				_, _, err := s.ConfirmLapse(ctx, id, moveKey, tid, Lapse{})
				return err
			}, want: errcode.LapseNotProposed},
		{name: "lapse before the offer expires", tender: lifecycle.Tender{State: lifecycle.StateSubmitted, LapseProposedAt: &now, StateChangedAt: past, OfferValidUntil: &future},
			run: func(s *Tenders, ctx context.Context, id identity.Identity, tid uuid.UUID) error {
				_, _, err := s.ConfirmLapse(ctx, id, moveKey, tid, Lapse{})
				return err
			}, want: errcode.LapseNotDue},
		{name: "contract execution before Won", tender: lifecycle.Tender{State: lifecycle.StateSubmitted},
			run: func(s *Tenders, ctx context.Context, id identity.Identity, tid uuid.UUID) error {
				_, _, err := s.RecordContractExecution(ctx, id, moveKey, tid, ContractExecution{ExecutedOn: "2026-12-01"})
				return err
			}, want: errcode.TenderStateConflict},
		{name: "contract execution naming a deleted version", tender: lifecycle.Tender{State: lifecycle.StateWon},
			setup: func(c *moveCase) {
				// Live at the first check, deleted by the time the Tender row is locked.
				c.cites(t, nil)
				gomock.InOrder(
					c.f.store.EXPECT().IsLiveDocumentVersion(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil),
					c.f.store.EXPECT().IsLiveDocumentVersion(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(false, nil))
			},
			run: func(s *Tenders, ctx context.Context, id identity.Identity, tid uuid.UUID) error {
				doc := uuid.New()
				_, _, err := s.RecordContractExecution(ctx, id, moveKey, tid, ContractExecution{ExecutedOn: "2026-12-01", DocumentVersionID: &doc})
				return err
			}, want: errcode.DocumentVersionNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newMoveCase(t, tt.tender, tt.text)
			if tt.setup != nil {
				tt.setup(c)
			}
			assert.Equal(t, tt.want, codeOf(t, tt.run(c.f.svc, context.Background(), c.id, c.tid)))
		})
	}
}

var lapseNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// lapsableTender is an assessing Tender whose lapse was proposed in this state and whose deadline has passed.
func lapsableTender() lifecycle.Tender {
	changed, proposed, deadline := lapseNow.Add(-48*time.Hour), lapseNow.Add(-2*time.Hour), lapseNow.Add(-time.Hour)
	return lifecycle.Tender{State: lifecycle.StateAssessing, StateChangedAt: changed, LapseProposedAt: &proposed, SubmissionDeadline: &deadline}
}

func newLapseCase(t *testing.T, cur lifecycle.Tender, withText bool) *moveCase {
	t.Helper()
	c := newMoveCase(t, cur, withText)
	c.f.svc.now = func() time.Time { return lapseNow }
	return c
}

// lapseWrites records what a lapse wrote and the order of its writes.
type lapseWrites struct {
	order   []string
	entries []evidence.Draft
	event   port.Event
}

func (w *lapseWrites) entry(entryType string) evidence.Draft {
	for _, e := range w.entries {
		if e.EntryType == entryType {
			return e
		}
	}
	return evidence.Draft{}
}

// lapseSucceeds expects a lapse's whole write over the live Stages; moved is the Tender the guarded update answers.
func lapseSucceeds(t *testing.T, c *moveCase, moved lifecycle.Tender, live []lifecycle.LiveStage, pending int) *lapseWrites {
	t.Helper()
	w := &lapseWrites{}
	c.f.store.EXPECT().Move(gomock.Any(), c.id.TenantID, c.tid, gomock.Any(), lifecycle.StateLapsed).DoAndReturn(
		func(_ context.Context, tenant, tid uuid.UUID, _, to lifecycle.State) (lifecycle.Tender, error) {
			w.order = append(w.order, "move")
			m := moved
			m.ID, m.TenantID, m.State = tid, tenant, to
			return m, nil
		})
	c.f.store.EXPECT().LockLiveStages(gomock.Any(), c.id.TenantID, c.tid).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) ([]lifecycle.LiveStage, error) {
			w.order = append(w.order, "lock")
			return live, nil
		})
	c.f.store.EXPECT().MoveStage(gomock.Any(), c.id.TenantID, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, _, to string) error {
			w.order = append(w.order, "stage:"+to)
			return nil
		}).Times(len(live))
	c.f.store.EXPECT().CancelInstancesOfEndedStages(gomock.Any(), c.id.TenantID, c.tid).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) error {
			w.order = append(w.order, "instances")
			return nil
		})
	c.f.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		require.NoError(t, evidence.Validate(d), "the payload fits its shape")
		w.order = append(w.order, "append:"+d.EntryType)
		w.entries = append(w.entries, d)
		return evidence.Entry{Draft: d, Seq: 9}, nil
	}).MinTimes(1)
	c.f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
		require.Len(t, evs, 1)
		w.order = append(w.order, "enqueue")
		w.event = evs[0]
		return nil
	})
	c.f.keys.EXPECT().Complete(gomock.Any(), c.id.TenantID, "k", gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, string, idempotency.Result) error {
			w.order = append(w.order, "complete")
			return nil
		})
	c.f.store.EXPECT().PendingEngineCalls(gomock.Any(), c.id.TenantID, c.tid).Return(pending, nil)
	return w
}

func TestConfirmLapse_SubmittedTender_EventNamesTheOfferValidityBasis(t *testing.T) {
	cur := lapsableTender()
	cur.State = lifecycle.StateSubmitted
	validUntil := lapseNow.Add(-time.Hour)
	cur.OfferValidUntil = &validUntil
	c := newLapseCase(t, cur, false)
	w := lapseSucceeds(t, c, lifecycle.Tender{}, nil, 0)

	_, _, err := c.f.svc.ConfirmLapse(context.Background(), c.id, moveKey, c.tid, Lapse{})
	require.NoError(t, err)
	payload := w.event.Payload.(map[string]any)
	assert.Equal(t, lifecycle.DeadlineOfferValidity, payload["basis"])
	assert.Equal(t, validUntil.UTC().Format(time.RFC3339Nano), payload["due_at"])
}

func TestConfirmLapse_TenderNotVisible_ReturnsTenderNotFound(t *testing.T) {
	owner := uuid.New()
	cases := []struct {
		name  string
		owner uuid.UUID
	}{
		{name: "no Tender has the id"},
		{name: "the Tender belongs to another tenant", owner: owner},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, id, tid := newFixture(t), admin(), uuid.New()
			f.store.EXPECT().Get(gomock.Any(), gomock.Any(), tid).DoAndReturn(
				func(_ context.Context, tenant, tid uuid.UUID) (lifecycle.Tender, error) {
					if tc.owner == uuid.Nil || tenant != tc.owner {
						return lifecycle.Tender{}, lifecycle.ErrNotFound
					}
					return lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateAssessing}, nil
				})

			// Nothing is encrypted, claimed or written: the mocks fail the test on any call.
			_, _, err := f.svc.ConfirmLapse(context.Background(), id, moveKey, tid, Lapse{})
			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, errcode.TenderNotFound, e.Code)
			assert.Equal(t, 404, e.Code.Status())
		})
	}
}

func TestConfirmLapse_RestrictedTenderWithViewGrant_ReturnsGrantLevelInsufficient(t *testing.T) {
	f, id, tid := newFixture(t), admin(), uuid.New()
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing, Restricted: true}, nil)
	f.grants.EXPECT().Check(gomock.Any(), id.TenantID, tid, id.UserID, true).Return(access.Grant{Level: access.LevelView}, nil)

	_, _, err := f.svc.ConfirmLapse(context.Background(), id, moveKey, tid, Lapse{})
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.GrantLevelInsufficient, e.Code)
	assert.Equal(t, 403, e.Code.Status())
}

func TestConfirmLapse_ReasonCategoryLength_AcceptsSixtyFourAndRefusesSixtyFive(t *testing.T) {
	sixtyFour := "abbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	require.Len(t, sixtyFour, 64)
	cases := []struct {
		name     string
		category string
		invalid  bool
	}{
		{name: "64 characters", category: sixtyFour},
		{name: "65 characters", category: sixtyFour + "b", invalid: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			category := tc.category
			if tc.invalid {
				// The category is checked before anything is read: the mocks fail the test on any call.
				_, _, err := newFixture(t).svc.ConfirmLapse(context.Background(), admin(), moveKey, uuid.New(), Lapse{ReasonCategory: &category})
				e, ok := errcode.As(err)
				require.True(t, ok, "%v", err)
				assert.Equal(t, errcode.ReasonCategoryInvalid, e.Code)
				assert.Equal(t, 422, e.Code.Status())
				return
			}
			c := newLapseCase(t, lapsableTender(), false)
			w := lapseSucceeds(t, c, lifecycle.Tender{}, nil, 0)
			_, _, err := c.f.svc.ConfirmLapse(context.Background(), c.id, moveKey, c.tid, Lapse{ReasonCategory: &category})
			require.NoError(t, err)
			assert.Equal(t, "TenderLapsed", w.event.Type)
		})
	}
}

func TestConfirmLapse_StateNotLapsable_ReturnsTenderStateConflict(t *testing.T) {
	cases := []struct {
		name string
		from lifecycle.State
	}{
		{name: "received", from: lifecycle.StateReceived},
		{name: "won", from: lifecycle.StateWon},
		{name: "on hold", from: lifecycle.StateOnHold},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cur := lapsableTender()
			cur.State = tc.from
			// No move, entry, event or key completion is expected: the mocks fail the test on any of them.
			c := newLapseCase(t, cur, false)
			_, _, err := c.f.svc.ConfirmLapse(context.Background(), c.id, moveKey, c.tid, Lapse{})
			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, errcode.TenderStateConflict, e.Code)
			assert.Equal(t, 409, e.Code.Status())
		})
	}
}

func TestConfirmLapse_ClosedHooks_RunInTheTransactionAfterTheStageMoves(t *testing.T) {
	c := newLapseCase(t, lapsableTender(), false)
	stage := lifecycle.LiveStage{ID: uuid.New(), TenderID: c.tid, Type: "bid_preparation", State: "in_progress"}
	w := lapseSucceeds(t, c, lifecycle.Tender{}, []lifecycle.LiveStage{stage}, 2)
	c.f.svc = NewTenders(c.f.svc.access, c.f.store, c.f.log, c.f.out, c.f.svc.writes, c.f.crypto, withdrawalHook{calls: &w.order, name: "constructor"}).
		WithDecisions(withdrawalHook{calls: &w.order, name: "decisions"}).
		WithDeliverables(withdrawalHook{calls: &w.order, name: "deliverables"})
	c.f.svc.now = func() time.Time { return lapseNow }

	res, _, err := c.f.svc.ConfirmLapse(context.Background(), c.id, moveKey, c.tid, Lapse{})
	require.NoError(t, err)
	assert.Equal(t, 2, res.EngineCallsPending)
	assert.Equal(t, []string{
		"move", "lock", "stage:cancelled", "append:" + lifecycle.EntryStageMoved, "instances",
		"decisions:lapsed", "constructor:lapsed", "deliverables:lapsed",
		"append:" + lifecycle.EntryTenderMoved, "enqueue", "complete",
	}, w.order, "the hooks run on the lapsed Tender after the Stages move, before the entry, the event and the key complete (§7.1.13 step 5)")
}

func TestConfirmLapse_Reason_IsSealedAndOnlyItsHashIsRecorded(t *testing.T) {
	reason := "offer validity ended without an award"
	c := newLapseCase(t, lapsableTender(), false)
	var plain []byte
	c.f.crypto.EXPECT().Encrypt(gomock.Any(), c.id.TenantID, "evidence_entry_text", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, p []byte) (string, error) {
			plain = p
			return "vault:v1:x", nil
		})
	w := lapseSucceeds(t, c, lifecycle.Tender{}, nil, 0)

	_, _, err := c.f.svc.ConfirmLapse(context.Background(), c.id, moveKey, c.tid, Lapse{Reason: &reason})
	require.NoError(t, err)
	require.JSONEq(t, `{"reason":"`+reason+`"}`, string(plain))
	moved := w.entry(lifecycle.EntryTenderMoved)
	require.NotNil(t, moved.Text)
	assert.Equal(t, "vault:v1:x", moved.Text.Protected, "the sealed text rides on the entry")
	assert.Equal(t, evidence.HashText(string(plain)), moved.Text.SHA256)
	assert.Equal(t, moved.Text.SHA256, moved.Payload["text_sha256"], "the facts carry the hash of the text")
	assert.NotContains(t, moved.Payload, "reason")
	for _, v := range moved.Payload {
		assert.NotEqual(t, reason, v)
	}
	assert.NotContains(t, w.event.Payload, "reason", "the event leaves the text out")
}

func TestConfirmLapse_WriteFails_ReturnsTheErrorAndCompletesNoKey(t *testing.T) {
	stage := lifecycle.LiveStage{ID: uuid.New(), Type: "expression_of_interest", State: "in_progress"}
	moved := func(c *moveCase) {
		c.f.store.EXPECT().Move(gomock.Any(), c.id.TenantID, c.tid, gomock.Any(), lifecycle.StateLapsed).Return(
			lifecycle.Tender{ID: c.tid, TenantID: c.id.TenantID, State: lifecycle.StateLapsed}, nil)
	}
	cases := []struct {
		name  string
		hook  bool
		setup func(c *moveCase)
	}{
		{name: "Tender move", setup: func(c *moveCase) {
			c.f.store.EXPECT().Move(gomock.Any(), c.id.TenantID, c.tid, gomock.Any(), lifecycle.StateLapsed).Return(lifecycle.Tender{}, assert.AnError)
		}},
		{name: "live Stage lock", setup: func(c *moveCase) {
			moved(c)
			c.f.store.EXPECT().LockLiveStages(gomock.Any(), c.id.TenantID, c.tid).Return(nil, assert.AnError)
		}},
		{name: "Stage move", setup: func(c *moveCase) {
			moved(c)
			c.f.store.EXPECT().LockLiveStages(gomock.Any(), c.id.TenantID, c.tid).Return([]lifecycle.LiveStage{stage}, nil)
			c.f.store.EXPECT().MoveStage(gomock.Any(), c.id.TenantID, stage.ID, stage.State, "lapsed").Return(assert.AnError)
		}},
		{name: "StageMoved append", setup: func(c *moveCase) {
			moved(c)
			c.f.store.EXPECT().LockLiveStages(gomock.Any(), c.id.TenantID, c.tid).Return([]lifecycle.LiveStage{stage}, nil)
			c.f.store.EXPECT().MoveStage(gomock.Any(), c.id.TenantID, stage.ID, stage.State, "lapsed").Return(nil)
			c.f.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, assert.AnError)
		}},
		{name: "instance cancel", setup: func(c *moveCase) {
			moved(c)
			c.f.store.EXPECT().LockLiveStages(gomock.Any(), c.id.TenantID, c.tid).Return(nil, nil)
			c.f.store.EXPECT().CancelInstancesOfEndedStages(gomock.Any(), c.id.TenantID, c.tid).Return(assert.AnError)
		}},
		{name: "closed-state hook", hook: true, setup: func(c *moveCase) {
			moved(c)
			c.closes()
		}},
		{name: "TenderMoved append", setup: func(c *moveCase) {
			moved(c)
			c.closes()
			c.f.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, assert.AnError)
		}},
		{name: "event enqueue", setup: func(c *moveCase) {
			moved(c)
			c.closes()
			c.f.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 9}, nil)
			c.f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(assert.AnError)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Nothing after the failing call is expected, and no key completion: the mocks fail the test on any.
			c := newLapseCase(t, lapsableTender(), false)
			if tc.hook {
				var calls []string
				c.f.svc.WithDecisions(withdrawalHook{calls: &calls, name: "decisions", err: assert.AnError})
			}
			tc.setup(c)
			_, _, err := c.f.svc.ConfirmLapse(context.Background(), c.id, moveKey, c.tid, Lapse{})
			require.ErrorIs(t, err, assert.AnError)
		})
	}
}

func TestConfirmLapse_ReplayedKey_AnswersTheCurrentTenderWithoutASecondMove(t *testing.T) {
	f, id, tid := newFixture(t), admin(), uuid.New()
	metrics := &movedMetrics{}
	f.svc.WithMetrics(metrics)
	current := lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateLapsed}
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(current, nil).Times(2)
	f.keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(&idempotency.Record{
		Fingerprint: "fp", Result: &idempotency.Result{Status: 200, Type: resultTender, ID: tid}}, nil)
	f.store.EXPECT().PendingEngineCalls(gomock.Any(), id.TenantID, tid).Return(1, nil)

	// No lock, move, entry, event or key completion is expected: the mocks fail the test on any of them.
	res, replayed, err := f.svc.ConfirmLapse(context.Background(), id, moveKey, tid, Lapse{})
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, lifecycle.StateLapsed, res.State)
	assert.Equal(t, 1, res.EngineCallsPending)
	assert.Empty(t, metrics.states, "a replay counts no move")
}

// The two requests are run one after the other with the first request's read stale: this stands in for the interleaving
// the row lock serialises, and checks the loser's answer, not the locking.
func TestConfirmLapse_SecondKeyAfterTheFirstCommitted_ReturnsTenderClosed(t *testing.T) {
	c := newLapseCase(t, lapsableTender(), false)
	lapseSucceeds(t, c, lifecycle.Tender{}, nil, 0)
	_, _, err := c.f.svc.ConfirmLapse(context.Background(), c.id, moveKey, c.tid, Lapse{})
	require.NoError(t, err)

	second := &write.Key{Value: "k2", Fingerprint: "fp2"}
	c.f.keys.EXPECT().Claim(gomock.Any(), c.id.TenantID, "k2", "fp2", nil).Return(nil, nil)
	c.f.store.EXPECT().GetForUpdate(gomock.Any(), c.id.TenantID, c.tid).Return(
		lifecycle.Tender{ID: c.tid, TenantID: c.id.TenantID, State: lifecycle.StateLapsed}, nil)
	_, _, err = c.f.svc.ConfirmLapse(context.Background(), c.id, second, c.tid, Lapse{})
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.TenderClosed, e.Code)
	assert.Equal(t, 409, e.Code.Status())
}

func TestConfirmLapse_Event_CarriesOptionalFieldsOnlyWhenSet(t *testing.T) {
	client, owner := uuid.New(), uuid.New()
	deadline := lapseNow.Add(-time.Hour)
	terminal := lapseNow
	cases := []struct {
		name    string
		moved   lifecycle.Tender
		present []string
		absent  []string
	}{
		{name: "fields set", moved: lifecycle.Tender{ClientID: &client, BDOwnerUserID: &owner, SubmissionDeadline: &deadline, TerminalAt: &terminal},
			present: []string{"client_id", "bd_owner_user_id", "submission_deadline", "terminal_at", "basis", "due_at"}},
		{name: "fields unset", moved: lifecycle.Tender{},
			present: []string{"basis", "due_at"}, absent: []string{"client_id", "bd_owner_user_id", "submission_deadline", "terminal_at"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newLapseCase(t, lapsableTender(), false)
			w := lapseSucceeds(t, c, tc.moved, nil, 0)
			_, _, err := c.f.svc.ConfirmLapse(context.Background(), c.id, moveKey, c.tid, Lapse{})
			require.NoError(t, err)
			assert.Equal(t, "TenderLapsed", w.event.Type)
			payload := w.event.Payload.(map[string]any)
			for _, k := range tc.present {
				assert.Contains(t, payload, k)
			}
			for _, k := range tc.absent {
				assert.NotContains(t, payload, k)
			}
		})
	}
}

func TestResume_GrantCheckFails_ReturnsTheErrorBeforeAnythingIsWritten(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code errcode.Code
	}{
		{name: "the grant service is down", err: errcode.New(errcode.TenderACLUnavailable, ""), code: errcode.TenderACLUnavailable},
		{name: "the grant check fails unexpectedly", err: assert.AnError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			id, tid := admin(), uuid.New()
			held := lifecycle.StateActive
			f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(
				lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateOnHold, HeldFromState: &held, Restricted: true}, nil)
			f.grants.EXPECT().Check(gomock.Any(), id.TenantID, tid, id.UserID, true).Return(access.Grant{}, tc.err)

			_, _, err := f.svc.Resume(context.Background(), id, moveKey, tid, "client is back")
			require.ErrorIs(t, err, tc.err)
			if tc.code != (errcode.Code{}) {
				assert.Equal(t, tc.code, codeOf(t, err))
			}
		})
	}
}

func TestMoveChecksBeforeTheTransaction(t *testing.T) {
	f := newFixture(t)
	bad := "Not Snake"
	_, _, err := f.svc.CounterpartyWithdrawal(context.Background(), admin(), moveKey, uuid.New(), Withdrawal{Party: "x", Reason: "y", ReasonCategory: &bad})
	assert.Equal(t, errcode.ReasonCategoryInvalid, codeOf(t, err))

	_, _, err = f.svc.Hold(context.Background(), identity.Identity{TenantID: uuid.New()}, moveKey, uuid.New(), Hold{Reason: "x"})
	assert.Equal(t, errcode.RoleInsufficient, codeOf(t, err), "moves are Tender Admin only")

	id, tid := admin(), uuid.New()
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, State: lifecycle.StateActive}, nil)
	f.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("", errcode.New(errcode.EncryptionUnavailable, ""))
	_, _, err = f.svc.Hold(context.Background(), id, moveKey, tid, Hold{Reason: "x"})
	assert.Equal(t, errcode.EncryptionUnavailable, codeOf(t, err), "nothing is written when the text cannot be encrypted")
}

// withdrawalWrites records what a withdrawal wrote: its evidence entries and its event.
type withdrawalWrites struct {
	entries []evidence.Draft
	event   port.Event
}

// withdrawalSucceeds expects a withdrawal's whole write over the live Stages and records it.
func withdrawalSucceeds(t *testing.T, c *moveCase, cur lifecycle.Tender, live []lifecycle.LiveStage, pending int) *withdrawalWrites {
	t.Helper()
	w := &withdrawalWrites{}
	terminal := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	c.f.store.EXPECT().Move(gomock.Any(), c.id.TenantID, c.tid, cur.State, lifecycle.StateWithdrawn).DoAndReturn(
		func(_ context.Context, tenant, tid uuid.UUID, _, to lifecycle.State) (lifecycle.Tender, error) {
			moved := cur
			moved.ID, moved.TenantID, moved.State, moved.TerminalAt = tid, tenant, to, &terminal
			return moved, nil
		})
	c.closes(live...)
	c.f.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		require.NoError(t, evidence.Validate(d), "the payload fits its shape")
		w.entries = append(w.entries, d)
		return evidence.Entry{Draft: d, Seq: 9}, nil
	}).MinTimes(1)
	c.f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
		require.Len(t, evs, 1)
		w.event = evs[0]
		return nil
	})
	c.f.keys.EXPECT().Complete(gomock.Any(), c.id.TenantID, "k", gomock.Any()).Return(nil)
	c.f.store.EXPECT().PendingEngineCalls(gomock.Any(), c.id.TenantID, c.tid).Return(pending, nil)
	return w
}

func TestCounterpartyWithdrawal_OpenStates_MovesToWithdrawn(t *testing.T) {
	cases := []struct {
		name string
		from lifecycle.State
	}{
		{name: "received", from: lifecycle.StateReceived},
		{name: "assessing", from: lifecycle.StateAssessing},
		{name: "active", from: lifecycle.StateActive},
		{name: "submitted", from: lifecycle.StateSubmitted},
		{name: "won", from: lifecycle.StateWon},
		{name: "on hold", from: lifecycle.StateOnHold},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newMoveCase(t, lifecycle.Tender{State: tc.from}, true)
			w := withdrawalSucceeds(t, c, lifecycle.Tender{State: tc.from}, nil, 0)
			_, replayed, err := c.f.svc.CounterpartyWithdrawal(context.Background(), c.id, moveKey, c.tid, Withdrawal{Party: "Client", Reason: "budget"})
			require.NoError(t, err)
			assert.False(t, replayed)

			require.NotEmpty(t, w.entries)
			moved := w.entries[len(w.entries)-1]
			assert.Equal(t, lifecycle.EntryTenderMoved, moved.EntryType)
			assert.Equal(t, string(tc.from), moved.Payload["from_state"])
			assert.Equal(t, "withdrawn", moved.Payload["to_state"])
			assert.Equal(t, lifecycle.CauseCounterpartyWithdrawal, moved.Payload["cause"])
			assert.Equal(t, "TenderWithdrawn", w.event.Type)
			assert.Equal(t, string(tc.from), w.event.Payload.(map[string]any)["withdrawn_from_state"])
			assert.Equal(t, "counterparty", w.event.Payload.(map[string]any)["party_kind"])
		})
	}
}

func TestCounterpartyWithdrawal_ClosedStates_ReturnsTenderClosed(t *testing.T) {
	cases := []struct {
		name string
		from lifecycle.State
	}{
		{name: "rejected", from: lifecycle.StateRejected},
		{name: "declined", from: lifecycle.StateDeclined},
		{name: "contracted", from: lifecycle.StateContracted},
		{name: "lost", from: lifecycle.StateLost},
		{name: "lapsed", from: lifecycle.StateLapsed},
		{name: "withdrawn", from: lifecycle.StateWithdrawn},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// No store move, entry, event or key completion is expected: the mocks fail the test on any of them.
			c := newMoveCase(t, lifecycle.Tender{State: tc.from}, true)
			_, _, err := c.f.svc.CounterpartyWithdrawal(context.Background(), c.id, moveKey, c.tid, Withdrawal{Party: "Client", Reason: "budget"})
			assert.Equal(t, errcode.TenderClosed, codeOf(t, err))
		})
	}
}

func TestCounterpartyWithdrawal_TenderGoneAtLock_ReturnsTenderNotFound(t *testing.T) {
	f, id, tid := newFixture(t), admin(), uuid.New()
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateActive}, nil)
	f.crypto.EXPECT().Encrypt(gomock.Any(), id.TenantID, "evidence_entry_text", gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
	f.keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(nil, nil)
	f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{}, lifecycle.ErrNotFound)
	_, _, err := f.svc.CounterpartyWithdrawal(context.Background(), id, moveKey, tid, Withdrawal{Party: "Client", Reason: "budget"})
	assert.Equal(t, errcode.TenderNotFound, codeOf(t, err))
}

// withdrawalHook is a closed-Tender hook that records the state it saw; as a StageDeliverables it also stands in for
// the deliverables module.
type withdrawalHook struct {
	calls *[]string
	name  string
	err   error
}

func (h withdrawalHook) OnTenderClosed(_ context.Context, t lifecycle.Tender) error {
	*h.calls = append(*h.calls, h.name+":"+string(t.State))
	return h.err
}

func (h withdrawalHook) Created(context.Context, portauth.StageStart) error { return nil }
func (h withdrawalHook) Ended(context.Context, portauth.StageEnd) error     { return nil }

func TestCounterpartyWithdrawal_ClosedHooks_RunInOrderAfterTheMove(t *testing.T) {
	c := newMoveCase(t, lifecycle.Tender{State: lifecycle.StateActive}, true)
	var calls []string
	c.f.svc = NewTenders(c.f.svc.access, c.f.store, c.f.log, c.f.out, c.f.svc.writes, c.f.crypto, withdrawalHook{calls: &calls, name: "constructor"}).
		WithDecisions(withdrawalHook{calls: &calls, name: "decisions"}).
		WithDeliverables(withdrawalHook{calls: &calls, name: "deliverables"})
	withdrawalSucceeds(t, c, lifecycle.Tender{State: lifecycle.StateActive}, nil, 0)
	_, _, err := c.f.svc.CounterpartyWithdrawal(context.Background(), c.id, moveKey, c.tid, Withdrawal{Party: "Client", Reason: "budget"})
	require.NoError(t, err)
	assert.Equal(t, []string{"decisions:withdrawn", "constructor:withdrawn", "deliverables:withdrawn"}, calls,
		"decisions first, then the constructor's hooks, then the deliverables module, each on the withdrawn Tender (§7.1.13 step 5)")
}

func TestCounterpartyWithdrawal_ClosingStepFails_ReturnsTheErrorAndWritesNothingMore(t *testing.T) {
	stage := lifecycle.LiveStage{ID: uuid.New(), Type: "bid_preparation", State: "in_progress"}
	moved := func(c *moveCase) {
		c.f.store.EXPECT().Move(gomock.Any(), c.id.TenantID, c.tid, gomock.Any(), lifecycle.StateWithdrawn).Return(
			lifecycle.Tender{ID: c.tid, TenantID: c.id.TenantID, State: lifecycle.StateWithdrawn}, nil)
	}
	cases := []struct {
		name  string
		hook  bool
		setup func(c *moveCase)
	}{
		{name: "Tender move", setup: func(c *moveCase) {
			c.f.store.EXPECT().Move(gomock.Any(), c.id.TenantID, c.tid, gomock.Any(), lifecycle.StateWithdrawn).Return(lifecycle.Tender{}, assert.AnError)
		}},
		{name: "live Stage lock", setup: func(c *moveCase) {
			moved(c)
			c.f.store.EXPECT().LockLiveStages(gomock.Any(), c.id.TenantID, c.tid).Return(nil, assert.AnError)
		}},
		{name: "Stage move", setup: func(c *moveCase) {
			moved(c)
			c.f.store.EXPECT().LockLiveStages(gomock.Any(), c.id.TenantID, c.tid).Return([]lifecycle.LiveStage{stage}, nil)
			c.f.store.EXPECT().MoveStage(gomock.Any(), c.id.TenantID, stage.ID, stage.State, "cancelled").Return(assert.AnError)
		}},
		{name: "StageMoved append", setup: func(c *moveCase) {
			moved(c)
			c.f.store.EXPECT().LockLiveStages(gomock.Any(), c.id.TenantID, c.tid).Return([]lifecycle.LiveStage{stage}, nil)
			c.f.store.EXPECT().MoveStage(gomock.Any(), c.id.TenantID, stage.ID, stage.State, "cancelled").Return(nil)
			c.f.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, assert.AnError)
		}},
		{name: "instance cancel", setup: func(c *moveCase) {
			moved(c)
			c.f.store.EXPECT().LockLiveStages(gomock.Any(), c.id.TenantID, c.tid).Return(nil, nil)
			c.f.store.EXPECT().CancelInstancesOfEndedStages(gomock.Any(), c.id.TenantID, c.tid).Return(assert.AnError)
		}},
		{name: "closed-state hook", hook: true, setup: func(c *moveCase) {
			moved(c)
			c.f.store.EXPECT().LockLiveStages(gomock.Any(), c.id.TenantID, c.tid).Return(nil, nil)
			c.f.store.EXPECT().CancelInstancesOfEndedStages(gomock.Any(), c.id.TenantID, c.tid).Return(nil)
		}},
		{name: "TenderMoved append", setup: func(c *moveCase) {
			moved(c)
			c.closes()
			c.f.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, assert.AnError)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Nothing after the failing call is expected, and no key completion: the mocks fail the test on any.
			c := newMoveCase(t, lifecycle.Tender{State: lifecycle.StateActive}, true)
			if tc.hook {
				var calls []string
				c.f.svc.WithDecisions(withdrawalHook{calls: &calls, name: "decisions", err: assert.AnError})
			}
			tc.setup(c)
			_, _, err := c.f.svc.CounterpartyWithdrawal(context.Background(), c.id, moveKey, c.tid, Withdrawal{Party: "Client", Reason: "budget"})
			require.ErrorIs(t, err, assert.AnError)
		})
	}
}

func TestCounterpartyWithdrawal_Success_LeavesEngineCallsToTheJob(t *testing.T) {
	c := newMoveCase(t, lifecycle.Tender{State: lifecycle.StateActive}, true)
	inline := &settler{}
	c.f.svc.WithEngine(inline)
	stage := lifecycle.LiveStage{ID: uuid.New(), Type: "bid_preparation", State: "in_progress"}
	withdrawalSucceeds(t, c, lifecycle.Tender{State: lifecycle.StateActive}, []lifecycle.LiveStage{stage}, 3)
	res, _, err := c.f.svc.CounterpartyWithdrawal(context.Background(), c.id, moveKey, c.tid, Withdrawal{Party: "Client", Reason: "budget"})
	require.NoError(t, err)
	assert.Empty(t, inline.tenders, "a withdrawal settles no engine call inside the request (§7.1.10)")
	assert.Equal(t, 3, res.EngineCallsPending, "the cancelled instances still to be sent")
}

func TestCounterpartyWithdrawal_Event_CarriesOptionalFieldsOnlyWhenSet(t *testing.T) {
	client, owner := uuid.New(), uuid.New()
	deadline := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		tender  lifecycle.Tender
		present []string
		absent  []string
	}{
		{name: "fields set", tender: lifecycle.Tender{State: lifecycle.StateActive, ClientID: &client, BDOwnerUserID: &owner, SubmissionDeadline: &deadline},
			present: []string{"client_id", "bd_owner_user_id", "submission_deadline", "terminal_at"}},
		{name: "fields unset", tender: lifecycle.Tender{State: lifecycle.StateActive},
			present: []string{"terminal_at"}, absent: []string{"client_id", "bd_owner_user_id", "submission_deadline"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newMoveCase(t, tc.tender, true)
			w := withdrawalSucceeds(t, c, tc.tender, nil, 0)
			if tc.tender.ClientID != nil {
				c.f.store.EXPECT().Client(gomock.Any(), c.id.TenantID, client).Return(portlc.Client{Name: "Ministry"}, nil).AnyTimes()
			}
			_, _, err := c.f.svc.CounterpartyWithdrawal(context.Background(), c.id, moveKey, c.tid, Withdrawal{Party: "Client", Reason: "budget"})
			require.NoError(t, err)
			payload := w.event.Payload.(map[string]any)
			for _, k := range tc.present {
				assert.Contains(t, payload, k)
			}
			for _, k := range tc.absent {
				assert.NotContains(t, payload, k)
			}
		})
	}
}

func TestCounterpartyWithdrawal_ClientNotFound_AnswersNullClientName(t *testing.T) {
	client := uuid.New()
	cur := lifecycle.Tender{State: lifecycle.StateActive, ClientID: &client}
	c := newMoveCase(t, cur, true)
	withdrawalSucceeds(t, c, cur, nil, 0)
	c.f.store.EXPECT().Client(gomock.Any(), c.id.TenantID, client).Return(portlc.Client{}, lifecycle.ErrNotFound).AnyTimes()
	res, _, err := c.f.svc.CounterpartyWithdrawal(context.Background(), c.id, moveKey, c.tid, Withdrawal{Party: "Client", Reason: "budget"})
	require.NoError(t, err)
	assert.Nil(t, res.ClientName)
}

// holdSucceeds expects a whole hold of cur and answers the event it enqueues, filled once the call has run.
func holdSucceeds(t *testing.T, c *moveCase, cur lifecycle.Tender) *port.Event {
	t.Helper()
	c.f.store.EXPECT().Move(gomock.Any(), c.id.TenantID, c.tid, cur.State, lifecycle.StateOnHold).DoAndReturn(
		func(_ context.Context, tenant, tid uuid.UUID, _, to lifecycle.State) (lifecycle.Tender, error) {
			moved := cur
			moved.ID, moved.TenantID, moved.State = tid, tenant, to
			return moved, nil
		})
	c.f.store.EXPECT().SetStagesWanted(gomock.Any(), c.id.TenantID, c.tid, lifecycle.PosturePaused).Return(nil)
	c.f.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		require.NoError(t, evidence.Validate(d), "the payload fits its shape")
		return evidence.Entry{Draft: d, Seq: 9}, nil
	}).MinTimes(1)
	got := &port.Event{}
	c.f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
		require.Len(t, evs, 1)
		*got = evs[0]
		return nil
	})
	c.f.keys.EXPECT().Complete(gomock.Any(), c.id.TenantID, "k", gomock.Any()).Return(nil)
	c.f.store.EXPECT().PendingEngineCalls(gomock.Any(), c.id.TenantID, c.tid).Return(0, nil)
	return got
}

func TestHold_Event_CarriesOptionalFieldsOnlyWhenSet(t *testing.T) {
	client, owner := uuid.New(), uuid.New()
	deadline := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	terminal := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		tender  lifecycle.Tender
		present []string
		absent  []string
	}{
		{name: "fields set", tender: lifecycle.Tender{State: lifecycle.StateActive, ClientID: &client, BDOwnerUserID: &owner,
			SubmissionDeadline: &deadline, TerminalAt: &terminal},
			present: []string{"client_id", "bd_owner_user_id", "submission_deadline", "terminal_at"}},
		{name: "fields unset", tender: lifecycle.Tender{State: lifecycle.StateActive},
			absent: []string{"client_id", "bd_owner_user_id", "submission_deadline", "terminal_at"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newMoveCase(t, tc.tender, true)
			ev := holdSucceeds(t, c, tc.tender)
			if tc.tender.ClientID != nil {
				c.f.store.EXPECT().Client(gomock.Any(), c.id.TenantID, client).Return(portlc.Client{Name: "Ministry"}, nil).AnyTimes()
			}
			_, _, err := c.f.svc.Hold(context.Background(), c.id, moveKey, c.tid, Hold{Reason: "client asked"})
			require.NoError(t, err)
			payload := ev.Payload.(map[string]any)
			for _, k := range tc.present {
				assert.Contains(t, payload, k)
			}
			for _, k := range tc.absent {
				assert.NotContains(t, payload, k)
			}
		})
	}
}

// movedMetrics records the states the moved metric was counted for.
type movedMetrics struct {
	port.NopMetrics
	states []string
}

func (m *movedMetrics) TenderMoved(to string) { m.states = append(m.states, to) }

func TestHold_ReplayedKey_RunsNoMoveSettleOrMovedMetric(t *testing.T) {
	f, id, tid := newFixture(t), admin(), uuid.New()
	metrics, inline := &movedMetrics{}, &settler{}
	f.svc.WithEngine(inline).WithMetrics(metrics)
	held := lifecycle.StateActive
	current := lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateOnHold, HeldFromState: &held}
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(current, nil).Times(2)
	f.crypto.EXPECT().Encrypt(gomock.Any(), id.TenantID, "evidence_entry_text", gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
	f.keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(&idempotency.Record{
		Fingerprint: "fp", Result: &idempotency.Result{Status: 200, Type: resultTender, ID: tid}}, nil)
	f.store.EXPECT().PendingEngineCalls(gomock.Any(), id.TenantID, tid).Return(1, nil)

	// No lock, move, entry, event or key completion is expected: the mocks fail the test on any of them.
	res, replayed, err := f.svc.Hold(context.Background(), id, moveKey, tid, Hold{Reason: "client asked"})
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, lifecycle.StateOnHold, res.State)
	assert.Empty(t, inline.tenders, "a replay settles no engine call")
	assert.Empty(t, metrics.states, "a replay counts no move")
}

func TestHold_WriteFails_ReturnsTheErrorAndSettlesNothing(t *testing.T) {
	cases := []struct {
		name  string
		setup func(c *moveCase)
	}{
		{name: "the key claim fails", setup: func(c *moveCase) {
			c.f.keys.EXPECT().Claim(gomock.Any(), c.id.TenantID, "k", "fp", nil).Return(nil, assert.AnError)
		}},
		{name: "the key completion fails", setup: func(c *moveCase) {
			c.f.keys.EXPECT().Claim(gomock.Any(), c.id.TenantID, "k", "fp", nil).Return(nil, nil)
			c.f.store.EXPECT().GetForUpdate(gomock.Any(), c.id.TenantID, c.tid).Return(lifecycle.Tender{ID: c.tid, TenantID: c.id.TenantID, State: lifecycle.StateActive}, nil)
			c.f.store.EXPECT().Move(gomock.Any(), c.id.TenantID, c.tid, lifecycle.StateActive, lifecycle.StateOnHold).Return(
				lifecycle.Tender{ID: c.tid, TenantID: c.id.TenantID, State: lifecycle.StateOnHold}, nil)
			c.f.store.EXPECT().SetStagesWanted(gomock.Any(), c.id.TenantID, c.tid, lifecycle.PosturePaused).Return(nil)
			c.f.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 9}, nil)
			c.f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
			c.f.keys.EXPECT().Complete(gomock.Any(), c.id.TenantID, "k", gomock.Any()).Return(assert.AnError)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, id, tid := newFixture(t), admin(), uuid.New()
			c := &moveCase{f: f, id: id, tid: tid}
			metrics, inline := &movedMetrics{}, &settler{}
			f.svc.WithEngine(inline).WithMetrics(metrics)
			f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateActive}, nil)
			f.crypto.EXPECT().Encrypt(gomock.Any(), id.TenantID, "evidence_entry_text", gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
			tc.setup(c)

			// The detail and pending-count reads after the write are not expected: the mocks fail the test on them.
			_, _, err := f.svc.Hold(context.Background(), id, moveKey, tid, Hold{Reason: "client asked"})
			require.ErrorIs(t, err, assert.AnError)
			assert.Empty(t, inline.tenders, "no engine call is settled for a hold that did not commit")
			assert.Empty(t, metrics.states)
		})
	}
}
