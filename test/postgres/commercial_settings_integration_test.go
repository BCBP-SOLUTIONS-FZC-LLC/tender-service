//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type settingsEnv struct {
	svc    *svccomm.Settings
	tenant uuid.UUID
	ctx    context.Context
	// active is the department list Org and Membership answers; down makes the read fail.
	active map[uuid.UUID]string
	down   bool
	// roles are the codes the Catalog roles read answers, active and assignable unless retired names them.
	roles   []string
	retired []string
	// tenantAdmin, owner, tenderAdmin, approver, reviewer and nobody are the callers of the routes.
	tenantAdmin, owner, tenderAdmin, approver, reviewer, nobody identity.Identity
	deps                                                        svccomm.SettingsDeps
	// noContracts answers a tenant that has no Contracts department.
	noContracts bool
}

// settingsRoles answers the Catalog roles read from the env: an outage while down.
type settingsRoles struct{ e *settingsEnv }

func (r settingsRoles) Roles(context.Context, uuid.UUID) (map[string]port.TenantRole, error) {
	if r.e.down {
		return nil, errcode.New(errcode.DepartmentsUnavailable, "")
	}
	m := map[string]port.TenantRole{}
	for _, c := range r.e.roles {
		m[c] = port.TenantRole{ID: uuid.New(), Active: !slices.Contains(r.e.retired, c), Assignable: true}
	}
	return m, nil
}

func newSettingsEnv(t *testing.T) *settingsEnv {
	t.Helper()
	tenant := uuid.New()
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	var e *settingsEnv
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).DoAndReturn(func(context.Context, uuid.UUID) (access.SystemDepartments, error) {
		if e.noContracts {
			return access.SystemDepartments{TenderBD: commBDDept}, nil
		}
		return access.SystemDepartments{TenderBD: commBDDept, Contracts: commContractsDept}, nil
	}).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	log := pgevidence.NewLog()
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, mocks.NewMockGrants(ctrl), store), store, log, postgres.NewOutbox(), writes, openCrypto{})
	prof, err := profile.Parse([]byte(`{"version":"7","compliance":{"risk_rules":{"rule_version":"r1","factors":[
		{"key":"liability","field_keys":["liability_cap","indirect_loss"],"weight":2},{"key":"payment","field_keys":["payment_terms"],"weight":1}]}}}`))
	require.NoError(t, err)
	e = &settingsEnv{tenant: tenant, ctx: asTenant(tenant), active: map[uuid.UUID]string{},
		roles: []string{"director", "managing_director", "board", "board-member_1", "cfo"}}
	dirs := mocks.NewMockDepartmentDirectory(ctrl)
	dirs.EXPECT().Active(gomock.Any(), tenant).DoAndReturn(func(context.Context, uuid.UUID) (map[uuid.UUID]string, error) {
		if e.down {
			return nil, errcode.New(errcode.DepartmentsUnavailable, "")
		}
		return e.active, nil
	}).AnyTimes()
	e.deps = svccomm.SettingsDeps{Tx: tx, Store: pgcomm.NewStore(pool), Tenders: svclc.NewGate(tenders), Departments: dirs,
		Profiles: fixedProfile{prof}, Evidence: log, Crypto: openCrypto{}, Outbox: postgres.NewOutbox(), Roles: settingsRoles{e}}
	e.svc = svccomm.NewSettings(e.deps)
	person := func(roles []string, level identity.Level) identity.Identity {
		id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: roles}
		if level != identity.LevelNone {
			id.Departments = map[uuid.UUID]identity.Level{commContractsDept: level}
		}
		return id
	}
	e.tenantAdmin = person([]string{identity.RoleTenantAdmin}, identity.LevelNone)
	e.owner = person([]string{identity.RoleTenantOwner}, identity.LevelNone)
	e.tenderAdmin = person([]string{identity.RoleTenderAdmin}, identity.LevelNone)
	e.approver = person(nil, identity.LevelApprover)
	e.reviewer = person(nil, identity.LevelReviewer)
	e.nobody = person(nil, identity.LevelNone)
	return e
}

// changes lists the TenantSettingChanged payloads of the tenant chain, oldest first.
func (e *settingsEnv) changes(t *testing.T) []map[string]any {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'TenantSettingChanged' ORDER BY seq`, e.tenant)
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		require.NoError(t, rows.Scan(&raw))
		var p map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &p))
		out = append(out, p)
	}
	return out
}

func codeIs(t *testing.T, want string, err error, msg ...any) {
	t.Helper()
	require.Error(t, err, msg...)
	assert.Equal(t, want, codeName(t, err), msg...)
}

func TestTenantSettingsRead(t *testing.T) {
	e := newSettingsEnv(t)

	got, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.True(t, got.TwoPersonRule, "the two-person rule is on by default (§2.18.13 step 2)")
	assert.Equal(t, 14, got.HandoverHoldDays)
	assert.Equal(t, 30, got.DeletedDocumentRetentionDays)
	assert.Equal(t, 7, got.RecordRetentionYears)
	assert.Equal(t, 30, got.WonReviewDays)
	assert.Equal(t, []int{7, 3, 1}, got.DeadlineWarningDays)
	assert.Equal(t, defaultLimits(), got.ApprovalLimits, "a new tenant starts with the business's default limits (§7.6.14 step 1)")
	assert.Empty(t, got.ContractPositions)
	assert.EqualValues(t, 1, got.RecordVersion)
	assert.Empty(t, e.changes(t), "creating the row appends no entry (§7.6.14 step 1)")

	for name, id := range map[string]identity.Identity{"a Tender Admin": e.tenderAdmin, "a Contracts member": e.reviewer, "a Tenant Owner": e.owner} {
		again, err := e.svc.Get(e.ctx, id)
		require.NoError(t, err, name)
		assert.Equal(t, got.RecordVersion, again.RecordVersion, name)
	}
	var rows int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM tenant_settings WHERE tenant_id = $1`, e.tenant).Scan(&rows))
	assert.Equal(t, 1, rows, "one row for the tenant")

	_, err = e.svc.Get(e.ctx, e.nobody)
	codeIs(t, "ROLE_INSUFFICIENT", err, "a member outside the three roles")
	other := newSettingsEnv(t)
	theirs, err := other.svc.Get(other.ctx, other.tenantAdmin)
	require.NoError(t, err)
	assert.EqualValues(t, 1, theirs.RecordVersion, "another tenant has a row of its own")
}

func TestTenantSettingsUpdate(t *testing.T) {
	e := newSettingsEnv(t)
	patch := func(body string) commercial.SettingsPatch {
		var p commercial.SettingsPatch
		require.NoError(t, json.Unmarshal([]byte(body), &p))
		return p
	}

	got, err := e.svc.Update(e.ctx, e.tenantAdmin, 1, patch(`{"two_person_rule":false,"two_person_rule_off_reason":"the second reviewer is on leave","handover_hold_days":30,"deadline_warning_days":[30,14]}`))
	require.NoError(t, err, "the first write of a tenant creates its row (§7.6.14 step 1)")
	assert.False(t, got.TwoPersonRule)
	assert.Equal(t, 30, got.HandoverHoldDays)
	assert.Equal(t, []int{30, 14}, got.DeadlineWarningDays)
	assert.Equal(t, 30, got.DeletedDocumentRetentionDays, "a setting the patch leaves out stays")
	assert.EqualValues(t, 2, got.RecordVersion)
	entries := e.changes(t)
	require.Len(t, entries, 3, "one entry for each changed setting (§2.18.13 step 13)")
	var names []string
	for _, p := range entries {
		names = append(names, p["setting"].(string))
		assert.EqualValues(t, 2, p["record_version"], "the row's new version")
	}
	assert.Equal(t, []string{"two_person_rule", "handover_hold_days", "deadline_warning_days"}, names)
	assert.Equal(t, evidence.HashText("false"), entries[0]["value_sha256"], "the hash of the new value")
	assert.Equal(t, evidence.HashText("30"), entries[1]["value_sha256"])
	assert.Equal(t, evidence.HashText("[30,14]"), entries[2]["value_sha256"])

	same, err := e.svc.Update(e.ctx, e.tenantAdmin, 2, patch(`{"handover_hold_days":30,"two_person_rule":false}`))
	require.NoError(t, err)
	assert.EqualValues(t, 2, same.RecordVersion, "a patch that gives every setting its stored value changes nothing")
	assert.Len(t, e.changes(t), 3)
	empty, err := e.svc.Update(e.ctx, e.owner, 2, patch(`{}`))
	require.NoError(t, err, "a Tenant Owner changes settings too")
	assert.EqualValues(t, 2, empty.RecordVersion)

	_, err = e.svc.Update(e.ctx, e.tenantAdmin, 1, patch(`{"won_review_days":60}`))
	codeIs(t, "OPTIMISTIC_LOCK_CONFLICT", err, "a stale version: the second editor retries (§7.6.14 step 3)")
	_, err = e.svc.Update(e.ctx, e.tenantAdmin, 3, patch(`{}`))
	codeIs(t, "OPTIMISTIC_LOCK_CONFLICT", err, "a version ahead of the row")
	for name, body := range map[string]string{
		"hold days of 0": `{"handover_hold_days":0}`, "retention years of 51": `{"record_retention_years":51}`,
		"seven offsets": `{"deadline_warning_days":[1,2,3,4,5,6,7]}`, "a repeated offset": `{"deadline_warning_days":[3,3]}`,
	} {
		_, err = e.svc.Update(e.ctx, e.tenantAdmin, 2, patch(body))
		codeIs(t, "SETTING_OUT_OF_RANGE", err, name)
	}
	for name, id := range map[string]identity.Identity{"a Tender Admin": e.tenderAdmin, "a Contracts approver": e.approver, "no role": e.nobody} {
		_, err = e.svc.Update(e.ctx, id, 2, patch(`{"won_review_days":60}`))
		codeIs(t, "ROLE_INSUFFICIENT", err, name+" changes no setting (§7.6.14 step 2)")
	}
	assert.Len(t, e.changes(t), 3, "a refusal appends nothing")

	retained, err := e.svc.Update(e.ctx, e.tenantAdmin, 2, patch(`{"record_retention_years":50,"deleted_document_retention_days":3650,"won_review_days":3650}`))
	require.NoError(t, err)
	assert.EqualValues(t, 3, retained.RecordVersion)
	assert.Len(t, e.changes(t), 6)
}

func TestTenantSettingsSingleSeniorApprover(t *testing.T) {
	e := newSettingsEnv(t)
	set := func(version int64, on bool) (commercial.Settings, error) {
		return e.svc.Update(e.ctx, e.tenantAdmin, version, commercial.SettingsPatch{SingleSeniorApprover: &on})
	}
	got, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.False(t, got.SingleSeniorApprover, "one person fills one slot until the Tenant Admin says otherwise (§3.8)")

	got, err = set(1, true)
	require.NoError(t, err)
	assert.True(t, got.SingleSeniorApprover)
	stored, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.True(t, stored.SingleSeniorApprover, "the setting is stored")
	assert.EqualValues(t, 2, stored.RecordVersion)

	same, err := set(2, true)
	require.NoError(t, err)
	assert.EqualValues(t, 2, same.RecordVersion, "the stored value again changes nothing")
	back, err := set(2, false)
	require.NoError(t, err)
	assert.False(t, back.SingleSeniorApprover)

	entries := e.changes(t)
	require.Len(t, entries, 2, "one entry for each change")
	assert.Equal(t, "single_senior_approver", entries[0]["setting"])
	assert.Equal(t, evidence.HashText("true"), entries[0]["value_sha256"])
	assert.Equal(t, evidence.HashText("false"), entries[1]["value_sha256"])
}

func settingsCategories(entries ...[3]any) commercial.SettingsPatch {
	list := make([]commercial.BidCostCategoryEntry, 0, len(entries))
	for _, e := range entries {
		key, label, active := e[0].(string), e[1].(string), e[2].(bool)
		list = append(list, commercial.BidCostCategoryEntry{Key: &key, Label: &label, Active: &active})
	}
	return commercial.SettingsPatch{BidCostCategories: &list}
}

func TestTenantSettingsBidCostCategories(t *testing.T) {
	e := newSettingsEnv(t)
	set := func(version int64, p commercial.SettingsPatch) (commercial.Settings, error) {
		return e.svc.Update(e.ctx, e.tenantAdmin, version, p)
	}
	got, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.Empty(t, got.BidCostCategories, "a tenant starts with none of its own")

	got, err = set(1, settingsCategories([3]any{"legal", " Legal ", true}, [3]any{"audit_fees", "Audit fees", true}))
	require.NoError(t, err)
	assert.Equal(t, []commercial.BidCostCategory{{Key: "legal", Label: "Legal", Active: true}, {Key: "audit_fees", Label: "Audit fees", Active: true}}, got.BidCostCategories,
		"the list keeps its order and the labels are trimmed")
	assert.EqualValues(t, 2, got.RecordVersion)

	same, err := set(2, settingsCategories([3]any{"legal", "Legal", true}, [3]any{"audit_fees", "Audit fees", true}))
	require.NoError(t, err)
	assert.EqualValues(t, 2, same.RecordVersion, "an equal list changes nothing")
	kept, err := set(2, commercial.SettingsPatch{})
	require.NoError(t, err)
	assert.Equal(t, got.BidCostCategories, kept.BidCostCategories, "an omitted list keeps the stored one")
	assert.EqualValues(t, 2, kept.RecordVersion)

	_, err = set(2, settingsCategories([3]any{"legal", "Legal", true}))
	codeIs(t, "SETTING_OUT_OF_RANGE", err, "a stored key may not be left out")
	_, err = set(2, settingsCategories([3]any{"legal", "Legal", true}, [3]any{"audit_fees", "legal", true}))
	codeIs(t, "SETTING_OUT_OF_RANGE", err, "a label may not repeat")
	_, err = set(2, settingsCategories([3]any{"legal", "Legal", true}, [3]any{"audit_fees", "Audit fees", true}, [3]any{"bonds", "Bonds", true}))
	codeIs(t, "SETTING_OUT_OF_RANGE", err, "a standard key is refused")
	after, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.Equal(t, got.BidCostCategories, after.BidCostCategories, "the refusals changed nothing")

	renamed, err := set(2, settingsCategories([3]any{"legal", "Law", false}, [3]any{"audit_fees", "Audit fees", true}))
	require.NoError(t, err)
	assert.False(t, renamed.BidCostCategories[0].Active, "a category is retired with active false")
	assert.Equal(t, "Law", renamed.BidCostCategories[0].Label)

	entries := e.changes(t)
	require.Len(t, entries, 2, "one entry for each change, none for the refusals or the equal list")
	assert.Equal(t, "bid_cost_categories", entries[0]["setting"])
	assert.EqualValues(t, 2, entries[0]["record_version"])
	assert.Equal(t, evidence.HashText(`[{"active":true,"key":"legal","label":"Legal"},{"active":true,"key":"audit_fees","label":"Audit fees"}]`), entries[0]["value_sha256"])
	assert.EqualValues(t, 3, entries[1]["record_version"])

	other := newSettingsEnv(t)
	theirs, err := other.svc.Get(other.ctx, other.tenantAdmin)
	require.NoError(t, err)
	assert.Empty(t, theirs.BidCostCategories, "another tenant's list is its own")
}

func TestTenantSettingsReturnablesHardStop(t *testing.T) {
	e := newSettingsEnv(t)
	set := func(version int64, on bool) (commercial.Settings, error) {
		return e.svc.Update(e.ctx, e.tenantAdmin, version, commercial.SettingsPatch{ReturnablesHardStop: &on})
	}
	got, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.False(t, got.ReturnablesHardStop, "an outstanding returnable refuses nothing until the Tenant Admin says otherwise (§3.8)")

	got, err = set(1, true)
	require.NoError(t, err)
	assert.True(t, got.ReturnablesHardStop)
	stored, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.True(t, stored.ReturnablesHardStop, "the setting is stored")
	assert.EqualValues(t, 2, stored.RecordVersion)

	same, err := set(2, true)
	require.NoError(t, err)
	assert.EqualValues(t, 2, same.RecordVersion, "the stored value again changes nothing")
	back, err := set(2, false)
	require.NoError(t, err)
	assert.False(t, back.ReturnablesHardStop)

	entries := e.changes(t)
	require.Len(t, entries, 2, "one entry for each change")
	assert.Equal(t, "returnables_hard_stop", entries[0]["setting"])
	assert.Equal(t, evidence.HashText("true"), entries[0]["value_sha256"])
	assert.Equal(t, evidence.HashText("false"), entries[1]["value_sha256"])
}

func TestTenantSettingsBaseCurrency(t *testing.T) {
	e := newSettingsEnv(t)
	got, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.Nil(t, got.BaseCurrency, "no base currency until the Tenant Admin sets one (§3.8)")

	aed, lower := "AED", "aed"
	got, err = e.svc.Update(e.ctx, e.tenantAdmin, 1, commercial.SettingsPatch{BaseCurrency: &aed})
	require.NoError(t, err)
	require.NotNil(t, got.BaseCurrency)
	assert.Equal(t, "AED", *got.BaseCurrency)
	stored, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	require.NotNil(t, stored.BaseCurrency)
	assert.Equal(t, "AED", *stored.BaseCurrency)
	entries := e.changes(t)
	require.Len(t, entries, 1)
	assert.Equal(t, "base_currency", entries[0]["setting"])
	assert.Equal(t, evidence.HashText(`"AED"`), entries[0]["value_sha256"])

	_, err = e.svc.Update(e.ctx, e.tenantAdmin, 2, commercial.SettingsPatch{BaseCurrency: &lower})
	codeIs(t, "SETTING_OUT_OF_RANGE", err, "a code that is not three upper-case letters (§5.2.6.7.2)")
}

func TestExchangeRatesChangesEnqueueTheRatesEventWithTheChange(t *testing.T) {
	e := newSettingsEnv(t)
	key := e.tenantAdmin.TenantID.String()
	rates := func() []string { return outboxOf(t, key, commercial.EventExchangeRatesChanged) }
	usd := []commercial.ExchangeRate{{Currency: "USD", Rate: "3.6725", AsOf: "2026-12-01", Source: "Finance"}}

	_, err := e.svc.Update(e.ctx, e.tenantAdmin, 1, commercial.SettingsPatch{BaseCurrency: new("AED")})
	require.NoError(t, err)
	assert.Len(t, rates(), 1, "setting the base currency enqueues one event, ordered by the tenant (§7.6.14 step 20)")
	_, err = e.svc.PutRates(e.ctx, e.tenantAdmin, 2, usd)
	require.NoError(t, err)
	assert.Len(t, rates(), 2, "a rates replacement enqueues one")
	_, err = e.svc.PutRates(e.ctx, e.tenantAdmin, 3, usd)
	require.NoError(t, err)
	_, err = e.svc.Update(e.ctx, e.tenantAdmin, 3, commercial.SettingsPatch{WonReviewDays: new(40)})
	require.NoError(t, err)
	assert.Len(t, rates(), 2, "an unchanged list and another setting enqueue none")

	var payload map[string]any
	require.NoError(t, admin(t).QueryRow(e.ctx, `SELECT payload FROM outbox_events WHERE ordering_key = $1 AND event_type = $2
		ORDER BY ordering_seq DESC LIMIT 1`, key, commercial.EventExchangeRatesChanged).Scan(&payload))
	data, _ := payload["data"].(map[string]any)
	if data == nil {
		data = payload
	}
	assert.Equal(t, "AED", data["base_currency"])
	assert.EqualValues(t, 3, data["settings_version"], "the version after the rates replacement")
	assert.Equal(t, []any{map[string]any{"currency": "USD", "rate": "3.6725", "as_of": "2026-12-01"}}, data["rates"])
}

func TestExchangeRatesReplacement(t *testing.T) {
	e := newSettingsEnv(t)
	list := []commercial.ExchangeRate{
		{Currency: "INR", Rate: "0.0441", AsOf: "2026-12-01", Source: "Finance, monthly table"},
		{Currency: "USD", Rate: "3.6725", AsOf: "2026-12-01", Source: "Finance, monthly table"},
	}
	_, err := e.svc.PutRates(e.ctx, e.tenantAdmin, 1, list)
	codeIs(t, "EXCHANGE_RATE_INVALID", err, "no base currency to convert into (§7.6.14 step 19)")
	_, err = e.svc.Update(e.ctx, e.tenantAdmin, 1, commercial.SettingsPatch{BaseCurrency: new("AED")})
	require.NoError(t, err)

	got, err := e.svc.PutRates(e.ctx, e.tenantAdmin, 2, list)
	require.NoError(t, err)
	assert.Equal(t, list, got.ExchangeRates)
	read, err := e.svc.Rates(e.ctx, e.tenderAdmin)
	require.NoError(t, err, "a Tender Admin reads the rates")
	assert.Equal(t, list, read.ExchangeRates)
	same, err := e.svc.PutRates(e.ctx, e.owner, 3, list)
	require.NoError(t, err)
	assert.EqualValues(t, 3, same.RecordVersion, "a list equal to the stored one changes nothing")
	for name, id := range map[string]identity.Identity{"a Tender Admin": e.tenderAdmin, "a Contracts approver": e.approver} {
		_, err = e.svc.PutRates(e.ctx, id, 3, nil)
		codeIs(t, "ROLE_INSUFFICIENT", err, name+" sets no rate")
	}
	_, err = e.svc.Rates(e.ctx, e.reviewer)
	codeIs(t, "ROLE_INSUFFICIENT", err, "a Contracts member reads no rate")
	_, err = e.svc.PutRates(e.ctx, e.tenantAdmin, 2, nil)
	codeIs(t, "OPTIMISTIC_LOCK_CONFLICT", err, "a stale version")

	kept, err := e.svc.Update(e.ctx, e.tenantAdmin, 3, commercial.SettingsPatch{BaseCurrency: new("AED"), WonReviewDays: new(45)})
	require.NoError(t, err)
	assert.Equal(t, list, kept.ExchangeRates, "the same base currency keeps the rates")
	emptied, err := e.svc.Update(e.ctx, e.tenantAdmin, 4, commercial.SettingsPatch{BaseCurrency: new("SAR")})
	require.NoError(t, err)
	assert.Empty(t, emptied.ExchangeRates, "rates into the old base currency are gone")
	var changed []any
	for _, c := range e.changes(t) {
		changed = append(changed, c["setting"])
	}
	assert.ElementsMatch(t, []any{"base_currency", "exchange_rates", "won_review_days", "base_currency", "exchange_rates"}, changed)

	again, err := e.svc.PutRates(e.ctx, e.tenantAdmin, emptied.RecordVersion, list)
	require.NoError(t, err)
	removed, err := e.svc.PutRates(e.ctx, e.tenantAdmin, again.RecordVersion, []commercial.ExchangeRate{})
	require.NoError(t, err)
	assert.Empty(t, removed.ExchangeRates, "an empty list removes the stored rates")
	read, err = e.svc.Rates(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.Empty(t, read.ExchangeRates)
}

func TestSettingsWritesRollBackWithAFailedEntryOrEvent(t *testing.T) {
	rates := []commercial.ExchangeRate{{Currency: "USD", Rate: "3.6725", AsOf: "2026-12-01", Source: "Finance"}}
	stored := func(t *testing.T, e *settingsEnv) string {
		t.Helper()
		var row string
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT to_jsonb(s)::text FROM tenant_settings s WHERE tenant_id = $1`, e.tenant).Scan(&row))
		return row
	}
	writes := map[string]func(svc *svccomm.Settings, e *settingsEnv) error{
		"settings": func(svc *svccomm.Settings, e *settingsEnv) error {
			_, err := svc.Update(e.ctx, e.tenantAdmin, 2, commercial.SettingsPatch{WonReviewDays: new(45)})
			return err
		},
		"approval limits": func(svc *svccomm.Settings, e *settingsEnv) error {
			_, err := svc.PutLimits(e.ctx, e.tenantAdmin, 2, []commercial.ApprovalLimit{{DecisionKind: "bid", MinValue: new("1"), ApproverRole: new("board")}})
			return err
		},
		"company positions": func(svc *svccomm.Settings, e *settingsEnv) error {
			_, err := svc.PutPositions(e.ctx, e.approver, 2, []commercial.ContractPosition{{FieldKey: "liability_cap", Direction: commercial.DirectionAtMost, AcceptedBound: 1}})
			return err
		},
		"exchange rates": func(svc *svccomm.Settings, e *settingsEnv) error {
			_, err := svc.PutRates(e.ctx, e.tenantAdmin, 2, rates)
			return err
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			e := newSettingsEnv(t)
			_, err := e.svc.Update(e.ctx, e.tenantAdmin, 1, commercial.SettingsPatch{BaseCurrency: new("AED")})
			require.NoError(t, err)
			before, entries := stored(t, e), len(e.changes(t))
			noEntry := e.deps
			noEntry.Evidence = lifecycleFailingEvidence{}

			require.ErrorContains(t, write(svccomm.NewSettings(noEntry), e), "evidence log unavailable")
			assert.Equal(t, before, stored(t, e))
			if name == "exchange rates" {
				noEvent := e.deps
				noEvent.Outbox = prvFailingOutbox{}
				require.ErrorIs(t, write(svccomm.NewSettings(noEvent), e), errInjected)
				assert.Equal(t, before, stored(t, e))
			}
			assert.Len(t, e.changes(t), entries, "no entry is left behind")
		})
	}
}

func TestExchangeRatesStayInTheirTenant(t *testing.T) {
	a, b := newSettingsEnv(t), newSettingsEnv(t)
	ratesOf := func(rate string) []commercial.ExchangeRate {
		return []commercial.ExchangeRate{{Currency: "USD", Rate: rate, AsOf: "2026-12-01", Source: "Finance"}}
	}
	for _, e := range []*settingsEnv{a, b} {
		_, err := e.svc.Update(e.ctx, e.tenantAdmin, 1, commercial.SettingsPatch{BaseCurrency: new("AED")})
		require.NoError(t, err)
	}
	_, err := a.svc.PutRates(a.ctx, a.tenantAdmin, 2, ratesOf("3.6725"))
	require.NoError(t, err)

	other, err := b.svc.Rates(b.ctx, b.tenantAdmin)
	require.NoError(t, err)
	assert.Empty(t, other.ExchangeRates, "another tenant's rates are not read")
	_, err = b.svc.PutRates(b.ctx, b.tenantAdmin, 2, ratesOf("3.7000"))
	require.NoError(t, err)
	own, err := a.svc.Rates(a.ctx, a.tenantAdmin)
	require.NoError(t, err)
	assert.Equal(t, ratesOf("3.6725"), own.ExchangeRates, "another tenant's write changes nothing here")
}

func TestExchangeRatesReplacementAnswersStoredRatesThatDoNotDecode(t *testing.T) {
	e := newSettingsEnv(t)
	_, err := e.svc.Update(e.ctx, e.tenantAdmin, 1, commercial.SettingsPatch{BaseCurrency: new("AED")})
	require.NoError(t, err)
	var version int64
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`UPDATE tenant_settings SET exchange_rates = '{"USD": 3}' WHERE tenant_id = $1 RETURNING record_version`, e.tenant).Scan(&version))

	_, err = e.svc.PutRates(e.ctx, e.tenantAdmin, version, nil)

	var decode *json.UnmarshalTypeError
	require.ErrorAs(t, err, &decode)
	_, coded := errcode.As(err)
	assert.False(t, coded, "the caller reads a plain internal error")
}

func TestTenantSettingsUpdate_TwoWritesAtTheSameVersionAnswerOneConflict(t *testing.T) {
	e := newSettingsEnv(t)
	_, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	days := []int{60, 61}
	got := make([]commercial.Settings, len(days))
	errs := make([]error, len(days))

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, d := range days {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got[i], errs[i] = e.svc.Update(e.ctx, e.tenantAdmin, 1, commercial.SettingsPatch{WonReviewDays: &d})
		}()
	}
	close(start)
	wg.Wait()

	winner, loser := 0, 1
	if errs[0] != nil {
		winner, loser = 1, 0
	}
	require.NoError(t, errs[winner], "one write wins")
	codeIs(t, "OPTIMISTIC_LOCK_CONFLICT", errs[loser], "the other is refused (§7.6.14 step 3)")
	assert.EqualValues(t, 2, got[winner].RecordVersion)
	assert.Equal(t, days[winner], got[winner].WonReviewDays)
	stored, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.EqualValues(t, 2, stored.RecordVersion, "the version moved once")
	assert.Equal(t, days[winner], stored.WonReviewDays, "the refused write left no trace")
	assert.Len(t, e.changes(t), 1, "one entry, for the write that won")
}

func TestApprovalLimitsRead(t *testing.T) {
	e := newSettingsEnv(t)
	got, _, err := e.svc.Limits(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.Equal(t, defaultLimits(), got.ApprovalLimits, "the default limits (§2.18.9 item 15)")
	assert.EqualValues(t, 1, got.RecordVersion)
	var rows int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM tenant_settings WHERE tenant_id = $1`, e.tenant).Scan(&rows))
	assert.Equal(t, 1, rows, "the first read creates the tenant's row")
	_, _, err = e.svc.Limits(e.ctx, e.tenderAdmin)
	require.NoError(t, err, "a Tender Admin reads the limits")
	_, _, err = e.svc.Limits(e.ctx, e.owner)
	require.NoError(t, err)

	_, err = e.svc.PutLimits(e.ctx, e.tenantAdmin, 1, []commercial.ApprovalLimit{{DecisionKind: "bid", MinValue: new("5000000"), ApproverRole: new("board")}})
	require.NoError(t, err)
	got, _, err = e.svc.Limits(e.ctx, e.tenderAdmin)
	require.NoError(t, err)
	require.Len(t, got.ApprovalLimits, 1)
	assert.Equal(t, "board", *got.ApprovalLimits[0].ApproverRole)
	assert.EqualValues(t, 2, got.RecordVersion)

	for name, id := range map[string]identity.Identity{"a Contracts approver": e.approver, "no role": e.nobody} {
		_, _, err = e.svc.Limits(e.ctx, id)
		codeIs(t, "ROLE_INSUFFICIENT", err, name)
	}
}

func TestApprovalLimitsReadWarnsOfARoleRetiredAfterTheSave(t *testing.T) {
	e := newSettingsEnv(t)
	list := []commercial.ApprovalLimit{{DecisionKind: "bid", MinValue: new("1"), ApproverRole: new("cfo")}}
	_, err := e.svc.PutLimits(e.ctx, e.tenantAdmin, 1, list)
	require.NoError(t, err)
	e.retired = []string{"cfo"}

	got, check, err := e.svc.Limits(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.Equal(t, list, got.ApprovalLimits, "the limit stays in force until it is replaced (§7.6.14 step 8a)")
	assert.EqualValues(t, 2, got.RecordVersion)
	assert.True(t, check.Checked)
	assert.Equal(t, []commercial.RoleWarning{{ApproverRole: "cfo", Reason: commercial.RoleRetired}}, check.Warnings)
	_, err = e.svc.PutLimits(e.ctx, e.tenantAdmin, 2, list)
	codeIs(t, "APPROVAL_LIMIT_INVALID", err, "the next replacement refuses the retired role (§7.6.14 step 8)")
	assert.Len(t, e.changes(t), 1, "a warning is no part of the setting's value")

	e.down = true
	_, check, err = e.svc.Limits(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.False(t, check.Checked)
	assert.Empty(t, check.Warnings)
}

func TestApprovalLimitsReplacement_TwoWritesAtTheSameVersionAnswerOneConflict(t *testing.T) {
	e := newSettingsEnv(t)
	_, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	lists := [][]commercial.ApprovalLimit{
		{{DecisionKind: "bid", MinValue: new("100"), ApproverRole: new("cfo")}},
		{{DecisionKind: "price", MinValue: new("200"), ApproverRole: new("board")}},
	}
	got := make([]commercial.Settings, len(lists))
	errs := make([]error, len(lists))

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, l := range lists {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got[i], errs[i] = e.svc.PutLimits(e.ctx, e.tenantAdmin, 1, l)
		}()
	}
	close(start)
	wg.Wait()

	winner, loser := 0, 1
	if errs[0] != nil {
		winner, loser = 1, 0
	}
	require.NoError(t, errs[winner], "one write wins")
	codeIs(t, "OPTIMISTIC_LOCK_CONFLICT", errs[loser], "the other is refused (§7.6.14 step 3)")
	assert.EqualValues(t, 2, got[winner].RecordVersion)
	stored, _, err := e.svc.Limits(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.EqualValues(t, 2, stored.RecordVersion, "the version moved once")
	assert.Equal(t, lists[winner], stored.ApprovalLimits, "the refused list left no trace")
	assert.Len(t, e.changes(t), 1, "one entry, for the write that won")
}

func TestApprovalLimitsReplacement(t *testing.T) {
	e := newSettingsEnv(t)
	dept := uuid.New()
	e.active[dept] = "Finance"
	list := []commercial.ApprovalLimit{
		{DecisionKind: "bid", MinValue: new("5000000.50"), ApproverRole: new("board-member_1")},
		{DecisionKind: "price", MinRiskScore: new(70.0), ApproverDepartmentID: &dept, ApproverRoleLevel: new("approver")},
		{DecisionKind: "contract_acceptance", MinValue: new("0"), MinRiskScore: new(0.0), ApproverRole: new("cfo")},
	}

	got, err := e.svc.PutLimits(e.ctx, e.tenantAdmin, 1, list)
	require.NoError(t, err)
	assert.Equal(t, list, got.ApprovalLimits)
	assert.EqualValues(t, 2, got.RecordVersion)
	entries := e.changes(t)
	require.Len(t, entries, 1)
	assert.Equal(t, "approval_limits", entries[0]["setting"])
	assert.EqualValues(t, 2, entries[0]["record_version"])
	assert.Len(t, entries[0]["value_sha256"], 64)
	var actorKind string
	var actor uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT actor_kind::text, actor_subject_id FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'TenantSettingChanged'`, e.tenant).Scan(&actorKind, &actor))
	assert.Equal(t, "person", actorKind)
	assert.Equal(t, e.tenantAdmin.UserID, actor)
	var stored string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT approval_limits->1->>'approver_department_id' FROM tenant_settings WHERE tenant_id = $1`, e.tenant).Scan(&stored))
	assert.Equal(t, dept.String(), stored, "the Sealing module reads the stored shape")

	same, err := e.svc.PutLimits(e.ctx, e.tenantAdmin, 2, list)
	require.NoError(t, err)
	assert.EqualValues(t, 2, same.RecordVersion, "a list equal to the stored one changes nothing")
	assert.Len(t, e.changes(t), 1, "and appends nothing (§7.6.14 step 12)")

	removed, err := e.svc.PutLimits(e.ctx, e.owner, 2, list[:1])
	require.NoError(t, err, "a limit the new list no longer holds is removed")
	assert.Len(t, removed.ApprovalLimits, 1)
	cleared, err := e.svc.PutLimits(e.ctx, e.tenantAdmin, 3, nil)
	require.NoError(t, err)
	assert.Empty(t, cleared.ApprovalLimits)
	assert.Len(t, e.changes(t), 3)
	var raw string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT approval_limits::text FROM tenant_settings WHERE tenant_id = $1`, e.tenant).Scan(&raw))
	assert.Equal(t, "[]", raw, "no limits are stored as an empty list, not null")

	_, err = e.svc.PutLimits(e.ctx, e.tenantAdmin, 3, list)
	codeIs(t, "OPTIMISTIC_LOCK_CONFLICT", err, "a stale version")
	for name, id := range map[string]identity.Identity{"a Tender Admin": e.tenderAdmin, "a Contracts approver": e.approver} {
		_, err = e.svc.PutLimits(e.ctx, id, 4, list)
		codeIs(t, "ROLE_INSUFFICIENT", err, name+" sets no limit")
	}
	unknown := uuid.New()
	tooMany := make([]commercial.ApprovalLimit, 101)
	for i := range tooMany {
		tooMany[i] = list[0]
	}
	for name, bad := range map[string][]commercial.ApprovalLimit{
		"an unknown kind":               {{DecisionKind: "reject", MinValue: new("1"), ApproverRole: new("cfo")}},
		"no minimum":                    {{DecisionKind: "bid", ApproverRole: new("cfo")}},
		"a negative value":              {{DecisionKind: "bid", MinValue: new("-1"), ApproverRole: new("cfo")}},
		"a score over 100":              {{DecisionKind: "bid", MinRiskScore: new(101.0), ApproverRole: new("cfo")}},
		"two approvers":                 {{DecisionKind: "bid", MinValue: new("1"), ApproverRole: new("cfo"), ApproverDepartmentID: &dept, ApproverRoleLevel: new("approver")}},
		"a role with a capital":         {{DecisionKind: "bid", MinValue: new("1"), ApproverRole: new("CFO")}},
		"a role of 65 characters":       {{DecisionKind: "bid", MinValue: new("1"), ApproverRole: new(strings.Repeat("r", 65))}},
		"a department the tenant lacks": {{DecisionKind: "bid", MinValue: new("1"), ApproverDepartmentID: &unknown, ApproverRoleLevel: new("approver")}},
		"a hundred and one limits":      tooMany,
	} {
		_, err = e.svc.PutLimits(e.ctx, e.tenantAdmin, 4, bad)
		codeIs(t, "APPROVAL_LIMIT_INVALID", err, name)
	}
	assert.Len(t, e.changes(t), 3, "a refusal changes nothing")

	e.down = true
	_, err = e.svc.PutLimits(e.ctx, e.tenantAdmin, 4, list)
	codeIs(t, "DEPARTMENTS_UNAVAILABLE", err, "an Org and Membership failure answers the standard 503")
	e.down = false
	_, err = e.svc.PutLimits(e.ctx, e.tenantAdmin, 4, list[:1])
	require.NoError(t, err, "a list that names no department reads no directory")
}

func TestContractPositionsRead(t *testing.T) {
	e := newSettingsEnv(t)
	got, err := e.svc.Positions(e.ctx, e.reviewer)
	require.NoError(t, err, "a Contracts member reads the positions")
	assert.Empty(t, got.ContractPositions)
	assert.EqualValues(t, 1, got.RecordVersion)
	for name, id := range map[string]identity.Identity{"a Tender Admin": e.tenderAdmin, "a Tenant Admin": e.tenantAdmin, "an approver": e.approver} {
		_, err = e.svc.Positions(e.ctx, id)
		require.NoError(t, err, name)
	}
	_, err = e.svc.PutPositions(e.ctx, e.approver, 1, []commercial.ContractPosition{{FieldKey: "liability_cap", Direction: "at_most", AcceptedBound: 100,
		FallbackBound: new(150.0), Unit: new("percent")}})
	require.NoError(t, err)
	got, err = e.svc.Positions(e.ctx, e.reviewer)
	require.NoError(t, err)
	require.Len(t, got.ContractPositions, 1)
	assert.Equal(t, "liability_cap", got.ContractPositions[0].FieldKey)
	assert.Equal(t, 150.0, *got.ContractPositions[0].FallbackBound)
	_, err = e.svc.Positions(e.ctx, e.nobody)
	codeIs(t, "ROLE_INSUFFICIENT", err)
}

func TestContractPositionsReplacement(t *testing.T) {
	e := newSettingsEnv(t)
	list := []commercial.ContractPosition{
		{FieldKey: "liability_cap", Direction: commercial.DirectionAtMost, AcceptedBound: 100, FallbackBound: new(150.0), Unit: new("percent of the contract value")},
		{FieldKey: "payment_terms", Direction: commercial.DirectionAtLeast, AcceptedBound: 30, FallbackBound: new(14.0), Unit: new("days")},
		{FieldKey: "indirect_loss", Direction: commercial.DirectionAtMost, AcceptedBound: 0},
	}

	got, err := e.svc.PutPositions(e.ctx, e.approver, 1, list)
	require.NoError(t, err, "a Contracts approver replaces the positions")
	assert.Equal(t, list, got.ContractPositions)
	assert.EqualValues(t, 2, got.RecordVersion)
	entries := e.changes(t)
	require.Len(t, entries, 1)
	assert.Equal(t, "contract_positions", entries[0]["setting"])
	assert.EqualValues(t, 2, entries[0]["record_version"])
	assert.Len(t, entries[0]["value_sha256"], 64)
	var actor uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT actor_subject_id FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'TenantSettingChanged'`, e.tenant).Scan(&actor))
	assert.Equal(t, e.approver.UserID, actor, "the approver, who is no Tenant Admin, is the actor")
	assert.Equal(t, "percent of the contract value", *got.ContractPositions[0].Unit, "a unit is stored as given")

	same, err := e.svc.PutPositions(e.ctx, e.tenantAdmin, 2, list)
	require.NoError(t, err, "a Tenant Admin replaces them too")
	assert.EqualValues(t, 2, same.RecordVersion, "a list equal to the stored one changes nothing")
	assert.Len(t, e.changes(t), 1)
	var recomputes int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND entry_type = 'RiskProfileComputed'`, e.tenant).Scan(&recomputes))
	assert.Zero(t, recomputes, "the reconciler picks the change up, not this route (§7.6.14 step 14)")

	shorter, err := e.svc.PutPositions(e.ctx, e.owner, 2, list[:1])
	require.NoError(t, err)
	assert.Len(t, shorter.ContractPositions, 1, "a position the new list no longer holds is removed")
	cleared, err := e.svc.PutPositions(e.ctx, e.approver, 3, nil)
	require.NoError(t, err)
	assert.Empty(t, cleared.ContractPositions)
	assert.Len(t, e.changes(t), 3)

	_, err = e.svc.PutPositions(e.ctx, e.approver, 3, list)
	codeIs(t, "OPTIMISTIC_LOCK_CONFLICT", err, "a stale version")
	for name, id := range map[string]identity.Identity{"a Contracts reviewer": e.reviewer, "a Tender Admin": e.tenderAdmin, "no role": e.nobody} {
		_, err = e.svc.PutPositions(e.ctx, id, 4, list)
		codeIs(t, "ROLE_INSUFFICIENT", err, name+" sets no position")
	}
	tooMany := make([]commercial.ContractPosition, 201)
	for i := range tooMany {
		tooMany[i] = commercial.ContractPosition{FieldKey: fmt.Sprintf("liability_cap_%d", i), Direction: "at_most", AcceptedBound: 1}
	}
	for name, bad := range map[string][]commercial.ContractPosition{
		"a field no risk factor names":          {{FieldKey: "submission_deadline", Direction: "at_most", AcceptedBound: 1}},
		"an at-most fallback that is stricter":  {{FieldKey: "liability_cap", Direction: "at_most", AcceptedBound: 100, FallbackBound: new(50.0)}},
		"an at-least fallback that is stricter": {{FieldKey: "payment_terms", Direction: "at_least", AcceptedBound: 14, FallbackBound: new(30.0)}},
		"an unknown direction":                  {{FieldKey: "liability_cap", Direction: "around", AcceptedBound: 1}},
		"a unit over 30 characters":             {{FieldKey: "liability_cap", Direction: "at_most", AcceptedBound: 1, Unit: new(strings.Repeat("u", 31))}},
		"a field named twice":                   {{FieldKey: "liability_cap", Direction: "at_most", AcceptedBound: 1}, {FieldKey: "liability_cap", Direction: "at_least", AcceptedBound: 1}},
		"two hundred and one positions":         tooMany,
	} {
		_, err = e.svc.PutPositions(e.ctx, e.approver, 4, bad)
		codeIs(t, "CONTRACT_POSITION_INVALID", err, name)
	}
	assert.Len(t, e.changes(t), 3, "a refusal changes nothing")
}

func TestContractPositionsReplacement_FirstWriteCreatesTheRow(t *testing.T) {
	e := newSettingsEnv(t)
	rows := func() int {
		var n int
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM tenant_settings WHERE tenant_id = $1`, e.tenant).Scan(&n))
		return n
	}
	require.Zero(t, rows(), "the tenant has no settings row before its first call")
	list := []commercial.ContractPosition{{FieldKey: "liability_cap", Direction: commercial.DirectionAtMost, AcceptedBound: 100}}

	got, err := e.svc.PutPositions(e.ctx, e.tenantAdmin, 1, list)
	require.NoError(t, err, "the default row's version is the one the first write names (§7.6.14 step 1)")
	assert.Equal(t, list, got.ContractPositions)
	assert.EqualValues(t, 2, got.RecordVersion)
	assert.Equal(t, 1, rows(), "the write created the tenant's row")
}

func TestContractPositionsReplacement_TwoWritesAtTheSameVersionAnswerOneConflict(t *testing.T) {
	e := newSettingsEnv(t)
	_, err := e.svc.Get(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	lists := [][]commercial.ContractPosition{
		{{FieldKey: "liability_cap", Direction: commercial.DirectionAtMost, AcceptedBound: 100}},
		{{FieldKey: "payment_terms", Direction: commercial.DirectionAtLeast, AcceptedBound: 30}},
	}
	got := make([]commercial.Settings, len(lists))
	errs := make([]error, len(lists))

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, l := range lists {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got[i], errs[i] = e.svc.PutPositions(e.ctx, e.tenantAdmin, 1, l)
		}()
	}
	close(start)
	wg.Wait()

	winner, loser := 0, 1
	if errs[0] != nil {
		winner, loser = 1, 0
	}
	require.NoError(t, errs[winner], "one write wins")
	codeIs(t, "OPTIMISTIC_LOCK_CONFLICT", errs[loser], "the other is refused (§7.6.14 step 3)")
	assert.EqualValues(t, 2, got[winner].RecordVersion)
	stored, err := e.svc.Positions(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.EqualValues(t, 2, stored.RecordVersion, "the version moved once")
	assert.Equal(t, lists[winner], stored.ContractPositions, "the refused list left no trace")
	assert.Len(t, e.changes(t), 1, "one entry, for the write that won")
}

func TestContractPositionsReplacement_LeavesAnotherTenantsRowAlone(t *testing.T) {
	a, b := newSettingsEnv(t), newSettingsEnv(t)
	theirs := []commercial.ContractPosition{{FieldKey: "payment_terms", Direction: commercial.DirectionAtLeast, AcceptedBound: 30}}
	_, err := b.svc.Get(b.ctx, b.tenantAdmin)
	require.NoError(t, err)
	_, err = b.svc.PutPositions(b.ctx, b.tenantAdmin, 1, theirs)
	require.NoError(t, err)

	got, err := a.svc.PutPositions(a.ctx, a.tenantAdmin, 1, []commercial.ContractPosition{{FieldKey: "liability_cap", Direction: commercial.DirectionAtMost, AcceptedBound: 100}})
	require.NoError(t, err)
	assert.EqualValues(t, 2, got.RecordVersion)

	after, err := b.svc.Positions(b.ctx, b.tenantAdmin)
	require.NoError(t, err)
	assert.Equal(t, theirs, after.ContractPositions, "tenant B's positions are as tenant B left them")
	assert.EqualValues(t, 2, after.RecordVersion, "tenant B's version moved only for tenant B's own write")
	assert.Len(t, b.changes(t), 1, "tenant A's write appended nothing to tenant B's chain")
	assert.Len(t, a.changes(t), 1)
}

// defaultLimits are the business's default limits of a new tenant: a Director above 5,000,000 and a Managing Director
// above 20,000,000 of the base currency on the bid and the contract acceptance, and a Director above risk score 40 and a
// Managing Director above 60 on the bid (§2.18.9 item 15).
func defaultLimits() []commercial.ApprovalLimit {
	value := func(kind, min, role string) commercial.ApprovalLimit {
		return commercial.ApprovalLimit{DecisionKind: commercial.DecisionKind(kind), MinValue: new(min), ApproverRole: new(role)}
	}
	score := func(min float64, role string) commercial.ApprovalLimit {
		return commercial.ApprovalLimit{DecisionKind: "bid", MinRiskScore: new(min), ApproverRole: new(role)}
	}
	return []commercial.ApprovalLimit{
		value("bid", "5000000.00", "director"), value("bid", "20000000.00", "managing_director"),
		score(40, "director"), score(60, "managing_director"),
		value("contract_acceptance", "5000000.00", "director"), value("contract_acceptance", "20000000.00", "managing_director"),
	}
}

func TestApprovalLimitsDefaultOnARowInsertedWithoutThem(t *testing.T) {
	db := admin(t)
	tenant := uuid.New()
	_, err := db.Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id) VALUES ($1)`, tenant)
	require.NoError(t, err)
	var raw []byte
	require.NoError(t, db.QueryRow(context.Background(), `SELECT approval_limits FROM tenant_settings WHERE tenant_id = $1`, tenant).Scan(&raw))
	var got []commercial.ApprovalLimit
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, defaultLimits(), got, "any insert of the row takes the defaults (§7.6.14 step 1)")
	assert.Empty(t, commercial.CheckLimits(got), "the defaults pass the route's own checks")
}

func TestWonReviewDaysDefaultsToThirtyOnANewSettingsRow(t *testing.T) {
	db := admin(t)
	tenant := uuid.New()
	_, err := db.Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id) VALUES ($1)`, tenant)
	require.NoError(t, err)
	var days int
	require.NoError(t, db.QueryRow(context.Background(),
		`SELECT won_review_days FROM tenant_settings WHERE tenant_id = $1`, tenant).Scan(&days))
	assert.Equal(t, 30, days)
}

func TestWonReviewDaysCheckRefusesValuesOutsideOneToThreeThousandSixHundredFifty(t *testing.T) {
	db := admin(t)
	for name, tc := range map[string]struct {
		days int
		ok   bool
	}{"zero": {0, false}, "negative": {-1, false}, "one": {1, true},
		"top of the range": {3650, true}, "above the range": {3651, false}} {
		_, err := db.Exec(context.Background(),
			`INSERT INTO tenant_settings (tenant_id, won_review_days) VALUES ($1, $2)`, uuid.New(), tc.days)
		if tc.ok {
			require.NoError(t, err, name)
			continue
		}
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "won_review_days", name)
	}
}

func TestTenantSettingsUpdateRefusesWonReviewDaysOutsideTheRange(t *testing.T) {
	e := newSettingsHTTP(t)
	const path = "/api/v1/tenant-settings"
	e.api.do(e.tenantAdmin, http.MethodGet, path, nil).ok(t, http.StatusOK)
	for _, days := range []int{0, 3651} {
		e.api.do(e.tenantAdmin, http.MethodPatch, path, map[string]any{"record_version": 1, "won_review_days": days}).
			refused(t, http.StatusUnprocessableEntity, "SETTING_OUT_OF_RANGE")
	}
	assert.Empty(t, e.changes(t), "a refusal appends nothing")
}

func TestSettingsStoreAnswersNotFoundForATenantWithNoSettingsOrWaiver(t *testing.T) {
	store := stxStore(t)
	tenant := uuid.New()
	ctx := asTenant(tenant)

	_, err := store.Settings(ctx, tenant)
	assert.ErrorIs(t, err, commercial.ErrNotFound, "settings are read only once the tenant's row exists")
	err = store.CloseWaiver(ctx, tenant, uuid.New(), time.Now())
	assert.ErrorIs(t, err, commercial.ErrNotFound, "closing a waiver that is not open changes no row")
}

func TestExchangeRatesTakeTwoHundredAndCheckTheVersionFirst(t *testing.T) {
	e := newSettingsEnv(t)
	_, err := e.svc.Update(e.ctx, e.tenantAdmin, 1, commercial.SettingsPatch{BaseCurrency: new("AED")})
	require.NoError(t, err)
	rates := make([]commercial.ExchangeRate, 200)
	for i := range rates {
		code := string([]byte{'B', byte('A' + i/26), byte('A' + i%26)})
		rates[i] = commercial.ExchangeRate{Currency: code, Rate: "1.5", AsOf: "2026-12-01", Source: "Finance"}
	}

	got, err := e.svc.PutRates(e.ctx, e.tenantAdmin, 2, rates)
	require.NoError(t, err)
	assert.Len(t, got.ExchangeRates, 200)
	stored, err := e.svc.Rates(e.ctx, e.tenantAdmin)
	require.NoError(t, err)
	assert.Len(t, stored.ExchangeRates, 200)

	bad := []commercial.ExchangeRate{{Currency: "USD", Rate: "0", AsOf: "2026-12-01", Source: "Finance"}}
	_, err = e.svc.PutRates(e.ctx, e.tenantAdmin, 2, bad)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "a stale version answers before the rates are judged (§7.6.14 step 19)")
	_, err = e.svc.PutRates(e.ctx, e.tenantAdmin, got.RecordVersion, bad)
	assert.Equal(t, "EXCHANGE_RATE_INVALID", codeName(t, err))
}
