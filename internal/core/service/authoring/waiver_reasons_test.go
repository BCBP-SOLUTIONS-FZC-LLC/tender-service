package authoring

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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

const waiverReasonTokenA, waiverReasonTokenB = "vault:v1:a", "vault:v1:b"

func waiverOutcome(waiver *uuid.UUID) authoring.ReviewOutcome {
	return authoring.ReviewOutcome{ID: uuid.New(), SectionID: uuid.New(), TwoPersonRuleWaiverID: waiver}
}

func TestWithWaiverReasonsDecryptsAPageInOneBatch(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, crypto := authoringmocks.NewMockReadStore(ctrl), mocks.NewMockEncrypter(ctrl)
	tenant, first, second := uuid.New(), uuid.New(), uuid.New()
	outcomes := []authoring.ReviewOutcome{waiverOutcome(&first), waiverOutcome(nil), waiverOutcome(&second), waiverOutcome(&first)}
	store.EXPECT().Waivers(gomock.Any(), tenant, gomock.InAnyOrder([]uuid.UUID{first, second})).Return([]portauth.Waiver{
		{ID: first, Protected: waiverReasonTokenA}, {ID: second, Protected: waiverReasonTokenB}}, nil)
	crypto.EXPECT().Decrypt(gomock.Any(), tenant, []port.Protected{
		{Table: "two_person_rule_waiver", RowID: first, Ciphertext: waiverReasonTokenA},
		{Table: "two_person_rule_waiver", RowID: second, Ciphertext: waiverReasonTokenB},
	}).Return([][]byte{[]byte(`{"reason":"first period"}`), []byte(`{"reason":"second period"}`)}, nil).Times(1)

	got, err := withWaiverReasons(context.Background(), store, crypto, tenant, outcomes)

	require.NoError(t, err)
	require.Len(t, got, 4)
	assert.Equal(t, new("first period"), got[0].TwoPersonRuleOffReason, "an outcome carries the reason of its own waiver")
	assert.Nil(t, got[1].TwoPersonRuleOffReason, "an outcome made with the rule on carries none")
	assert.Equal(t, new("second period"), got[2].TwoPersonRuleOffReason)
	assert.Equal(t, new("first period"), got[3].TwoPersonRuleOffReason, "two outcomes of one waiver share its reason")
	assert.Nil(t, outcomes[0].TwoPersonRuleOffReason, "the page that was read is not changed")
}

func TestWaiverReasonsAnswersEachReasonByItsWaiver(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, crypto := authoringmocks.NewMockReadStore(ctrl), mocks.NewMockEncrypter(ctrl)
	tenant, waiver := uuid.New(), uuid.New()
	store.EXPECT().Waivers(gomock.Any(), tenant, []uuid.UUID{waiver}).Return([]portauth.Waiver{{ID: waiver, Protected: waiverReasonTokenA}}, nil)
	crypto.EXPECT().Decrypt(gomock.Any(), tenant, gomock.Len(1)).Return([][]byte{[]byte(`{"reason":"one estimator on site"}`)}, nil)

	got, err := New(Deps{Reads: store, Crypto: crypto}).WaiverReasons(context.Background(), tenant, []uuid.UUID{waiver})

	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]*string{waiver: new("one estimator on site")}, got)
}

func TestWithWaiverReasonsLeavesAnErasedReasonOut(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, crypto := authoringmocks.NewMockReadStore(ctrl), mocks.NewMockEncrypter(ctrl)
	tenant, erased, kept := uuid.New(), uuid.New(), uuid.New()
	store.EXPECT().Waivers(gomock.Any(), tenant, []uuid.UUID{erased, kept}).Return([]portauth.Waiver{
		{ID: erased, Protected: waiverReasonTokenA}, {ID: kept, Protected: waiverReasonTokenB}}, nil)
	crypto.EXPECT().Decrypt(gomock.Any(), tenant, []port.Protected{
		{Table: "two_person_rule_waiver", RowID: erased, Ciphertext: waiverReasonTokenA},
		{Table: "two_person_rule_waiver", RowID: kept, Ciphertext: waiverReasonTokenB},
	}).Return([][]byte{
		[]byte(`{"erased_at":"2026-12-10T10:00:00Z","erasure_request_id":"r1"}`), []byte(`{"reason":"still here"}`)}, nil)

	got, err := withWaiverReasons(context.Background(), store, crypto, tenant,
		[]authoring.ReviewOutcome{waiverOutcome(&erased), waiverOutcome(&kept)})

	require.NoError(t, err)
	assert.Nil(t, got[0].TwoPersonRuleOffReason, "an outcome whose waiver reason an erasure replaced carries none (§7.3.24 step 9)")
	require.NotNil(t, got[0].TwoPersonRuleWaiverID, "the outcome still names its waiver")
	assert.Equal(t, new("still here"), got[1].TwoPersonRuleOffReason)
}

func TestWithWaiverReasonsReadsNothingWhenNoOutcomeNamesAWaiver(t *testing.T) {
	ctrl := gomock.NewController(t)
	// Neither the store nor the crypto mock has an expectation: any read or decrypt fails the test.
	store, crypto := authoringmocks.NewMockReadStore(ctrl), mocks.NewMockEncrypter(ctrl)
	outcomes := []authoring.ReviewOutcome{waiverOutcome(nil), waiverOutcome(nil)}

	got, err := withWaiverReasons(context.Background(), store, crypto, uuid.New(), outcomes)

	require.NoError(t, err)
	assert.Equal(t, outcomes, got)
}

func TestWithWaiverReasonsFailures(t *testing.T) {
	down := errors.New("key service down")
	waiver, tenant := uuid.New(), uuid.New()
	cases := []struct {
		name string
		wire func(store *authoringmocks.MockReadStore, crypto *mocks.MockEncrypter)
	}{
		{name: "the waivers cannot be read", wire: func(store *authoringmocks.MockReadStore, _ *mocks.MockEncrypter) {
			store.EXPECT().Waivers(gomock.Any(), tenant, []uuid.UUID{waiver}).Return(nil, down)
		}},
		{name: "the reasons cannot be decrypted", wire: func(store *authoringmocks.MockReadStore, crypto *mocks.MockEncrypter) {
			store.EXPECT().Waivers(gomock.Any(), tenant, []uuid.UUID{waiver}).Return([]portauth.Waiver{{ID: waiver, Protected: waiverReasonTokenA}}, nil)
			crypto.EXPECT().Decrypt(gomock.Any(), tenant, []port.Protected{
				{Table: "two_person_rule_waiver", RowID: waiver, Ciphertext: waiverReasonTokenA}}).Return(nil, down)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store, crypto := authoringmocks.NewMockReadStore(ctrl), mocks.NewMockEncrypter(ctrl)
			tc.wire(store, crypto)

			_, err := withWaiverReasons(context.Background(), store, crypto, tenant, []authoring.ReviewOutcome{waiverOutcome(&waiver)})

			assert.ErrorIs(t, err, down)
		})
	}
}

func TestWithWaiverReasonsFailsOnAnUnreadableReason(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, crypto := authoringmocks.NewMockReadStore(ctrl), mocks.NewMockEncrypter(ctrl)
	waiver, tenant := uuid.New(), uuid.New()
	store.EXPECT().Waivers(gomock.Any(), tenant, []uuid.UUID{waiver}).Return([]portauth.Waiver{{ID: waiver, Protected: waiverReasonTokenA}}, nil)
	crypto.EXPECT().Decrypt(gomock.Any(), tenant, []port.Protected{
		{Table: "two_person_rule_waiver", RowID: waiver, Ciphertext: waiverReasonTokenA}}).Return([][]byte{[]byte("not json")}, nil)

	_, err := withWaiverReasons(context.Background(), store, crypto, tenant, []authoring.ReviewOutcome{waiverOutcome(&waiver)})

	var syntax *json.SyntaxError
	assert.ErrorAs(t, err, &syntax)
}

func TestSectionReadCarriesTheReasonOfEachOutcomesWaiver(t *testing.T) {
	ctrl := gomock.NewController(t)
	tenders, store, crypto := lifecyclemocks.NewMockTenderAccess(ctrl), authoringmocks.NewMockReadStore(ctrl), mocks.NewMockEncrypter(ctrl)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	s := authoring.Section{ID: uuid.New(), TenantID: id.TenantID, DeliverableID: uuid.New(), TenderID: uuid.New()}
	waiver := uuid.New()
	tenders.EXPECT().Load(gomock.Any(), id, s.TenderID, access.LevelView, false).Return(lifecycle.Tender{ID: s.TenderID}, nil)
	store.EXPECT().Section(gomock.Any(), id.TenantID, s.TenderID, s.ID).Return(s, nil)
	store.EXPECT().LatestKTI(gomock.Any(), id.TenantID, s.TenderID).Return(nil, nil).AnyTimes()
	store.EXPECT().OpenCommentCounts(gomock.Any(), id.TenantID, []uuid.UUID{s.ID}).Return(nil, nil)
	store.EXPECT().OpenGapCounts(gomock.Any(), id.TenantID, s.TenderID).Return(nil, nil)
	store.EXPECT().SectionsWithDraft(gomock.Any(), id.TenantID, []uuid.UUID{s.ID}).Return(nil, nil)
	store.EXPECT().ContentVersionsByID(gomock.Any(), id.TenantID, []uuid.UUID(nil)).Return(nil, nil).AnyTimes()
	store.EXPECT().Outcomes(gomock.Any(), id.TenantID, s.ID, 50).Return(
		[]authoring.ReviewOutcome{waiverOutcome(&waiver), waiverOutcome(nil)}, nil)
	store.EXPECT().TwoPersonRule(gomock.Any(), id.TenantID).Return(false, nil)
	store.EXPECT().Waivers(gomock.Any(), id.TenantID, []uuid.UUID{waiver}).Return([]portauth.Waiver{{ID: waiver, Protected: waiverReasonTokenA}}, nil)
	crypto.EXPECT().Decrypt(gomock.Any(), id.TenantID, []port.Protected{
		{Table: "two_person_rule_waiver", RowID: waiver, Ciphertext: waiverReasonTokenA}}).Return([][]byte{[]byte(`{"reason":"on leave"}`)}, nil)
	r := NewReads(ReadsDeps{Store: store, Tenders: tenders, Crypto: crypto})

	got, err := r.Section(context.Background(), id, s.TenderID, s.ID)

	require.NoError(t, err)
	require.Len(t, got.Outcomes, 2)
	assert.Equal(t, new("on leave"), got.Outcomes[0].TwoPersonRuleOffReason, "to every caller who may read the outcome")
	assert.Nil(t, got.Outcomes[1].TwoPersonRuleOffReason)
}

func TestSectionReadFailsWhenTheWaiverReasonsCannotBeRead(t *testing.T) {
	down := errors.New("key service down")
	ctrl := gomock.NewController(t)
	tenders, store := lifecyclemocks.NewMockTenderAccess(ctrl), authoringmocks.NewMockReadStore(ctrl)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	s := authoring.Section{ID: uuid.New(), TenantID: id.TenantID, DeliverableID: uuid.New(), TenderID: uuid.New()}
	waiver := uuid.New()
	tenders.EXPECT().Load(gomock.Any(), id, s.TenderID, access.LevelView, false).Return(lifecycle.Tender{ID: s.TenderID}, nil)
	store.EXPECT().Section(gomock.Any(), id.TenantID, s.TenderID, s.ID).Return(s, nil)
	store.EXPECT().LatestKTI(gomock.Any(), id.TenantID, s.TenderID).Return(nil, nil).AnyTimes()
	store.EXPECT().OpenCommentCounts(gomock.Any(), id.TenantID, []uuid.UUID{s.ID}).Return(nil, nil)
	store.EXPECT().OpenGapCounts(gomock.Any(), id.TenantID, s.TenderID).Return(nil, nil)
	store.EXPECT().SectionsWithDraft(gomock.Any(), id.TenantID, []uuid.UUID{s.ID}).Return(nil, nil)
	store.EXPECT().ContentVersionsByID(gomock.Any(), id.TenantID, []uuid.UUID(nil)).Return(nil, nil).AnyTimes()
	store.EXPECT().Outcomes(gomock.Any(), id.TenantID, s.ID, 50).Return([]authoring.ReviewOutcome{waiverOutcome(&waiver)}, nil)
	store.EXPECT().Waivers(gomock.Any(), id.TenantID, []uuid.UUID{waiver}).Return(nil, down)
	r := NewReads(ReadsDeps{Store: store, Tenders: tenders, Crypto: mocks.NewMockEncrypter(ctrl)})

	_, err := r.Section(context.Background(), id, s.TenderID, s.ID)

	assert.ErrorIs(t, err, down)
}

func TestOutcomeAnswerCarriesTheReasonOfEachOutcomesWaiver(t *testing.T) {
	waiver := uuid.New()
	tenant := uuid.New()
	section := authoring.Section{ID: uuid.New(), TenantID: tenant, DeliverableID: uuid.New(), TenderID: uuid.New()}
	made := authoring.ReviewOutcome{ID: uuid.New(), SectionID: section.ID, TwoPersonRuleWaiverID: &waiver,
		ActorID: uuid.New(), CreatedAt: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)}
	cases := []struct {
		name     string
		replayed bool
	}{
		{name: "an outcome just recorded"},
		{name: "an outcome answered again from its idempotency key", replayed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			reads, store, crypto := authoringmocks.NewMockReadStore(ctrl), authoringmocks.NewMockStore(ctrl), mocks.NewMockEncrypter(ctrl)
			if tc.replayed {
				store.EXPECT().OutcomeRow(gomock.Any(), tenant, made.ID).Return(made, nil)
				reads.EXPECT().Section(gomock.Any(), tenant, section.TenderID, section.ID).Return(section, nil)
				reads.EXPECT().Outcomes(gomock.Any(), tenant, section.ID, replayWindow).Return([]authoring.ReviewOutcome{made}, nil)
				reads.EXPECT().Deliverable(gomock.Any(), tenant, section.TenderID, section.DeliverableID).Return(authoring.Deliverable{}, nil)
			}
			reads.EXPECT().Waivers(gomock.Any(), tenant, []uuid.UUID{waiver}).Return([]portauth.Waiver{{ID: waiver, Protected: waiverReasonTokenA}}, nil)
			crypto.EXPECT().Decrypt(gomock.Any(), tenant, []port.Protected{
				{Table: "two_person_rule_waiver", RowID: waiver, Ciphertext: waiverReasonTokenA}}).Return([][]byte{[]byte(`{"reason":"on leave"}`)}, nil)
			a := New(Deps{Reads: reads, Store: store, Crypto: crypto})
			id := identity.Identity{TenantID: tenant, UserID: made.ActorID}
			d := authoring.Deliverable{ID: section.DeliverableID, TenderID: section.TenderID}

			got, _, err := a.outcomeAnswer(context.Background(), id, d, []uuid.UUID{section.ID}, OutcomeResult{Outcomes: []authoring.ReviewOutcome{made}},
				idempotency.Result{ID: made.ID, Type: resultOutcome + ":" + StepNone}, tc.replayed, nil)

			require.NoError(t, err)
			require.Len(t, got.Outcomes, 1)
			assert.Equal(t, new("on leave"), got.Outcomes[0].TwoPersonRuleOffReason, "the review route's answer shows the reason")
		})
	}
}
