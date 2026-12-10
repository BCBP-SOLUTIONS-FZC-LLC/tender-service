//go:build integration

package postgres_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// triggerProfile has two stage types that the role drawings triggers, one that bill_of_quantities triggers, and one that
// a key field triggers.
const triggerProfile = `{"version":"7","taxonomy":{"document_roles":["bill_of_quantities","drawings","addendum","unknown"]},
	"intake_flow":{"stage_types":{
		"bid_no_bid":{"trigger":{"kind":"document_role","value":"drawings"}},
		"bid_preparation":{"trigger":{"kind":"document_role","value":"drawings"}},
		"prequalification":{"trigger":{"kind":"document_role","value":"bill_of_quantities"}},
		"tender_strategy":{"trigger":{"kind":"key_field","value":"drawings"}}}}}`

// factTriggerProfile has a key-field trigger with no condition, one that needs a value, and two decision triggers.
const factTriggerProfile = `{"version":"7","intake_flow":{"stage_types":{
	"expression_of_interest":{"trigger":{"kind":"key_field","value":"bid_bond"}},
	"prequalification":{"trigger":{"kind":"key_field","value":"bid_bond","condition":{"equals":"required"}}},
	"bid_no_bid":{"trigger":{"kind":"decision","value":"bid"}},
	"bid_preparation":{"trigger":{"kind":"decision","value":"strategy_approval"}}}}}`

func stageTriggers(t *testing.T) *svclc.StageTriggers { return stageTriggersOf(t, triggerProfile) }

func stageTriggersOf(t *testing.T, body string) *svclc.StageTriggers {
	t.Helper()
	prof, err := profile.Parse([]byte(body))
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleApp)
	return svclc.NewStageTriggers(postgres.NewTransactor(pool), pglc.NewStore(pool), fixedProfile{prof}, postgres.NewOutbox(), nopLog{})
}

// triggerNotice is a TenderStageTriggerMet as the outbox holds it.
type triggerNotice struct{ StageType, Kind, Fact string }

func triggerNotices(t *testing.T, tender uuid.UUID) []triggerNotice {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT payload->'data'->>'stage_type', payload->'data'->>'trigger_kind', payload->'data'->>'fact_id'
		FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderStageTriggerMet' ORDER BY payload->'data'->>'stage_type', payload->'data'->>'fact_id'`,
		tender.String())
	require.NoError(t, err)
	defer rows.Close()
	out := []triggerNotice{}
	for rows.Next() {
		var n triggerNotice
		require.NoError(t, rows.Scan(&n.StageType, &n.Kind, &n.Fact))
		out = append(out, n)
	}
	return out
}

func startedTender(t *testing.T, tender uuid.UUID) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'assessing' WHERE id = $1`, tender)
	require.NoError(t, err)
}

func TestStageTriggerCheckNamesEachStageTypeTheRoleTriggers(t *testing.T) {
	tenant, tender := acceptedTender(t)
	trig := stageTriggers(t)
	ctx := asTenant(tenant)
	fact := uuid.New()

	trig.DocumentRole(ctx, tenant, tender, fact, "drawings")
	assert.Equal(t, []triggerNotice{{"bid_no_bid", "document_role", fact.String()}, {"bid_preparation", "document_role", fact.String()}},
		triggerNotices(t, tender), "one notice per stage type whose trigger the role is (§7.1.34 step 3); the key-field type is no match")

	trig.DocumentRole(ctx, tenant, tender, fact, "drawings")
	assert.Len(t, triggerNotices(t, tender), 2, "a repeated check of the same fact enqueues nothing (§7.1.34 step 4)")

	other := uuid.New()
	trig.DocumentRole(ctx, tenant, tender, other, "drawings")
	assert.Len(t, triggerNotices(t, tender), 4, "another fact is a notice of its own")

	trig.DocumentRole(ctx, tenant, tender, uuid.New(), "addendum")
	trig.DocumentRole(ctx, tenant, tender, uuid.New(), "")
	assert.Len(t, triggerNotices(t, tender), 4, "a role no stage type names, and no role, name nothing")
}

func TestStageTriggerCheckNamesEachStageTypeTheFoundFieldsTrigger(t *testing.T) {
	tenant, tender := acceptedTender(t)
	trig := stageTriggersOf(t, factTriggerProfile)
	ctx := asTenant(tenant)
	fact := uuid.New()

	trig.KeyFields(ctx, tenant, tender, fact, []portlc.KeyFieldValue{{Key: "bid_bond", Value: "2%"}, {Key: "closing_date", Value: "2027-01-15"}})
	assert.Equal(t, []triggerNotice{{"expression_of_interest", "key_field", fact.String()}}, triggerNotices(t, tender),
		"a found field meets a trigger with no condition; a condition that wants another value is not met (§7.1.34 step 3)")

	required := uuid.New()
	trig.KeyFields(ctx, tenant, tender, required, []portlc.KeyFieldValue{{Key: "bid_bond", Value: "required"}})
	assert.ElementsMatch(t, []triggerNotice{
		{"expression_of_interest", "key_field", fact.String()}, {"expression_of_interest", "key_field", required.String()},
		{"prequalification", "key_field", required.String()},
	}, triggerNotices(t, tender), "the value the condition names meets it, and another version is a fact of its own")

	trig.KeyFields(ctx, tenant, tender, required, []portlc.KeyFieldValue{{Key: "bid_bond", Value: "required"}})
	trig.KeyFields(ctx, tenant, tender, uuid.New(), []portlc.KeyFieldValue{{Key: "closing_date", Value: "required"}})
	trig.KeyFields(ctx, tenant, tender, uuid.New(), nil)
	assert.Len(t, triggerNotices(t, tender), 3, "a repeated version, a field no stage type names, and no found field enqueue nothing (§7.1.34 step 4)")
}

func TestStageTriggerCheckNamesEachStageTypeTheSealedDecisionTriggers(t *testing.T) {
	tenant, tender := acceptedTender(t)
	trig := stageTriggersOf(t, factTriggerProfile)
	ctx := asTenant(tenant)
	fact := uuid.New()

	trig.Decision(ctx, tenant, tender, fact, "bid")
	assert.Equal(t, []triggerNotice{{"bid_no_bid", "decision", fact.String()}}, triggerNotices(t, tender), "the kind the trigger names, no other")
	trig.Decision(ctx, tenant, tender, fact, "bid")
	trig.Decision(ctx, tenant, tender, uuid.New(), "price")
	trig.Decision(ctx, tenant, tender, uuid.New(), "")
	assert.Len(t, triggerNotices(t, tender), 1, "a repeated decision and a kind no stage type names enqueue nothing")
}

func TestStageTriggerCheckHoldsEveryKindBackForAStageTheTenderHolds(t *testing.T) {
	tenant, tender := acceptedTender(t)
	insertStage(t, tenant, tender, "expression_of_interest", false)
	ended := insertStage(t, tenant, tender, "bid_no_bid", false)
	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET state = 'cancelled', engine_wanted = 'cancelled', engine_applied = 'cancelled' WHERE id = $1`, ended)
	require.NoError(t, err)
	trig := stageTriggersOf(t, factTriggerProfile)
	ctx := asTenant(tenant)
	fact := uuid.New()

	trig.KeyFields(ctx, tenant, tender, fact, []portlc.KeyFieldValue{{Key: "bid_bond", Value: "required"}})
	trig.Decision(ctx, tenant, tender, fact, "bid")
	assert.Equal(t, []triggerNotice{{"prequalification", "key_field", fact.String()}}, triggerNotices(t, tender),
		"a live Stage and an ended Stage of the type each stop the notice")
}

func TestStageTriggerCheckGivesNoNoticeOfAnyKindToAReceivedOnHoldOrClosedTender(t *testing.T) {
	db := admin(t)
	tenant := uuid.New()
	closed := seedTender(t, db, tenant, "assessing", nil)
	closeTender(t, closed)
	cases := map[string]uuid.UUID{
		"received": seedTender(t, db, tenant, "received", nil),
		"on hold":  seedTender(t, db, tenant, "on_hold", nil),
		"closed":   closed,
	}
	trig := stageTriggersOf(t, factTriggerProfile)
	for name, tender := range cases {
		trig.KeyFields(asTenant(tenant), tenant, tender, uuid.New(), []portlc.KeyFieldValue{{Key: "bid_bond", Value: "required"}})
		trig.Decision(asTenant(tenant), tenant, tender, uuid.New(), "bid")
		assert.Empty(t, triggerNotices(t, tender), name)
	}
	live := seedTender(t, db, tenant, "submitted", nil)
	trig.KeyFields(asTenant(tenant), tenant, live, uuid.New(), []portlc.KeyFieldValue{{Key: "bid_bond", Value: "required"}})
	trig.Decision(asTenant(tenant), tenant, live, uuid.New(), "bid")
	assert.Len(t, triggerNotices(t, live), 3, "a Submitted Tender takes the notices (§7.1.34 step 5)")
}

func TestStageTriggerCheckSkipsAStageTypeTheTenderHolds(t *testing.T) {
	tenant, tender := acceptedTender(t)
	insertStage(t, tenant, tender, "bid_no_bid", false)
	fact := uuid.New()

	stageTriggers(t).DocumentRole(asTenant(tenant), tenant, tender, fact, "drawings")
	assert.Equal(t, []triggerNotice{{"bid_preparation", "document_role", fact.String()}}, triggerNotices(t, tender),
		"a Stage of the type holds the notice back")
}

func TestStageTriggerCheckGivesNoNoticeToAReceivedOnHoldOrClosedTender(t *testing.T) {
	db := admin(t)
	tenant := uuid.New()
	closed := seedTender(t, db, tenant, "assessing", nil)
	closeTender(t, closed)
	cases := map[string]uuid.UUID{
		"received": seedTender(t, db, tenant, "received", nil),
		"on hold":  seedTender(t, db, tenant, "on_hold", nil),
		"closed":   closed,
	}
	live := seedTender(t, db, tenant, "submitted", nil)
	trig := stageTriggers(t)
	for name, tender := range cases {
		trig.DocumentRole(asTenant(tenant), tenant, tender, uuid.New(), "drawings")
		assert.Empty(t, triggerNotices(t, tender), name)
	}
	trig.DocumentRole(asTenant(tenant), tenant, live, uuid.New(), "drawings")
	assert.Len(t, triggerNotices(t, live), 2, "a Submitted Tender takes the notice (§7.1.34 step 5)")

	trig.DocumentRole(asTenant(tenant), tenant, uuid.New(), uuid.New(), "drawings")
}

func TestStageTriggerCheckLogsAFailureAndLeavesNothingWritten(t *testing.T) {
	tenant, tender := acceptedTender(t)
	prof, err := profile.Parse([]byte(triggerProfile))
	require.NoError(t, err)
	f := newArmedFaults(t)
	c := f.ctrl
	pool := tenantPool(t, postgres.RoleApp)
	logger := &recordLog{}
	trig := svclc.NewStageTriggers(
		faulty[port.Transactor](f, "Tx", mocks.NewMockTransactor(c), port.Transactor(postgres.NewTransactor(pool))),
		faulty[portlc.Store](f, "Store", lifecyclemocks.NewMockStore(c), portlc.Store(pglc.NewStore(pool))),
		faulty[port.ProfileSource](f, "Profiles", mocks.NewMockProfileSource(c), port.ProfileSource(fixedProfile{prof})),
		faulty[port.OnceOutbox](f, "Outbox", mocks.NewMockOnceOutbox(c), port.OnceOutbox(postgres.NewOutbox())), logger)

	var failed []string
	for call := 1; call <= 20; call++ {
		f.arm(call)
		trig.DocumentRole(asTenant(tenant), tenant, tender, uuid.New(), "drawings")
		name, fired := f.result()
		f.arm(0)
		if !fired {
			break
		}
		failed = append(failed, name)
		assert.Equal(t, call, logger.count(), "a failed %s is logged once", name)
		assert.Empty(t, triggerNotices(t, tender), "a failed %s leaves no notice", name)
	}
	assert.Equal(t, []string{"Profiles.Latest", "Tx.RunInTenantTx", "Store.GetForUpdate", "Store.Stages", "Outbox.EnqueueOnce"}, failed[:5])
	assert.Len(t, triggerNotices(t, tender), 2, "the run that no failure reached enqueued both")
}

func TestStageTriggerCheck_CallerContextTenant_RunsInTheTriggerTenant(t *testing.T) {
	cases := []struct {
		name string
		ctx  func(tenant uuid.UUID) context.Context
	}{
		{"the context already carries the same tenant", asTenant},
		{"the context carries no tenant", func(uuid.UUID) context.Context { return context.Background() }},
		{"the context carries another tenant", func(uuid.UUID) context.Context { return asTenant(uuid.New()) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenant, tender := acceptedTender(t)
			trig := stageTriggersOf(t, factTriggerProfile)
			fact := uuid.New()

			trig.Decision(tc.ctx(tenant), tenant, tender, fact, "bid")
			assert.Equal(t, []triggerNotice{{"bid_no_bid", "decision", fact.String()}}, triggerNotices(t, tender),
				"the Tender lock, the Stage read and the notice all run under the trigger's tenant (§7.1.34 step 4)")
		})
	}
}
