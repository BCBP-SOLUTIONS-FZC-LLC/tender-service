package commercial

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
)

func TestSecurityKindAndStatusValid(t *testing.T) {
	for _, k := range []SecurityKind{SecurityBidBond, SecurityPerformanceBond, SecurityAdvancePaymentGuarantee, SecurityRetentionBond,
		SecurityInsuranceCertificate} {
		assert.True(t, k.Valid(), k)
	}
	assert.False(t, SecurityKind("warranty").Valid())
	for _, s := range []SecurityStatus{SecurityRequested, SecurityReceived, SecuritySubmitted, SecurityExtensionRequested, SecurityExtended,
		SecurityReleased, SecurityExpired, SecurityCancelled} {
		assert.True(t, s.Valid(), s)
	}
	assert.False(t, SecurityStatus("lost").Valid())
}

func TestSecurityStatusTerminal(t *testing.T) {
	cases := map[SecurityStatus]bool{
		SecurityRequested: false, SecurityReceived: false, SecuritySubmitted: false, SecurityExtensionRequested: false,
		SecurityExtended: false, SecurityReleased: true, SecurityExpired: true, SecurityCancelled: true,
	}
	for s, want := range cases {
		assert.Equal(t, want, s.Terminal(), s)
	}
}

func TestSecurityStatusExpirable(t *testing.T) {
	cases := map[SecurityStatus]bool{
		SecurityRequested: false, SecurityReceived: true, SecuritySubmitted: true, SecurityExtensionRequested: true,
		SecurityExtended: true, SecurityReleased: false, SecurityExpired: false, SecurityCancelled: false,
	}
	for s, want := range cases {
		assert.Equal(t, want, s.Expirable(), s)
	}
}

func TestRouteMove(t *testing.T) {
	all := []SecurityStatus{SecurityRequested, SecurityReceived, SecuritySubmitted, SecurityExtensionRequested, SecurityExtended,
		SecurityReleased, SecurityExpired, SecurityCancelled}
	legal := map[[2]SecurityStatus]bool{
		{SecurityRequested, SecurityReceived}:          true,
		{SecurityReceived, SecuritySubmitted}:          true,
		{SecurityExtensionRequested, SecurityExtended}: true,
		{SecurityReceived, SecurityReleased}:           true,
		{SecuritySubmitted, SecurityReleased}:          true,
		{SecurityExtensionRequested, SecurityReleased}: true,
		{SecurityExtended, SecurityReleased}:           true,
		{SecurityRequested, SecurityCancelled}:         true,
	}
	for _, from := range all {
		for _, to := range all {
			assert.Equal(t, legal[[2]SecurityStatus{from, to}], RouteMove(from, to), "%s to %s (§7.6.3 rule 3)", from, to)
		}
	}
}

func TestFilesInstrument(t *testing.T) {
	assert.True(t, FilesInstrument(SecurityReceived))
	assert.True(t, FilesInstrument(SecurityExtended))
	for _, to := range []SecurityStatus{SecuritySubmitted, SecurityReleased, SecurityCancelled} {
		assert.False(t, FilesInstrument(to), to)
	}
}

func TestSecurityReleasable(t *testing.T) {
	cases := []struct {
		name string
		s    Security
		want bool
	}{
		{"a bid bond whose release is not due", Security{Kind: SecurityBidBond}, false},
		{"a bid bond whose release is due", Security{Kind: SecurityBidBond, ReleaseDue: true}, true},
		{"a performance bond needs no release mark", Security{Kind: SecurityPerformanceBond}, true},
		{"an insurance needs no release mark", Security{Kind: SecurityInsuranceCertificate}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, tc.s.Releasable()) })
	}
}

func TestSecurityFieldsApplyReplacesOnlyTheNamedFields(t *testing.T) {
	str := func(s string) *string { return &s }
	cur := Security{Amount: str("10.00"), Currency: str("AED"), Beneficiary: str("Client"), Issuer: str("Bank"), RequiredForm: str("original"),
		RequiredUntil: str("2027-01-01"), DueOn: str("2026-12-31"), ReturnableKey: str("bond")}
	got := SecurityFields{Amount: str("20.00"), Issuer: str("Insurer"), DueOn: str("2027-02-01")}.Apply(cur)
	want := cur
	want.Amount, want.Issuer, want.DueOn = str("20.00"), str("Insurer"), str("2027-02-01")
	assert.Equal(t, want, got)

	all := SecurityFields{Amount: str("1.00"), Currency: str("USD"), Beneficiary: str("B"), Issuer: str("I"), RequiredForm: str("F"),
		RequiredUntil: str("2028-01-01"), DueOn: str("2028-02-01"), ReturnableKey: str("K")}.Apply(Security{})
	assert.Equal(t, Security{Amount: str("1.00"), Currency: str("USD"), Beneficiary: str("B"), Issuer: str("I"), RequiredForm: str("F"),
		RequiredUntil: str("2028-01-01"), DueOn: str("2028-02-01"), ReturnableKey: str("K")}, all)
}

func TestSecurityCheckAmount(t *testing.T) {
	str := func(s string) *string { return &s }
	cases := []struct {
		name  string
		s     Security
		field string
	}{
		{"both", Security{Amount: str("1.00"), Currency: str("AED")}, ""},
		{"neither", Security{}, ""},
		{"an amount without a currency", Security{Amount: str("1.00")}, "currency"},
		{"a currency without an amount", Security{Currency: str("AED")}, "amount"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := tc.s.CheckAmount()
			if tc.field == "" {
				assert.Empty(t, bad)
				return
			}
			require.Len(t, bad, 1)
			assert.Equal(t, tc.field, bad[0].Field)
		})
	}
}

func TestSecurityFacts(t *testing.T) {
	s := Security{ID: uuid.New(), Kind: SecurityBidBond}
	assert.Equal(t, map[string]any{"security_id": s.ID, "kind": "bid_bond", "from_state": nil, "to_state": "requested"},
		SecurityMovedFacts(s, "", SecurityRequested), "a new record moves from none")
	assert.Equal(t, map[string]any{"security_id": s.ID, "kind": "bid_bond", "from_state": "requested", "to_state": "received"},
		SecurityMovedFacts(s, SecurityRequested, SecurityReceived))
	assert.Equal(t, map[string]any{"security_id": s.ID, "kind": "bid_bond"}, SecurityCancelledFacts(s))
}

func TestSecurityCoverageGap(t *testing.T) {
	str := func(s string) *string { return &s }
	offer := time.Date(2026, 9, 30, 23, 59, 59, 0, time.UTC)
	cases := []struct {
		name  string
		s     Security
		offer *time.Time
		want  bool
	}{
		{"bid bond ending before the offer validity", Security{Kind: SecurityBidBond, ValidUntil: str("2026-09-29")}, &offer, true},
		{"bid bond ending on the offer validity day", Security{Kind: SecurityBidBond, ValidUntil: str("2026-09-30")}, &offer, false},
		{"bid bond judged by the offer validity, not its own required_until", Security{Kind: SecurityBidBond, ValidUntil: str("2026-09-15"),
			RequiredUntil: str("2026-09-01")}, &offer, true},
		{"bid bond of a Tender with no offer validity", Security{Kind: SecurityBidBond, ValidUntil: str("2026-01-01")}, nil, false},
		{"performance bond ending before its required end", Security{Kind: SecurityPerformanceBond, ValidUntil: str("2027-01-01"),
			RequiredUntil: str("2027-06-30")}, &offer, true},
		{"performance bond covering its required end", Security{Kind: SecurityPerformanceBond, ValidUntil: str("2027-06-30"),
			RequiredUntil: str("2027-06-30")}, &offer, false},
		{"performance bond with no required end is never judged by the offer validity", Security{Kind: SecurityPerformanceBond,
			ValidUntil: str("2026-01-01")}, &offer, false},
		{"security with no validity end", Security{Kind: SecurityBidBond}, &offer, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, tc.s.CoverageGap(tc.offer)) })
	}
}

func TestSecurityEntryShapesAreRegistered(t *testing.T) {
	s := Security{ID: uuid.New(), Kind: SecurityRetentionBond}
	for entry, facts := range map[string]map[string]any{
		EntrySecurityRecordMoved: SecurityMovedFacts(s, SecurityReceived, SecuritySubmitted),
		EntrySecurityCancelled:   SecurityCancelledFacts(s),
	} {
		fields, ok := evidence.Shape(entry)
		require.True(t, ok, entry)
		assert.Len(t, fields, len(facts), entry)
		for _, f := range fields {
			assert.Contains(t, facts, f, entry)
		}
	}
}
