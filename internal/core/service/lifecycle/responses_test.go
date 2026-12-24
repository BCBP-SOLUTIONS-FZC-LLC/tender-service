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

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

func filledBidCost() []lifecycle.BidCostItem {
	out := make([]lifecycle.BidCostItem, 0, len(lifecycle.RequiredBidCostCategories))
	for _, c := range lifecycle.RequiredBidCostCategories {
		out = append(out, lifecycle.BidCostItem{Category: c, Amount: "0.00"})
	}
	return out
}

// A move to Won or Lost is refused before any other store call, so the fixture's strict store holds no other
// expectation: a write on the way to the refusal would fail the test (LLD §7.6.12 rule 8).
func TestApplyResponse_BidCostMissing_RefusesTheMovesToWonAndLost(t *testing.T) {
	conditional := awardConditional
	yes, no := true, false
	id := admin()
	moves := map[string]portlc.ResponseMove{
		"a favourable award":            {Kind: responseAward, Favourable: &yes},
		"an unfavourable award":         {Kind: responseAward, Favourable: &no},
		"a failed qualification result": {Kind: responseQualification, Favourable: &no},
		// The recording service refuses these first. Here they never pass as favourable.
		"a qualification result with no answer": {Kind: responseQualification},
		"a conditional award with no answer":    {Kind: responseAward, AwardKind: &conditional},
	}
	aed := "AED"
	states := map[string]struct {
		items    []lifecycle.BidCostItem
		currency *string
	}{
		"no category":              {nil, &aed},
		"three of four categories": {filledBidCost()[:3], &aed},
		"no currency":              {filledBidCost(), nil},
		// A count of rows would pass these, because the optional and tenant categories make up the numbers.
		"six categories without bonds": {append(filledBidCost()[:3:3], lifecycle.BidCostItem{Category: "materials", Amount: "1.00"},
			lifecycle.BidCostItem{Category: "other", Amount: "1.00"}, lifecycle.BidCostItem{Category: "legal", Amount: "1.00"}), &aed},
	}
	for moveName, m := range moves {
		for stateName, s := range states {
			t.Run(moveName+" with "+stateName, func(t *testing.T) {
				f := newFixture(t)
				f.bidCost = s.items
				cur := lifecycle.Tender{ID: uuid.New(), TenantID: id.TenantID, State: lifecycle.StateSubmitted, BidCostCurrency: s.currency}

				err := f.svc.ApplyResponse(context.Background(), id, cur, m)

				require.Error(t, err)
				assert.Equal(t, errcode.BidCostRequired, codeOf(t, err))
			})
		}
	}
}

func TestRequireBidCost_OptionalAndTenantCategoriesBesideTheFour_Passes(t *testing.T) {
	f := newFixture(t)
	aed := "AED"
	f.bidCost = append(filledBidCost(), lifecycle.BidCostItem{Category: "materials", Amount: "1.00"}, lifecycle.BidCostItem{Category: "legal", Amount: "0.00"})

	err := f.svc.requireBidCost(context.Background(), lifecycle.Tender{ID: uuid.New(), TenantID: uuid.New(), BidCostCurrency: &aed})

	assert.NoError(t, err, "zero counts as filled (§2.18.7 item 4)")
}

func TestApplyResponse_ConditionalAward_IsNotRefusedForTheBidCost(t *testing.T) {
	yes := true
	conditional := awardConditional
	id := admin()
	cur := lifecycle.Tender{ID: uuid.New(), TenantID: id.TenantID, State: lifecycle.StateSubmitted}

	err := newFixture(t).svc.ApplyResponse(context.Background(), id, cur,
		portlc.ResponseMove{Kind: responseAward, Favourable: &yes, AwardKind: &conditional})

	assert.NoError(t, err, "a conditional award moves nothing")
}

func (f *fixture) records(entries *[]evidence.Draft, times int) {
	f.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		*entries = append(*entries, d)
		return evidence.Entry{Draft: d, Seq: int64(len(*entries))}, nil
	}).Times(times)
}

// The fixture's store is strict: a move, a Stage read or an entry on these paths would fail the test.
func TestApplyResponse_NothingToMove(t *testing.T) {
	yes := true
	id := admin()
	for name, c := range map[string]struct {
		state lifecycle.State
		move  portlc.ResponseMove
	}{
		"a favourable award on a Tender already won": {lifecycle.StateWon, portlc.ResponseMove{Kind: responseAward, Favourable: &yes}},
		"a kind that moves nothing":                  {lifecycle.StateSubmitted, portlc.ResponseMove{Kind: "other", Favourable: &yes}},
	} {
		t.Run(name, func(t *testing.T) {
			cur := lifecycle.Tender{ID: uuid.New(), TenantID: id.TenantID, State: c.state}
			require.NoError(t, newFixture(t).svc.ApplyResponse(context.Background(), id, cur, c.move))
		})
	}
}

func TestApplyResponse_FavourableQualification_MovesTheFirstWaitingPrequalificationStage(t *testing.T) {
	yes := true
	id := admin()
	response := uuid.New()
	move := portlc.ResponseMove{ResponseID: response, Kind: responseQualification, Favourable: &yes}
	stage := func(stageType, state string) lifecycle.LiveStage {
		return lifecycle.LiveStage{ID: uuid.New(), Type: stageType, State: state}
	}
	for _, from := range []string{"in_progress", "submitted"} {
		f := newFixture(t)
		cur := lifecycle.Tender{ID: uuid.New(), TenantID: id.TenantID, State: lifecycle.StateActive}
		first := stage("prequalification", from)
		f.store.EXPECT().LockLiveStages(gomock.Any(), id.TenantID, cur.ID).
			Return([]lifecycle.LiveStage{stage("bid_preparation", "in_progress"), first, stage("prequalification", "submitted")}, nil)
		f.store.EXPECT().MoveStage(gomock.Any(), id.TenantID, first.ID, from, "qualified").Return(nil)
		var entries []evidence.Draft
		f.records(&entries, 1)

		require.NoError(t, f.svc.ApplyResponse(context.Background(), id, cur, move))

		assert.Equal(t, lifecycle.EntryStageMoved, entries[0].EntryType)
		assert.Equal(t, "counterparty_response", entries[0].Payload["cause"])
		assert.Equal(t, response, entries[0].Payload["response_id"])
		assert.Equal(t, responseQualification, entries[0].Payload["response_kind"])
	}

	f := newFixture(t)
	cur := lifecycle.Tender{ID: uuid.New(), TenantID: id.TenantID}
	f.store.EXPECT().LockLiveStages(gomock.Any(), id.TenantID, cur.ID).
		Return([]lifecycle.LiveStage{stage("prequalification", "not_started")}, nil)
	require.NoError(t, f.svc.ApplyResponse(context.Background(), id, cur, move), "no waiting Stage, nothing to move")
}

func TestApplyResponse_FailedQualification_LosesTheTenderAndCancelsTheOtherStages(t *testing.T) {
	no := false
	id := admin()
	response := uuid.New()
	aed := "AED"
	f := newFixture(t)
	f.bidCost = filledBidCost()
	cur := lifecycle.Tender{ID: uuid.New(), TenantID: id.TenantID, State: lifecycle.StateSubmitted, BidCostCurrency: &aed}
	lost := cur
	lost.State = lifecycle.StateLost
	waiting := lifecycle.LiveStage{ID: uuid.New(), Type: "prequalification", State: "submitted"}
	idle := lifecycle.LiveStage{ID: uuid.New(), Type: "prequalification", State: "not_started"}
	bid := lifecycle.LiveStage{ID: uuid.New(), Type: "bid_preparation", State: "in_progress"}
	f.store.EXPECT().WorkingDepartments(gomock.Any(), id.TenantID, cur.ID).Return(nil, nil)
	f.store.EXPECT().Move(gomock.Any(), id.TenantID, cur.ID, lifecycle.StateSubmitted, lifecycle.StateLost).Return(lost, nil)
	f.store.EXPECT().LockLiveStages(gomock.Any(), id.TenantID, cur.ID).Return([]lifecycle.LiveStage{waiting, idle, bid}, nil)
	f.store.EXPECT().MoveStage(gomock.Any(), id.TenantID, waiting.ID, "submitted", "not_qualified").Return(nil)
	f.store.EXPECT().MoveStage(gomock.Any(), id.TenantID, idle.ID, "not_started", "cancelled").Return(nil)
	f.store.EXPECT().MoveStage(gomock.Any(), id.TenantID, bid.ID, "in_progress", "cancelled").Return(nil)
	f.store.EXPECT().CancelInstancesOfEndedStages(gomock.Any(), id.TenantID, cur.ID).Return(nil)
	var entries []evidence.Draft
	f.records(&entries, 4)
	var told port.Event
	f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
		told = evs[0]
		return nil
	})

	require.NoError(t, f.svc.ApplyResponse(context.Background(), id, cur,
		portlc.ResponseMove{ResponseID: response, Kind: responseQualification, Favourable: &no}))

	causes := []any{entries[0].Payload["cause"], entries[1].Payload["cause"], entries[2].Payload["cause"]}
	assert.Equal(t, []any{"counterparty_response", lifecycle.CauseTenderClosed, lifecycle.CauseTenderClosed}, causes)
	assert.Equal(t, lifecycle.EntryTenderMoved, entries[3].EntryType)
	assert.Equal(t, response, entries[3].Payload["response_id"])
	assert.Equal(t, "TenderLost", told.Type)
	payload, ok := told.Payload.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, response, payload["response_id"])
	assert.Equal(t, responseQualification, payload["response_kind"])
}

func TestLiveInstancesNamesTheRunningInstancesOfLiveStages(t *testing.T) {
	f := newFixture(t)
	tenant, tender, running, ended := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	f.store.EXPECT().Stages(gomock.Any(), tenant, tender, true, nil, liveInstancePage).
		Return([]lifecycle.Stage{{}, {InstanceID: &ended, EngineEndedAt: &at}, {InstanceID: &running}}, nil)

	got, err := f.svc.LiveInstances(context.Background(), tenant, tender)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{running}, got)

	down := errors.New("database down")
	f.store.EXPECT().Stages(gomock.Any(), tenant, tender, true, nil, liveInstancePage).Return(nil, down)
	_, err = f.svc.LiveInstances(context.Background(), tenant, tender)
	require.ErrorIs(t, err, down)
}
