//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// offerRole names the Deliverable the compiled offer of its Stage.
type offerRole struct{}

func (offerRole) DeliverableRole(_ context.Context, _, _, id uuid.UUID) (portauth.DeliverableRole, error) {
	return portauth.DeliverableRole{ID: id, StageType: "bid_preparation", Role: "compiled_offer", State: authoring.DeliverableAwaitingApproval}, nil
}

// returnables answers the latest Key Tender Information version's returnable fields.
type returnables struct{ fields []documents.KeyField }

func (r returnables) Returnables(context.Context, identity.Identity, uuid.UUID) (documents.KeyVersion, []documents.KeyField, error) {
	return documents.KeyVersion{}, r.fields, nil
}

func insertPriceDecision(t *testing.T, e *artifactEnv, round int) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO decision_record (id, tenant_id, tender_id, kind, outcome, state, deliverable_id, offer_round,
		accountable_subject_id, taken_at, auth_time, inputs, rationale_hash, canonical_hash, seal, seal_key_version, sealed_at, protected)
		VALUES ($1, $2, $3, 'price', 'approved', 'sealed', $4, $5, $6, now(), now(), '{}', 'h', 'c', '\x01', 1, now(), 'p')`,
		id, e.id.TenantID, e.tender, e.deliverable, round, e.approver.UserID)
	require.NoError(t, err)
	return id
}

func TestApprovalChecksListWhatTheApproverMustSee(t *testing.T) {
	e := newArtifactEnv(t)
	got, err := e.svc.Checks(e.ctx, e.approver, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.False(t, got.IsCompiledOffer)
	require.NotNil(t, got.ArtifactID)
	assert.Equal(t, e.artifact, *got.ArtifactID, "the live rendered artifact (§7.4.12 step 1)")
	assert.NotEmpty(t, *got.RenderedHash)
	assert.False(t, got.PriceDecisionRequired)
	assert.Empty(t, got.OutstandingReturnables)

	_, err = e.svc.Checks(e.ctx, e.preparator, e.tender, e.deliverable)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a preparator is neither reviewer nor approver")
	_, err = e.svc.Checks(e.ctx, e.approver, e.tender, uuid.New())
	assert.Equal(t, "DELIVERABLE_NOT_FOUND", codeName(t, err))
	_, err = e.svc.Checks(e.ctx, e.id, e.tender, e.deliverable)
	require.NoError(t, err, "a Tender Admin reads the checks")
}

func TestApprovalChecksOfACompiledOffer(t *testing.T) {
	e := newArtifactEnv(t)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits, base_currency) VALUES ($1, $2, 'AED')`+limitsAndBaseUpsert, e.id.TenantID,
		`[{"decision_kind":"price","min_value":"1000000","approver_role":"cfo"}]`)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value = 2500000, estimated_value_currency = 'AED' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	deps := e.deps
	deps.Roles = offerRole{}
	mark := "supplied"
	deps.Returnables = returnables{fields: []documents.KeyField{
		{Key: "bid_bond", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeFound},
		{Key: "power_of_attorney", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeFound, ReturnableMark: &mark},
		{Key: "tender_title", Group: "general", Outcome: documents.OutcomeFound},
	}}
	svc := svcseal.NewArtifactService(deps)

	got, err := svc.Checks(e.ctx, e.approver, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.True(t, got.IsCompiledOffer)
	assert.True(t, got.PriceDecisionRequired, "the tenant has a price limit (§7.4.12 step 3)")
	assert.Nil(t, got.PriceDecisionID)
	require.Len(t, got.OutstandingReturnables, 1, "only a required returnable still outstanding is listed (§7.4.12 step 6)")
	assert.Equal(t, svcseal.Returnable{Key: "bid_bond", Name: "bid_bond", Mark: documents.ReturnableOutstanding}, got.OutstandingReturnables[0])
	assert.Empty(t, got.StalePricing)
	assert.Empty(t, got.ExpiredCitations)

	insertPriceDecision(t, e, 2)
	got, err = svc.Checks(e.ctx, e.approver, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.Nil(t, got.PriceDecisionID, "a price decision of another offer round does not satisfy the rule (§7.4.12 step 4)")
	satisfied := insertPriceDecision(t, e, 1)
	got, err = svc.Checks(e.ctx, e.approver, e.tender, e.deliverable)
	require.NoError(t, err)
	require.NotNil(t, got.PriceDecisionID)
	assert.Equal(t, satisfied, *got.PriceDecisionID)
	assert.False(t, got.PriceRestingOnSuperseded)

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value = 10 WHERE id = $1`, e.tender)
	require.NoError(t, err)
	got, err = svc.Checks(e.ctx, e.approver, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.True(t, got.PriceDecisionRequired, "a low estimate says nothing about the final price (§2.12.4 step 3)")

	_, err = admin(t).Exec(context.Background(), `UPDATE tenant_settings SET approval_limits = '[]' WHERE tenant_id = $1`, e.id.TenantID)
	require.NoError(t, err)
	got, err = svc.Checks(e.ctx, e.approver, e.tender, e.deliverable)
	require.NoError(t, err)
	assert.False(t, got.PriceDecisionRequired, "the check reads the limits at the moment of the call (§7.4.12 step 9)")
}

func TestApprovalChecksListAnAddendumUntilItIsAcknowledged(t *testing.T) {
	e := newArtifactEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7"}`))
	require.NoError(t, err)
	keys := svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		pgdoc.NewStore(pool), fixedProfile{prof}, openCrypto{}, pgevidence.NewLog())
	deps := e.deps
	deps.Roles = offerRole{}
	deps.Returnables = keys
	svc := svcseal.NewArtifactService(deps)
	outstanding := func() []string {
		got, err := svc.Checks(e.ctx, e.approver, e.tender, e.deliverable)
		require.NoError(t, err)
		var out []string
		for _, r := range got.OutstandingReturnables {
			out = append(out, r.Key)
		}
		return out
	}

	assert.Empty(t, outstanding(), "no version and no addendum")
	addendum := insertClientDocument(t, e.id.TenantID, e.tender, documents.RoleAddendum)
	assert.Equal(t, []string{documents.AddendumKey(addendum)}, outstanding(), "a live addendum is a required returnable even before an extraction (§2.8.1)")
	insertKey(t, e.id.TenantID, e.tender, 1, keyInfo("15 January"))
	assert.Equal(t, []string{"bid_bond", documents.AddendumKey(addendum)}, outstanding(), "the returnable of the version comes first")

	_, items, err := keys.Returnables(e.ctx, e.id, e.tender)
	require.NoError(t, err)
	revision := items[len(items)-1].Revision
	_, err = keys.Mark(e.ctx, e.id, e.tender, documents.AddendumKey(addendum), 0, revision, documents.ReturnableSupplied)
	require.NoError(t, err)
	assert.Equal(t, []string{"bid_bond"}, outstanding(), "an acknowledged addendum is supplied")

	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET addendum_acknowledged_mark = NULL WHERE id = $1`, addendum)
	require.NoError(t, err)
	assert.Equal(t, []string{"bid_bond", documents.AddendumKey(addendum)}, outstanding(), "a withdrawn mark is outstanding again")
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() + interval '1 day' WHERE id = $1`, addendum)
	require.NoError(t, err)
	assert.Equal(t, []string{"bid_bond"}, outstanding(), "a deleted addendum asks nothing")
}

func TestApprovalChecksReturnEveryStoreFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newArtifactEnv(t)
		_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits) VALUES ($1, $2)`+limitsUpsert, e.id.TenantID,
			`[{"decision_kind":"price","min_value":"1000000","approver_role":"cfo"}]`)
		require.NoError(t, err)
		_, err = admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value = 2500000, estimated_value_currency = 'AED' WHERE id = $1`, e.tender)
		require.NoError(t, err)
		insertPriceDecision(t, e, 1)
		deps := e.deps
		deps.Roles = offerRole{}
		mark := "supplied"
		deps.Returnables = returnables{fields: []documents.KeyField{
			{Key: "bid_bond", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeFound},
			{Key: "power_of_attorney", Group: documents.ReturnablesGroup, Outcome: documents.OutcomeFound, ReturnableMark: &mark},
		}}
		svc := faultyArtifacts(t, f, deps)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			_, err := svc.Checks(e.ctx, e.approver, e.tender, e.deliverable)
			return err
		}}
	}, nil, nil)
}
