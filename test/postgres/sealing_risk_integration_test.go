//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	domlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const riskRulesProfile = `{"compliance":{"risk_rules":{"rule_version":"r1","bid_threshold":40,"factors":[
	{"key":"payment","field_keys":["payment_days"],"weight":3},{"key":"warranty","field_keys":["warranty_months"],"weight":1}]}}}`

const riskPositions = `[{"field_key":"payment_days","direction":"at_most","accepted_bound":60,"fallback_bound":90},
	{"field_key":"warranty_months","direction":"at_least","accepted_bound":24}]`

// riskProfiles serves a profile a test replaces.
type riskProfiles struct{ p profile.Profile }

func (r *riskProfiles) Latest(context.Context, uuid.UUID) (profile.Profile, error) { return r.p, nil }
func (r *riskProfiles) Pinned(context.Context, uuid.UUID, string) (profile.Profile, error) {
	return r.p, nil
}
func (r *riskProfiles) Invalidate(context.Context, *uuid.UUID) {}

type riskEnv struct {
	svc      *svcseal.Risk
	lock     *lockHook
	profiles *riskProfiles
	id       identity.Identity
	tender   uuid.UUID
	ctx      context.Context
	version  int
}

func newRiskEnv(t *testing.T) *riskEnv {
	t.Helper()
	return newRiskEnvWith(t, nil)
}

// newRiskEnvWith builds the service with every port of its dependencies wrapped by f, when f is set.
func newRiskEnvWith(t *testing.T, f *faults) *riskEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).Return(access.Grant{}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), writes, openCrypto{})
	prof, err := profile.Parse([]byte(riskRulesProfile))
	require.NoError(t, err)
	e := &riskEnv{profiles: &riskProfiles{p: prof}, tender: tender, ctx: asTenant(tenant),
		id: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}}
	gate := svclc.NewGate(tenders)
	e.lock = &lockHook{TenderAccess: gate}
	keys := svcdoc.NewKeys(tx, gate, svclc.NewDates(store, postgres.NewOutbox()), pgdoc.NewStore(pool), e.profiles, openCrypto{}, pgevidence.NewLog())
	deps := svcseal.RiskDeps{Tx: tx, Store: pgseal.NewStore(pool), Keys: keys, Tenders: e.lock, Profiles: e.profiles,
		Scorer: svcseal.BoundsScorer{}, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Writes: writes}
	if f != nil {
		faultDeps(t, f, &deps)
		deps.Writes = write.NewRunner(deps.Tx, wrapped[port.IdempotencyStore](t, f, "Idem", mocks.NewMockIdempotencyStore, pgidem.NewStore()))
	}
	e.svc = svcseal.NewRisk(deps)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, contract_positions) VALUES ($1, $2::jsonb)`, tenant, riskPositions)
	require.NoError(t, err)
	return e
}

// key stores the next Key Tender Information version with the two values the rule set reads.
func (e *riskEnv) key(t *testing.T, payment, warranty any) uuid.UUID {
	t.Helper()
	e.version++
	field := func(key string, v any) documents.KeyField {
		return documents.KeyField{Key: key, Group: "commercial", Outcome: documents.OutcomeFound, Provenance: documents.ProvenanceDocument,
			Verification: documents.Unverified, Extracts: []documents.Extract{}, Interpretation: map[string]any{"value": v}}
	}
	return insertKey(t, e.id.TenantID, e.tender, e.version, documents.KeyInformation{Fields: []documents.KeyField{
		field("payment_days", payment), field("warranty_months", warranty)}})
}

func (e *riskEnv) recompute(key string) (svcseal.RiskResult, bool, error) {
	return e.svc.RecomputeByUser(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender)
}

func TestRecomputeRiskProfileByAUser_RunsInEveryOpenState(t *testing.T) {
	for _, state := range []string{"received", "active", "submitted", "won", "on_hold"} {
		t.Run(state, func(t *testing.T) {
			e := newRiskEnv(t)
			e.key(t, 75.0, "30")
			held := "NULL"
			if state == "on_hold" {
				held = "'assessing'"
			}
			asReplica(t, "UPDATE tender SET state = '"+state+"', held_from_state = "+held+" WHERE id = '"+e.tender.String()+"'")

			got, _, err := e.recompute("r")

			require.NoError(t, err)
			assert.True(t, got.Recomputed)
		})
	}
}

func riskEntries(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	n := 0
	for _, s := range entryTypes(t, tender) {
		if s == "RiskProfileComputed" {
			n++
		}
	}
	return n
}

func TestRecomputeRiskProfile(t *testing.T) {
	e := newRiskEnv(t)
	_, _, err := e.recompute("none")
	assert.Equal(t, "NO_KEY_INFORMATION", codeName(t, err), "§7.4.21 step 3")

	e.key(t, 75.0, "30")
	none, err := profile.Parse([]byte(`{"compliance":{"risk_rules":{"rule_version":"r1","factors":[]}}}`))
	require.NoError(t, err)
	good := e.profiles.p
	e.profiles.p = none
	_, _, err = e.recompute("unresolvable")
	assert.Equal(t, "PROFILE_UNRESOLVABLE", codeName(t, err), "a rule set that cannot be resolved answers 503 (§7.4.21 step 4)")
	e.profiles.p = good

	bad := e.id
	bad.Roles = []string{"tender_member"}
	_, _, err = e.svc.RecomputeByUser(e.ctx, bad, &write.Key{Value: "role", Fingerprint: "role"}, e.tender)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))

	first, replayed, err := e.recompute("first")
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.True(t, first.Recomputed)
	p := first.Profile
	assert.Equal(t, 1, p.VersionNo)
	assert.Equal(t, "r1", p.RuleVersion)
	assert.Equal(t, "37.50", p.Score, "(3*50 + 1*0) / 4: payment is beyond the accepted bound and within the fallback")
	assert.True(t, p.RecommendBid, "a score at or below the threshold of 40 bids")
	require.Len(t, p.Factors, 2)
	assert.Equal(t, "payment", p.Factors[0].Key)
	assert.InDelta(t, 50, p.Factors[0].Score, 0)
	assert.Equal(t, []string{"payment_days"}, p.Factors[0].FieldKeys)
	assert.Len(t, p.Inputs.Positions, 2)
	assert.Len(t, p.Inputs.Signature, 64)
	assert.Equal(t, 1, riskEntries(t, e.tender))
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderRecommendationReady")

	again, _, err := e.recompute("second")
	require.NoError(t, err)
	assert.False(t, again.Recomputed, "equal inputs insert nothing (§7.4.21 step 5)")
	assert.Equal(t, p.ID, again.Profile.ID)
	assert.Equal(t, 1, riskEntries(t, e.tender))

	replay, replayed, err := e.recompute("first")
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.True(t, replay.Recomputed, "a replay answers as the first call did")

	dev := uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO compliance_item (id, tenant_id, tender_id, from_contract_review, field_key, statement,
		position_result, handling, recorded_by_subject_id, protected) VALUES ($1, $2, $3, true, 'payment_days', 'deviates', 'within_fallback',
		'accept', $4, 'vault:v1:x')`, dev, e.id.TenantID, e.tender, uuid.New())
	require.NoError(t, err)
	withDeviation, _, err := e.recompute("third")
	require.NoError(t, err)
	assert.True(t, withDeviation.Recomputed, "a deviation changes the inputs")
	assert.Equal(t, 2, withDeviation.Profile.VersionNo)
	assert.Equal(t, []uuid.UUID{dev}, withDeviation.Profile.Factors[0].DeviationIDs)

	e.key(t, 120.0, "6")
	worse, _, err := e.recompute("fourth")
	require.NoError(t, err)
	assert.Equal(t, 3, worse.Profile.VersionNo)
	assert.Equal(t, "100.00", worse.Profile.Score)
	assert.False(t, worse.Profile.RecommendBid)

	old, replayed, err := e.recompute("first")
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, p.ID, old.Profile.ID, "a repeated key answers the version the first call answered, not the latest")

	closeTender(t, e.tender)
	_, _, err = e.recompute("closed")
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "§7.4.21 step 2")
}

func TestRiskRecompute_NewVersion_WritesItsEvidenceAndEventFacts(t *testing.T) {
	e := newRiskEnv(t)
	kti := e.key(t, 75.0, "30")
	got, _, err := e.recompute("first")
	require.NoError(t, err)
	p := got.Profile

	entries := responseJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RiskProfileComputed'`, e.tender)
	require.Len(t, entries, 1)
	assert.Subset(t, entries[0], map[string]any{"risk_profile_id": p.ID.String(), "version_no": float64(1), "kti_version_id": kti.String(),
		"rule_version": "r1", "score": "37.50", "recommend_bid": true, "input_signature": p.Inputs.Signature}, "§7.4.20 step 10")

	events := responseJSONRows(t, `SELECT (payload::jsonb -> 'data')::text FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderRecommendationReady'`,
		e.tender.String())
	require.Len(t, events, 1)
	assert.Subset(t, events[0], map[string]any{"tender_id": e.tender.String(), "risk_profile_id": p.ID.String(), "version_no": float64(1),
		"kti_version_id": kti.String(), "rule_version": "r1", "score": 37.5, "recommend_bid": true}, "§6.2.4.6")
}

// sealingRiskRewriteKey edits a Key Tender Information version in place, as a field correction does, so its id stays.
func sealingRiskRewriteKey(t *testing.T, e *riskEnv, id uuid.UUID, payment, warranty any) {
	t.Helper()
	field := func(key string, v any) documents.KeyField {
		return documents.KeyField{Key: key, Group: "commercial", Outcome: documents.OutcomeFound, Provenance: documents.ProvenanceDocument,
			Verification: documents.Unverified, Extracts: []documents.Extract{}, Interpretation: map[string]any{"value": v}}
	}
	b, err := json.Marshal(documents.KeyInformation{Fields: []documents.KeyField{field("payment_days", payment), field("warranty_months", warranty)}})
	require.NoError(t, err)
	sealed, err := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, documents.KeyTable, id, b)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE kti_version SET protected = $1 WHERE id = $2`, sealed, id)
	require.NoError(t, err)
}

func TestRiskRecomputeAfterAFieldEditedInPlaceStoresANewVersion(t *testing.T) {
	e := newRiskEnv(t)
	kti := e.key(t, 75.0, "30")
	first, _, err := e.recompute("first")
	require.NoError(t, err)
	require.True(t, first.Recomputed)
	require.Equal(t, "37.50", first.Profile.Score)

	sealingRiskRewriteKey(t, e, kti, 120.0, "30")
	second, _, err := e.recompute("second")

	require.NoError(t, err)
	assert.True(t, second.Recomputed, "a changed value is a changed input")
	assert.Equal(t, 2, second.Profile.VersionNo)
	assert.Equal(t, kti, second.Profile.KTIVersionID, "the version id did not change")
	assert.Equal(t, "75.00", second.Profile.Score, "payment is beyond both bounds now: 3*100 / 4")
	assert.NotEqual(t, first.Profile.Inputs.Signature, second.Profile.Inputs.Signature)
	assert.Equal(t, 2, riskEntries(t, e.tender))
}

func TestRiskRecompute_FieldThatTurnsOutNotToApply_StoresANewVersionWithoutItsRisk(t *testing.T) {
	e := newRiskEnv(t)
	payment := documents.KeyField{Key: "payment_days", Group: "commercial", Outcome: documents.OutcomeFound, Provenance: documents.ProvenanceDocument,
		Verification: documents.Unverified, Extracts: []documents.Extract{}, Interpretation: map[string]any{"value": 45.0}}
	warranty := documents.KeyField{Key: "warranty_months", Group: "commercial", Outcome: documents.OutcomeNoSupport,
		Verification: documents.Unverified, Extracts: []documents.Extract{}}
	insertKey(t, e.id.TenantID, e.tender, 1, documents.KeyInformation{Fields: []documents.KeyField{payment, warranty}})
	missing, _, err := e.recompute("missing")
	require.NoError(t, err)
	require.Equal(t, "12.50", missing.Profile.Score, "a missing term is an unknown risk: 1*50 / 4")

	warranty.Outcome = documents.OutcomeNotApplicable
	insertKey(t, e.id.TenantID, e.tender, 2, documents.KeyInformation{Fields: []documents.KeyField{payment, warranty}})
	got, _, err := e.recompute("not applicable")

	require.NoError(t, err)
	assert.Equal(t, 2, got.Profile.VersionNo)
	assert.Equal(t, "0.00", got.Profile.Score, "a term that does not arise is no risk (§7.4.20 step 7)")
	assert.Equal(t, []string{"warranty_months does not apply"}, got.Profile.Factors[1].Notes)
}

func TestRiskProfileNotesAnUnreadableValue(t *testing.T) {
	e := newRiskEnv(t)
	e.key(t, "net thirty", 12.0)
	got, _, err := e.recompute("unreadable")
	require.NoError(t, err)
	assert.Equal(t, "25.00", got.Profile.Score, "the unreadable payment value scores 0; the warranty is beyond both bounds, at a quarter of the weight")
	assert.Equal(t, []string{"the value of payment_days is not a number"}, got.Profile.Factors[0].Notes)
}

func TestGetRiskProfile(t *testing.T) {
	e := newRiskEnv(t)
	_, err := e.svc.Get(e.ctx, e.id, e.tender, nil)
	assert.Equal(t, "RISK_PROFILE_NOT_FOUND", codeName(t, err), "a Tender with no version")

	e.key(t, 45.0, 30.0)
	first, _, err := e.recompute("one")
	require.NoError(t, err)
	e.key(t, 120.0, 30.0)
	second, _, err := e.recompute("two")
	require.NoError(t, err)

	latest, err := e.svc.Get(e.ctx, e.id, e.tender, nil)
	require.NoError(t, err)
	assert.Equal(t, second.Profile.ID, latest.ID)
	one := 1
	named, err := e.svc.Get(e.ctx, e.id, e.tender, &one)
	require.NoError(t, err)
	assert.Equal(t, first.Profile.ID, named.ID)
	assert.Equal(t, "0.00", named.Score)
	nine := 9
	_, err = e.svc.Get(e.ctx, e.id, e.tender, &nine)
	assert.Equal(t, "RISK_PROFILE_NOT_FOUND", codeName(t, err))
	other := newRiskEnv(t)
	_, err = other.svc.Get(other.ctx, other.id, other.tender, &one)
	assert.Equal(t, "RISK_PROFILE_NOT_FOUND", codeName(t, err), "another Tender's versions are not read")
}

func TestListRiskProfileVersions(t *testing.T) {
	e := newRiskEnv(t)
	for i, payment := range []float64{45, 75, 120} {
		e.key(t, payment, 30.0)
		_, _, err := e.recompute("v" + string(rune('a'+i)))
		require.NoError(t, err)
	}
	page, more, err := e.svc.Versions(e.ctx, e.id, e.tender, nil, 2)
	require.NoError(t, err)
	assert.True(t, more)
	require.Len(t, page, 2)
	assert.Equal(t, []int{3, 2}, []int{page[0].VersionNo, page[1].VersionNo}, "newest first")
	assert.Equal(t, "75.00", page[0].Score)

	rest, more, err := e.svc.Versions(e.ctx, e.id, e.tender, &page[1].VersionNo, 2)
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, rest, 1)
	assert.Equal(t, 1, rest[0].VersionNo)
}

func TestRiskRecomputeAfterATrigger(t *testing.T) {
	e := newRiskEnv(t)
	inserted, err := e.svc.RiskRecompute(e.ctx, e.id.TenantID, e.tender)
	require.NoError(t, err)
	assert.False(t, inserted, "a Tender with no Key Tender Information version is left for the reconciler")

	e.key(t, 75.0, 30.0)
	inserted, err = e.svc.RiskRecompute(context.Background(), e.id.TenantID, e.tender)
	require.NoError(t, err, "a call with no request identity binds the tenant itself")
	assert.True(t, inserted)
	inserted, err = e.svc.RiskRecompute(context.Background(), e.id.TenantID, e.tender)
	require.NoError(t, err)
	assert.False(t, inserted, "equal inputs insert nothing (§7.4.20 step 6)")
	var caller interface {
		Recompute(ctx context.Context, tenantID, tenderID uuid.UUID) error
	} = e.svc // the caller port of the Commercial module
	require.NoError(t, caller.Recompute(context.Background(), e.id.TenantID, e.tender))

	client := uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch)
		VALUES ($1, $2, 'Ministry', 'owner', 1, 0)`, client, e.id.TenantID)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET client_id = $2 WHERE id = $1`, e.tender, client)
	require.NoError(t, err)
	earlier := uuid.New()
	require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), earlier, e.id.TenantID))
	_, err = admin(t).Exec(context.Background(), `INSERT INTO tender_outcome (id, tenant_id, tender_id, chain_seq, client_id, final_state, closed_on)
		VALUES ($1, $2, $3, 1, $4, 'lost', '2026-01-01')`, uuid.New(), e.id.TenantID, earlier, client)
	require.NoError(t, err)
	inserted, err = e.svc.RiskRecompute(context.Background(), e.id.TenantID, e.tender)
	require.NoError(t, err)
	assert.True(t, inserted, "an earlier outcome with the same client enters the signature, not the score (§7.4.20 step 7)")
	latest, err := e.svc.Get(e.ctx, e.id, e.tender, nil)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{earlier}, latest.Inputs.OutcomeIDs)
	assert.Equal(t, "37.50", latest.Score)

	_, err = admin(t).Exec(context.Background(), `UPDATE tender_outcome SET restricted = true WHERE tender_id = $1`, earlier)
	require.NoError(t, err)
	inserted, err = e.svc.RiskRecompute(context.Background(), e.id.TenantID, e.tender)
	require.NoError(t, err)
	assert.True(t, inserted, "the outcomes of restricted Tenders are left out entirely")

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = 'active' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	e.key(t, 120.0, 6.0)
	inserted, err = e.svc.RiskRecompute(context.Background(), e.id.TenantID, e.tender)
	require.NoError(t, err)
	assert.False(t, inserted, "only a Tender in Assessing is computed automatically (§7.4.20 step 1)")
}

func TestRiskRecomputeByUser_TenderClosesBeforeTheLock_AnswersTenderClosedAndStoresNothing(t *testing.T) {
	e := newRiskEnv(t)
	e.key(t, 75.0, "30")
	e.lock.before = func() { closeTender(t, e.tender) }

	_, _, err := e.recompute("closing")
	require.Nil(t, e.lock.before, "the Tender closed between the first check and the lock")
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "the state is checked again under the lock (§7.4.21 step 2)")
	assert.Zero(t, riskVersions(t, e.tender), "no version is stored")
	assert.Zero(t, riskEntries(t, e.tender), "no evidence entry is appended")
	var keys int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = 'closing'`,
		e.id.TenantID).Scan(&keys))
	assert.Zero(t, keys, "the key is not stored")
}

func TestRiskComputationRepeatsItsReadsWhenItsInputsMovedBeforeTheLock(t *testing.T) {
	moves := []struct {
		name string
		move func(t *testing.T, e *riskEnv) (kti uuid.UUID)
		// check reads what the repeated pass stored.
		check func(t *testing.T, e *riskEnv, p sealing.RiskProfile, kti uuid.UUID)
	}{
		{"a Key Tender Information version stored after the reads", func(t *testing.T, e *riskEnv) uuid.UUID {
			return e.key(t, 120.0, 6.0)
		}, func(t *testing.T, _ *riskEnv, p sealing.RiskProfile, kti uuid.UUID) {
			assert.Equal(t, kti, p.KTIVersionID, "the pass that stored a version read the newer Key Tender Information")
			assert.Equal(t, "100.00", p.Score)
		}},
		{"a deviation recorded after the reads", func(t *testing.T, e *riskEnv) uuid.UUID {
			_, err := admin(t).Exec(context.Background(), `INSERT INTO compliance_item (id, tenant_id, tender_id, from_contract_review, field_key, statement,
				position_result, handling, recorded_by_subject_id, protected) VALUES ($1, $2, $3, true, 'payment_days', 'deviates', 'within_fallback',
				'accept', $4, 'vault:v1:x')`, uuid.New(), e.id.TenantID, e.tender, uuid.New())
			require.NoError(t, err)
			return uuid.Nil
		}, func(t *testing.T, _ *riskEnv, p sealing.RiskProfile, _ uuid.UUID) {
			assert.Len(t, p.Inputs.Deviations, 1, "the pass that stored a version read the new deviation")
		}},
	}
	callers := []struct {
		name string
		run  func(e *riskEnv) (inserted bool, err error)
	}{
		{"the automatic computation", func(e *riskEnv) (bool, error) { return e.svc.RiskRecompute(e.ctx, e.id.TenantID, e.tender) }},
		{"the recompute of a user", func(e *riskEnv) (bool, error) {
			res, _, err := e.recompute("moved")
			return res.Recomputed, err
		}},
	}
	for _, m := range moves {
		for _, c := range callers {
			t.Run(c.name+" after "+m.name, func(t *testing.T) {
				e := newRiskEnv(t)
				e.key(t, 75.0, 30.0)
				var kti uuid.UUID
				e.lock.before = func() { kti = m.move(t, e) }

				inserted, err := c.run(e)
				require.NoError(t, err)
				assert.True(t, inserted)
				assert.Equal(t, 2, e.lock.locks, "the moved pass was repeated once (§7.4.20 step 6)")
				got, err := e.svc.Get(e.ctx, e.id, e.tender, nil)
				require.NoError(t, err)
				assert.Equal(t, 1, got.VersionNo, "the pass that found its inputs moved stored nothing")
				m.check(t, e, got, kti)
			})
		}
	}
}

// An edit in place keeps the Key Tender Information version id, so a computation that read before the edit can only tell
// by the Risk Profile the edit's own computation inserted (§7.4.20 steps 2 and 12).
func TestRiskComputationThatReadBeforeAFieldEditDoesNotStoreOverTheEditsOwn(t *testing.T) {
	callers := []struct {
		name string
		run  func(e *riskEnv) error
	}{
		{"the automatic computation", func(e *riskEnv) error { _, err := e.svc.RiskRecompute(e.ctx, e.id.TenantID, e.tender); return err }},
		{"the recompute of a user", func(e *riskEnv) error { _, _, err := e.recompute("older"); return err }},
	}
	for _, c := range callers {
		for _, earlier := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, earlier profile %t", c.name, earlier), func(t *testing.T) {
				e := newRiskEnv(t)
				kti := e.key(t, 75.0, "30")
				versions := 1
				if earlier {
					_, _, err := e.recompute("earlier")
					require.NoError(t, err)
					// The older computation reads its own values, unlike the earlier profile's.
					sealingRiskRewriteKey(t, e, kti, 75.0, "6")
					versions = 2
				}
				edited := false
				e.lock.before = func() {
					edited = true
					sealingRiskRewriteKey(t, e, kti, 120.0, "30")
					_, _, err := e.recompute("edit")
					require.NoError(t, err)
				}

				require.NoError(t, c.run(e))

				require.True(t, edited, "the edit and its computation ran between the reads and the lock")
				got, err := e.svc.Get(e.ctx, e.id, e.tender, nil)
				require.NoError(t, err)
				assert.Equal(t, "75.00", got.Score, "the latest Risk Profile is that of the edited values")
				assert.Equal(t, versions, riskVersions(t, e.tender), "the older computation stored nothing")
			})
		}
	}
}

// riskJob is the risk reconciler of §7.4.20 step 13 on the loop role. Every other Assessing Tender is parked for a day,
// because the claim reads all tenants.
func riskJob(t *testing.T, e *riskEnv) *svcseal.Risk {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET risk_lease_until = now() + interval '1 day' WHERE id <> $1 AND state = 'assessing'`, e.tender)
	require.NoError(t, err)
	loop := tenantPool(t, postgres.RoleLoop)
	tx := postgres.NewTransactor(loop)
	gate := svclc.NewLockGate(pglc.NewStore(loop))
	keys := svcdoc.NewKeys(tx, gate, svclc.NewDates(pglc.NewStore(loop), postgres.NewOutbox()), pgdoc.NewStore(loop), e.profiles, openCrypto{}, pgevidence.NewLog())
	return svcseal.NewRisk(svcseal.RiskDeps{Tx: tx, Store: pgseal.NewStore(loop), Keys: keys, Tenders: gate, Profiles: e.profiles,
		Scorer: svcseal.BoundsScorer{}, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox()})
}

func riskVersions(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM risk_profile WHERE tender_id = $1`, tender).Scan(&n))
	return n
}

func TestRiskReconcilerComputesAssessingTenders(t *testing.T) {
	e := newRiskEnv(t)
	e.key(t, 75.0, 30.0)
	job := riskJob(t, e)

	n, err := job.RiskPass(context.Background(), 200, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the claimed Assessing Tender gets its first version (§7.4.20 step 13)")
	assert.Equal(t, 1, riskVersions(t, e.tender))
	assert.Equal(t, 1, riskEntries(t, e.tender))

	n, err = job.RiskPass(context.Background(), 200, time.Minute)
	require.NoError(t, err)
	assert.Zero(t, n, "the lease keeps the Tender out of the next claim")

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET risk_lease_until = NULL WHERE id = $1`, e.tender)
	require.NoError(t, err)
	n, err = job.RiskPass(context.Background(), 200, time.Minute)
	require.NoError(t, err)
	assert.Zero(t, n, "an unchanged input signature inserts nothing (§7.4.20 step 6)")
	assert.Equal(t, 1, riskVersions(t, e.tender))

	e.key(t, 120.0, 6.0)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET risk_lease_until = NULL WHERE id = $1`, e.tender)
	require.NoError(t, err)
	n, err = job.RiskPass(context.Background(), 200, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "a newer Key Tender Information version changes the signature")
	assert.Equal(t, 2, riskVersions(t, e.tender))
}

func TestRiskReconcilerLeavesTendersItCannotCompute(t *testing.T) {
	noKey := newRiskEnv(t)
	active := newRiskEnv(t)
	active.key(t, 75.0, 30.0)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'active' WHERE id = $1`, active.tender)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET risk_lease_until = now() + interval '1 day' WHERE id = $1`, active.tender)
	require.NoError(t, err)

	n, err := riskJob(t, noKey).RiskPass(context.Background(), 200, time.Minute)
	require.NoError(t, err)
	assert.Zero(t, n, "a Tender with no Key Tender Information version is left for the next run")
	assert.Zero(t, riskVersions(t, noKey.tender))
	assert.Zero(t, riskVersions(t, active.tender), "a Tender that left Assessing is not computed (§8.7)")
}

func TestRiskComputationStopsAtTheAttemptBound(t *testing.T) {
	setup := func(t *testing.T) *riskEnv {
		e := newRiskEnv(t)
		e.key(t, 75.0, 30.0)
		var move func()
		move = func() {
			e.key(t, 80.0, 30.0)
			e.lock.before = move
		}
		e.lock.before = move
		return e
	}
	t.Run("the automatic computation leaves the Tender to the reconciler", func(t *testing.T) {
		e := setup(t)
		inserted, err := e.svc.RiskRecompute(e.ctx, e.id.TenantID, e.tender)
		require.NoError(t, err)
		assert.False(t, inserted)
		assert.Equal(t, 3, e.lock.locks, "three passes, then it stops (§7.4.20)")
		_, err = e.svc.Get(e.ctx, e.id, e.tender, nil)
		assert.Equal(t, "RISK_PROFILE_NOT_FOUND", codeName(t, err))
	})
	t.Run("the recompute of a user answers a lock conflict", func(t *testing.T) {
		e := setup(t)
		_, _, err := e.recompute("always-moving")
		assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "§7.4.21")
		assert.Equal(t, 3, e.lock.locks)
		_, err = e.svc.Get(e.ctx, e.id, e.tender, nil)
		assert.Equal(t, "RISK_PROFILE_NOT_FOUND", codeName(t, err))
	})
}

// faultyRiskStore is the store of the risk reconciler with the faults a test sets: a claim that fails and the Tenders whose
// read fails.
type faultyRiskStore struct {
	portseal.RiskStore
	mu         sync.Mutex
	claimErr   error
	failTender map[uuid.UUID]error
	// failFirst fails the read of the first Tender a claim returns, which the claim orders as the database pleases, so a
	// test names no Tender in advance; failing is that Tender.
	failFirst error
	failing   uuid.UUID
	claims    int
	reads     int
	claimed   []uuid.UUID
}

func (s *faultyRiskStore) ClaimRiskChecks(ctx context.Context, lease time.Duration, batch int) ([]portseal.Ref, error) {
	s.mu.Lock()
	s.claims++
	err := s.claimErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	refs, err := s.RiskStore.ClaimRiskChecks(ctx, lease, batch)
	s.mu.Lock()
	for _, r := range refs {
		s.claimed = append(s.claimed, r.ID)
	}
	if s.failFirst != nil && len(refs) > 0 && s.failing == uuid.Nil {
		s.failing = refs[0].ID
		s.failTender[s.failing] = s.failFirst
	}
	s.mu.Unlock()
	return refs, err
}

func (s *faultyRiskStore) RiskTender(ctx context.Context, tenantID, tenderID uuid.UUID) (portseal.RiskTender, error) {
	s.mu.Lock()
	s.reads++
	err := s.failTender[tenderID]
	s.mu.Unlock()
	if err != nil {
		return portseal.RiskTender{}, err
	}
	return s.RiskStore.RiskTender(ctx, tenantID, tenderID)
}

// riskJobOver is the risk reconciler on the loop role over the store a test wraps. Every Assessing Tender but the named
// ones is parked for a day, because the claim reads all tenants.
func riskJobOver(t *testing.T, e *riskEnv, wrap func(portseal.RiskStore) portseal.RiskStore, mine ...uuid.UUID) *svcseal.Risk {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET risk_lease_until = now() + interval '1 day' WHERE id <> ALL($1) AND state = 'assessing'`, mine)
	require.NoError(t, err)
	loop := tenantPool(t, postgres.RoleLoop)
	tx := postgres.NewTransactor(loop)
	gate := svclc.NewLockGate(pglc.NewStore(loop))
	keys := svcdoc.NewKeys(tx, gate, svclc.NewDates(pglc.NewStore(loop), postgres.NewOutbox()), pgdoc.NewStore(loop), e.profiles, openCrypto{}, pgevidence.NewLog())
	return svcseal.NewRisk(svcseal.RiskDeps{Tx: tx, Store: wrap(pgseal.NewStore(loop)), Keys: keys, Tenders: gate, Profiles: e.profiles,
		Scorer: svcseal.BoundsScorer{}, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox()})
}

func TestRiskReconcilerKeepsTheErrorOfATenderItCannotComputeAndComputesTheRest(t *testing.T) {
	ctx := context.Background()
	envs := []*riskEnv{newRiskEnv(t), newRiskEnv(t), newRiskEnv(t)}
	var tenders []uuid.UUID
	for _, e := range envs {
		e.key(t, 75.0, 30.0)
		tenders = append(tenders, e.tender)
	}
	var store *faultyRiskStore
	job := riskJobOver(t, envs[0], func(real portseal.RiskStore) portseal.RiskStore {
		store = &faultyRiskStore{RiskStore: real, failTender: map[uuid.UUID]error{}, failFirst: errors.New("risk read failed")}
		return store
	}, tenders...)

	n, err := job.RiskPass(ctx, 200, time.Minute)
	assert.ErrorContains(t, err, "risk read failed", "the Tender's error is the run's")
	assert.Equal(t, 2, n, "the answer counts the versions inserted for the rest of the batch")
	require.ElementsMatch(t, tenders, store.claimed, "the batch held all three Tenders")
	failing := store.failing
	require.NotEqual(t, uuid.Nil, failing)
	assert.Zero(t, riskVersions(t, failing))
	for _, id := range tenders {
		if id != failing {
			assert.Equal(t, 1, riskVersions(t, id), "a Tender after the failed one is still computed")
		}
	}

	// The failed Tender kept its lease, so the next run takes it once the lease has passed.
	delete(store.failTender, failing)
	_, err = admin(t).Exec(ctx, `UPDATE tender SET risk_lease_until = now() - interval '1 minute' WHERE id = $1`, failing)
	require.NoError(t, err)
	n, err = job.RiskPass(ctx, 200, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the next run computes the Tender it left, and only that one")
	assert.Equal(t, 1, riskVersions(t, failing))
}

func TestRiskReconcilerEndsTheRunWhenItsClaimFails(t *testing.T) {
	e := newRiskEnv(t)
	e.key(t, 75.0, 30.0)
	errClaim := errors.New("claim function unavailable")
	var store *faultyRiskStore
	job := riskJobOver(t, e, func(real portseal.RiskStore) portseal.RiskStore {
		store = &faultyRiskStore{RiskStore: real, claimErr: errClaim}
		return store
	}, e.tender)

	n, err := job.RiskPass(context.Background(), 200, time.Minute)
	assert.ErrorIs(t, err, errClaim)
	assert.Zero(t, n)
	assert.Equal(t, 1, store.claims)
	assert.Zero(t, store.reads, "no Tender is read after the failed claim")
	assert.Zero(t, riskVersions(t, e.tender))
}

// riskWithOutcomes gives the Tender a key version, a client with an earlier outcome and a contract-review deviation, so a
// computation reads every input.
func riskWithOutcomes(t *testing.T, e *riskEnv) {
	t.Helper()
	e.key(t, 75.0, 30.0)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO compliance_item (id, tenant_id, tender_id, from_contract_review, field_key, statement,
		position_result, handling, recorded_by_subject_id, protected) VALUES ($1, $2, $3, true, 'payment_days', 'deviates', 'within_fallback',
		'accept', $4, 'vault:v1:x')`, uuid.New(), e.id.TenantID, e.tender, uuid.New())
	require.NoError(t, err)
	client := uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch)
		VALUES ($1, $2, 'Ministry', 'owner', 1, 0)`, client, e.id.TenantID)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET client_id = $2 WHERE id = $1`, e.tender, client)
	require.NoError(t, err)
	earlier := uuid.New()
	require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), earlier, e.id.TenantID))
	_, err = admin(t).Exec(context.Background(), `INSERT INTO tender_outcome (id, tenant_id, tender_id, chain_seq, client_id, final_state, closed_on)
		VALUES ($1, $2, $3, 1, $4, 'lost', '2026-01-01')`, uuid.New(), e.id.TenantID, earlier, client)
	require.NoError(t, err)
}

func TestRiskRecomputeByUserReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newRiskEnvWith(t, f)
		riskWithOutcomes(t, e)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			if _, _, err := e.recompute("first"); err != nil {
				return err
			}
			if _, err := e.svc.Get(e.ctx, e.id, e.tender, nil); err != nil {
				return err
			}
			_, _, err := e.svc.Versions(e.ctx, e.id, e.tender, nil, 5)
			return err
		}}
	}, nil, nil)
}

// sealingRiskBarrier holds the first two Tender locks of a service until both callers reached the lock, so both have read
// their inputs before either one writes.
type sealingRiskBarrier struct {
	portlc.TenderAccess
	arrived chan struct{}
	release chan struct{}
	locks   atomic.Int32
}

func (b *sealingRiskBarrier) Lock(ctx context.Context, tenantID, tenderID uuid.UUID) (domlc.Tender, error) {
	if b.locks.Add(1) <= 2 {
		b.arrived <- struct{}{}
		select {
		case <-b.release:
		case <-ctx.Done():
			return domlc.Tender{}, ctx.Err()
		}
	}
	return b.TenderAccess.Lock(ctx, tenantID, tenderID)
}

// sealingRiskOver is the Risk service of e over the same stores, with its Tender lock behind the barrier and no hook that
// counts locks, which two concurrent callers would race on.
func sealingRiskOver(t *testing.T, e *riskEnv, barrier func(portlc.TenderAccess) portlc.TenderAccess) *svcseal.Risk {
	t.Helper()
	tenant := e.id.TenantID
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).Return(access.Grant{}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	tenders := svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), writes, openCrypto{})
	gate := svclc.NewGate(tenders)
	keys := svcdoc.NewKeys(tx, gate, svclc.NewDates(store, postgres.NewOutbox()), pgdoc.NewStore(pool), e.profiles, openCrypto{}, pgevidence.NewLog())
	return svcseal.NewRisk(svcseal.RiskDeps{Tx: tx, Store: pgseal.NewStore(pool), Keys: keys, Tenders: barrier(gate), Profiles: e.profiles,
		Scorer: svcseal.BoundsScorer{}, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Writes: writes})
}

func TestRiskRecompute_TwoCallsWithUnchangedInputs_InsertExactlyOneVersion(t *testing.T) {
	e := newRiskEnv(t)
	e.key(t, 75.0, "30")
	b := &sealingRiskBarrier{arrived: make(chan struct{}, 2), release: make(chan struct{})}
	svc := sealingRiskOver(t, e, func(a portlc.TenderAccess) portlc.TenderAccess { b.TenderAccess = a; return b })
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()

	results := make([]svcseal.RiskResult, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			k := fmt.Sprintf("sealing-concurrent-%d-%s", i, e.tender)
			results[i], _, errs[i] = svc.RecomputeByUser(ctx, e.id, &write.Key{Value: k, Fingerprint: k}, e.tender)
		}()
	}
	for range 2 {
		select {
		case <-b.arrived:
		case <-time.After(30 * time.Second):
			cancel()
			wg.Wait()
			require.FailNow(t, "both recomputes did not reach the Tender lock")
		}
	}
	close(b.release)
	wg.Wait()

	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	inserted := 0
	for _, r := range results {
		if r.Recomputed {
			inserted++
		}
		assert.Equal(t, 1, r.Profile.VersionNo)
	}
	assert.Equal(t, 1, inserted, "the second caller under the Tender lock finds the first one's version with an equal signature (§7.4.21 step 5)")
	assert.Equal(t, results[0].Profile.ID, results[1].Profile.ID)
	assert.Equal(t, 1, riskVersions(t, e.tender))
	assert.Equal(t, 1, riskEntries(t, e.tender))
}

func TestAutomaticRiskRecomputeReturnsEveryStoreAndPeerFailure(t *testing.T) {
	const left = "a computation that cannot read its inputs is left to the risk reconciler (§7.4.20 step 3)"
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newRiskEnvWith(t, f)
		riskWithOutcomes(t, e)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			_, err := e.svc.RiskRecompute(e.ctx, e.id.TenantID, e.tender)
			return err
		}}
	}, map[string]string{"Profiles.Latest": left, "Keys.LatestKeyInformation": left}, nil)
}
