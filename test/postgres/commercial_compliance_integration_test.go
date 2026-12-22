//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

var (
	commBDDept        = uuid.New()
	commContractsDept = uuid.New()
)

// commRisk records the Tenders a write asked the Risk Profile to recompute.
type commRisk struct {
	calls []uuid.UUID
	err   error
}

func (r *commRisk) Recompute(_ context.Context, _, tender uuid.UUID) error {
	r.calls = append(r.calls, tender)
	return r.err
}

type commLog struct{ warned int }

func (l *commLog) Debug(string, map[string]any) {}
func (l *commLog) Info(string, map[string]any)  {}
func (l *commLog) Warn(string, map[string]any)  { l.warned++ }
func (l *commLog) Error(string, map[string]any) {}

type commEnv struct {
	svc    *svccomm.Compliance
	deps   svccomm.ComplianceDeps
	risk   *commRisk
	log    *commLog
	tenant uuid.UUID
	tender uuid.UUID
	ctx    context.Context
	// admin is a Tender Admin, bd a Tender/BD member and contracts a Contracts member with a working department.
	admin, bd, contracts identity.Identity
	keys                 int
	// grant is what the Tender ACL answers for a restricted Tender.
	grant access.Grant
}

func newCommEnv(t *testing.T) *commEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: commBDDept, Contracts: commContractsDept}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	log := pgevidence.NewLog()
	grants := mocks.NewMockGrants(ctrl)
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, log, postgres.NewOutbox(), writes, openCrypto{})
	e := &commEnv{risk: &commRisk{}, log: &commLog{}, tenant: tenant, tender: tender, ctx: asTenant(tenant)}
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
			return e.grant, nil
		}).AnyTimes()
	e.deps = svccomm.ComplianceDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Tenders: svclc.NewGate(tenders), Crypto: openCrypto{}, Evidence: log, Writes: writes,
		Risk: e.risk, Log: e.log,
	}
	e.svc = svccomm.NewCompliance(e.deps)
	person := func(roles []string, dept uuid.UUID) identity.Identity {
		id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: roles}
		if dept != uuid.Nil {
			id.Departments = map[uuid.UUID]identity.Level{dept: identity.LevelPreparator}
		}
		return id
	}
	e.admin = person([]string{identity.RoleTenderAdmin}, uuid.Nil)
	e.bd = person(nil, commBDDept)
	e.contracts = person(nil, commContractsDept)
	// A Contracts member has standing on the Tender through a Deliverable the department owns (§7.1.0).
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, owning_department_id) VALUES ($1, $2, $3, $4, 'contract_review', 'Contract review', 'v1', 'not_generatable', $5)`,
		uuid.New(), tenant, tender, stage, commContractsDept)
	require.NoError(t, err)
	return e
}

func (e *commEnv) key() *write.Key {
	e.keys++
	k := "key-" + strings.Repeat("k", e.keys)
	return &write.Key{Value: k, Fingerprint: k}
}

func (e *commEnv) matrix() svccomm.NewItem {
	return svccomm.NewItem{Statement: commercial.StatementComplies, Text: commercial.Text{Requirement: "Warranty of ten years"}}
}

func (e *commEnv) deviation() svccomm.NewItem {
	return svccomm.NewItem{FromContractReview: true, FieldKey: new("liability_cap"), Statement: commercial.StatementDeviates,
		PositionResult: new(commercial.ResultBeyond), Handling: new(commercial.HandlingAccept),
		Text: commercial.Text{Requirement: "Liability is unlimited", QualificationWording: new("Cap at the contract value")}}
}

func (e *commEnv) create(t *testing.T, id identity.Identity, in svccomm.NewItem) commercial.Item {
	t.Helper()
	got, replayed, err := e.svc.Create(e.ctx, id, e.key(), e.tender, in)
	require.NoError(t, err)
	assert.False(t, replayed)
	return got
}

// commOtherTender gives the tenant a second Tender with a Package, a Section and a Clarification item.
func commOtherTender(t *testing.T, tenant uuid.UUID) (tender, pkg, section, clarification uuid.UUID) {
	t.Helper()
	tender, pkg, section, clarification = uuid.New(), uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
	commOwn(t, tenant, tender, pkg, section, clarification)
	return tender, pkg, section, clarification
}

// commOwn inserts a Package, a Section and a Clarification item of the Tender.
func commOwn(t *testing.T, tenant, tender, pkg, section, clarification uuid.UUID) {
	t.Helper()
	stage, deliverable := insertStage(t, tenant, tender, "bid_preparation", false), uuid.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id) VALUES ($1, $2, $3, 1, 'Civil', $4)`,
			[]any{pkg, tenant, tender, commBDDept}},
		{`INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version, eligibility, owning_department_id)
			VALUES ($1, $2, $3, $4, 'offer', 'Offer', 'v1', 'generatable', $5)`, []any{deliverable, tenant, tender, stage, commBDDept}},
		{`INSERT INTO section (id, tenant_id, deliverable_id, tender_id, position, title, tiers) VALUES ($1, $2, $3, $4, 1, 'Scope', '{1}')`,
			[]any{section, tenant, deliverable, tender}},
		{`INSERT INTO clarification_item (id, tenant_id, tender_id, round, raised_by_department_id, protected) VALUES ($1, $2, $3, 1, $4, 'x')`,
			[]any{clarification, tenant, tender, commBDDept}},
	} {
		_, err := admin(t).Exec(context.Background(), q.sql, q.args...)
		require.NoError(t, err, q.sql)
	}
}

func TestComplianceItemCreation(t *testing.T) {
	e := newCommEnv(t)
	pkg, section, clarification := uuid.New(), uuid.New(), uuid.New()
	commOwn(t, e.tenant, e.tender, pkg, section, clarification)

	matrix := e.matrix()
	matrix.PackageID, matrix.SectionID = &pkg, &section
	got := e.create(t, e.bd, matrix)
	assert.Equal(t, commercial.StatementComplies, got.Statement)
	assert.Equal(t, "Warranty of ten years", got.Text.Requirement)
	assert.Equal(t, e.bd.UserID, got.RecordedBy)
	assert.EqualValues(t, 1, got.RecordVersion)
	assert.Empty(t, e.risk.calls, "a matrix item that complies is no deviation (§7.6.10 step 10)")
	var stored string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT protected FROM compliance_item WHERE id = $1`, got.ID).Scan(&stored))
	assert.NotContains(t, stored, "Warranty", "the wording is stored as the protected object (§7.6.10 step 5)")
	assert.NotContains(t, entryTypes(t, e.tender), "ComplianceItemWithdrawn", "a creation appends no entry (§5.2.6.4.2)")

	dev := e.deviation()
	dev.ClarificationItemID, dev.Handling = &clarification, new(commercial.HandlingClarify)
	review := e.create(t, e.contracts, dev)
	assert.True(t, review.FromContractReview)
	assert.Equal(t, "Cap at the contract value", *review.Text.QualificationWording)
	assert.Equal(t, []uuid.UUID{e.tender}, e.risk.calls, "a deviation on an Assessing Tender computes a Risk Profile version")

	statedDeviation := e.matrix()
	statedDeviation.Statement = commercial.StatementDeviates
	e.create(t, e.admin, statedDeviation)
	assert.Len(t, e.risk.calls, 2, "a matrix item that states a deviation counts as one")

	_, _, err := e.svc.Create(e.ctx, e.contracts, e.key(), e.tender, e.matrix())
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a Contracts member prepares no matrix item (§2.18.8 table)")
	_, _, err = e.svc.Create(e.ctx, e.bd, e.key(), e.tender, e.deviation())
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a Tender/BD user records no contract-review deviation")
	outsider := identity.Identity{TenantID: e.tenant, UserID: uuid.New()}
	_, _, err = e.svc.Create(e.ctx, outsider, e.key(), e.tender, e.matrix())
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err), "no standing on the Tender")
	_, _, err = e.svc.Create(e.ctx, e.admin, e.key(), uuid.New(), e.matrix())
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))

	bad := e.matrix()
	bad.PositionResult = new(commercial.ResultBeyond)
	_, _, err = e.svc.Create(e.ctx, e.admin, e.key(), e.tender, bad)
	assert.Equal(t, "COMPLIANCE_FIELDS_INVALID", codeName(t, err), "a matrix item carries no position result (§7.6.10 step 3)")
	bad = e.deviation()
	bad.Handling = new(commercial.HandlingClarify)
	_, _, err = e.svc.Create(e.ctx, e.admin, e.key(), e.tender, bad)
	assert.Equal(t, "COMPLIANCE_FIELDS_INVALID", codeName(t, err), "the handling clarify names a Clarification item (§7.6.10 step 4)")
	_, otherPkg, otherSection, otherClarification := commOtherTender(t, e.tenant)
	for name, in := range map[string]svccomm.NewItem{
		"a Package of another Tender":     {PackageID: &otherPkg},
		"a Section of another Tender":     {SectionID: &otherSection},
		"a Clarification of another one":  {ClarificationItemID: &otherClarification, FromContractReview: true, Handling: new(commercial.HandlingClarify)},
		"a Section that does not exist":   {SectionID: new(uuid.New())},
		"a Package that does not exist":   {PackageID: new(uuid.New())},
		"a Clarification item of nowhere": {ClarificationItemID: new(uuid.New()), FromContractReview: true, Handling: new(commercial.HandlingClarify)},
	} {
		in.Statement, in.Text = commercial.StatementComplies, commercial.Text{Requirement: "r"}
		_, _, err = e.svc.Create(e.ctx, e.admin, e.key(), e.tender, in)
		assert.Equal(t, "COMPLIANCE_FIELDS_INVALID", codeName(t, err), name)
	}

	key := e.key()
	first, replayed, err := e.svc.Create(e.ctx, e.admin, key, e.tender, e.matrix())
	require.NoError(t, err)
	assert.False(t, replayed)
	again, replayed, err := e.svc.Create(e.ctx, e.admin, key, e.tender, e.matrix())
	require.NoError(t, err)
	assert.True(t, replayed, "a repeated key answers the first item (§10.3 rule 4)")
	assert.Equal(t, first.ID, again.ID)
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM compliance_item WHERE tender_id = $1`, e.tender).Scan(&n))
	assert.Equal(t, 4, n)

	closeTender(t, e.tender)
	_, _, err = e.svc.Create(e.ctx, e.admin, e.key(), e.tender, e.matrix())
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed Tender takes no new item (§2.18.12 step 6)")
}

func TestComplianceDeviationOutsideAssessingComputesNoRiskProfile(t *testing.T) {
	e := newCommEnv(t)
	setTenderState(t, e.tender, "active")

	e.create(t, e.admin, e.deviation())

	assert.Empty(t, e.risk.calls, "§7.6.10 step 10")
}

func TestComplianceRiskRecomputeFailureDoesNotFailTheWrite(t *testing.T) {
	e := newCommEnv(t)
	e.risk.err = context.DeadlineExceeded
	got := e.create(t, e.contracts, e.deviation())
	assert.NotEqual(t, uuid.Nil, got.ID, "the item is recorded and the reconciler retries the computation (§7.4.20 step 13)")
	assert.Equal(t, 1, e.log.warned)
}

func TestComplianceItemsList(t *testing.T) {
	e := newCommEnv(t)
	first := e.create(t, e.admin, e.matrix())
	deviating := e.matrix()
	deviating.Statement = commercial.StatementDeviates
	second := e.create(t, e.bd, deviating)
	third := e.create(t, e.contracts, e.deviation())
	_, err := e.svc.Withdraw(e.ctx, e.admin, e.tender, first.ID, first.RecordVersion)
	require.NoError(t, err)

	page, more, err := e.svc.List(e.ctx, e.admin, e.tender, portcomm.ComplianceFilter{Limit: 10})
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, page, 2, "a withdrawn item is hidden unless asked for (§4.6.6)")
	assert.Equal(t, []uuid.UUID{second.ID, third.ID}, []uuid.UUID{page[0].ID, page[1].ID})
	assert.Equal(t, "Liability is unlimited", page[1].Text.Requirement, "the page's text is decrypted")

	page, _, err = e.svc.List(e.ctx, e.admin, e.tender, portcomm.ComplianceFilter{Limit: 10, IncludeWithdrawn: true})
	require.NoError(t, err)
	assert.Len(t, page, 3)
	assert.NotNil(t, page[0].WithdrawnAt)

	page, more, err = e.svc.List(e.ctx, e.admin, e.tender, portcomm.ComplianceFilter{Limit: 1, IncludeWithdrawn: true})
	require.NoError(t, err)
	assert.True(t, more)
	require.Len(t, page, 1)
	assert.Equal(t, first.ID, page[0].ID)
	page, more, err = e.svc.List(e.ctx, e.admin, e.tender, portcomm.ComplianceFilter{Limit: 1, IncludeWithdrawn: true, After: first.ID})
	require.NoError(t, err)
	assert.True(t, more)
	assert.Equal(t, second.ID, page[0].ID, "the cursor continues after the last id")

	deviates, review, no := commercial.StatementDeviates, true, false
	page, _, err = e.svc.List(e.ctx, e.admin, e.tender, portcomm.ComplianceFilter{Limit: 10, Statement: &deviates})
	require.NoError(t, err)
	assert.Len(t, page, 2, "the statement filter keeps both deviating items")
	page, _, err = e.svc.List(e.ctx, e.admin, e.tender, portcomm.ComplianceFilter{Limit: 10, FromContractReview: &review})
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, third.ID, page[0].ID)
	page, _, err = e.svc.List(e.ctx, e.admin, e.tender, portcomm.ComplianceFilter{Limit: 10, FromContractReview: &no})
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, second.ID, page[0].ID)

	_, _, err = e.svc.List(e.ctx, e.admin, uuid.New(), portcomm.ComplianceFilter{Limit: 10})
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))
	outsider := identity.Identity{TenantID: e.tenant, UserID: uuid.New()}
	_, _, err = e.svc.List(e.ctx, outsider, e.tender, portcomm.ComplianceFilter{Limit: 10})
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err), "a member with no standing sees no list")
	page, _, err = e.svc.List(e.ctx, e.contracts, e.tender, portcomm.ComplianceFilter{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, page, 2, "a member with standing reads the list whatever the role")
}

func TestComplianceItemDetail(t *testing.T) {
	e := newCommEnv(t)
	created := e.create(t, e.contracts, e.deviation())

	got, err := e.svc.Get(e.ctx, e.bd, e.tender, created.ID)
	require.NoError(t, err, "any member with standing reads an item")
	assert.Equal(t, created.ID, got.ID)
	assert.Equal(t, "Liability is unlimited", got.Text.Requirement)
	assert.Equal(t, "liability_cap", *got.FieldKey)
	assert.Equal(t, commercial.ResultBeyond, *got.PositionResult)
	assert.Nil(t, got.WithdrawnAt)

	_, err = e.svc.Get(e.ctx, e.bd, e.tender, uuid.New())
	assert.Equal(t, "COMPLIANCE_ITEM_NOT_FOUND", codeName(t, err))
	otherTender, _, _, _ := commOtherTender(t, e.tenant)
	_, err = e.svc.Get(e.ctx, e.admin, otherTender, created.ID)
	assert.Equal(t, "COMPLIANCE_ITEM_NOT_FOUND", codeName(t, err), "another Tender's item is not found under this Tender")
	_, err = e.svc.Get(e.ctx, e.admin, uuid.New(), created.ID)
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))
	other := asTenant(uuid.New())
	_, err = e.svc.Get(other, identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}, e.tender, created.ID)
	assert.Error(t, err, "another tenant reads nothing")
}

func TestComplianceItemUpdate(t *testing.T) {
	e := newCommEnv(t)
	pkg, section, clarification := uuid.New(), uuid.New(), uuid.New()
	commOwn(t, e.tenant, e.tender, pkg, section, clarification)
	dev := e.deviation()
	dev.PackageID, dev.SectionID = &pkg, &section
	created := e.create(t, e.contracts, dev)
	e.risk.calls = nil

	var p commercial.ItemPatch
	patch := func(body string) commercial.ItemPatch {
		p = commercial.ItemPatch{}
		require.NoError(t, json.Unmarshal([]byte(body), &p))
		return p
	}
	got, err := e.svc.Update(e.ctx, e.contracts, e.tender, created.ID, created.RecordVersion,
		patch(`{"field_key":null,"statement":"clarifies","handling":"clarify","clarification_item_id":"`+clarification.String()+`","requirement":"Liability is capped at 150%","company_statement":"We accept 150%"}`))
	require.NoError(t, err)
	assert.Nil(t, got.FieldKey, "an explicit null clears the field")
	assert.Equal(t, commercial.StatementClarifies, got.Statement)
	assert.Equal(t, commercial.HandlingClarify, *got.Handling)
	assert.Equal(t, clarification, *got.ClarificationItemID)
	assert.Equal(t, "Liability is capped at 150%", got.Text.Requirement)
	assert.Equal(t, "We accept 150%", *got.Text.CompanyStatement)
	assert.Equal(t, "Cap at the contract value", *got.Text.QualificationWording, "wording the patch leaves out stays")
	assert.Equal(t, section, *got.SectionID, "a field the patch leaves out stays")
	assert.Greater(t, got.RecordVersion, created.RecordVersion)
	assert.Equal(t, []uuid.UUID{e.tender}, e.risk.calls, "a deviation that changes on an Assessing Tender computes a version")

	same, err := e.svc.Update(e.ctx, e.contracts, e.tender, created.ID, got.RecordVersion, patch(`{}`))
	require.NoError(t, err)
	assert.Equal(t, got.RecordVersion, same.RecordVersion, "a patch that names no field changes nothing")
	cleared, err := e.svc.Update(e.ctx, e.contracts, e.tender, created.ID, got.RecordVersion,
		patch(`{"handling":null,"clarification_item_id":null,"position_result":null,"package_id":null,"section_id":null,"company_statement":null}`))
	require.NoError(t, err)
	assert.Nil(t, cleared.Handling)
	assert.Nil(t, cleared.PackageID)
	assert.Nil(t, cleared.SectionID)
	assert.Nil(t, cleared.Text.CompanyStatement, "a null wording clears it")
	assert.Equal(t, "Liability is capped at 150%", cleared.Text.Requirement)

	_, err = e.svc.Update(e.ctx, e.contracts, e.tender, created.ID, got.RecordVersion, patch(`{"statement":"complies"}`))
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "a stale version (§7.6.10 step 6)")
	_, err = e.svc.Update(e.ctx, e.bd, e.tender, created.ID, cleared.RecordVersion, patch(`{"statement":"complies"}`))
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a Tender/BD user changes no contract-review deviation")
	_, err = e.svc.Update(e.ctx, e.admin, e.tender, created.ID, cleared.RecordVersion, patch(`{"position_result":"beyond","handling":"clarify"}`))
	assert.Equal(t, "COMPLIANCE_FIELDS_INVALID", codeName(t, err), "the merged item still needs its Clarification item")
	_, otherPkg, _, _ := commOtherTender(t, e.tenant)
	_, err = e.svc.Update(e.ctx, e.admin, e.tender, created.ID, cleared.RecordVersion, patch(`{"package_id":"`+otherPkg.String()+`"}`))
	assert.Equal(t, "COMPLIANCE_FIELDS_INVALID", codeName(t, err), "a Package of another Tender")
	_, err = e.svc.Update(e.ctx, e.admin, e.tender, uuid.New(), 1, patch(`{}`))
	assert.Equal(t, "COMPLIANCE_ITEM_NOT_FOUND", codeName(t, err))

	matrix := e.create(t, e.bd, e.matrix())
	e.risk.calls = nil
	_, err = e.svc.Update(e.ctx, e.contracts, e.tender, matrix.ID, matrix.RecordVersion, patch(`{"requirement":"x"}`))
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a Contracts member changes no matrix item")
	moved, err := e.svc.Update(e.ctx, e.bd, e.tender, matrix.ID, matrix.RecordVersion, patch(`{"statement":"deviates"}`))
	require.NoError(t, err)
	assert.Equal(t, commercial.StatementDeviates, moved.Statement)
	assert.Len(t, e.risk.calls, 1, "a matrix item that begins to state a deviation changes the inputs")
	_, err = e.svc.Update(e.ctx, e.bd, e.tender, matrix.ID, moved.RecordVersion, patch(`{"statement":"complies"}`))
	require.NoError(t, err)
	assert.Len(t, e.risk.calls, 2, "and so does one that stops stating it")
	_, err = e.svc.Update(e.ctx, e.bd, e.tender, matrix.ID, moved.RecordVersion+1, patch(`{"requirement":"Ten years, parts included"}`))
	require.NoError(t, err)
	assert.Len(t, e.risk.calls, 2, "a wording change of a matrix item that complies leaves the inputs alone")

	gone, err := e.svc.Withdraw(e.ctx, e.bd, e.tender, matrix.ID, moved.RecordVersion+2)
	require.NoError(t, err)
	_, err = e.svc.Update(e.ctx, e.bd, e.tender, matrix.ID, gone.RecordVersion, patch(`{"requirement":"y"}`))
	assert.Equal(t, "COMPLIANCE_ITEM_STATE_INVALID", codeName(t, err), "a withdrawn item takes no change")

	closeTender(t, e.tender)
	_, err = e.svc.Update(e.ctx, e.admin, e.tender, created.ID, cleared.RecordVersion, patch(`{"statement":"complies"}`))
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
}

func TestComplianceItemWithdrawal(t *testing.T) {
	e := newCommEnv(t)
	matrix := e.create(t, e.bd, e.matrix())
	dev := e.create(t, e.contracts, e.deviation())
	e.risk.calls = nil
	e.bd.RequestID = "req-withdraw"

	got, err := e.svc.Withdraw(e.ctx, e.bd, e.tender, matrix.ID, matrix.RecordVersion)
	require.NoError(t, err)
	assert.Equal(t, "person|"+e.bd.UserID.String()+"|req-withdraw", entryActor(t, e.tender, "ComplianceItemWithdrawn"))
	require.NotNil(t, got.WithdrawnAt)
	assert.Equal(t, e.bd.UserID, *got.WithdrawnBy, "a withdrawal records the time and the person (§2.18.8 step 15)")
	assert.Greater(t, got.RecordVersion, matrix.RecordVersion)
	assert.Equal(t, "Warranty of ten years", got.Text.Requirement)
	assert.Empty(t, e.risk.calls, "a matrix item that complies is no input of the Risk Profile")
	assert.Equal(t, "ComplianceItemWithdrawn", entryTypes(t, e.tender)[len(entryTypes(t, e.tender))-1])
	var payload []byte
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT payload::text::bytea FROM evidence_log WHERE chain_key = $1 AND entry_type = 'ComplianceItemWithdrawn'`, e.tender).Scan(&payload))
	var facts map[string]any
	require.NoError(t, json.Unmarshal(payload, &facts))
	assert.Equal(t, matrix.ID.String(), facts["item_id"])
	assert.Equal(t, e.bd.UserID.String(), facts["actor_id"])
	assert.Equal(t, false, facts["from_contract_review"])
	assert.Equal(t, "complies", facts["statement"])
	assert.NotContains(t, string(payload), "Warranty", "an entry carries no wording")

	_, err = e.svc.Withdraw(e.ctx, e.bd, e.tender, matrix.ID, got.RecordVersion)
	assert.Equal(t, "COMPLIANCE_ITEM_STATE_INVALID", codeName(t, err), "an item is withdrawn once")
	_, err = e.svc.Withdraw(e.ctx, e.bd, e.tender, dev.ID, dev.RecordVersion)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a Tender/BD user withdraws no contract-review deviation")
	_, err = e.svc.Withdraw(e.ctx, e.contracts, e.tender, dev.ID, dev.RecordVersion+7)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	_, err = e.svc.Withdraw(e.ctx, e.bd, e.tender, uuid.New(), 1)
	assert.Equal(t, "COMPLIANCE_ITEM_NOT_FOUND", codeName(t, err))
	_, err = e.svc.Withdraw(e.ctx, e.bd, uuid.New(), matrix.ID, 1)
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))

	out, err := e.svc.Withdraw(e.ctx, e.contracts, e.tender, dev.ID, dev.RecordVersion)
	require.NoError(t, err, "a Contracts member withdraws a contract-review deviation (§2.18.8 table)")
	assert.NotNil(t, out.WithdrawnAt)
	assert.Equal(t, []uuid.UUID{e.tender}, e.risk.calls, "withdrawing a deviation on an Assessing Tender computes a Risk Profile version")
	assert.Equal(t, 2, countEntries(t, e.tender, "ComplianceItemWithdrawn"))

	spare := e.create(t, e.admin, e.matrix())
	closeTender(t, e.tender)
	_, err = e.svc.Withdraw(e.ctx, e.admin, e.tender, spare.ID, spare.RecordVersion)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed Tender's items are not changed (§2.18.12 step 6)")
}

func TestComplianceItemRestore(t *testing.T) {
	e := newCommEnv(t)
	matrix := e.create(t, e.bd, e.matrix())
	dev := e.create(t, e.contracts, e.deviation())
	_, err := e.svc.Restore(e.ctx, e.bd, e.tender, matrix.ID, matrix.RecordVersion)
	assert.Equal(t, "COMPLIANCE_ITEM_STATE_INVALID", codeName(t, err), "an item that is not withdrawn is not restored")

	gone, err := e.svc.Withdraw(e.ctx, e.contracts, e.tender, dev.ID, dev.RecordVersion)
	require.NoError(t, err)
	e.risk.calls = nil

	_, err = e.svc.Restore(e.ctx, e.bd, e.tender, dev.ID, gone.RecordVersion)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))
	_, err = e.svc.Restore(e.ctx, e.contracts, e.tender, dev.ID, gone.RecordVersion+3)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	e.contracts.RequestID = "req-restore"
	back, err := e.svc.Restore(e.ctx, e.contracts, e.tender, dev.ID, gone.RecordVersion)
	require.NoError(t, err)
	assert.Equal(t, "person|"+e.contracts.UserID.String()+"|req-restore", entryActor(t, e.tender, "ComplianceItemRestored"))
	var restored string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload::text FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'ComplianceItemRestored'`, e.tender).Scan(&restored))
	for _, want := range []string{dev.ID.String(), e.contracts.UserID.String(), `"statement": "deviates"`, `"from_contract_review": true`} {
		assert.Contains(t, restored, want)
	}
	assert.NotContains(t, restored, "Liability", "an entry carries no wording")
	assert.Nil(t, back.WithdrawnAt, "undoing a withdrawal clears the time and the person (§2.18.8 step 15)")
	assert.Nil(t, back.WithdrawnBy)
	assert.Equal(t, "Liability is unlimited", back.Text.Requirement)
	assert.Greater(t, back.RecordVersion, gone.RecordVersion)
	assert.Equal(t, []uuid.UUID{e.tender}, e.risk.calls, "a restored deviation computes a Risk Profile version")
	assert.Equal(t, 1, countEntries(t, e.tender, "ComplianceItemRestored"))
	_, err = e.svc.Restore(e.ctx, e.admin, e.tender, uuid.New(), 1)
	assert.Equal(t, "COMPLIANCE_ITEM_NOT_FOUND", codeName(t, err))

	again, err := e.svc.Withdraw(e.ctx, e.admin, e.tender, dev.ID, back.RecordVersion)
	require.NoError(t, err)
	closeTender(t, e.tender)
	_, err = e.svc.Restore(e.ctx, e.admin, e.tender, dev.ID, again.RecordVersion)
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
}

// entryActor is the actor kind, subject and trace id of the chain's one entry of a type.
func entryActor(t *testing.T, chain uuid.UUID, entry string) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT actor_kind::text || '|' || actor_subject_id::text || '|' || coalesce(trace_id, '')
		FROM evidence_log WHERE chain_key = $1 AND entry_type = $2`, chain, entry).Scan(&s))
	return s
}

func countEntries(t *testing.T, chain uuid.UUID, entry string) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = $2`, chain, entry).Scan(&n))
	return n
}

func TestComplianceWritersWaitOnTheItemRowAndRecheckUnderIt(t *testing.T) {
	update := func(e *commEnv, it commercial.Item) error {
		var p commercial.ItemPatch
		require.NoError(t, json.Unmarshal([]byte(`{"requirement":"Warranty of twelve years"}`), &p))
		_, err := e.svc.Update(e.ctx, e.bd, e.tender, it.ID, it.RecordVersion, p)
		return err
	}
	withdraw := func(e *commEnv, it commercial.Item) error {
		_, err := e.svc.Withdraw(e.ctx, e.bd, e.tender, it.ID, it.RecordVersion)
		return err
	}
	tests := []struct {
		name string
		// write is the second writer; other is what the writer holding the row lock does before it commits.
		write func(e *commEnv, it commercial.Item) error
		other string
		code  string
	}{
		{"an update after another writer changed the version", update, `UPDATE compliance_item SET statement = 'clarifies' WHERE id = $1`, "OPTIMISTIC_LOCK_CONFLICT"},
		{"a withdrawal after another writer changed the version", withdraw, `UPDATE compliance_item SET statement = 'clarifies' WHERE id = $1`, "OPTIMISTIC_LOCK_CONFLICT"},
		{"an update after another writer withdrew the item", update, `UPDATE compliance_item SET withdrawn_at = now(), withdrawn_by_subject_id = gen_random_uuid() WHERE id = $1`, "COMPLIANCE_ITEM_STATE_INVALID"},
		{"a withdrawal after another writer withdrew the item", withdraw, `UPDATE compliance_item SET withdrawn_at = now(), withdrawn_by_subject_id = gen_random_uuid() WHERE id = $1`, "COMPLIANCE_ITEM_STATE_INVALID"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newCommEnv(t)
			it := e.create(t, e.bd, e.matrix())
			ctx := context.Background()

			holder, err := admin(t).Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = holder.Rollback(ctx) }()
			_, err = holder.Exec(ctx, `SELECT 1 FROM compliance_item WHERE id = $1 FOR UPDATE`, it.ID)
			require.NoError(t, err)

			done := make(chan error, 1)
			go func() { done <- tt.write(e, it) }()

			watcher := admin(t)
			require.Eventually(t, func() bool {
				var waiting int
				err := watcher.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()
					AND wait_event_type = 'Lock' AND query LIKE '%FROM compliance_item%FOR UPDATE%'`).Scan(&waiting)
				return err == nil && waiting == 1
			}, 30*time.Second, 5*time.Millisecond, "the writer waits on the item row with its locking read (§10.2 rule 1)")
			_, err = watcher.Exec(ctx, `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE NOWAIT`, e.tender)
			var pgErr *pgconn.PgError
			require.True(t, errors.As(err, &pgErr), "the waiting writer already holds the Tender row lock")
			assert.Equal(t, "55P03", pgErr.Code, "the Tender lock comes before the item lock")

			_, err = holder.Exec(ctx, tt.other, it.ID)
			require.NoError(t, err)
			require.NoError(t, holder.Commit(ctx))
			select {
			case err := <-done:
				assert.Equal(t, tt.code, codeName(t, err), "the state and version checks repeat under the locks (§7.6.10 steps 6 and 7)")
			case <-time.After(30 * time.Second):
				t.Fatal("the writer did not finish after the row lock was released")
			}
			assert.Empty(t, e.risk.calls, "a refused write recomputes nothing")
			var text string
			require.NoError(t, admin(t).QueryRow(ctx, `SELECT protected FROM compliance_item WHERE id = $1`, it.ID).Scan(&text))
			assert.Equal(t, it.Protected, text, "the refused write changed nothing")
		})
	}
}

// holdFirstInsert parks the first Insert inside its transaction until release closes, and says so on entered.
type holdFirstInsert struct {
	portcomm.ComplianceStore
	inserts atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (h *holdFirstInsert) Insert(ctx context.Context, it commercial.Item) error {
	if h.inserts.Add(1) == 1 {
		close(h.entered)
		select {
		case <-h.release:
		case <-time.After(30 * time.Second):
			return errors.New("the first insert was never released")
		}
	}
	return h.ComplianceStore.Insert(ctx, it)
}

func TestComplianceCreateWithAKeyStillInItsFirstTransactionWaitsAndReplays(t *testing.T) {
	e := newCommEnv(t)
	held := &holdFirstInsert{ComplianceStore: e.deps.Store, entered: make(chan struct{}), release: make(chan struct{})}
	e.deps.Store = held
	e.svc = svccomm.NewCompliance(e.deps)
	key := e.key()
	type outcome struct {
		item     commercial.Item
		replayed bool
		err      error
	}
	start := func(out chan<- outcome) {
		go func() {
			it, replayed, err := e.svc.Create(e.ctx, e.admin, key, e.tender, e.matrix())
			out <- outcome{it, replayed, err}
		}()
	}
	wait := func(out <-chan outcome, who string) outcome {
		select {
		case o := <-out:
			return o
		case <-time.After(30 * time.Second):
			t.Fatalf("the %s request did not finish", who)
			return outcome{}
		}
	}

	first, second := make(chan outcome, 1), make(chan outcome, 1)
	start(first)
	select {
	case <-held.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the first request did not reach its insert")
	}
	start(second)
	watcher := admin(t)
	require.Eventually(t, func() bool {
		var waiting int
		err := watcher.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()
			AND wait_event_type = 'Lock' AND query LIKE '%INSERT INTO idempotency_key%'`).Scan(&waiting)
		return err == nil && waiting >= 1
	}, 30*time.Second, 5*time.Millisecond, "the second request waits on the first one's key row (§10.3 rule 4)")

	close(held.release)
	won, again := wait(first, "first"), wait(second, "second")
	require.NoError(t, won.err)
	require.NoError(t, again.err, "the second request is not answered IDEMPOTENCY_KEY_IN_FLIGHT")
	assert.False(t, won.replayed)
	assert.True(t, again.replayed)
	assert.Equal(t, won.item.ID, again.item.ID)
	assert.EqualValues(t, 1, held.inserts.Load(), "the second request inserts nothing")
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM compliance_item WHERE tender_id = $1`, e.tender).Scan(&n))
	assert.Equal(t, 1, n)
}

// staleVersion writes with the version before the one it was given, as a writer that lost a race would.
type staleVersion struct{ portcomm.ComplianceStore }

func (s staleVersion) Update(ctx context.Context, tenantID, tenderID, id uuid.UUID, version int64, p commercial.ItemPatch, protected *string) error {
	return s.ComplianceStore.Update(ctx, tenantID, tenderID, id, version-1, p, protected)
}

func (s staleVersion) Withdraw(ctx context.Context, tenantID, tenderID, id uuid.UUID, version int64, by uuid.UUID, at time.Time) error {
	return s.ComplianceStore.Withdraw(ctx, tenantID, tenderID, id, version-1, by, at)
}

func TestComplianceWriteThatMatchesNoRowAnswersALockConflict(t *testing.T) {
	e := newCommEnv(t)
	e.deps.Store = staleVersion{e.deps.Store}
	e.svc = svccomm.NewCompliance(e.deps)
	it := e.create(t, e.bd, e.matrix())
	var p commercial.ItemPatch
	require.NoError(t, json.Unmarshal([]byte(`{"requirement":"Warranty of twelve years"}`), &p))

	_, err := e.svc.Update(e.ctx, e.bd, e.tender, it.ID, it.RecordVersion, p)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "an update that matches no row (§7.6.10 step 6)")
	_, err = e.svc.Withdraw(e.ctx, e.bd, e.tender, it.ID, it.RecordVersion)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "a withdrawal that matches no row (§7.6.10 step 7)")
	assert.Zero(t, countEntries(t, e.tender, "ComplianceItemWithdrawn"), "the refused withdrawal appended no entry")
}

func TestComplianceWritesMatchOnlyTheItemsOfTheirTender(t *testing.T) {
	e := newCommEnv(t)
	it := e.create(t, e.bd, e.matrix())
	other := uuid.New()
	var p commercial.ItemPatch
	require.NoError(t, json.Unmarshal([]byte(`{"requirement":"Warranty of twelve years"}`), &p))

	err := e.deps.Store.Update(e.ctx, e.tenant, other, it.ID, it.RecordVersion, p, nil)
	assert.ErrorIs(t, err, commercial.ErrNotFound, "an update names the Tender of the item (§10.2 rule 1)")
	err = e.deps.Store.Withdraw(e.ctx, e.tenant, other, it.ID, it.RecordVersion, e.bd.UserID, time.Now())
	assert.ErrorIs(t, err, commercial.ErrNotFound, "a withdrawal names the Tender of the item")
	got, err := e.svc.Get(e.ctx, e.bd, e.tender, it.ID)
	require.NoError(t, err)
	assert.Equal(t, it.RecordVersion, got.RecordVersion, "no write reached the item")
	assert.False(t, got.Withdrawn())

	withdrawn, err := e.svc.Withdraw(e.ctx, e.bd, e.tender, it.ID, it.RecordVersion)
	require.NoError(t, err)
	err = e.deps.Store.Restore(e.ctx, e.tenant, other, it.ID, withdrawn.RecordVersion)
	assert.ErrorIs(t, err, commercial.ErrNotFound, "a restore names the Tender of the item")
}

func TestComplianceItemsList_ItemsOfAnotherTenderOrTenant_AreNotListed(t *testing.T) {
	e := newCommEnv(t)
	a := e.create(t, e.admin, e.matrix())
	b := e.create(t, e.admin, e.deviation())

	otherTender, _, _, _ := commOtherTender(t, e.tenant)
	require.NoError(t, e.deps.Store.Insert(e.ctx, commercial.Item{
		ID: uuid.New(), TenantID: e.tenant, TenderID: otherTender, Statement: commercial.StatementComplies, RecordedBy: e.admin.UserID, Protected: "x",
	}))
	foreign := newCommEnv(t)
	foreign.create(t, foreign.admin, foreign.matrix())

	page, more, err := e.svc.List(e.ctx, e.admin, e.tender, portcomm.ComplianceFilter{Limit: 10, IncludeWithdrawn: true})
	require.NoError(t, err)
	assert.False(t, more)
	got := make([]uuid.UUID, len(page))
	for i, it := range page {
		got[i] = it.ID
	}
	assert.ElementsMatch(t, []uuid.UUID{a.ID, b.ID}, got)

	rows, err := e.deps.Store.List(e.ctx, e.tenant, foreign.tender, portcomm.ComplianceFilter{Limit: 10, IncludeWithdrawn: true})
	require.NoError(t, err)
	assert.Empty(t, rows, "another tenant's Tender holds nothing visible to this tenant")
	rows, err = e.deps.Store.List(e.ctx, foreign.tenant, foreign.tender, portcomm.ComplianceFilter{Limit: 10, IncludeWithdrawn: true})
	require.NoError(t, err)
	assert.Empty(t, rows, "row-level security hides another tenant's items even when its ids are named")
}

type commLostKey struct{ openCrypto }

func (commLostKey) Decrypt(context.Context, uuid.UUID, []port.Protected) ([][]byte, error) {
	return nil, errcode.New(errcode.EncryptionUnavailable, "")
}

func TestComplianceMovesWhileTheKeyServiceIsDownWriteNothing(t *testing.T) {
	e := newCommEnv(t)
	live := e.create(t, e.contracts, e.deviation())
	gone := e.create(t, e.contracts, e.deviation())
	gone, err := e.svc.Withdraw(e.ctx, e.contracts, e.tender, gone.ID, gone.RecordVersion)
	require.NoError(t, err)
	deps := e.deps
	deps.Crypto = commLostKey{}
	down := svccomm.NewCompliance(deps)
	entries := len(entryTypes(t, e.tender))

	_, err = down.Withdraw(e.ctx, e.contracts, e.tender, live.ID, live.RecordVersion)
	assert.Equal(t, "ENCRYPTION_UNAVAILABLE", codeName(t, err), "§5.2.0 a route that decrypts")
	_, err = down.Restore(e.ctx, e.contracts, e.tender, gone.ID, gone.RecordVersion)
	assert.Equal(t, "ENCRYPTION_UNAVAILABLE", codeName(t, err), "§5.2.0 a route that decrypts")

	assert.Len(t, entryTypes(t, e.tender), entries)
	for id, version := range map[uuid.UUID]int64{live.ID: live.RecordVersion, gone.ID: gone.RecordVersion} {
		var got int64
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT record_version FROM compliance_item WHERE id = $1`, id).Scan(&got))
		assert.Equal(t, version, got)
	}
}
