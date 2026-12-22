package sealing

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
)

type awardCase struct {
	name       string
	favourable *bool
	awardKind  *string
	kind       sealing.ResponseKind
}

func awardCases() []awardCase {
	yes, no := true, false
	loa, loi, conditional := "letter_of_award", "letter_of_intent", sealing.AwardConditional
	return []awardCase{
		{"a favourable letter of award", &yes, &loa, sealing.ResponseAward},
		{"a favourable letter of intent", &yes, &loi, sealing.ResponseAward},
		{"a favourable conditional award", &yes, &conditional, sealing.ResponseAward},
		{"an unfavourable award", &no, nil, sealing.ResponseAward},
		{"a client verdict", nil, nil, sealing.ResponseClientVerdict},
	}
}

type awardEnv struct {
	svc     *Responses
	store   *sealingmocks.MockResponseStore
	effects *commercialmocks.MockSecurityEffects
	reader  *documentsmocks.MockPostAwardReader
	caller  identity.Identity
	rec     sealing.Response
}

func newAwardEnv(t *testing.T, c awardCase, wired bool) *awardEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	e := &awardEnv{
		store: sealingmocks.NewMockResponseStore(ctrl), effects: commercialmocks.NewMockSecurityEffects(ctrl),
		reader: documentsmocks.NewMockPostAwardReader(ctrl),
		caller: identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), RequestID: "req-1"},
	}
	awardedOn := "2026-12-03"
	e.rec = sealing.Response{ID: uuid.New(), TenantID: e.caller.TenantID, TenderID: uuid.New(), Kind: c.kind, Favourable: c.favourable,
		AwardKind: c.awardKind, AwardedOn: &awardedOn}
	e.svc = NewResponses(ResponseDeps{Store: e.store})
	if wired {
		e.svc.WithSecurities(e.effects, e.reader)
	}
	return e
}

func TestResponsesPostAwardRequirements(t *testing.T) {
	down := errors.New("key service down")
	days := 28
	reqs := []documents.PostAwardRequirement{{Kind: "performance_bond", DueDays: &days}}
	for _, c := range awardCases() {
		for _, wired := range []bool{true, false} {
			t.Run(c.name, func(t *testing.T) {
				e := newAwardEnv(t, c, wired)
				isLoA := c.awardKind != nil && *c.awardKind == "letter_of_award" && *c.favourable
				if isLoA && wired {
					e.reader.EXPECT().PostAwardRequirements(gomock.Any(), e.caller.TenantID, e.rec.TenderID).Return(reqs, nil)
				}

				got, err := e.svc.postAwardRequirements(context.Background(), e.rec)

				require.NoError(t, err)
				if isLoA && wired {
					assert.Equal(t, reqs, got)
				} else {
					assert.Empty(t, got, "only a wired letter of award reads the requirements")
				}
			})
		}
	}
	t.Run("a failed read is answered", func(t *testing.T) {
		c := awardCases()[0]
		e := newAwardEnv(t, c, true)
		e.reader.EXPECT().PostAwardRequirements(gomock.Any(), e.caller.TenantID, e.rec.TenderID).Return(nil, down)
		_, err := e.svc.postAwardRequirements(context.Background(), e.rec)
		require.ErrorIs(t, err, down)
	})
}

func TestResponsesAwardSecurities(t *testing.T) {
	down := errors.New("database down")
	days := 28
	reqs := []documents.PostAwardRequirement{{Kind: "performance_bond", DueDays: &days}}
	actor := func(e *awardEnv) evidence.Actor {
		return evidence.Actor{Kind: evidence.ActorPerson, SubjectID: e.caller.UserID}
	}

	t.Run("the first letter of award makes the records and marks the bonds", func(t *testing.T) {
		e := newAwardEnv(t, awardCases()[0], true)
		e.store.EXPECT().LetterOfAwardRecorded(gomock.Any(), e.caller.TenantID, e.rec.TenderID, e.rec.ID).Return(false, nil)
		e.effects.EXPECT().AwardSecurities(gomock.Any(), actor(e), "req-1", e.caller.TenantID, e.rec.TenderID, "2026-12-03", reqs).Return(nil)
		require.NoError(t, e.svc.awardSecurities(context.Background(), e.caller, e.rec, reqs))
	})
	t.Run("a letter of award after another makes nothing and marks nothing", func(t *testing.T) {
		e := newAwardEnv(t, awardCases()[0], true)
		e.store.EXPECT().LetterOfAwardRecorded(gomock.Any(), e.caller.TenantID, e.rec.TenderID, e.rec.ID).Return(true, nil)
		require.NoError(t, e.svc.awardSecurities(context.Background(), e.caller, e.rec, reqs))
	})
	for _, c := range awardCases()[1:] {
		t.Run(c.name+" makes nothing and marks nothing", func(t *testing.T) {
			e := newAwardEnv(t, c, true)
			require.NoError(t, e.svc.awardSecurities(context.Background(), e.caller, e.rec, reqs))
		})
	}
	t.Run("with no Commercial side nothing is made", func(t *testing.T) {
		e := newAwardEnv(t, awardCases()[0], false)
		require.NoError(t, e.svc.awardSecurities(context.Background(), e.caller, e.rec, reqs))
	})
	t.Run("a failed history read is answered and makes nothing", func(t *testing.T) {
		e := newAwardEnv(t, awardCases()[0], true)
		e.store.EXPECT().LetterOfAwardRecorded(gomock.Any(), e.caller.TenantID, e.rec.TenderID, e.rec.ID).Return(false, down)
		require.ErrorIs(t, e.svc.awardSecurities(context.Background(), e.caller, e.rec, reqs), down)
	})
	t.Run("a failed effect is answered", func(t *testing.T) {
		e := newAwardEnv(t, awardCases()[0], true)
		e.store.EXPECT().LetterOfAwardRecorded(gomock.Any(), e.caller.TenantID, e.rec.TenderID, e.rec.ID).Return(false, nil)
		e.effects.EXPECT().AwardSecurities(gomock.Any(), actor(e), "req-1", e.caller.TenantID, e.rec.TenderID, "2026-12-03", reqs).Return(down)
		require.ErrorIs(t, e.svc.awardSecurities(context.Background(), e.caller, e.rec, reqs), down)
	})
}

func TestResponsesReadOutcome(t *testing.T) {
	t.Run("the standing awards are handed to the record in their order", func(t *testing.T) {
		e := newAwardEnv(t, awardCases()[0], false)
		outcomes := commercialmocks.NewMockOutcomeEffects(gomock.NewController(t))
		e.svc.WithOutcomes(outcomes)
		on, earlier := "2026-12-20", "2026-12-03"
		e.store.EXPECT().StandingAwards(gomock.Any(), e.caller.TenantID, e.rec.TenderID).Return([]sealing.Response{
			{Kind: sealing.ResponseAward, AwardedOn: &on},
			{Kind: sealing.ResponseAward, AwardedOn: &earlier, ReasonCategory: new("price")},
		}, nil)
		outcomes.EXPECT().ReadAwards(gomock.Any(), evidence.Actor{Kind: evidence.ActorPerson, SubjectID: e.caller.UserID}, e.caller.RequestID,
			e.caller.TenantID, e.rec.TenderID, []lifecycle.AwardFacts{{AwardedOn: on}, {AwardedOn: earlier, ReasonCategory: new("price")}})

		require.NoError(t, e.svc.readOutcome(context.Background(), e.caller, e.rec))
	})
	t.Run("a failed read of the awards is answered", func(t *testing.T) {
		down := errors.New("database down")
		e := newAwardEnv(t, awardCases()[0], false)
		e.svc.WithOutcomes(commercialmocks.NewMockOutcomeEffects(gomock.NewController(t)))
		e.store.EXPECT().StandingAwards(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, down)

		require.ErrorIs(t, e.svc.readOutcome(context.Background(), e.caller, e.rec), down)
	})
	t.Run("another kind reads nothing", func(t *testing.T) {
		e := newAwardEnv(t, awardCases()[4], false)
		e.svc.WithOutcomes(commercialmocks.NewMockOutcomeEffects(gomock.NewController(t)))

		require.NoError(t, e.svc.readOutcome(context.Background(), e.caller, e.rec))
	})
}

func TestResponsesAwardFacts_AwardResponse_CarriesWhatTheOutcomeRecordKeeps(t *testing.T) {
	award := sealing.Response{Kind: sealing.ResponseAward, AwardedOn: new("2026-12-03"), ContractValue: new("10.00"), Currency: new("AED"),
		Competitors: []sealing.Competitor{{Name: "Acme", Price: new("9.00"), Currency: new("AED"), Rank: new(1)}}}
	got := awardFacts(award)
	require.NotNil(t, got)
	assert.Equal(t, "2026-12-03", got.AwardedOn)
	assert.Equal(t, new("10.00"), got.Value)
	assert.Equal(t, new("AED"), got.Currency)
	require.Len(t, got.Competitors, 1)
	assert.Equal(t, "Acme", got.Competitors[0].Name)
	assert.Equal(t, new("9.00"), got.Competitors[0].Price)
	assert.Equal(t, new(1), got.Competitors[0].Rank)

	assert.Nil(t, awardFacts(sealing.Response{Kind: sealing.ResponseQualificationResult, AwardedOn: new("2026-12-03")}), "another kind says nothing")
	assert.Nil(t, awardFacts(sealing.Response{Kind: sealing.ResponseAward}), "an award with no date says nothing")
}
