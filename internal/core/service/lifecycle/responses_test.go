package lifecycle

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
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
