package commercial

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

func effectActor(r *secRig) evidence.Actor {
	return evidence.Actor{Kind: evidence.ActorPerson, SubjectID: r.id.UserID}
}

func TestSecurityEffectsRequestBidBondExtensions(t *testing.T) {
	down := errors.New("database down")
	first, second := uuid.MustParse("00000000-0000-7000-8000-000000000001"), uuid.MustParse("00000000-0000-7000-8000-000000000002")
	newEnd := time.Date(2027, 3, 15, 23, 59, 59, 0, time.UTC)
	tests := []struct {
		name      string
		until     time.Time
		moved     []commercial.BondMove
		storeErr  error
		entryErr  error
		wantDate  string
		wantFacts []map[string]any
		wantErr   error
	}{
		{
			name: "every bond the store moves gets its own SecurityRecordMoved with the status it left", until: newEnd, wantDate: "2027-03-15",
			moved: []commercial.BondMove{{ID: first, From: commercial.SecurityReceived}, {ID: second, From: commercial.SecurityExtended}},
			wantFacts: []map[string]any{
				{"security_id": first, "kind": "bid_bond", "from_state": "received", "to_state": "extension_requested"},
				{"security_id": second, "kind": "bid_bond", "from_state": "extended", "to_state": "extension_requested"},
			},
		},
		{name: "no bond to move appends nothing", until: newEnd, wantDate: "2027-03-15"},
		{
			name: "the date is the UTC day of the new validity end", wantDate: "2027-03-15",
			until: time.Date(2027, 3, 16, 2, 0, 0, 0, time.FixedZone("GST", 4*3600)),
		},
		{name: "a store failure is answered", until: newEnd, wantDate: "2027-03-15", storeErr: down, wantErr: down},
		{
			name: "an evidence failure is answered", until: newEnd, wantDate: "2027-03-15", entryErr: down, wantErr: down,
			moved: []commercial.BondMove{{ID: first, From: commercial.SecurityReceived}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newSecRig(t)
			r.entryErr = tc.entryErr
			r.store.EXPECT().RequestBidBondExtensions(gomock.Any(), r.id.TenantID, r.tender, tc.wantDate).Return(tc.moved, tc.storeErr)
			err := r.svc.RequestBidBondExtensions(context.Background(), effectActor(r), "trace-1", r.id.TenantID, r.tender, tc.until)
			require.ErrorIs(t, err, tc.wantErr)
			if tc.wantErr != nil {
				return
			}
			require.Len(t, r.entries, len(tc.wantFacts))
			for i, want := range tc.wantFacts {
				assert.Equal(t, commercial.EntrySecurityRecordMoved, r.entries[i].EntryType)
				assert.Equal(t, want, r.entries[i].Payload)
				assert.Equal(t, r.tender, r.entries[i].ChainKey)
				assert.Equal(t, effectActor(r), r.entries[i].Actor)
				assert.Equal(t, "trace-1", r.entries[i].TraceID)
			}
		})
	}
}

func TestSecurityEffectsAwardSecurities(t *testing.T) {
	down := errors.New("database down")
	days := func(n int) *int { return &n }
	performance := documents.PostAwardRequirement{Kind: "performance_bond", Amount: secStr("250000.00"), Currency: secStr("AED"),
		DueDays: days(28), RequiredUntil: secStr("2028-12-31")}
	advance := documents.PostAwardRequirement{Kind: "advance_payment_guarantee", Amount: secStr("100000.00"), Currency: secStr("AED"), DueDays: days(14)}
	insurance := documents.PostAwardRequirement{Kind: "insurance_certificate"}

	t.Run("each requirement becomes a requested record due the stated days after the award, then the bonds are marked", func(t *testing.T) {
		r := newSecRig(t)
		r.svc.newID = uuid.New
		var inserted []commercial.Security
		insert := r.store.EXPECT().InsertSecurity(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, s commercial.Security) error { inserted = append(inserted, s); return nil }).Times(3)
		r.store.EXPECT().MarkBidBondsReleaseDue(gomock.Any(), r.id.TenantID, r.tender).Return(nil).After(insert)

		err := r.svc.AwardSecurities(context.Background(), effectActor(r), "trace-1", r.id.TenantID, r.tender, "2026-12-03",
			[]documents.PostAwardRequirement{performance, advance, insurance})
		require.NoError(t, err)

		require.Len(t, inserted, 3)
		assert.Equal(t, commercial.SecurityPerformanceBond, inserted[0].Kind)
		assert.Equal(t, commercial.SecurityRequested, inserted[0].Status)
		assert.Equal(t, "250000.00", *inserted[0].Amount)
		assert.Equal(t, "AED", *inserted[0].Currency)
		assert.Equal(t, "2026-12-31", *inserted[0].DueOn, "2026-12-03 and 28 days")
		assert.Equal(t, "2028-12-31", *inserted[0].RequiredUntil)
		assert.Equal(t, "2026-12-17", *inserted[1].DueOn, "2026-12-03 and 14 days")
		assert.Nil(t, inserted[1].RequiredUntil)
		assert.Nil(t, inserted[2].DueOn, "the terms state no days")
		assert.Nil(t, inserted[2].Amount)
		assert.Equal(t, commercial.SecurityInsuranceCertificate, inserted[2].Kind)
		for _, s := range inserted {
			assert.Equal(t, r.tender, s.TenderID)
			assert.Equal(t, r.id.TenantID, s.TenantID)
		}

		require.Len(t, r.entries, 3)
		for i, e := range r.entries {
			assert.Equal(t, commercial.EntrySecurityRecordMoved, e.EntryType)
			assert.Equal(t, map[string]any{"security_id": inserted[i].ID, "kind": string(inserted[i].Kind), "from_state": nil, "to_state": "requested"}, e.Payload)
			assert.Equal(t, effectActor(r), e.Actor)
			assert.Equal(t, "trace-1", e.TraceID)
		}
	})

	t.Run("no requirement inserts nothing and still marks the bid bonds", func(t *testing.T) {
		r := newSecRig(t)
		r.store.EXPECT().MarkBidBondsReleaseDue(gomock.Any(), r.id.TenantID, r.tender).Return(nil)
		require.NoError(t, r.svc.AwardSecurities(context.Background(), effectActor(r), "", r.id.TenantID, r.tender, "2026-12-03", nil))
		assert.Empty(t, r.entries)
	})

	refused := []struct {
		name string
		date string
		req  documents.PostAwardRequirement
	}{
		{"a bid bond is no post-award requirement", "2026-12-03", documents.PostAwardRequirement{Kind: "bid_bond"}},
		{"an unknown kind", "2026-12-03", documents.PostAwardRequirement{Kind: "surety"}},
		{"an amount without a currency", "2026-12-03", documents.PostAwardRequirement{Kind: "performance_bond", Amount: secStr("1.00")}},
		{"a currency without an amount", "2026-12-03", documents.PostAwardRequirement{Kind: "performance_bond", Currency: secStr("AED")}},
		{"an award date that is no date", "soon", performance},
	}
	for _, tc := range refused {
		t.Run(tc.name+" is refused before anything is written", func(t *testing.T) {
			r := newSecRig(t)
			err := r.svc.AwardSecurities(context.Background(), effectActor(r), "", r.id.TenantID, r.tender, tc.date,
				[]documents.PostAwardRequirement{advance, tc.req})
			require.Error(t, err)
			assert.Empty(t, r.entries)
		})
	}

	t.Run("an insert failure is answered and marks nothing", func(t *testing.T) {
		r := newSecRig(t)
		r.store.EXPECT().InsertSecurity(gomock.Any(), gomock.Any()).Return(down)
		err := r.svc.AwardSecurities(context.Background(), effectActor(r), "", r.id.TenantID, r.tender, "2026-12-03",
			[]documents.PostAwardRequirement{performance})
		require.ErrorIs(t, err, down)
	})
	t.Run("an evidence failure is answered and marks nothing", func(t *testing.T) {
		r := newSecRig(t)
		r.entryErr = down
		r.store.EXPECT().InsertSecurity(gomock.Any(), gomock.Any()).Return(nil)
		err := r.svc.AwardSecurities(context.Background(), effectActor(r), "", r.id.TenantID, r.tender, "2026-12-03",
			[]documents.PostAwardRequirement{performance})
		require.ErrorIs(t, err, down)
	})
	t.Run("a marking failure is answered", func(t *testing.T) {
		r := newSecRig(t)
		r.store.EXPECT().MarkBidBondsReleaseDue(gomock.Any(), r.id.TenantID, r.tender).Return(down)
		err := r.svc.AwardSecurities(context.Background(), effectActor(r), "", r.id.TenantID, r.tender, "2026-12-03", nil)
		require.ErrorIs(t, err, down)
	})
}

func TestSecurityEffectsOnTenderClosed(t *testing.T) {
	down := errors.New("database down")
	first, second := uuid.MustParse("00000000-0000-7000-8000-000000000001"), uuid.MustParse("00000000-0000-7000-8000-000000000002")
	cancelled := []commercial.Security{{ID: second, Kind: commercial.SecurityPerformanceBond}, {ID: first, Kind: commercial.SecurityBidBond}}
	both := []map[string]any{{"security_id": first, "kind": "bid_bond"}, {"security_id": second, "kind": "performance_bond"}}
	tests := []struct {
		name        string
		state       lifecycle.State
		cancelErr   error
		entryErr    error
		markErr     error
		wantMarked  bool
		wantCancel  bool
		wantEntries []map[string]any
		wantErr     error
	}{
		{name: "a rejection cancels the requested records and marks no bond", state: lifecycle.StateRejected, wantCancel: true, wantEntries: both},
		{name: "a decline cancels the requested records and marks no bond", state: lifecycle.StateDeclined, wantCancel: true, wantEntries: both},
		{name: "a loss cancels and marks the bid bonds", state: lifecycle.StateLost, wantCancel: true, wantMarked: true, wantEntries: both},
		{name: "a lapse cancels and marks the bid bonds", state: lifecycle.StateLapsed, wantCancel: true, wantMarked: true, wantEntries: both},
		{name: "a withdrawal cancels and marks the bid bonds", state: lifecycle.StateWithdrawn, wantCancel: true, wantMarked: true, wantEntries: both},
		{name: "a contract keeps the requested records", state: lifecycle.StateContracted},
		{name: "a Tender that is not closed is left alone", state: lifecycle.StateWon},
		{name: "a cancel failure is answered", state: lifecycle.StateLost, wantCancel: true, cancelErr: down, wantErr: down},
		{name: "an evidence failure is answered and marks nothing", state: lifecycle.StateLost, wantCancel: true, entryErr: down, wantErr: down},
		{name: "a marking failure is answered", state: lifecycle.StateLost, wantCancel: true, wantMarked: true, markErr: down, wantErr: down, wantEntries: both},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newSecRig(t)
			r.entryErr = tc.entryErr
			if tc.wantCancel {
				r.store.EXPECT().CancelRequestedOnClose(gomock.Any(), r.id.TenantID, r.tender).Return(slices.Clone(cancelled), tc.cancelErr)
			}
			if tc.wantMarked {
				r.store.EXPECT().MarkBidBondsReleaseDue(gomock.Any(), r.id.TenantID, r.tender).Return(tc.markErr)
			}
			err := r.svc.OnTenderClosed(context.Background(), lifecycle.Tender{ID: r.tender, TenantID: r.id.TenantID, State: tc.state})
			require.ErrorIs(t, err, tc.wantErr)
			if tc.entryErr != nil {
				return
			}
			require.Len(t, r.entries, len(tc.wantEntries))
			for i, want := range tc.wantEntries {
				assert.Equal(t, commercial.EntrySecurityCancelled, r.entries[i].EntryType)
				assert.Equal(t, want, r.entries[i].Payload, "one entry for each record, in id order")
				assert.Equal(t, r.tender, r.entries[i].ChainKey)
				assert.Equal(t, evidence.JobActor("tender_closed"), r.entries[i].Actor)
			}
		})
	}
}
