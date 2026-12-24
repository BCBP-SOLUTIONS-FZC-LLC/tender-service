package sealing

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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// sealingDecisionEnv wires the reference checks of a decision over strict fakes.
type sealingDecisionEnv struct {
	svc     *Decisions
	tenders *lifecyclemocks.MockTenderAccess
	store   *sealingmocks.MockDecisionStore
	refs    *sealingmocks.MockReferences
	caller  identity.Identity
	tender  lifecycle.Tender
	// unclean is what the clean-files check answers.
	unclean error
}

func newSealingDecisionEnv(t *testing.T) *sealingDecisionEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	e := &sealingDecisionEnv{
		tenders: lifecyclemocks.NewMockTenderAccess(ctrl), store: sealingmocks.NewMockDecisionStore(ctrl), refs: sealingmocks.NewMockReferences(ctrl),
		caller: identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}, tender: lifecycle.Tender{ID: uuid.New()},
	}
	cited := documentsmocks.NewMockCitedMarker(ctrl)
	cited.EXPECT().CheckCitable(gomock.Any(), e.caller.TenantID, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, []uuid.UUID) error { return e.unclean }).AnyTimes()
	e.svc = NewDecisions(DecisionDeps{Tenders: e.tenders, Store: e.store, Refs: e.refs, Cited: cited})
	return e
}

func (e *sealingDecisionEnv) references(in TakeInput) error {
	dr := draft{t: e.tender}
	_, err := e.svc.references(context.Background(), e.caller, &dr, in, map[string]any{})
	return err
}

func TestDecisionsReferences_LookupOfTheStageOrTheRiskProfile_RefusesOnlyWhatIsNotFound(t *testing.T) {
	t.Parallel()
	down := errors.New("database timeout")
	stage, profile := uuid.New(), uuid.New()
	ended := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		name    string
		in      func() TakeInput
		arrange func(e *sealingDecisionEnv)
		invalid bool
	}{
		{"a Stage the Tender does not hold", func() TakeInput { return TakeInput{Kind: sealing.KindReject, StageID: &stage} },
			func(e *sealingDecisionEnv) {
				e.tenders.EXPECT().Stage(gomock.Any(), e.caller.TenantID, e.tender.ID, stage).Return(lifecycle.Stage{}, errcode.New(errcode.StageNotFound, ""))
			}, true},
		{"a Stage that has ended", func() TakeInput { return TakeInput{Kind: sealing.KindReject, StageID: &stage} },
			func(e *sealingDecisionEnv) {
				e.tenders.EXPECT().Stage(gomock.Any(), e.caller.TenantID, e.tender.ID, stage).Return(lifecycle.Stage{ID: stage, EndedAt: &ended}, nil)
			}, true},
		{"a Stage read that fails in the database", func() TakeInput { return TakeInput{Kind: sealing.KindReject, StageID: &stage} },
			func(e *sealingDecisionEnv) {
				e.tenders.EXPECT().Stage(gomock.Any(), e.caller.TenantID, e.tender.ID, stage).Return(lifecycle.Stage{}, down)
			}, false},
		{"a Risk Profile that is not a version of the Tender", func() TakeInput { return TakeInput{Kind: sealing.KindBid, RiskProfileID: &profile} },
			func(e *sealingDecisionEnv) {
				e.store.EXPECT().RiskProfile(gomock.Any(), e.caller.TenantID, e.tender.ID, profile).Return(sealing.RiskRef{}, sealing.ErrNotFound)
			}, true},
		{"a Risk Profile read that fails in the database", func() TakeInput { return TakeInput{Kind: sealing.KindBid, RiskProfileID: &profile} },
			func(e *sealingDecisionEnv) {
				e.store.EXPECT().RiskProfile(gomock.Any(), e.caller.TenantID, e.tender.ID, profile).Return(sealing.RiskRef{}, down)
			}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newSealingDecisionEnv(t)
			tc.arrange(e)

			err := e.references(tc.in())

			require.Error(t, err)
			if tc.invalid {
				assert.ErrorIs(t, err, errcode.New(errcode.DecisionReferenceInvalid, ""))
				return
			}
			assert.ErrorIs(t, err, down)
			_, mapped := errcode.As(err)
			assert.False(t, mapped, "a database failure is no catalogue code, so the route answers a 5xx")
		})
	}
}

func TestDecisionsPriceTerms_NeedThreeMoneyAmountsAndAPositiveFinalPrice(t *testing.T) {
	t.Parallel()
	terms := func(margin, contingency, final string) *PriceTerms {
		return &PriceTerms{Margin: margin, Contingency: contingency, FinalPrice: final, Currency: "AED"}
	}
	cases := map[string]struct {
		terms *PriceTerms
		valid bool
	}{
		"three amounts and a positive price":     {terms("10.00", "0", "250000.50"), true},
		"no terms":                               {nil, false},
		"a margin that is no amount":             {terms("ten", "0", "250000"), false},
		"a contingency that is no amount":        {terms("10", "", "250000"), false},
		"a final price that is no amount":        {terms("10", "0", "1e5"), false},
		"a final price of zero":                  {terms("10", "0", "0.00"), false},
		"a final price below zero":               {terms("10", "0", "-1"), false},
		"a margin of zero with a positive price": {terms("0", "0", "1"), true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.valid, validPriceTerms(tc.terms))
		})
	}
}

func TestDecisionsSlots_RiskScoreLimitWithNoRiskProfile_RefusesWhenTheDecisionIsTaken(t *testing.T) {
	t.Parallel()
	score, base := 50.0, "AED"
	e := newSealingDecisionEnv(t)
	profiles := portmocks.NewMockProfileSource(gomock.NewController(t))
	svc := NewDecisions(DecisionDeps{Tenders: e.tenders, Store: e.store, Refs: e.refs, Profiles: profiles})
	profiles.EXPECT().Latest(gomock.Any(), e.caller.TenantID).Return(profile.Profile{}, nil).Times(2)
	e.store.EXPECT().LimitSettings(gomock.Any(), e.caller.TenantID).Return(sealing.LimitSettings{
		BaseCurrency: &base, Limits: []sealing.ApprovalLimit{{DecisionKind: sealing.KindBid, MinRiskScore: &score}},
	}, nil).Times(2)

	dr := &draft{rec: sealing.Decision{TenantID: e.caller.TenantID, Kind: sealing.KindBid}}
	slots, _, err := svc.slots(context.Background(), dr, "")

	assert.Empty(t, slots, "no slot is made for a decision that is refused")
	assert.ErrorIs(t, err, errcode.New(errcode.RiskProfileRequired, ""), "§2.12.2: refused at the take, not at an approval")

	dr.risk = &sealing.RiskRef{Score: "80"}
	slots, _, err = svc.slots(context.Background(), dr, "")

	require.NoError(t, err)
	assert.Len(t, slots, 1, "with a Risk Profile version the limit makes its slot")
}

func TestDecisionsSlots_SeveralLimitsCrossed_MakeOneSlotForEachDifferentApprover(t *testing.T) {
	t.Parallel()
	base, dirValue, mdValue, dirScore, mdScore := "AED", "5000000", "20000000", 40.0, 60.0
	director, managing, approver, reviewer := "director", "managing_director", "approver", "reviewer"
	finance, legal := uuid.New(), uuid.New()
	byRole := func(role string, value *string, score *float64) sealing.ApprovalLimit {
		return sealing.ApprovalLimit{DecisionKind: sealing.KindBid, MinValue: value, MinRiskScore: score, ApproverRole: &role}
	}
	byLevel := func(dept uuid.UUID, level string, value *string, score *float64) sealing.ApprovalLimit {
		return sealing.ApprovalLimit{DecisionKind: sealing.KindBid, MinValue: value, MinRiskScore: score, ApproverDepartmentID: &dept, ApproverRoleLevel: &level}
	}
	defaults := []sealing.ApprovalLimit{byRole(director, &dirValue, nil), byRole(managing, &mdValue, nil),
		byRole(director, nil, &dirScore), byRole(managing, nil, &mdScore)}
	cases := []struct {
		name      string
		value     string
		score     string
		limits    []sealing.ApprovalLimit
		entries   string
		approvers []string
		positions [][]int
	}{
		{"above every default limit", "25000000", "65", defaults, "", []string{director, managing}, [][]int{{0, 2}, {1, 3}}},
		{"above the value limits only", "25000000", "10", defaults, "", []string{director, managing}, [][]int{{0}, {1}}},
		{"above one value limit and every score limit", "6000000", "65", defaults, "", []string{director, managing}, [][]int{{0, 2}, {3}}},
		{"the same department at the same level", "25000000", "65",
			[]sealing.ApprovalLimit{byLevel(finance, approver, &dirValue, nil), byLevel(finance, approver, nil, &dirScore)}, "",
			[]string{finance.String() + "/" + approver}, [][]int{{0, 1}}},
		{"the same department at another level, and another department", "25000000", "65",
			[]sealing.ApprovalLimit{byLevel(finance, approver, &dirValue, nil), byLevel(finance, reviewer, &dirValue, nil), byLevel(legal, approver, nil, &dirScore)}, "",
			[]string{finance.String() + "/" + approver, finance.String() + "/" + reviewer, legal.String() + "/" + approver}, [][]int{{0}, {1}, {2}}},
		{"a profile entry that names a limit's approver keeps its own slot", "25000000", "10",
			[]sealing.ApprovalLimit{byLevel(finance, approver, &dirValue, nil)}, `{"department_id":"` + finance.String() + `","role_level":"approver"}`,
			[]string{finance.String() + "/" + approver, finance.String() + "/" + approver}, [][]int{nil, {0}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newSealingDecisionEnv(t)
			prof, err := profile.Parse([]byte(`{"version":"v1","approvals":{"bid":[` + tc.entries + `]}}`))
			require.NoError(t, err)
			profiles := portmocks.NewMockProfileSource(gomock.NewController(t))
			profiles.EXPECT().Latest(gomock.Any(), e.caller.TenantID).Return(prof, nil)
			e.store.EXPECT().LimitSettings(gomock.Any(), e.caller.TenantID).Return(sealing.LimitSettings{BaseCurrency: &base, Limits: tc.limits}, nil)
			svc := NewDecisions(DecisionDeps{Tenders: e.tenders, Store: e.store, Refs: e.refs, Profiles: profiles})
			dr := &draft{rec: sealing.Decision{TenantID: e.caller.TenantID, Kind: sealing.KindBid},
				value: &sealing.Money{Amount: tc.value, Currency: &base}, risk: &sealing.RiskRef{Score: tc.score}}

			slots, provenance, err := svc.slots(context.Background(), dr, "")

			require.NoError(t, err)
			var approvers []string
			for _, s := range slots {
				if s.ApproverRole != nil {
					approvers = append(approvers, *s.ApproverRole)
					continue
				}
				approvers = append(approvers, s.DepartmentID.String()+"/"+*s.RoleLevel)
			}
			assert.Equal(t, tc.approvers, approvers, "limits that name the same approver share a slot (§7.4.2 step 14)")
			require.Len(t, provenance, len(slots), "each slot says what named it (§7.4.2 step 15)")
			for i, want := range tc.positions {
				named, _ := provenance[i]["limits"].([]map[string]any)
				var got []int
				for _, l := range named {
					got = append(got, l["position"].(int))
					assert.Len(t, l["limit_sha256"], 64)
				}
				assert.Equal(t, want, got, "slot %d names every limit behind it", i)
			}
		})
	}
}

func TestDecisionsInputRefs_DocumentVersionRef_MustBeALiveVersionOfTheTender(t *testing.T) {
	t.Parallel()
	down := errors.New("database timeout")
	version, other := uuid.New(), uuid.New()
	cases := []struct {
		name    string
		refs    []InputRef
		arrange func(e *sealingDecisionEnv)
		want    error
	}{
		{"a live version of the Tender", []InputRef{{Kind: "document_version", ID: version}},
			func(e *sealingDecisionEnv) {
				e.refs.EXPECT().LiveDocumentVersion(gomock.Any(), e.caller.TenantID, e.tender.ID, version).Return(true, nil)
			}, nil},
		{"a version of another Tender or a deleted one", []InputRef{{Kind: "document_version", ID: version}},
			func(e *sealingDecisionEnv) {
				e.refs.EXPECT().LiveDocumentVersion(gomock.Any(), e.caller.TenantID, e.tender.ID, version).Return(false, nil)
			}, errcode.New(errcode.DecisionReferenceInvalid, "")},
		{"a second ref that is not a version of the Tender", []InputRef{{Kind: "document_version", ID: version}, {Kind: "document_version", ID: other}},
			func(e *sealingDecisionEnv) {
				e.refs.EXPECT().LiveDocumentVersion(gomock.Any(), e.caller.TenantID, e.tender.ID, version).Return(true, nil)
				e.refs.EXPECT().LiveDocumentVersion(gomock.Any(), e.caller.TenantID, e.tender.ID, other).Return(false, nil)
			}, errcode.New(errcode.DecisionReferenceInvalid, "")},
		{"a read that fails in the database", []InputRef{{Kind: "document_version", ID: version}},
			func(e *sealingDecisionEnv) {
				e.refs.EXPECT().LiveDocumentVersion(gomock.Any(), e.caller.TenantID, e.tender.ID, version).Return(false, down)
			}, down},
		{"a version the scan blocked", []InputRef{{Kind: "document_version", ID: version}},
			func(e *sealingDecisionEnv) {
				e.refs.EXPECT().LiveDocumentVersion(gomock.Any(), e.caller.TenantID, e.tender.ID, version).Return(true, nil)
				e.unclean = errcode.New(errcode.DocumentBlocked, "")
			}, errcode.New(errcode.DocumentBlocked, "")},
		{"a kind the module does not check", []InputRef{{Kind: "key_information_version", ID: version}}, func(*sealingDecisionEnv) {}, nil},
		{"no refs", nil, func(*sealingDecisionEnv) {}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newSealingDecisionEnv(t)
			tc.arrange(e)

			err := e.svc.inputRefs(context.Background(), e.caller.TenantID, e.tender.ID, tc.refs)

			if tc.want == nil {
				require.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, tc.want)
		})
	}
}

func TestDecisionsRequestBondExtensions(t *testing.T) {
	down := errors.New("database down")
	until := time.Date(2027, 3, 15, 23, 59, 59, 0, time.UTC)
	tests := []struct {
		name       string
		kind       sealing.DecisionKind
		outcome    string
		validUntil *time.Time
		wired      bool
		calls      int
		effectErr  error
		wantErr    error
	}{
		{name: "an accepted validity extension asks for the bond extensions", kind: sealing.KindValidityExtension, outcome: "accept",
			validUntil: &until, wired: true, calls: 1},
		{name: "a refused validity extension changes nothing", kind: sealing.KindValidityExtension, outcome: "refuse", validUntil: &until, wired: true},
		{name: "an accepted extension with no requested date changes nothing", kind: sealing.KindValidityExtension, outcome: "accept", wired: true},
		{name: "another decision kind changes nothing", kind: sealing.KindPrice, outcome: "approved", validUntil: &until, wired: true},
		{name: "with no Commercial side nothing is asked", kind: sealing.KindValidityExtension, outcome: "accept", validUntil: &until},
		{name: "a failed effect is answered", kind: sealing.KindValidityExtension, outcome: "accept", validUntil: &until, wired: true, calls: 1,
			effectErr: down, wantErr: down},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newSealingDecisionEnv(t)
			caller := e.caller
			caller.RequestID = "req-1"
			d := sealing.Decision{TenantID: caller.TenantID, TenderID: e.tender.ID, Kind: tc.kind, Outcome: tc.outcome}
			if tc.wired {
				effects := commercialmocks.NewMockSecurityEffects(gomock.NewController(t))
				effects.EXPECT().RequestBidBondExtensions(gomock.Any(), evidence.Actor{Kind: evidence.ActorPerson, SubjectID: caller.UserID},
					"req-1", caller.TenantID, e.tender.ID, until).Return(tc.effectErr).Times(tc.calls)
				e.svc.WithSecurities(effects)
			}

			err := e.svc.requestBondExtensions(context.Background(), caller, d, tc.validUntil)

			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

func TestDecisionsPricingInputs(t *testing.T) {
	down := errors.New("database down")
	str := func(s string) *string { return &s }
	handoff := uuid.New()
	returned := &commercial.Handoff{ID: handoff, DirectCost: str("100.00"), IndirectCost: str("20.00"), RiskCost: str("5.50"), Currency: str("AED")}
	tests := []struct {
		name    string
		kind    sealing.DecisionKind
		wired   bool
		read    bool
		latest  *commercial.Handoff
		readErr error
		want    map[string]any
		wantErr error
	}{
		{name: "a price decision records the latest returned hand-off and its cost build-up", kind: sealing.KindPrice, wired: true, read: true, latest: returned,
			want: map[string]any{"pricing_handoff_id": handoff, "cost_build_up": map[string]any{
				"direct_cost": "100.00", "indirect_cost": "20.00", "risk_cost": "5.50", "currency": "AED"}}},
		{name: "a price decision with no returned hand-off records none", kind: sealing.KindPrice, wired: true, read: true, want: map[string]any{}},
		{name: "another decision kind reads nothing", kind: sealing.KindBid, wired: true, want: map[string]any{}},
		{name: "with no Commercial side nothing is read", kind: sealing.KindPrice, want: map[string]any{}},
		{name: "a failed read is answered", kind: sealing.KindPrice, wired: true, read: true, readErr: down, wantErr: down, want: map[string]any{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newSealingDecisionEnv(t)
			if tc.wired {
				reads := commercialmocks.NewMockPricingReads(gomock.NewController(t))
				if tc.read {
					reads.EXPECT().LatestReturned(gomock.Any(), e.caller.TenantID, e.tender.ID).Return(tc.latest, tc.readErr)
				}
				e.svc.WithPricing(reads)
			}
			inputs := map[string]any{}

			err := e.svc.pricingInputs(context.Background(), e.caller.TenantID, e.tender.ID, tc.kind, inputs)

			require.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, tc.want, inputs)
		})
	}
}

func TestDecisionsInputReason_ReasonCategoryInTheInputs_IsReadForTheOutcomeRecord(t *testing.T) {
	tests := []struct {
		name   string
		inputs map[string]any
		want   *string
	}{
		{name: "a category is read", inputs: map[string]any{"reason_category": "no_capacity"}, want: new("no_capacity")},
		{name: "no category gives nil", inputs: map[string]any{"estimated_value": "1.00"}},
		{name: "a value that is no string gives nil", inputs: map[string]any{"reason_category": 3}},
		{name: "no inputs gives nil"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, inputReason(tc.inputs))
		})
	}
}

func TestDecisionsRecordedRecipientsNameTheRoleHoldersOfAnOrdinaryTender(t *testing.T) {
	dept, holder, grantee := uuid.New(), uuid.New(), uuid.New()
	level := "approver"
	d := sealing.Decision{State: sealing.DecisionAwaiting, Slots: []sealing.Slot{
		{DepartmentID: &dept, RoleLevel: &level}, {ApproverRole: new("director")}}}

	assert.Equal(t, []map[string]any{{"kind": "department", "id": dept.String()}, {"kind": "user", "id": holder.String()}},
		recordedRecipients(d, false, nil, []uuid.UUID{holder}), "the open slots' departments, then the role holders as users (§6.2.4.1)")
	assert.Equal(t, []map[string]any{{"kind": "user", "id": grantee.String()}},
		recordedRecipients(d, true, []uuid.UUID{grantee}, []uuid.UUID{holder}), "a restricted Tender names its grant holders only")
	d.State = sealing.DecisionSealed
	assert.Empty(t, recordedRecipients(d, false, nil, []uuid.UUID{holder}), "a decision no longer waiting names no one")
}

func TestDecisionsRoleHoldersAreReadForTheOpenTenantRoleSlots(t *testing.T) {
	tenant, director, md := uuid.New(), uuid.New(), uuid.New()
	a, b := uuid.New(), uuid.New()
	approved := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	slots := []sealing.Slot{{ApproverRole: new("director")}, {ApproverRole: new("director")},
		{ApproverRole: new("managing_director"), ApprovedAt: &approved}, {ApproverRole: new("ceo")}}
	served := map[string]uuid.UUID{"director": director, "managing_director": md}

	t.Run("each open role once, each holder once", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		roles, members := portmocks.NewMockTenantRoles(ctrl), portmocks.NewMockRoleHolders(ctrl)
		roles.EXPECT().Roles(gomock.Any(), tenant).Return(served, true, nil)
		// The approved managing director slot and the role the tenant does not hold read no holders.
		members.EXPECT().Holders(gomock.Any(), tenant, director).Return([]uuid.UUID{a, b, a}, nil)
		s := &Decisions{d: DecisionDeps{TenantRoles: roles, RoleHolders: members}}
		assert.Equal(t, []uuid.UUID{a, b}, s.roleHolders(context.Background(), tenant, false, slots))
	})
	t.Run("a failed or unserved read adds no one", func(t *testing.T) {
		for name, wire := range map[string]func(*portmocks.MockTenantRoles, *portmocks.MockRoleHolders){
			"roles down": func(r *portmocks.MockTenantRoles, _ *portmocks.MockRoleHolders) {
				r.EXPECT().Roles(gomock.Any(), tenant).Return(nil, false, errors.New("down"))
			},
			"roles not served": func(r *portmocks.MockTenantRoles, _ *portmocks.MockRoleHolders) {
				r.EXPECT().Roles(gomock.Any(), tenant).Return(nil, false, nil)
			},
			"members down": func(r *portmocks.MockTenantRoles, m *portmocks.MockRoleHolders) {
				r.EXPECT().Roles(gomock.Any(), tenant).Return(served, true, nil)
				m.EXPECT().Holders(gomock.Any(), tenant, director).Return(nil, errors.New("down"))
			},
		} {
			t.Run(name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				roles, members := portmocks.NewMockTenantRoles(ctrl), portmocks.NewMockRoleHolders(ctrl)
				wire(roles, members)
				s := &Decisions{d: DecisionDeps{TenantRoles: roles, RoleHolders: members}}
				assert.Empty(t, s.roleHolders(context.Background(), tenant, false, slots), "§16.4 rule 3")
			})
		}
	})
	t.Run("a restricted Tender or no reads wired reads nothing", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		roles, members := portmocks.NewMockTenantRoles(ctrl), portmocks.NewMockRoleHolders(ctrl)
		s := &Decisions{d: DecisionDeps{TenantRoles: roles, RoleHolders: members}}
		assert.Empty(t, s.roleHolders(context.Background(), tenant, true, slots), "the mocks have no expectation, so a read fails the test")
		assert.Empty(t, (&Decisions{}).roleHolders(context.Background(), tenant, false, slots))
	})
}

// rejectRig wires the rejection of a Received Tender over strict fakes: a call no test expects fails the test.
type rejectRig struct {
	svc    *Decisions
	store  *sealingmocks.MockDecisionStore
	crypto *portmocks.MockEncrypter
	idem   *portmocks.MockIdempotencyStore
	sealer *sealingmocks.MockRecordSealer
	caller identity.Identity
	tender lifecycle.Tender
}

func newRejectRig(t *testing.T) *rejectRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	r := &rejectRig{
		store: sealingmocks.NewMockDecisionStore(ctrl), crypto: portmocks.NewMockEncrypter(ctrl), idem: portmocks.NewMockIdempotencyStore(ctrl),
		sealer: sealingmocks.NewMockRecordSealer(ctrl),
		caller: identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{roleTenderAdmin}, AuthTime: "2026-03-01T10:00:00Z"},
	}
	r.tender = lifecycle.Tender{ID: uuid.New(), TenantID: r.caller.TenantID, State: lifecycle.StateReceived}
	tx := portmocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	tenders.EXPECT().Load(gomock.Any(), r.caller, r.tender.ID, gomock.Any(), gomock.Any()).Return(r.tender, nil)
	tenders.EXPECT().Holders(gomock.Any(), r.tender, r.caller.UserID).Return(nil)
	tenders.EXPECT().Lock(gomock.Any(), r.caller.TenantID, r.tender.ID).Return(r.tender, nil).AnyTimes()
	profiles := portmocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), r.caller.TenantID).Return(profile.Profile{}, nil)
	r.idem.EXPECT().Lookup(gomock.Any(), r.caller.TenantID, "k1").Return(nil, nil)
	r.svc = NewDecisions(DecisionDeps{Tx: tx, Store: r.store, Tenders: tenders, Profiles: profiles, Crypto: r.crypto, Sealer: r.sealer,
		Writes: write.NewRunner(tx, r.idem), Lease: time.Minute})
	return r
}

func (r *rejectRig) reject() error {
	return r.svc.Reject(context.Background(), r.caller, &write.Key{Value: "k1", Fingerprint: "fp"}, r.tender.ID, "out of scope", nil)
}

func TestDecisionsReject_RationaleEncryptionFails_AnswersTheFailureBeforeAnyKeyOrDecisionIsWritten(t *testing.T) {
	t.Parallel()
	r := newRejectRig(t)
	unavailable := errcode.New(errcode.EncryptionUnavailable, "")
	r.crypto.EXPECT().Encrypt(gomock.Any(), r.caller.TenantID, tableDecision, gomock.Any(), []byte("out of scope")).Return("", unavailable)
	// No Claim, InsertDecision or Release is expected: a key row or decision written here fails the test.

	err := r.reject()

	assert.ErrorIs(t, err, unavailable)
}

func TestDecisionsReject_StoreReportsADecisionAlreadyTaken_AnswersItAndReleasesTheKey(t *testing.T) {
	t.Parallel()
	r := newRejectRig(t)
	r.crypto.EXPECT().Encrypt(gomock.Any(), r.caller.TenantID, tableDecision, gomock.Any(), gomock.Any()).Return("enc:rationale", nil)
	r.idem.EXPECT().Claim(gomock.Any(), r.caller.TenantID, "k1", "fp", gomock.Any()).Return(nil, nil).Times(2)
	r.sealer.EXPECT().Record(gomock.Any(), r.caller.TenantID, gomock.Any()).Return(sealing.Seal{Version: 1, Hash: "h", SealedAt: time.Unix(1, 0).UTC()}, nil)
	r.store.EXPECT().InsertDecision(gomock.Any(), gomock.Any()).Return(sealing.Decision{}, sealing.ErrDecisionTaken)
	r.idem.EXPECT().Release(gomock.Any(), r.caller.TenantID, "k1").Return(nil)
	// Complete is not expected: the refused request records no result.

	err := r.reject()

	require.Error(t, err)
	assert.ErrorIs(t, err, errcode.New(errcode.DecisionAlreadyTaken, ""))
}
