//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

const classificationProfile = `{"version":"v3","classification_rules":{"regimes":[{"key":"public","expected_roles":[]},{"key":"private","expected_roles":[]}],
	"structures":["design_build","lump_sum"]}}`

// classifyCalls records the addendum flags and the required-document checks a classification makes.
type classifyCalls struct {
	flags    []string
	required int
}

func (c *classifyCalls) FlagLatest(_ context.Context, _ identity.Identity, _ lifecycle.Tender, reason string) error {
	c.flags = append(c.flags, reason)
	return nil
}

func (c *classifyCalls) CheckRequiredDocuments(context.Context, identity.Identity, uuid.UUID) error {
	c.required++
	return nil
}

// classifyingTenders is the Tender service with its classification checks wired, over ports f wraps when it is set.
func classifyingTenders(t *testing.T, f *faults, calls *classifyCalls) *svclc.Tenders {
	t.Helper()
	prof, err := profile.Parse([]byte(classificationProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(gomock.NewController(t))
	profiles.EXPECT().Latest(gomock.Any(), gomock.Any()).Return(prof, nil).AnyTimes()
	return tenderServiceWith(t, f).WithClassification(
		wrapped[port.ProfileSource](t, f, "Profiles", mocks.NewMockProfileSource, port.ProfileSource(profiles)),
		wrapped[portlc.AddendumFlagger](t, f, "Flagger", lifecyclemocks.NewMockAddendumFlagger, portlc.AddendumFlagger(calls)),
		wrapped[portauth.RequiredDocuments](t, f, "Required", authoringmocks.NewMockRequiredDocuments, portauth.RequiredDocuments(calls)))
}

func TestClassificationConfirmsOrCorrectsTheRegimeAndStructure(t *testing.T) {
	calls := &classifyCalls{}
	svc, id := classifyingTenders(t, nil, calls), tenderAdmin()
	ctx := asTenant(id.TenantID)
	tender := movedTender(t, svc, id, "assessing")

	_, err := svc.Classify(ctx, id, tender, svclc.Classification{})
	assert.Equal(t, "CLASSIFICATION_EMPTY", codeName(t, err), "a request that names neither axis")
	_, err = svc.Classify(ctx, id, tender, svclc.Classification{Regime: new("military")})
	assert.Equal(t, "PROFILE_CLASSIFICATION_UNKNOWN", codeName(t, err), "a Regime the profile does not list")
	_, err = svc.Classify(ctx, id, tender, svclc.Classification{Structure: new("barter")})
	assert.Equal(t, "PROFILE_CLASSIFICATION_UNKNOWN", codeName(t, err), "a Structure the profile does not list")
	assert.Empty(t, calls.flags)

	got, err := svc.Classify(ctx, id, tender, svclc.Classification{Regime: new("public"), Structure: new("design_build"), Note: new("Per the ITT.")})
	require.NoError(t, err)
	assert.Equal(t, "public", *got.Regime)
	assert.Equal(t, []string{"regime_or_structure_changed"}, calls.flags, "a first classification after acceptance flags the latest version")
	assert.Equal(t, 1, calls.required, "a new Regime re-runs the required-document check")

	_, err = svc.Classify(ctx, id, tender, svclc.Classification{Regime: new("public")})
	require.NoError(t, err, "a confirmation changes nothing")
	assert.Equal(t, 1, calls.required)
	assert.Len(t, calls.flags, 1)

	closeTender(t, tender)
	_, err = svc.Classify(ctx, id, tender, svclc.Classification{Regime: new("private")})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
}

func TestClassificationReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		svc, id := classifyingTenders(t, f, &classifyCalls{}), tenderAdmin()
		tender := movedTender(t, svc, id, "assessing")
		return failureScenario{writes: tenderWrites(t, tender), run: func() error {
			_, err := svc.Classify(asTenant(id.TenantID), id, tender, svclc.Classification{Regime: new("public"), Structure: new("lump_sum"), Note: new("Per the ITT.")})
			return err
		}}
	}, nil, nil)
}
