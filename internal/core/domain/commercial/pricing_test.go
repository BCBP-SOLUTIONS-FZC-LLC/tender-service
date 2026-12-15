package commercial

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func pt(s string) *string { return &s }

func TestHandoffState(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	assert.Equal(t, HandoffSent, Handoff{}.State())
	assert.Equal(t, HandoffReturned, Handoff{ReturnedAt: &at}.State())
}

func TestBundleObjectKey(t *testing.T) {
	tenant, handoff := uuid.MustParse("11111111-1111-7111-8111-111111111111"), uuid.MustParse("22222222-2222-7222-8222-222222222222")
	assert.Equal(t, "tenants/11111111-1111-7111-8111-111111111111/pricing/22222222-2222-7222-8222-222222222222/bundle.zip",
		BundleObjectKey(tenant, handoff))
}

func TestNonNegativeMoney(t *testing.T) {
	for in, want := range map[string]bool{
		"0": true, "0.00": true, "12.5": true, "9999999999999999.99": true,
		"-0.01": false, "-1": false, "1.234": false, "": false, "abc": false, "1,5": false,
	} {
		assert.Equal(t, want, NonNegativeMoney(in), in)
	}
}

func TestHandoffMovedFacts(t *testing.T) {
	id := uuid.New()
	assert.Equal(t, map[string]any{"handoff_id": id, "from_state": nil, "to_state": "sent"}, HandoffMovedFacts(id, "", HandoffSent))
	assert.Equal(t, map[string]any{"handoff_id": id, "from_state": "sent", "to_state": "returned"}, HandoffMovedFacts(id, HandoffSent, HandoffReturned))
}

func TestPricingFlagsStaleAndSuperseded(t *testing.T) {
	change := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	before, after := change.Add(-time.Hour), change.Add(time.Hour)
	diff := []StalePrice{{PackageID: uuid.New(), PriceSent: pt("100.00"), PriceSelected: pt("120.00")}}
	for _, tc := range []struct {
		name       string
		flags      PricingFlags
		decision   *time.Time
		wantStale  bool
		wantSupers bool
	}{
		{"no decision leaves the differing prices", PricingFlags{HasHandoff: true, Differing: diff, LatestChange: &change}, nil, true, false},
		{"a decision sealed before the change leaves them and rests on superseded prices", PricingFlags{HasHandoff: true, Differing: diff, LatestChange: &change}, &before, true, true},
		{"a decision sealed after the change clears the flag", PricingFlags{HasHandoff: true, Differing: diff, LatestChange: &change}, &after, false, false},
		{"a decision sealed at the change clears the flag", PricingFlags{HasHandoff: true, Differing: diff, LatestChange: &change}, &change, false, false},
		{"no differing price is not stale", PricingFlags{HasHandoff: true, LatestChange: &change}, nil, false, false},
		{"no price change leaves a decision resting on nothing superseded", PricingFlags{HasHandoff: true, Differing: diff}, &before, true, false},
		{"a Tender with no hand-off has no stale price", PricingFlags{}, &before, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.flags.Stale(tc.decision)
			if tc.wantStale {
				assert.Equal(t, diff, got)
			} else {
				assert.Empty(t, got)
			}
			assert.Equal(t, tc.wantSupers, tc.flags.Superseded(tc.decision))
		})
	}
}
