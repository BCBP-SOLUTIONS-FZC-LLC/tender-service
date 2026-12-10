package sealing_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

type checksRig struct {
	svc         *svcseal.ArtifactService
	store       *sealingmocks.MockArtifactStore
	decisions   *sealingmocks.MockDecisionStore
	roles       *authoringmocks.MockRoledDeliverables
	returnables *documentsmocks.MockReturnableReader
	id          identity.Identity
	tender      lifecycle.Tender
	deliverable authoring.Deliverable
}

func newChecksRig(t *testing.T, value *string) *checksRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tenant, tender := uuid.New(), uuid.New()
	var currency *string
	if value != nil {
		aed := "AED"
		currency = &aed
	}
	r := &checksRig{
		store: sealingmocks.NewMockArtifactStore(ctrl), decisions: sealingmocks.NewMockDecisionStore(ctrl),
		roles: authoringmocks.NewMockRoledDeliverables(ctrl), returnables: documentsmocks.NewMockReturnableReader(ctrl),
		id:          identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{"tender_admin"}},
		tender:      lifecycle.Tender{ID: tender, TenantID: tenant, EstimatedValue: value, EstimatedValueCurrency: currency},
		deliverable: authoring.Deliverable{ID: uuid.New(), TenantID: tenant, TenderID: tender},
	}
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	handoff := authoringmocks.NewMockApprovalHandoff(ctrl)
	tenders.EXPECT().Load(gomock.Any(), r.id, tender, access.LevelView, false).Return(r.tender, nil)
	handoff.EXPECT().Deliverable(gomock.Any(), tenant, tender, r.deliverable.ID).Return(r.deliverable, nil)
	r.svc = svcseal.NewArtifactService(svcseal.ArtifactDeps{Tenders: tenders, Handoff: handoff, Store: r.store, Decisions: r.decisions,
		Roles: r.roles, Returnables: r.returnables})
	return r
}

func TestArtifactServiceChecks_RoleOrStageOutsideCompiledOffer_SkipsPriceAndReturnables(t *testing.T) {
	cases := []struct {
		name string
		role portauth.DeliverableRole
	}{
		{"a compiled offer outside bid preparation", portauth.DeliverableRole{Role: "compiled_offer", StageType: "evaluation"}},
		{"another role in bid preparation", portauth.DeliverableRole{Role: "technical_offer", StageType: "bid_preparation"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newChecksRig(t, nil) // no expectation on the limits, the risk profile or the returnables: calling any fails the test
			r.store.EXPECT().Rendered(gomock.Any(), r.id.TenantID, r.deliverable.ID).Return(sealing.Artifact{}, sealing.ErrNotFound)
			r.roles.EXPECT().DeliverableRole(gomock.Any(), r.id.TenantID, r.tender.ID, r.deliverable.ID).Return(tc.role, nil)

			got, err := r.svc.Checks(context.Background(), r.id, r.tender.ID, r.deliverable.ID)
			require.NoError(t, err)
			assert.False(t, got.IsCompiledOffer)
			assert.False(t, got.PriceDecisionRequired)
			assert.Nil(t, got.PriceDecisionID)
			assert.Equal(t, []svcseal.Returnable{}, got.OutstandingReturnables)
			assert.True(t, got.Satisfied())
		})
	}
}

func TestArtifactServiceChecks_RenderedArtifact_ReportsItOrNullWhenAbsent(t *testing.T) {
	live := sealing.Artifact{ID: uuid.New(), RenderedHash: "abc123"}
	cases := []struct {
		name     string
		rendered sealing.Artifact
		err      error
		wantID   *uuid.UUID
		wantHash *string
	}{
		{"no rendered artifact", sealing.Artifact{}, sealing.ErrNotFound, nil, nil},
		{"a rendered artifact", live, nil, &live.ID, &live.RenderedHash},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newChecksRig(t, nil)
			r.store.EXPECT().Rendered(gomock.Any(), r.id.TenantID, r.deliverable.ID).Return(tc.rendered, tc.err)
			r.roles.EXPECT().DeliverableRole(gomock.Any(), r.id.TenantID, r.tender.ID, r.deliverable.ID).Return(portauth.DeliverableRole{Role: "technical_offer"}, nil)

			got, err := r.svc.Checks(context.Background(), r.id, r.tender.ID, r.deliverable.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantID, got.ArtifactID)
			assert.Equal(t, tc.wantHash, got.RenderedHash)
		})
	}
}

func TestArtifactServiceChecks_CompiledOffer_PriceDecisionRequiredByTheLimits(t *testing.T) {
	str := func(s string) *string { return &s }
	flt := func(f float64) *float64 { return &f }
	price := sealing.KindPrice
	cases := []struct {
		name   string
		value  *string
		limits []sealing.ApprovalLimit
		risk   *sealing.RiskRef
		want   bool
	}{
		{"a value that reaches the minimum", str("1000"), []sealing.ApprovalLimit{{DecisionKind: price, MinValue: str("1000")}}, nil, true},
		{"a value below the minimum", str("999.99"), []sealing.ApprovalLimit{{DecisionKind: price, MinValue: str("1000")}}, nil, false},
		{"a risk score that reaches the minimum", nil, []sealing.ApprovalLimit{{DecisionKind: price, MinRiskScore: flt(60)}}, &sealing.RiskRef{Score: "72.5"}, true},
		{"no risk profile and a score limit still requires the decision", nil, []sealing.ApprovalLimit{{DecisionKind: price, MinRiskScore: flt(60)}}, nil, true},
		{"no estimated value against a value limit applies (§2.12.4 step 4)", nil, []sealing.ApprovalLimit{{DecisionKind: price, MinValue: str("1000")}}, nil, true},
		{"an unparseable estimated value", str("a lot"), []sealing.ApprovalLimit{{DecisionKind: price, MinValue: str("1000")}}, nil, false},
		{"a non-numeric risk score", nil, []sealing.ApprovalLimit{{DecisionKind: price, MinRiskScore: flt(60)}}, &sealing.RiskRef{Score: "high"}, false},
		{"a limit with neither bound", str("5000"), []sealing.ApprovalLimit{{DecisionKind: price}}, &sealing.RiskRef{Score: "99"}, false},
		{"only limits of another decision kind", str("5000"), []sealing.ApprovalLimit{{DecisionKind: sealing.KindBid, MinValue: str("1")}}, nil, false},
		{"no limits at all", str("5000"), nil, &sealing.RiskRef{Score: "99"}, false},
	}
	aed := "AED"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newChecksRig(t, tc.value)
			r.store.EXPECT().Rendered(gomock.Any(), r.id.TenantID, r.deliverable.ID).Return(sealing.Artifact{}, sealing.ErrNotFound)
			r.roles.EXPECT().DeliverableRole(gomock.Any(), r.id.TenantID, r.tender.ID, r.deliverable.ID).
				Return(portauth.DeliverableRole{Role: "compiled_offer", StageType: "bid_preparation"}, nil)
			r.decisions.EXPECT().LimitSettings(gomock.Any(), r.id.TenantID).Return(sealing.LimitSettings{Limits: tc.limits, BaseCurrency: &aed}, nil)
			r.decisions.EXPECT().LatestRiskProfile(gomock.Any(), r.id.TenantID, r.tender.ID).Return(tc.risk, nil)
			r.store.EXPECT().SealedRevisedOfferMakes(gomock.Any(), r.id.TenantID, r.tender.ID).Return(0, nil)
			r.store.EXPECT().LatestSealedPriceDecision(gomock.Any(), r.id.TenantID, r.tender.ID, r.deliverable.ID, 1).Return(nil, nil)
			r.returnables.EXPECT().Returnables(gomock.Any(), r.id, r.tender.ID).Return(documents.KeyVersion{}, nil, errcode.New(errcode.KeyInformationNotFound, ""))

			got, err := r.svc.Checks(context.Background(), r.id, r.tender.ID, r.deliverable.ID)
			require.NoError(t, err)
			assert.True(t, got.IsCompiledOffer)
			assert.Equal(t, tc.want, got.PriceDecisionRequired)
			assert.Equal(t, !tc.want, got.Satisfied(), "an unmet requirement leaves the checks unsatisfied (§7.4.12 step 8)")
		})
	}
}
