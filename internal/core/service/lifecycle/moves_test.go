package lifecycle

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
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
			c.f.store.EXPECT().IsLiveDocumentVersion(gomock.Any(), c.id.TenantID, c.tid, doc).Return(true, nil)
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
				c.f.store.EXPECT().IsLiveDocumentVersion(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(false, nil)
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
