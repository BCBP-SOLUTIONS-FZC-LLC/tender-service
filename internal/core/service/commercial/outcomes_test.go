package commercial

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

// ocRig is the Outcomes service over mocks. The entry it appends has sequence 42, and the record the store holds
// after a write is the one the test names.
type ocRig struct {
	svc     *Outcomes
	store   *commercialmocks.MockOutcomeStore
	tenders *lifecyclemocks.MockTenderAccess
	id      identity.Identity
	tender  lifecycle.Tender

	entries   []evidence.Draft
	events    []port.Event
	entryErr  error
	enqueueEr error
}

func newOcRig(t *testing.T) *ocRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), RequestID: "req-1"}
	client := uuid.New()
	r := &ocRig{
		store: commercialmocks.NewMockOutcomeStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl), id: id,
		tender: lifecycle.Tender{
			ID: uuid.New(), TenantID: id.TenantID, ClientID: &client, Sector: new("infrastructure"), Region: new("gcc"),
			EstimatedValue: new("100000.00"), EstimatedValueCurrency: new("AED"), BidCostHours: new("40.50"), BidCostAmount: new("5000.25"),
			BidCostCurrency: new("AED"), Restricted: true, StateChangedAt: time.Date(2026, 12, 1, 23, 30, 0, 0, time.FixedZone("GST", 4*3600)),
		},
	}
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		if r.entryErr != nil {
			return evidence.Entry{}, r.entryErr
		}
		r.entries = append(r.entries, d)
		return evidence.Entry{Draft: d, Seq: 42}, nil
	}).AnyTimes()
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
		if r.enqueueEr != nil {
			return r.enqueueEr
		}
		r.events = append(r.events, evs...)
		return nil
	}).AnyTimes()
	r.svc = NewOutcomes(OutcomeDeps{Store: r.store, Tenders: r.tenders, Evidence: log, Outbox: outbox})
	return r
}

func (r *ocRig) moved(state lifecycle.State) lifecycle.Tender {
	t := r.tender
	t.State = state
	return t
}

// announced expects the read the event is built from and answers the record the store holds.
func (r *ocRig) announced(rec commercial.Outcome) {
	rec.TenderID, rec.TenantID = r.tender.ID, r.id.TenantID
	r.store.EXPECT().Outcome(gomock.Any(), r.id.TenantID, r.tender.ID).Return(rec, nil)
}

var errOutcomeDown = errors.New("database down")

func TestOutcomesOnTenderOutcomeInsertsTheRecord(t *testing.T) {
	sent := time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC)
	award := &lifecycle.AwardFacts{AwardedOn: "2026-12-03", Value: new("2500000.50"), Currency: new("AED"),
		Competitors: []lifecycle.Competitor{{Name: "Acme", Price: new("90000.00"), Currency: new("AED"), Rank: new(1)}}}
	tests := []struct {
		name          string
		state, from   lifecycle.State
		facts         lifecycle.OutcomeFacts
		submitted     *time.Time
		wantFinal     string
		wantClosedOn  string
		wantEstimated *string
		wantAwarded   *string
		wantCurrency  string
		wantReason    *string
		wantComps     string
	}{
		{name: "a Won Tender closes on the award date and keeps the estimate in the same currency", state: lifecycle.StateWon, from: lifecycle.StateSubmitted,
			facts: lifecycle.OutcomeFacts{ReasonCategory: new("best_value"), Award: award}, submitted: &sent, wantFinal: "won",
			wantClosedOn: "2026-12-03", wantEstimated: new("100000.00"), wantAwarded: new("2500000.50"), wantCurrency: "AED",
			wantReason: new("best_value"), wantComps: `[{"name":"Acme","price":"90000.00","currency":"AED","rank":1}]`},
		{name: "an award in another currency empties the estimate", state: lifecycle.StateWon, from: lifecycle.StateSubmitted,
			facts:     lifecycle.OutcomeFacts{Award: &lifecycle.AwardFacts{AwardedOn: "2026-12-03", Value: new("10.00"), Currency: new("USD")}},
			wantFinal: "won", wantClosedOn: "2026-12-03", wantAwarded: new("10.00"), wantCurrency: "USD", wantComps: `[]`},
		{name: "a lost Tender closes on the move date in UTC and keeps the award's competitors", state: lifecycle.StateLost, from: lifecycle.StateSubmitted,
			facts:     lifecycle.OutcomeFacts{ReasonCategory: new("price"), Award: &lifecycle.AwardFacts{AwardedOn: "2026-12-03", Competitors: award.Competitors}},
			wantFinal: "lost", wantClosedOn: "2026-12-01", wantEstimated: new("100000.00"), wantCurrency: "AED", wantReason: new("price"),
			wantComps: `[{"name":"Acme","price":"90000.00","currency":"AED","rank":1}]`},
		{name: "a rejection with no reason leaves it null", state: lifecycle.StateRejected, from: lifecycle.StateAssessing, wantFinal: "rejected",
			wantClosedOn: "2026-12-01", wantEstimated: new("100000.00"), wantCurrency: "AED", wantComps: `[]`},
		{name: "a decline", state: lifecycle.StateDeclined, from: lifecycle.StateAssessing, wantFinal: "declined", wantClosedOn: "2026-12-01",
			wantEstimated: new("100000.00"), wantCurrency: "AED", wantComps: `[]`},
		{name: "a lapse", state: lifecycle.StateLapsed, from: lifecycle.StateActive, wantFinal: "lapsed", wantClosedOn: "2026-12-01",
			wantEstimated: new("100000.00"), wantCurrency: "AED", wantComps: `[]`},
		{name: "a withdrawal from another state than Won inserts", state: lifecycle.StateWithdrawn, from: lifecycle.StateActive, wantFinal: "withdrawn",
			facts:        lifecycle.OutcomeFacts{WithdrawnBy: new(lifecycle.PartyCounterparty)},
			wantClosedOn: "2026-12-01", wantEstimated: new("100000.00"), wantCurrency: "AED", wantComps: `[]`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newOcRig(t)
			var inserted commercial.Outcome
			r.store.EXPECT().FirstMainOfferSentAt(gomock.Any(), r.id.TenantID, r.tender.ID).Return(tc.submitted, nil)
			r.store.EXPECT().InsertOutcome(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, o commercial.Outcome) error {
				inserted = o
				return nil
			})
			r.announced(commercial.Outcome{ID: uuid.New(), FinalState: tc.wantFinal, ClosedOn: tc.wantClosedOn, Competitors: json.RawMessage(tc.wantComps),
				ChainSeq: 42, RecordVersion: 1, Restricted: true, OccurredAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})

			require.NoError(t, r.svc.OnTenderOutcome(context.Background(), r.id, r.moved(tc.state), tc.from, tc.facts))

			assert.Equal(t, tc.wantFinal, inserted.FinalState)
			assert.Equal(t, tc.wantClosedOn, inserted.ClosedOn)
			assert.Equal(t, tc.wantEstimated, inserted.EstimatedValue)
			assert.Equal(t, tc.wantAwarded, inserted.AwardedValue)
			assert.Equal(t, tc.wantCurrency, *inserted.Currency)
			assert.Equal(t, tc.wantReason, inserted.ReasonCategory)
			assert.Equal(t, tc.facts.WithdrawnBy, inserted.WithdrawnBy, "the party of a withdrawal (rule 16)")
			assert.JSONEq(t, tc.wantComps, string(inserted.Competitors))
			assert.Equal(t, tc.submitted, inserted.SubmittedAt)
			assert.Equal(t, r.tender.ClientID, inserted.ClientID)
			assert.Equal(t, r.tender.Sector, inserted.Sector)
			assert.Equal(t, r.tender.Region, inserted.Region)
			assert.Equal(t, new("40.50"), inserted.BidCostHours, "the bid cost is copied as stored")
			assert.Equal(t, new("5000.25"), inserted.BidCostAmount)
			assert.Equal(t, new("AED"), inserted.BidCostCurrency, "the currency of the amount is copied with it")
			assert.True(t, inserted.Restricted, "the Tender's restricted flag is copied (rule 14)")
			assert.EqualValues(t, 42, inserted.ChainSeq, "the record keeps the sequence of the entry appended before it")

			require.Len(t, r.entries, 1)
			assert.Equal(t, commercial.EntryOutcomeWritten, r.entries[0].EntryType)
			assert.Equal(t, commercial.OutcomeWrittenFacts(r.tender.ID, tc.wantFinal), r.entries[0].Payload)
			assert.Equal(t, r.tender.ID, r.entries[0].ChainKey)
			assert.Equal(t, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: r.id.UserID}, r.entries[0].Actor)
			require.NoError(t, evidence.Validate(r.entries[0]), "the payload fits its registered shape")
			require.Len(t, r.events, 1)
			assert.Equal(t, commercial.EventOutcomeRecorded, r.events[0].Type)
			assert.Equal(t, r.tender.ID, r.events[0].OrderingKey)
		})
	}
}

func TestOutcomesOnTenderOutcomeUpdatesTheWonRecord(t *testing.T) {
	tests := []struct {
		name         string
		state        lifecycle.State
		withdrawnBy  *string
		wantClosedOn *string
	}{
		{name: "a contract keeps the award date", state: lifecycle.StateContracted},
		{name: "a withdrawal from Won takes the date and the party of the withdrawal", state: lifecycle.StateWithdrawn,
			withdrawnBy: new(lifecycle.PartyCompany), wantClosedOn: new("2026-12-01")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newOcRig(t)
			won := commercial.Outcome{ID: uuid.New(), FinalState: "won", ClosedOn: "2026-12-03", Competitors: json.RawMessage(`[]`)}
			r.store.EXPECT().Outcome(gomock.Any(), r.id.TenantID, r.tender.ID).Return(won, nil).Times(2)
			r.store.EXPECT().UpdateOutcomeState(gomock.Any(), r.id.TenantID, r.tender.ID, string(tc.state), tc.withdrawnBy, tc.wantClosedOn, int64(42)).Return(nil)

			require.NoError(t, r.svc.OnTenderOutcome(context.Background(), r.id, r.moved(tc.state), lifecycle.StateWon,
				lifecycle.OutcomeFacts{WithdrawnBy: tc.withdrawnBy}))

			require.Len(t, r.entries, 1)
			assert.Equal(t, commercial.OutcomeWrittenFacts(r.tender.ID, string(tc.state)), r.entries[0].Payload)
			require.Len(t, r.events, 1)
		})
	}
}

func TestOutcomesOnTenderOutcomeInsertsWhenTheWonRecordIsMissing(t *testing.T) {
	t.Run("a withdrawal from Won inserts the withdrawn record", func(t *testing.T) {
		r := newOcRig(t)
		r.store.EXPECT().Outcome(gomock.Any(), r.id.TenantID, r.tender.ID).Return(commercial.Outcome{}, commercial.ErrNotFound)
		r.store.EXPECT().FirstMainOfferSentAt(gomock.Any(), r.id.TenantID, r.tender.ID).Return(nil, nil)
		r.store.EXPECT().InsertOutcome(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, o commercial.Outcome) error {
			assert.Equal(t, "withdrawn", o.FinalState)
			return nil
		})
		r.announced(commercial.Outcome{ID: uuid.New(), FinalState: "withdrawn", Competitors: json.RawMessage(`[]`)})

		require.NoError(t, r.svc.OnTenderOutcome(context.Background(), r.id, r.moved(lifecycle.StateWithdrawn), lifecycle.StateWon, lifecycle.OutcomeFacts{}))
		assert.Len(t, r.events, 1)
	})
	t.Run("a contract inserts the record as won and moves it on, in one write", func(t *testing.T) {
		r := newOcRig(t)
		r.store.EXPECT().Outcome(gomock.Any(), r.id.TenantID, r.tender.ID).Return(commercial.Outcome{}, commercial.ErrNotFound)
		r.store.EXPECT().FirstMainOfferSentAt(gomock.Any(), r.id.TenantID, r.tender.ID).Return(nil, nil)
		r.store.EXPECT().InsertOutcome(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, o commercial.Outcome) error {
			assert.Equal(t, "won", o.FinalState, "the record's state machine has no move from nothing to contracted")
			return nil
		})
		r.store.EXPECT().UpdateOutcomeState(gomock.Any(), r.id.TenantID, r.tender.ID, "contracted", nil, nil, int64(42)).Return(nil)
		r.announced(commercial.Outcome{ID: uuid.New(), FinalState: "contracted", Competitors: json.RawMessage(`[]`)})

		require.NoError(t, r.svc.OnTenderOutcome(context.Background(), r.id, r.moved(lifecycle.StateContracted), lifecycle.StateWon, lifecycle.OutcomeFacts{}))
		require.Len(t, r.entries, 1)
		assert.Equal(t, commercial.OutcomeWrittenFacts(r.tender.ID, "contracted"), r.entries[0].Payload, "the entry names the final state")
		assert.Len(t, r.events, 1)
	})
}

func TestOutcomesOnTenderOutcomeIgnoresAStateThatHasNoRecord(t *testing.T) {
	for _, state := range []lifecycle.State{lifecycle.StateActive, lifecycle.StateSubmitted, lifecycle.StateOnHold} {
		r := newOcRig(t)
		require.NoError(t, r.svc.OnTenderOutcome(context.Background(), r.id, r.moved(state), lifecycle.StateAssessing, lifecycle.OutcomeFacts{}), state)
		assert.Empty(t, r.entries)
		assert.Empty(t, r.events)
	}
}

func TestOutcomesOnTenderOutcomeAnswersEveryFailure(t *testing.T) {
	steps := []struct {
		name  string
		setup func(r *ocRig)
	}{
		{name: "the submission read", setup: func(r *ocRig) {
			r.store.EXPECT().FirstMainOfferSentAt(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errOutcomeDown)
		}},
		{name: "the entry", setup: func(r *ocRig) {
			r.entryErr = errOutcomeDown
			r.store.EXPECT().FirstMainOfferSentAt(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
		}},
		{name: "the insert", setup: func(r *ocRig) {
			r.store.EXPECT().FirstMainOfferSentAt(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			r.store.EXPECT().InsertOutcome(gomock.Any(), gomock.Any()).Return(errOutcomeDown)
		}},
		{name: "the read of the written record", setup: func(r *ocRig) {
			r.store.EXPECT().FirstMainOfferSentAt(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			r.store.EXPECT().InsertOutcome(gomock.Any(), gomock.Any()).Return(nil)
			r.store.EXPECT().Outcome(gomock.Any(), gomock.Any(), gomock.Any()).Return(commercial.Outcome{}, errOutcomeDown)
		}},
		{name: "the enqueue", setup: func(r *ocRig) {
			r.enqueueEr = errOutcomeDown
			r.store.EXPECT().FirstMainOfferSentAt(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			r.store.EXPECT().InsertOutcome(gomock.Any(), gomock.Any()).Return(nil)
			r.store.EXPECT().Outcome(gomock.Any(), gomock.Any(), gomock.Any()).Return(commercial.Outcome{Competitors: json.RawMessage(`[]`)}, nil)
		}},
	}
	for _, tc := range steps {
		t.Run(tc.name, func(t *testing.T) {
			r := newOcRig(t)
			tc.setup(r)
			err := r.svc.OnTenderOutcome(context.Background(), r.id, r.moved(lifecycle.StateLost), lifecycle.StateSubmitted, lifecycle.OutcomeFacts{})
			require.ErrorIs(t, err, errOutcomeDown)
		})
	}
	t.Run("the lookup of the Won record", func(t *testing.T) {
		r := newOcRig(t)
		r.store.EXPECT().Outcome(gomock.Any(), gomock.Any(), gomock.Any()).Return(commercial.Outcome{}, errOutcomeDown)
		err := r.svc.OnTenderOutcome(context.Background(), r.id, r.moved(lifecycle.StateContracted), lifecycle.StateWon, lifecycle.OutcomeFacts{})
		require.ErrorIs(t, err, errOutcomeDown)
	})
}

func TestOutcomesReadAwards(t *testing.T) {
	actor := evidence.Actor{Kind: evidence.ActorPerson, SubjectID: uuid.New()}
	award := lifecycle.AwardFacts{AwardedOn: "2026-12-05", Value: new("2400000.00"), Currency: new("USD"),
		ReasonCategory: new("technical_score"), Competitors: []lifecycle.Competitor{{Name: "Gamma", Rank: new(2)}}}
	awards := []lifecycle.AwardFacts{award}
	tests := []struct {
		name          string
		final         string
		wantClosedOn  *string
		wantEstimated *string
	}{
		{name: "a Won record follows the corrected award date", final: "won", wantClosedOn: new("2026-12-05")},
		{name: "a Contracted record follows it too", final: "contracted", wantClosedOn: new("2026-12-05")},
		{name: "a lost record keeps the date of its move", final: "lost"},
		{name: "a withdrawn record keeps the date of its move", final: "withdrawn"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newOcRig(t)
			var got commercial.OutcomeAward
			r.store.EXPECT().Outcome(gomock.Any(), r.id.TenantID, r.tender.ID).Return(commercial.Outcome{ID: uuid.New(), FinalState: tc.final}, nil).Times(2)
			r.store.EXPECT().TenderEstimate(gomock.Any(), r.id.TenantID, r.tender.ID).Return(new("100000.00"), new("AED"), nil)
			r.store.EXPECT().UpdateOutcomeAward(gomock.Any(), r.id.TenantID, r.tender.ID, gomock.Any(), int64(42)).DoAndReturn(
				func(_ context.Context, _, _ uuid.UUID, a commercial.OutcomeAward, _ int64) error {
					got = a
					return nil
				})

			require.NoError(t, r.svc.ReadAwards(context.Background(), actor, "trace-1", r.id.TenantID, r.tender.ID, awards))

			assert.Equal(t, tc.wantClosedOn, got.ClosedOn)
			assert.Equal(t, new("2400000.00"), got.AwardedValue)
			assert.Equal(t, new("USD"), got.Currency)
			assert.Nil(t, got.EstimatedValue, "the one-currency rule applies to the corrected award")
			assert.Equal(t, new("technical_score"), got.ReasonCategory)
			assert.JSONEq(t, `[{"name":"Gamma","rank":2}]`, string(got.Competitors))
			require.Len(t, r.entries, 1)
			assert.Equal(t, actor, r.entries[0].Actor, "the entry is the caller's")
			assert.Equal(t, "trace-1", r.entries[0].TraceID)
			assert.Equal(t, commercial.OutcomeWrittenFacts(r.tender.ID, tc.final), r.entries[0].Payload)
			assert.Len(t, r.events, 1)
		})
	}

	t.Run("a Tender with no record is left alone", func(t *testing.T) {
		r := newOcRig(t)
		r.store.EXPECT().Outcome(gomock.Any(), r.id.TenantID, r.tender.ID).Return(commercial.Outcome{}, commercial.ErrNotFound)
		require.NoError(t, r.svc.ReadAwards(context.Background(), actor, "", r.id.TenantID, r.tender.ID, awards))
		assert.Empty(t, r.entries)
		assert.Empty(t, r.events)
	})
	t.Run("no standing award leaves the record as it is", func(t *testing.T) {
		r := newOcRig(t)
		require.NoError(t, r.svc.ReadAwards(context.Background(), actor, "", r.id.TenantID, r.tender.ID, nil))
		assert.Empty(t, r.entries)
		assert.Empty(t, r.events)
	})
	t.Run("each fact comes from the first award that states it", func(t *testing.T) {
		r := newOcRig(t)
		var got commercial.OutcomeAward
		r.store.EXPECT().Outcome(gomock.Any(), gomock.Any(), gomock.Any()).Return(commercial.Outcome{FinalState: "won"}, nil).Times(2)
		r.store.EXPECT().TenderEstimate(gomock.Any(), gomock.Any(), gomock.Any()).Return(new("100000.00"), new("AED"), nil)
		r.store.EXPECT().UpdateOutcomeAward(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, _, _ uuid.UUID, a commercial.OutcomeAward, _ int64) error {
				got = a
				return nil
			})

		require.NoError(t, r.svc.ReadAwards(context.Background(), actor, "", r.id.TenantID, r.tender.ID, []lifecycle.AwardFacts{
			{AwardedOn: "2026-12-20"},
			{AwardedOn: "2026-12-03", Value: new("2000000.00"), Currency: new("AED"), ReasonCategory: new("best_value")},
			{AwardedOn: "2026-12-01", Value: new("1.00"), Currency: new("USD"), ReasonCategory: new("price"),
				Competitors: []lifecycle.Competitor{{Name: "Acme"}}},
		}))

		assert.Equal(t, new("2000000.00"), got.AwardedValue)
		assert.Equal(t, new("AED"), got.Currency)
		assert.Equal(t, new("best_value"), got.ReasonCategory)
		assert.JSONEq(t, `[{"name":"Acme"}]`, string(got.Competitors))
		assert.Equal(t, new("2026-12-20"), got.ClosedOn, "the date is the first award's")
	})
	t.Run("an award that changes no fact writes nothing", func(t *testing.T) {
		r := newOcRig(t)
		r.store.EXPECT().Outcome(gomock.Any(), gomock.Any(), gomock.Any()).Return(commercial.Outcome{FinalState: "won", ClosedOn: "2026-12-05",
			AwardedValue: new("2400000.00"), Currency: new("USD"), ReasonCategory: new("technical_score"),
			Competitors: []byte(`[{"rank": 2, "name": "Gamma"}]`)}, nil)
		r.store.EXPECT().TenderEstimate(gomock.Any(), gomock.Any(), gomock.Any()).Return(new("100000.00"), new("AED"), nil)

		require.NoError(t, r.svc.ReadAwards(context.Background(), actor, "", r.id.TenantID, r.tender.ID, awards))

		assert.Empty(t, r.entries)
		assert.Empty(t, r.events)
	})
	t.Run("a stored competitors list that does not parse is answered", func(t *testing.T) {
		r := newOcRig(t)
		r.store.EXPECT().Outcome(gomock.Any(), gomock.Any(), gomock.Any()).Return(commercial.Outcome{Competitors: []byte(`{`)}, nil)
		r.store.EXPECT().TenderEstimate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil, nil)
		require.Error(t, r.svc.ReadAwards(context.Background(), actor, "", r.id.TenantID, r.tender.ID, awards))
	})
	t.Run("an award with no competitors stores an empty list", func(t *testing.T) {
		r := newOcRig(t)
		r.store.EXPECT().Outcome(gomock.Any(), r.id.TenantID, r.tender.ID).Return(commercial.Outcome{FinalState: "won"}, nil).Times(2)
		r.store.EXPECT().TenderEstimate(gomock.Any(), gomock.Any(), gomock.Any()).Return(new("100000.00"), new("AED"), nil)
		r.store.EXPECT().UpdateOutcomeAward(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, _, _ uuid.UUID, a commercial.OutcomeAward, _ int64) error {
				assert.JSONEq(t, `[]`, string(a.Competitors))
				assert.Equal(t, new("100000.00"), a.EstimatedValue, "the same currency keeps the estimate")
				return nil
			})
		require.NoError(t, r.svc.ReadAwards(context.Background(), actor, "", r.id.TenantID, r.tender.ID,
			[]lifecycle.AwardFacts{{AwardedOn: "2026-12-05", Value: new("1.00"), Currency: new("AED")}}))
	})
	failures := []struct {
		name  string
		setup func(r *ocRig)
	}{
		{name: "the record read", setup: func(r *ocRig) {
			r.store.EXPECT().Outcome(gomock.Any(), gomock.Any(), gomock.Any()).Return(commercial.Outcome{}, errOutcomeDown)
		}},
		{name: "the estimate read", setup: func(r *ocRig) {
			r.store.EXPECT().Outcome(gomock.Any(), gomock.Any(), gomock.Any()).Return(commercial.Outcome{FinalState: "won"}, nil)
			r.store.EXPECT().TenderEstimate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil, errOutcomeDown)
		}},
		{name: "the entry", setup: func(r *ocRig) {
			r.entryErr = errOutcomeDown
			r.store.EXPECT().Outcome(gomock.Any(), gomock.Any(), gomock.Any()).Return(commercial.Outcome{FinalState: "won"}, nil)
			r.store.EXPECT().TenderEstimate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil, nil)
		}},
		{name: "the update", setup: func(r *ocRig) {
			r.store.EXPECT().Outcome(gomock.Any(), gomock.Any(), gomock.Any()).Return(commercial.Outcome{FinalState: "won"}, nil)
			r.store.EXPECT().TenderEstimate(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil, nil)
			r.store.EXPECT().UpdateOutcomeAward(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(errOutcomeDown)
		}},
	}
	for _, tc := range failures {
		t.Run("a failure of "+tc.name+" is answered", func(t *testing.T) {
			r := newOcRig(t)
			tc.setup(r)
			require.ErrorIs(t, r.svc.ReadAwards(context.Background(), actor, "", r.id.TenantID, r.tender.ID, awards), errOutcomeDown)
		})
	}
}

func TestOutcomesOnTenderRestricted(t *testing.T) {
	t.Run("a record is marked with the restriction's sequence and announced again", func(t *testing.T) {
		r := newOcRig(t)
		r.store.EXPECT().Outcome(gomock.Any(), r.id.TenantID, r.tender.ID).Return(commercial.Outcome{ID: uuid.New()}, nil).Times(2)
		r.store.EXPECT().SetOutcomeRestricted(gomock.Any(), r.id.TenantID, r.tender.ID, int64(77)).Return(nil)

		require.NoError(t, r.svc.OnTenderRestricted(context.Background(), r.id.TenantID, r.tender.ID, 77))

		assert.Empty(t, r.entries, "the restriction's own entry carries the sequence")
		require.Len(t, r.events, 1)
		assert.Equal(t, commercial.EventOutcomeRecorded, r.events[0].Type)
	})
	t.Run("a Tender with no record writes nothing", func(t *testing.T) {
		r := newOcRig(t)
		r.store.EXPECT().Outcome(gomock.Any(), r.id.TenantID, r.tender.ID).Return(commercial.Outcome{}, commercial.ErrNotFound)
		require.NoError(t, r.svc.OnTenderRestricted(context.Background(), r.id.TenantID, r.tender.ID, 77))
		assert.Empty(t, r.events)
	})
	t.Run("a read failure is answered", func(t *testing.T) {
		r := newOcRig(t)
		r.store.EXPECT().Outcome(gomock.Any(), gomock.Any(), gomock.Any()).Return(commercial.Outcome{}, errOutcomeDown)
		require.ErrorIs(t, r.svc.OnTenderRestricted(context.Background(), r.id.TenantID, r.tender.ID, 77), errOutcomeDown)
	})
	t.Run("an update failure is answered and announces nothing", func(t *testing.T) {
		r := newOcRig(t)
		r.store.EXPECT().Outcome(gomock.Any(), gomock.Any(), gomock.Any()).Return(commercial.Outcome{}, nil)
		r.store.EXPECT().SetOutcomeRestricted(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(errOutcomeDown)
		require.ErrorIs(t, r.svc.OnTenderRestricted(context.Background(), r.id.TenantID, r.tender.ID, 77), errOutcomeDown)
		assert.Empty(t, r.events)
	})
}

func TestOutcomesGet(t *testing.T) {
	rec := commercial.Outcome{ID: uuid.New(), FinalState: "won"}
	tests := []struct {
		name     string
		loadErr  error
		storeErr error
		wantErr  error
	}{
		{name: "a caller with standing reads the record"},
		{name: "a missing record answers OUTCOME_NOT_FOUND", storeErr: commercial.ErrNotFound, wantErr: errcode.New(errcode.OutcomeNotFound, "")},
		{name: "a refused load is answered and reads nothing", loadErr: errcode.New(errcode.TenderNotFound, "")},
		{name: "a read failure is answered", storeErr: errOutcomeDown, wantErr: errOutcomeDown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newOcRig(t)
			r.tenders.EXPECT().Load(gomock.Any(), r.id, r.tender.ID, access.LevelView, false).Return(r.tender, tc.loadErr)
			if tc.loadErr == nil {
				r.store.EXPECT().Outcome(gomock.Any(), r.id.TenantID, r.tender.ID).Return(rec, tc.storeErr)
			}
			got, err := r.svc.Get(context.Background(), r.id, r.tender.ID)
			switch {
			case tc.loadErr != nil:
				require.ErrorIs(t, err, tc.loadErr)
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
			default:
				require.NoError(t, err)
				assert.Equal(t, rec, got)
			}
		})
	}
}

func TestOutcomeEventOmitsWhatIsUnset(t *testing.T) {
	o := commercial.Outcome{ID: uuid.New(), TenderID: uuid.New(), FinalState: "lost", ClosedOn: "2026-12-01", Competitors: json.RawMessage(`[]`),
		RecordVersion: 3, ChainSeq: 9, OccurredAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.FixedZone("GST", 4*3600))}
	p := outcomeEvent(o)
	for _, unset := range []string{"client_id", "sector", "region", "submitted_at", "reason_category", "estimated_value", "awarded_value", "currency",
		"bid_cost_hours", "bid_cost_amount", "bid_cost_currency", "bid_cost_by_category", "withdrawn_by"} {
		assert.NotContains(t, p, unset)
	}
	o.BidCostByCategory = json.RawMessage(`{}`)
	assert.NotContains(t, outcomeEvent(o), "bid_cost_by_category", "a record with no category amount sends none")
	assert.Equal(t, o.OccurredAt.UTC(), p["occurred_at"])
	assert.Equal(t, int64(9), p["chain_seq"])
	assert.Equal(t, false, p["restricted"])

	client, sent := uuid.New(), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	o.ClientID, o.SubmittedAt, o.Sector, o.Region, o.ReasonCategory = &client, &sent, new("s"), new("r"), new("price")
	o.EstimatedValue, o.AwardedValue, o.Currency, o.BidCostHours, o.BidCostAmount = new("1.00"), new("2.00"), new("AED"), new("3.00"), new("4.00")
	o.BidCostCurrency, o.WithdrawnBy, o.BidCostByCategory = new("USD"), new(lifecycle.PartyCompany), json.RawMessage(`{"travel":"4.00"}`)
	p = outcomeEvent(o)
	assert.Equal(t, json.RawMessage(`{"travel":"4.00"}`), p["bid_cost_by_category"])
	assert.Equal(t, "company", p["withdrawn_by"])
	assert.Equal(t, "USD", p["bid_cost_currency"], "the bid cost currency is its own field, apart from the award's")
	assert.Equal(t, "AED", p["currency"])
	assert.Equal(t, client, p["client_id"])
	assert.Equal(t, sent, p["submitted_at"])
	assert.Equal(t, "price", p["reason_category"])
	assert.Equal(t, "4.00", p["bid_cost_amount"])
}
