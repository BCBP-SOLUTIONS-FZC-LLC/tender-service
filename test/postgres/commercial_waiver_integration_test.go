//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

const waiverReasonText = "the second reviewer is on leave until the deadline"

// waiverSealed is a waiver reason as the test crypto stores it.
func waiverSealed(t *testing.T, reason string) string {
	t.Helper()
	plain, err := commercial.SealReason(reason)
	require.NoError(t, err)
	return "vault:v1:" + base64.StdEncoding.EncodeToString(plain)
}

type waiverRow struct {
	ID            uuid.UUID
	SwitchedOffBy uuid.UUID
	SwitchedOffAt time.Time
	SwitchedOnAt  *time.Time
	Protected     string
}

// waiverRows lists the tenant's waivers, oldest switch-off first, read with the admin role.
func waiverRows(t *testing.T, tenant uuid.UUID) []waiverRow {
	t.Helper()
	rows, err := admin(t).Query(context.Background(),
		`SELECT id, switched_off_by, switched_off_at, switched_on_at, protected FROM two_person_rule_waiver
		 WHERE tenant_id = $1 ORDER BY switched_off_at, id`, tenant)
	require.NoError(t, err)
	defer rows.Close()
	var out []waiverRow
	for rows.Next() {
		var r waiverRow
		require.NoError(t, rows.Scan(&r.ID, &r.SwitchedOffBy, &r.SwitchedOffAt, &r.SwitchedOnAt, &r.Protected))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

// waiverSettingsRow reads the rule and the open waiver the tenant's settings row names.
func waiverSettingsRow(t *testing.T, tenant uuid.UUID) (rule bool, waiver *uuid.UUID) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT two_person_rule, two_person_rule_waiver_id FROM tenant_settings WHERE tenant_id = $1`, tenant).Scan(&rule, &waiver))
	return rule, waiver
}

func waiverPatch(t *testing.T, body string) commercial.SettingsPatch {
	t.Helper()
	var p commercial.SettingsPatch
	require.NoError(t, json.Unmarshal([]byte(body), &p))
	return p
}

func TestTwoPersonRuleSwitchOffOpensAWaiverHoldingTheReason(t *testing.T) {
	e := newSettingsEnv(t)
	before := time.Now()

	got, err := e.svc.Update(e.ctx, e.tenantAdmin, 1, waiverPatch(t, `{"two_person_rule":false,"two_person_rule_off_reason":"`+waiverReasonText+`"}`))

	after := time.Now()
	require.NoError(t, err, "the first write of a tenant creates its row, then switches the rule off")
	waivers := waiverRows(t, e.tenant)
	require.Len(t, waivers, 1, "one waiver for the switch-off")
	w := waivers[0]
	assert.Equal(t, e.tenantAdmin.UserID, w.SwitchedOffBy, "the caller switched the rule off")
	assert.False(t, w.SwitchedOffAt.Before(before.Add(-time.Second)) || w.SwitchedOffAt.After(after.Add(time.Second)), "the time of the switch-off")
	assert.Nil(t, w.SwitchedOnAt, "the waiver is open")
	assert.NotContains(t, w.Protected, waiverReasonText, "the reason is not stored in clear (§3.10)")
	assert.True(t, strings.HasPrefix(w.Protected, "vault:v1:"), "the reason is stored as the key service's token")
	rule, open := waiverSettingsRow(t, e.tenant)
	assert.False(t, rule)
	require.NotNil(t, open)
	assert.Equal(t, w.ID, *open, "the settings row names the waiver it opened")
	require.NotNil(t, got.TwoPersonRuleOffReason)
	assert.Equal(t, waiverReasonText, *got.TwoPersonRuleOffReason, "the Tenant Admin's answer shows the reason")
}

// waiverKeyDown is a key service that seals but cannot open.
type waiverKeyDown struct{ openCrypto }

func (waiverKeyDown) Decrypt(context.Context, uuid.UUID, []port.Protected) ([][]byte, error) {
	return nil, errWaiverKeyDown
}

var errWaiverKeyDown = errors.New("key service down")

// waiverSettingsWithKeyDown is a settings service over the real store whose key service cannot open a reason.
func waiverSettingsWithKeyDown(t *testing.T) *svccomm.Settings {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	return svccomm.NewSettings(svccomm.SettingsDeps{Tx: postgres.NewTransactor(pool), Store: pgcomm.NewStore(pool),
		Evidence: pgevidence.NewLog(), Crypto: waiverKeyDown{}, Outbox: postgres.NewOutbox(), Roles: settingsRoles{&settingsEnv{}}})
}

func TestTwoPersonRuleSwitchOffIsStoredAndAnsweredWhileTheKeyServiceCannotOpenReasons(t *testing.T) {
	e := newSettingsEnv(t)
	svc := waiverSettingsWithKeyDown(t)

	got, err := svc.Update(e.ctx, e.tenantAdmin, 1, waiverPatch(t, `{"two_person_rule":false,"two_person_rule_off_reason":"`+waiverReasonText+`"}`))

	require.NoError(t, err)
	require.NotNil(t, got.TwoPersonRuleOffReason)
	assert.Equal(t, waiverReasonText, *got.TwoPersonRuleOffReason, "the answer carries the reason of the patch")
	assert.Len(t, waiverRows(t, e.tenant), 1, "the waiver is stored")
	rule, open := waiverSettingsRow(t, e.tenant)
	assert.False(t, rule)
	assert.NotNil(t, open)
}

func TestTwoPersonRuleUpdateOfAnotherSettingStoresNothingWhenTheOpenReasonCannotBeOpened(t *testing.T) {
	e := newSettingsEnv(t)
	_, err := e.svc.Update(e.ctx, e.tenantAdmin, 1, waiverPatch(t, `{"two_person_rule":false,"two_person_rule_off_reason":"`+waiverReasonText+`"}`))
	require.NoError(t, err)
	version := func() int64 {
		var v int64
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT record_version FROM tenant_settings WHERE tenant_id = $1`, e.tenant).Scan(&v))
		return v
	}
	before := version()
	svc := waiverSettingsWithKeyDown(t)

	_, err = svc.Update(e.ctx, e.tenantAdmin, before, waiverPatch(t, `{"handover_hold_days":9}`))

	require.ErrorIs(t, err, errWaiverKeyDown)
	assert.Equal(t, before, version(), "the failed answer rolled the write back")
	var days int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT handover_hold_days FROM tenant_settings WHERE tenant_id = $1`, e.tenant).Scan(&days))
	assert.NotEqual(t, 9, days)
	_, err = e.svc.Update(e.ctx, e.tenantAdmin, before, waiverPatch(t, `{"handover_hold_days":9}`))
	require.NoError(t, err, "the retry with the same version is not a conflict")
}

func TestTwoPersonRuleSwitchOffThatIsRefusedOpensNoWaiver(t *testing.T) {
	e := newSettingsEnv(t)
	_, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	cases := []struct {
		name    string
		version int64
		body    string
		want    string
	}{
		{name: "a stale version", version: 7, body: `{"two_person_rule":false,"two_person_rule_off_reason":"x"}`, want: "OPTIMISTIC_LOCK_CONFLICT"},
		{name: "no reason", version: 1, body: `{"two_person_rule":false}`, want: "SETTING_OUT_OF_RANGE"},
		{name: "a reason of 2001 characters", version: 1, body: `{"two_person_rule":false,"two_person_rule_off_reason":"` + strings.Repeat("a", 2001) + `"}`,
			want: "SETTING_OUT_OF_RANGE"},
		{name: "a stale version and no reason answers the range failure first", version: 7, body: `{"two_person_rule":false}`, want: "SETTING_OUT_OF_RANGE"},
	}
	for _, tc := range cases {
		_, err := e.svc.Update(e.ctx, e.tenantAdmin, tc.version, waiverPatch(t, tc.body))
		codeIs(t, tc.want, err, tc.name)
	}

	assert.Empty(t, waiverRows(t, e.tenant), "no refusal leaves a waiver behind")
	rule, open := waiverSettingsRow(t, e.tenant)
	assert.True(t, rule)
	assert.Nil(t, open)
}

func TestTwoPersonRuleAcceptsReasonsAtTheLimits(t *testing.T) {
	for name, reason := range map[string]string{"one character": "x", "2000 characters": strings.Repeat("a", 2000), "2000 multibyte characters": strings.Repeat("é", 2000)} {
		e := newSettingsEnv(t)

		got, err := e.svc.Update(e.ctx, e.tenantAdmin, 1, commercial.SettingsPatch{TwoPersonRule: new(false), TwoPersonRuleOffReason: &reason})

		require.NoError(t, err, name)
		require.NotNil(t, got.TwoPersonRuleOffReason, name)
		assert.Equal(t, reason, *got.TwoPersonRuleOffReason, name)
	}
}

func TestTwoPersonRuleReasonIsRefusedOutsideASwitchOff(t *testing.T) {
	e := newSettingsEnv(t)
	cases := []struct {
		name    string
		version int64
		body    string
	}{
		{name: "the rule set on while it is on", version: 1, body: `{"two_person_rule":true,"two_person_rule_off_reason":"x"}`},
		{name: "a reason with no rule setting", version: 1, body: `{"handover_hold_days":20,"two_person_rule_off_reason":"x"}`},
	}
	for _, tc := range cases {
		_, err := e.svc.Update(e.ctx, e.tenantAdmin, tc.version, waiverPatch(t, tc.body))
		codeIs(t, "SETTING_OUT_OF_RANGE", err, tc.name)
		assert.Equal(t, []string{"two_person_rule_off_reason"}, waiverFailingFields(t, err), tc.name+": the 422 names the reason as the failing setting")
	}

	_, err := e.svc.Update(e.ctx, e.tenantAdmin, 1, waiverPatch(t, `{"two_person_rule":false,"two_person_rule_off_reason":"first"}`))
	require.NoError(t, err)
	again := waiverPatch(t, `{"two_person_rule":false,"two_person_rule_off_reason":"a changed reason"}`)
	_, err = e.svc.Update(e.ctx, e.tenantAdmin, 2, again)
	codeIs(t, "SETTING_OUT_OF_RANGE", err, "the rule is already off, so the patch is no switch-off and a stated reason is not changed")

	waivers := waiverRows(t, e.tenant)
	require.Len(t, waivers, 1)
	got, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	require.NotNil(t, got.TwoPersonRuleOffReason)
	assert.Equal(t, "first", *got.TwoPersonRuleOffReason, "the stated reason is never changed afterwards")
	same, err := e.svc.Update(e.ctx, e.tenantAdmin, 2, waiverPatch(t, `{"two_person_rule":false}`))
	require.NoError(t, err, "a patch that sets the rule false while it is off and carries no reason changes nothing")
	assert.EqualValues(t, 2, same.RecordVersion)
}

func waiverFailingFields(t *testing.T, err error) []string {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	var out []string
	for _, f := range e.Fields {
		out = append(out, f.Field)
	}
	return out
}

func TestTwoPersonRuleSwitchOnClosesTheWaiverAndKeepsIt(t *testing.T) {
	e := newSettingsEnv(t)
	_, err := e.svc.Update(e.ctx, e.tenantAdmin, 1, waiverPatch(t, `{"two_person_rule":false,"two_person_rule_off_reason":"first period"}`))
	require.NoError(t, err)

	on, err := e.svc.Update(e.ctx, e.tenantAdmin, 2, waiverPatch(t, `{"two_person_rule":true}`))

	require.NoError(t, err)
	assert.True(t, on.TwoPersonRule)
	assert.Nil(t, on.TwoPersonRuleOffReason, "with the rule on no reason is shown")
	waivers := waiverRows(t, e.tenant)
	require.Len(t, waivers, 1, "the waiver is kept after the switch-on (§3.8 retention)")
	require.NotNil(t, waivers[0].SwitchedOnAt, "switching on sets switched_on_at")
	assert.False(t, waivers[0].SwitchedOnAt.Before(waivers[0].SwitchedOffAt), "never before the switch-off")
	rule, open := waiverSettingsRow(t, e.tenant)
	assert.True(t, rule)
	assert.Nil(t, open, "the settings row names no waiver while the rule is on")

	_, err = e.svc.Update(e.ctx, e.tenantAdmin, 3, waiverPatch(t, `{"two_person_rule":false,"two_person_rule_off_reason":"second period"}`))
	require.NoError(t, err)
	waivers = waiverRows(t, e.tenant)
	require.Len(t, waivers, 2, "each switch-off opens a waiver of its own")
	open2 := 0
	for _, w := range waivers {
		if w.SwitchedOnAt == nil {
			open2++
		}
	}
	assert.Equal(t, 1, open2, "one waiver is open")
	assert.Equal(t, waivers[0].Protected, waiverSealed(t, "first period"), "the first reason is still there")
}

func TestTenantSettingsReadShowsTheWaiverReasonToATenantAdminOnly(t *testing.T) {
	e := newSettingsEnv(t)
	_, err := e.svc.Update(e.ctx, e.tenantAdmin, 1, waiverPatch(t, `{"two_person_rule":false,"two_person_rule_off_reason":"`+waiverReasonText+`"}`))
	require.NoError(t, err)

	asAdmin, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	require.NotNil(t, asAdmin.TwoPersonRuleOffReason)
	assert.Equal(t, waiverReasonText, *asAdmin.TwoPersonRuleOffReason)
	asOwner, err := e.svc.Get(e.ctx, e.owner)
	require.NoError(t, err)
	require.NotNil(t, asOwner.TwoPersonRuleOffReason, "a Tenant Owner is a Tenant Admin")
	asTenderAdmin, err := e.svc.Get(e.ctx, e.tenderAdmin)
	require.NoError(t, err)
	assert.Nil(t, asTenderAdmin.TwoPersonRuleOffReason, "a Tender Admin does not receive the reason")
	asContracts, err := e.svc.Get(e.ctx, e.reviewer)
	require.NoError(t, err)
	assert.Nil(t, asContracts.TwoPersonRuleOffReason, "a Contracts member does not receive the reason")

	_, err = admin(t).Exec(context.Background(), `UPDATE two_person_rule_waiver SET protected = $2 WHERE tenant_id = $1`, e.tenant,
		"vault:v1:"+base64.StdEncoding.EncodeToString([]byte(`{"erased_at":"2026-12-10T10:00:00Z","erasure_request_id":"r1"}`)))
	require.NoError(t, err)
	erased, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.Nil(t, erased.TwoPersonRuleOffReason, "a tombstoned reason shows nothing")
}

func TestWaiverTablesHoldTheirInvariants(t *testing.T) {
	ctx := context.Background()
	tenant, user := uuid.New(), uuid.New()
	openWaiver := func(id uuid.UUID) error {
		_, err := admin(t).Exec(ctx, `INSERT INTO two_person_rule_waiver (id, tenant_id, switched_off_at, switched_off_by, protected)
			VALUES ($1, $2, now(), $3, 'p')`, id, tenant, user)
		return err
	}
	first := uuid.New()
	require.NoError(t, openWaiver(first))

	assert.ErrorContains(t, openWaiver(uuid.New()), `violates unique constraint "two_person_rule_waiver_open_idx"`, "a tenant has at most one open waiver")

	_, err := admin(t).Exec(ctx, `UPDATE two_person_rule_waiver SET switched_on_at = switched_off_at - interval '1 second' WHERE id = $1`, first)
	assert.ErrorContains(t, err, `violates check constraint "two_person_rule_waiver_check"`, "switched_on_at is never before switched_off_at")

	_, err = admin(t).Exec(ctx, `INSERT INTO tenant_settings (tenant_id, two_person_rule, two_person_rule_waiver_id) VALUES ($1, false, NULL)`, tenant)
	assert.ErrorContains(t, err, `violates check constraint "tenant_settings_`, "the rule off needs a waiver")
	_, err = admin(t).Exec(ctx, `INSERT INTO tenant_settings (tenant_id, two_person_rule, two_person_rule_waiver_id) VALUES ($1, true, $2)`, tenant, first)
	assert.ErrorContains(t, err, `violates check constraint "tenant_settings_`, "the rule on names no waiver")
	_, err = admin(t).Exec(ctx, `INSERT INTO tenant_settings (tenant_id, two_person_rule, two_person_rule_waiver_id) VALUES ($1, false, $2)`, tenant, first)
	require.NoError(t, err, "the rule off with its open waiver is accepted")
	_, err = admin(t).Exec(ctx, `DELETE FROM two_person_rule_waiver WHERE id = $1`, first)
	assert.ErrorContains(t, err, "violates RESTRICT setting of foreign key constraint", "a waiver the settings row names cannot be deleted")

	_, err = admin(t).Exec(ctx, `UPDATE tenant_settings SET two_person_rule = true, two_person_rule_waiver_id = NULL WHERE tenant_id = $1`, tenant)
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `UPDATE two_person_rule_waiver SET switched_on_at = now() WHERE id = $1`, first)
	require.NoError(t, err)
	require.NoError(t, openWaiver(uuid.New()), "a closed waiver leaves room for the next one")
}

// waiverSetRule puts the tenant's rule on or off in the database, opening a waiver with the reason when it is switched
// off, and answers the waiver it opened.
func waiverSetRule(t *testing.T, tenant, user uuid.UUID, on bool, reason string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	waiver := uuid.New()
	if on {
		_, err := admin(t).Exec(ctx, `UPDATE tenant_settings SET two_person_rule = true, two_person_rule_waiver_id = NULL WHERE tenant_id = $1`, tenant)
		require.NoError(t, err)
		_, err = admin(t).Exec(ctx, `UPDATE two_person_rule_waiver SET switched_on_at = now() WHERE tenant_id = $1 AND switched_on_at IS NULL`, tenant)
		require.NoError(t, err)
		return uuid.Nil
	}
	_, err := admin(t).Exec(ctx, `INSERT INTO two_person_rule_waiver (id, tenant_id, switched_off_at, switched_off_by, protected)
		VALUES ($1, $2, now(), $3, $4)`, waiver, tenant, user, waiverSealed(t, reason))
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `INSERT INTO tenant_settings (tenant_id, two_person_rule, two_person_rule_waiver_id) VALUES ($1, false, $2)
		ON CONFLICT (tenant_id) DO UPDATE SET two_person_rule = false, two_person_rule_waiver_id = EXCLUDED.two_person_rule_waiver_id`, tenant, waiver)
	require.NoError(t, err)
	return waiver
}

func TestReviewOutcomeNamesTheWaiverOpenWhenItWasMade(t *testing.T) {
	e := newReviewEnv(t)
	scope, method, scopeVersion, methodVersion := e.twoReviewed(t)
	waiver := waiverSetRule(t, e.id.TenantID, e.id.UserID, false, "first period")
	readsDeps := e.readsEnv.deps
	readsDeps.Crypto = openCrypto{}
	reads := svcauth.NewReads(readsDeps)
	outcomeWaiver := func(section uuid.UUID) *uuid.UUID {
		var w *uuid.UUID
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT two_person_rule_waiver_id FROM review_outcome WHERE section_id = $1`, section).Scan(&w))
		return w
	}

	made, replayed, err := e.record(t, e.svc, e.reviewer, "off-approve", scope, scopeVersion, authoring.TierReview, true)
	require.NoError(t, err)
	require.False(t, replayed)
	require.Len(t, made.Outcomes, 1)
	require.NotNil(t, made.Outcomes[0].TwoPersonRuleWaiverID)
	assert.Equal(t, waiver, *made.Outcomes[0].TwoPersonRuleWaiverID, "an outcome made with the rule off names the open waiver")
	assert.Equal(t, &waiver, outcomeWaiver(scope), "the row stores it")
	require.NotNil(t, made.Outcomes[0].TwoPersonRuleOffReason, "the review route's answer carries the reason")
	assert.Equal(t, "first period", *made.Outcomes[0].TwoPersonRuleOffReason)

	waiverSetRule(t, e.id.TenantID, e.id.UserID, true, "")
	second, _, err := e.record(t, e.svc, e.reviewer, "on-approve", method, methodVersion, authoring.TierReview, true)
	require.NoError(t, err)
	require.Len(t, second.Outcomes, 1)
	assert.Nil(t, second.Outcomes[0].TwoPersonRuleWaiverID, "an outcome made with the rule on names no waiver")
	assert.Nil(t, second.Outcomes[0].TwoPersonRuleOffReason, "and carries no reason")
	assert.Nil(t, outcomeWaiver(method))

	again, replayed, err := e.record(t, e.svc, e.reviewer, "off-approve", scope, scopeVersion, authoring.TierReview, true)
	require.NoError(t, err)
	require.True(t, replayed)
	require.Len(t, again.Outcomes, 1)
	require.NotNil(t, again.Outcomes[0].TwoPersonRuleOffReason, "a replay answers with the reason as the first request did")
	assert.Equal(t, "first period", *again.Outcomes[0].TwoPersonRuleOffReason)

	read := func(section uuid.UUID) []authoring.ReviewOutcome {
		got, err := reads.Section(e.ctx, e.id, e.tender, section)
		require.NoError(t, err)
		return got.Outcomes
	}
	scopeOutcomes, methodOutcomes := read(scope), read(method)
	require.Len(t, scopeOutcomes, 1)
	require.NotNil(t, scopeOutcomes[0].TwoPersonRuleOffReason, "the Section read keeps the reason of the outcome's own period after the rule is on again")
	assert.Equal(t, "first period", *scopeOutcomes[0].TwoPersonRuleOffReason)
	require.Len(t, methodOutcomes, 1)
	assert.Nil(t, methodOutcomes[0].TwoPersonRuleOffReason)

	_, err = admin(t).Exec(context.Background(), `UPDATE two_person_rule_waiver SET protected = $2 WHERE id = $1`, waiver,
		"vault:v1:"+base64.StdEncoding.EncodeToString([]byte(`{"erased_at":"2026-12-10T10:00:00Z","erasure_request_id":"r1"}`)))
	require.NoError(t, err)
	erased := read(scope)
	require.Len(t, erased, 1)
	assert.Nil(t, erased[0].TwoPersonRuleOffReason, "an outcome whose waiver reason an erasure replaced carries none")
	require.NotNil(t, erased[0].TwoPersonRuleWaiverID)
}
