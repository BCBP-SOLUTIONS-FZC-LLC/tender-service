//go:build integration

package postgres_test

import (
	"context"
	"crypto"
	"crypto/x509"
	"strings"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// decisionKeys signs with a fixed signature; decisionStamps answers a fixed token.
type decisionKeys struct{ signs int }

func (k *decisionKeys) Sign(context.Context, uuid.UUID, int, []byte) ([]byte, int, error) {
	k.signs++
	return []byte("signature"), 3, nil
}
func (k *decisionKeys) LatestVersion(context.Context, uuid.UUID) (int, error) { return 3, nil }
func (k *decisionKeys) PublicKey(context.Context, uuid.UUID, int) (crypto.PublicKey, error) {
	return nil, nil
}
func (k *decisionKeys) Chain(context.Context, uuid.UUID, int) ([]*x509.Certificate, error) {
	return nil, nil
}

type decisionStamps struct{}

func (decisionStamps) Stamp(context.Context, []byte) ([]byte, time.Time, error) {
	return []byte("token"), time.Now(), nil
}

type noRoles struct{}

func (noRoles) DeliverableRole(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (portauth.DeliverableRole, error) {
	return portauth.DeliverableRole{}, nil
}

type decisionEnv struct {
	svc *svcseal.Decisions
	// granted names the restricted Tenders the batch grant check gives approve level.
	granted map[uuid.UUID]bool
	keys    *decisionKeys
	limit   *int
	id      identity.Identity
	tender  uuid.UUID
	ctx     context.Context
	engine  *fakeEngine
}

// decisionProfile adds approval entries to the assignment profile: bid decisions wait for the engineering approver.
func decisionProfile(t *testing.T, approvals string) profile.Profile {
	t.Helper()
	raw := assignmentProfile
	if approvals != "" {
		raw = `{"approvals":` + approvals + `,` + strings.TrimPrefix(assignmentProfile, "{")
	}
	prof, err := profile.Parse([]byte(raw))
	require.NoError(t, err)
	return prof
}

func newDecisionEnv(t *testing.T, approvals string) *decisionEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	e := &decisionEnv{keys: &decisionKeys{}, tender: tender, ctx: asTenant(tenant), granted: map[uuid.UUID]bool{},
		engine: &fakeEngine{starts: map[uuid.UUID]error{}, started: map[uuid.UUID]uuid.UUID{}},
		id: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin},
			AuthTime: time.Now().UTC().Format(time.RFC3339)}}
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, tender, _ uuid.UUID, _ bool) (access.Grant, error) {
			if e.granted[tender] {
				return access.Grant{Level: access.LevelApprove}, nil
			}
			return access.Grant{}, nil
		}).AnyTimes()
	grants.EXPECT().BatchCheck(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
			out := make([]access.Grant, len(pairs))
			for i, p := range pairs {
				if e.granted[p.TenderID] {
					out[i] = access.Grant{Level: access.LevelApprove}
				}
			}
			return out, nil
		}).AnyTimes()
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), writes, openCrypto{})
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(decisionProfile(t, approvals), nil).AnyTimes()
	ents := mocks.NewMockEntitlementSource(ctrl)
	ents.EXPECT().Get(gomock.Any(), tenant).DoAndReturn(func(context.Context, uuid.UUID) (port.Entitlements, error) {
		return port.Entitlements{State: "active", ConcurrentTenderLimit: e.limit}, nil
	}).AnyTimes()
	e.svc = svcseal.NewDecisions(svcseal.DecisionDeps{
		Grants: grants,
		Tx:     tx, Store: pgseal.NewStore(pool), Tenders: svclc.NewGate(tenders), Moves: tenders, Roles: noRoles{}, Engine: e.engine,
		Steps: e.engine, Failures: svclc.NewRecorder(store, pgevidence.NewLog(), "sealing"), Cited: pgdoc.NewStore(pool),
		Entitlements: ents, Profiles: profiles, Sealer: svcseal.NewSealer(e.keys, decisionStamps{}), Crypto: openCrypto{},
		Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Writes: writes, Lease: 10 * time.Second,
	})
	tenders.WithDecisions(e.svc)
	return e
}

func (e *decisionEnv) take(key string, in svcseal.TakeInput) (svcseal.Decision, bool, error) {
	if in.Rationale == "" {
		in.Rationale = "Strong fit with our pipeline."
	}
	return e.svc.Take(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, in)
}

func tenderState(t *testing.T, tender uuid.UUID) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM tender WHERE id = $1`, tender).Scan(&s))
	return s
}

func TestBidDecisionSealsAndActivatesTheTender(t *testing.T) {
	e := newDecisionEnv(t, "")
	stage := insertStage(t, e.id.TenantID, e.tender, "bid_no_bid", false)

	got, replayed, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", ReasonCategory: new("good_fit")})
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, sealing.DecisionSealed, got.State, "a decision with no slot is sealed at creation (§7.4.2 step 14)")
	require.NotNil(t, got.CanonicalHash)
	assert.Equal(t, 3, *got.SealKeyVersion)
	assert.Equal(t, "Strong fit with our pipeline.", *got.Rationale)
	assert.Equal(t, "active", tenderState(t, e.tender), "a sealed bid moves the Tender to Active (§7.4.5)")
	var stageState string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM stage WHERE id = $1`, stage).Scan(&stageState))
	assert.Equal(t, "bid", stageState, "the live bid_no_bid Stage moves to bid")
	assert.Equal(t, []string{"DecisionRecorded", "TenderMoved", "StageMoved"}, entryTypes(t, e.tender)[len(entryTypes(t, e.tender))-3:])
	assert.Subset(t, outboxTypes(t, e.tender.String()), []string{"TenderDecisionRecorded", "TenderActivated"})

	again, replayed, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	assert.True(t, replayed, "a repeated key answers the first decision")
	assert.Equal(t, got.ID, again.ID)
	assert.Equal(t, 1, e.keys.signs)

	_, _, err = e.take("bid-2", svcseal.TakeInput{Kind: sealing.KindNoBid, Outcome: "no_bid"})
	assert.Equal(t, "DECISION_NOT_ALLOWED_IN_STATE", codeName(t, err), "an Active Tender takes no bid decision")
}

func TestBidDecisionAtTheLimitReleasesItsKey(t *testing.T) {
	e := newDecisionEnv(t, "")
	zero := 0
	e.limit = &zero
	_, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	assert.Equal(t, "TENDER_LIMIT_REACHED", codeName(t, err), "a limit of zero refuses every bid (§7.4.4 step 10)")
	assert.Equal(t, "assessing", tenderState(t, e.tender))

	one := 1
	e.limit = &one
	got, replayed, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err, "the released key runs again (§7.4.4 step 6)")
	assert.False(t, replayed)
	assert.Equal(t, sealing.DecisionSealed, got.State)
}

func TestDecisionWithSlotsAwaitsApproval(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits) VALUES ($1, $2)`, e.id.TenantID,
		`[{"decision_kind":"bid","min_value":"1000000","approver_role":"board"},{"decision_kind":"price","min_value":"1","approver_role":"cfo"}]`)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value = 2500000, estimated_value_currency = 'AED' WHERE id = $1`, e.tender)
	require.NoError(t, err)

	got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionAwaiting, got.State)
	require.Len(t, got.Slots, 2, "the profile's approver and the bid limit the value reaches (§7.4.2 step 14)")
	assert.Equal(t, engDept, *got.Slots[0].DepartmentID)
	assert.Equal(t, "board", *got.Slots[1].ApproverRole)
	assert.Nil(t, got.CanonicalHash, "an awaiting decision has no seal")
	assert.Equal(t, 0, e.keys.signs)
	assert.Equal(t, "assessing", tenderState(t, e.tender), "an awaiting decision moves nothing (§7.4.2 step 24)")
	assert.Len(t, got.Inputs["slots"], 2, "each slot's source is in the inputs (§7.4.2 step 15)")

	_, _, err = e.take("bid-2", svcseal.TakeInput{Kind: sealing.KindNoBid, Outcome: "no_bid"})
	assert.Equal(t, "DECISION_ALREADY_TAKEN", codeName(t, err), "an awaiting bid decision is live (§7.4.2 step 10)")

	other := e.id
	other.UserID = uuid.New()
	_, _, err = e.svc.Cancel(e.ctx, other, &write.Key{Value: "c0", Fingerprint: "c0"}, e.tender, got.ID, got.RecordVersion)
	assert.Equal(t, "NOT_DECISION_AUTHOR", codeName(t, err))
	_, _, err = e.svc.Cancel(e.ctx, e.id, &write.Key{Value: "c1", Fingerprint: "c1"}, e.tender, got.ID, got.RecordVersion+1)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	cancelled, _, err := e.svc.Cancel(e.ctx, e.id, &write.Key{Value: "c2", Fingerprint: "c2"}, e.tender, got.ID, got.RecordVersion)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionCancelled, cancelled.State)
	assert.Equal(t, sealing.CancelByAuthor, *cancelled.CancelReason)
	assert.Len(t, cancelled.Slots, 2, "a cancelled decision keeps its slots (§7.4.7 step 4)")
	_, _, err = e.svc.Cancel(e.ctx, e.id, &write.Key{Value: "c3", Fingerprint: "c3"}, e.tender, got.ID, cancelled.RecordVersion)
	assert.Equal(t, "DECISION_NOT_AWAITING_APPROVAL", codeName(t, err))

	again, _, err := e.take("bid-3", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err, "a cancelled decision is taken again as a new one (§7.4.7 step 6)")
	assert.NotEqual(t, got.ID, again.ID)
}

func TestClosingTheTenderCancelsAwaitingDecisions(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	awaiting, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)

	withdrawn, _, err := e.take("withdraw", svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw"})
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionSealed, withdrawn.State)
	assert.Equal(t, "withdrawn", tenderState(t, e.tender))

	got, err := e.svc.Get(e.ctx, e.id, e.tender, awaiting.ID)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionCancelled, got.State, "the closing move cancels it (§7.4.22 step 1)")
	assert.Equal(t, sealing.CancelTenderClosed, *got.CancelReason)
	assert.Nil(t, got.CancelledBy)
	assert.Contains(t, entryTypes(t, e.tender), "DecisionCancelled")
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderWithdrawn")

	_, _, err = e.take("late", svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw"})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
}

func TestRejectAndDeclineDecisions(t *testing.T) {
	e := newDecisionEnv(t, "")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'received' WHERE id = $1`, e.tender)
	require.Error(t, err, "a Tender never moves back to Received")
	asReplica(t, "UPDATE tender SET state = 'received' WHERE id = '"+e.tender.String()+"'")
	_, _, err = e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	assert.Equal(t, "DECISION_NOT_ALLOWED_IN_STATE", codeName(t, err), "a bid needs Assessing (§7.4.2 step 9)")
	_, _, err = e.take("x", svcseal.TakeInput{Kind: sealing.KindReject, Outcome: "bid"})
	assert.Equal(t, "DECISION_OUTCOME_INVALID", codeName(t, err))
	_, _, err = e.take("ro", svcseal.TakeInput{Kind: sealing.KindRevisedOffer, Outcome: "make"})
	assert.Equal(t, "DECISION_OUTCOME_INVALID", codeName(t, err), "a revised offer is phase 2")
	_, _, err = e.take("rc", svcseal.TakeInput{Kind: sealing.KindReject, Outcome: "reject", ReasonCategory: new("Not A Token")})
	assert.Equal(t, "REASON_CATEGORY_INVALID", codeName(t, err))

	got, _, err := e.take("reject", svcseal.TakeInput{Kind: sealing.KindReject, Outcome: "reject"})
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionSealed, got.State)
	assert.Equal(t, "rejected", tenderState(t, e.tender))
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderRejected")

	d := newDecisionEnv(t, "")
	eoi := insertStage(t, d.id.TenantID, d.tender, "expression_of_interest", false)
	other := insertStage(t, d.id.TenantID, d.tender, "generic", false)
	_, _, err = d.take("eoi", svcseal.TakeInput{Kind: sealing.KindEOIResponse, Outcome: "decline"})
	require.NoError(t, err)
	assert.Equal(t, "declined", tenderState(t, d.tender))
	states := map[uuid.UUID]string{}
	for _, s := range []uuid.UUID{eoi, other} {
		var st string
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM stage WHERE id = $1`, s).Scan(&st))
		states[s] = st
	}
	assert.Equal(t, "declined", states[eoi], "the decision's own Stage moves to declined")
	assert.Equal(t, "cancelled", states[other], "every other live Stage is cancelled (§7.1.13)")
	assert.Contains(t, outboxTypes(t, d.tender.String()), "TenderDeclined")
}

func TestDecisionStepAndReferenceChecks(t *testing.T) {
	e := newDecisionEnv(t, "")
	stage := insertStage(t, e.id.TenantID, e.tender, "bid_no_bid", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
	e.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "BidDecision", Holders: []uuid.UUID{uuid.New()}}}

	_, _, err := e.take("s1", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("Other")})
	assert.Equal(t, "STEP_NOT_OPEN", codeName(t, err), "§7.4.2 step 12")
	_, _, err = e.take("s2", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
	assert.Equal(t, "NOT_STEP_HOLDER", codeName(t, err))
	missing := uuid.New()
	_, _, err = e.take("s3", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &missing})
	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err), "a Stage of another Tender")
	_, _, err = e.take("s4", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", RiskProfileID: &missing})
	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err), "a Risk Profile of another Tender")

	e.engine.steps[0].Holders = []uuid.UUID{e.id.UserID}
	got, _, err := e.take("s5", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
	require.NoError(t, err)
	assert.Equal(t, "BidDecision", *got.StepKey)

	noAuth := e.id
	noAuth.AuthTime = ""
	_, _, err = e.svc.Take(e.ctx, noAuth, &write.Key{Value: "s6", Fingerprint: "s6"}, e.tender, svcseal.TakeInput{Kind: sealing.KindWithdraw,
		Outcome: "withdraw", Rationale: "r"})
	assert.Equal(t, "FRESH_AUTHENTICATION_REQUIRED", codeName(t, err))
	bd := e.id
	bd.Roles = []string{"tender_bd"}
	_, _, err = e.svc.Take(e.ctx, bd, &write.Key{Value: "s7", Fingerprint: "s7"}, e.tender, svcseal.TakeInput{Kind: sealing.KindWithdraw,
		Outcome: "withdraw", Rationale: "r"})
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))
}

func TestDecisionListPagesNewestFirst(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	first, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	_, _, err = e.svc.Cancel(e.ctx, e.id, &write.Key{Value: "c", Fingerprint: "c"}, e.tender, first.ID, first.RecordVersion)
	require.NoError(t, err)
	second, _, err := e.take("bid-2", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)

	page, more, err := e.svc.List(e.ctx, e.id, e.tender, portseal.DecisionFilter{Limit: 1})
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.True(t, more)
	assert.Equal(t, second.ID, page[0].ID)
	page, more, err = e.svc.List(e.ctx, e.id, e.tender, portseal.DecisionFilter{Limit: 1, After: &page[0].Decision})
	require.NoError(t, err)
	assert.False(t, more)
	assert.Equal(t, first.ID, page[0].ID)
	cancelled := sealing.DecisionCancelled
	page, _, err = e.svc.List(e.ctx, e.id, e.tender, portseal.DecisionFilter{Limit: 10, State: &cancelled})
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, first.ID, page[0].ID)

	_, err = e.svc.Get(e.ctx, e.id, uuid.New(), first.ID)
	assert.Error(t, err)
	_, err = e.svc.Get(e.ctx, e.id, e.tender, uuid.New())
	assert.Equal(t, "DECISION_NOT_FOUND", codeName(t, err))
}

func TestIntakeRejection(t *testing.T) {
	e := newDecisionEnv(t, "")
	err := e.svc.Reject(e.ctx, e.id, &write.Key{Value: "r0", Fingerprint: "r0"}, e.tender, "Out of scope.", nil)
	assert.Equal(t, "ACCEPTANCE_NOT_RECEIVED", codeName(t, err), "only a Received Tender is rejected (§7.1.6 step 6)")

	asReplica(t, "UPDATE tender SET state = 'received' WHERE id = '"+e.tender.String()+"'")
	require.NoError(t, e.svc.Reject(e.ctx, e.id, &write.Key{Value: "r1", Fingerprint: "r1"}, e.tender, "Out of scope.", new("not_our_sector")))
	assert.Equal(t, "rejected", tenderState(t, e.tender))
	page, _, err := e.svc.List(e.ctx, e.id, e.tender, portseal.DecisionFilter{Limit: 5})
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, sealing.KindReject, page[0].Kind)
	assert.Equal(t, sealing.DecisionSealed, page[0].State)
	assert.Equal(t, "not_our_sector", page[0].Inputs["reason_category"])
	require.NoError(t, e.svc.Reject(e.ctx, e.id, &write.Key{Value: "r1", Fingerprint: "r1"}, e.tender, "Out of scope.", new("not_our_sector")),
		"a repeated key replays")
}

func TestSealedDecisionMarksTheDocumentVersionsItCites(t *testing.T) {
	e := newDecisionEnv(t, "")
	cited, other := insertDocumentVersion(t, e.id.TenantID, e.tender), insertDocumentVersion(t, e.id.TenantID, e.tender)

	_, _, err := e.take("withdraw", svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw", InputRefs: []svcseal.InputRef{
		{Kind: "document_version", ID: cited}, {Kind: "key_information_version", ID: other}}})
	require.NoError(t, err)
	assert.True(t, documentCited(t, cited), "a sealed decision marks the document versions its inputs name (§7.4.2 step 20)")
	assert.False(t, documentCited(t, other), "an input of another kind names no document version")
}

func TestSealingStoreAnswersAnUnknownTenderWithNothing(t *testing.T) {
	store := pgseal.NewStore(tenantPool(t, postgres.RoleApp))
	tenant, tender := uuid.New(), uuid.New()
	ctx := asTenant(tenant)

	validity, err := store.CurrentValidityRequest(ctx, tenant, tender)
	require.NoError(t, err)
	assert.Nil(t, validity, "no validity request is pending")
	filled, err := store.FillSlot(ctx, tenant, uuid.New(), sealing.Slot{ID: uuid.New()})
	require.NoError(t, err)
	assert.False(t, filled, "a slot that does not exist is not filled")
	waiting, err := store.WaitingOnMe(ctx, tenant, nil, nil, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, waiting)
	count, err := store.CountWaitingOnMe(ctx, tenant, nil, nil)
	require.NoError(t, err)
	assert.Zero(t, count)
	positions, err := store.ContractPositions(ctx, tenant)
	require.NoError(t, err)
	assert.Empty(t, positions, "a tenant with no recorded positions has none")
	kind := sealing.DecisionKind("bid")
	decisions, err := store.Decisions(ctx, tenant, tender, portseal.DecisionFilter{Kind: &kind, Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, decisions)
}

func TestSealingStoreRefusesAResponseItCannotEncode(t *testing.T) {
	store := pgseal.NewStore(tenantPool(t, postgres.RoleApp))
	ctx := asTenant(uuid.New())
	bad := "not a value"
	for name, r := range map[string]sealing.Response{
		"contract value":     {ContractValue: &bad},
		"award date":         {AwardedOn: &bad},
		"requested validity": {RequestedValidUntil: &bad},
	} {
		assert.Error(t, store.InsertResponse(ctx, r), name)
	}
	_, err := store.InsertRisk(ctx, sealing.RiskProfile{Score: bad})
	assert.Error(t, err, "a risk score that is not a number")
}

func TestSealingStoreAnswersADeadConnection(t *testing.T) {
	store := pgseal.NewStore(tenantPool(t, postgres.RoleApp))
	ctx, cancel := context.WithCancel(asTenant(uuid.New()))
	cancel()
	id, other := uuid.New(), uuid.New()
	ids := []uuid.UUID{id}
	now := time.Now()
	checks := map[string]func() error{
		"InsertDecision":            func() error { _, err := store.InsertDecision(ctx, sealing.Decision{}); return err },
		"Decision":                  func() error { _, err := store.Decision(ctx, id, other); return err },
		"Decisions":                 func() error { _, err := store.Decisions(ctx, id, other, portseal.DecisionFilter{Limit: 1}); return err },
		"CancelByAuthor":            func() error { return store.CancelByAuthor(ctx, id, other, id, now) },
		"CancelOnClose":             func() error { _, err := store.CancelOnClose(ctx, id, other, now); return err },
		"LiveBidDecision":           func() error { _, err := store.LiveBidDecision(ctx, id, other); return err },
		"LatestRiskProfile":         func() error { _, err := store.LatestRiskProfile(ctx, id, other); return err },
		"RiskProfile":               func() error { _, err := store.RiskProfile(ctx, id, other, id); return err },
		"ApprovalLimits":            func() error { _, err := store.ApprovalLimits(ctx, id); return err },
		"CurrentValidityRequest":    func() error { _, err := store.CurrentValidityRequest(ctx, id, other); return err },
		"DecisionForUpdate":         func() error { _, err := store.DecisionForUpdate(ctx, id, other); return err },
		"FillSlot":                  func() error { _, err := store.FillSlot(ctx, id, other, sealing.Slot{ID: id}); return err },
		"SealAwaiting":              func() error { return store.SealAwaiting(ctx, id, other, sealing.Seal{}) },
		"SetStepCompleted":          func() error { return store.SetStepCompleted(ctx, id, other, now) },
		"SetStepTask":               func() error { return store.SetStepTask(ctx, id, other, id) },
		"WaitingOnMe":               func() error { _, err := store.WaitingOnMe(ctx, id, nil, nil, nil, 1); return err },
		"CountWaitingOnMe":          func() error { _, err := store.CountWaitingOnMe(ctx, id, nil, nil); return err },
		"InsertResponse":            func() error { return store.InsertResponse(ctx, sealing.Response{}) },
		"Response":                  func() error { _, err := store.Response(ctx, id, other); return err },
		"Responses":                 func() error { _, err := store.Responses(ctx, id, other, sealing.ResponseFilter{Limit: 1}); return err },
		"SetWorkflowCompletion":     func() error { _, err := store.SetWorkflowCompletion(ctx, id, other, "approved"); return err },
		"LiveDocumentVersion":       func() error { _, err := store.LiveDocumentVersion(ctx, id, other, id); return err },
		"CurrentSubmission":         func() error { _, err := store.CurrentSubmission(ctx, id, other, id); return err },
		"LatestRisk":                func() error { _, err := store.LatestRisk(ctx, id, other); return err },
		"RiskByVersion":             func() error { _, err := store.RiskByVersion(ctx, id, other, 1); return err },
		"RiskVersions":              func() error { _, err := store.RiskVersions(ctx, id, other, nil, 1); return err },
		"InsertRisk":                func() error { _, err := store.InsertRisk(ctx, sealing.RiskProfile{Score: "0.5"}); return err },
		"RiskTender":                func() error { _, err := store.RiskTender(ctx, id, other); return err },
		"LatestKeyVersion":          func() error { _, err := store.LatestKeyVersion(ctx, id, other); return err },
		"ContractPositions":         func() error { _, err := store.ContractPositions(ctx, id); return err },
		"ActiveDeviations":          func() error { _, err := store.ActiveDeviations(ctx, id, other); return err },
		"OutcomeTenders":            func() error { _, err := store.OutcomeTenders(ctx, id, other, 1); return err },
		"Rendered":                  func() error { _, err := store.Rendered(ctx, id, other); return err },
		"InsertRendered":            func() error { _, err := store.InsertRendered(ctx, sealing.Artifact{}); return err },
		"VoidRendered":              func() error { _, err := store.VoidRendered(ctx, id, other); return err },
		"Artifact":                  func() error { _, err := store.Artifact(ctx, id, other); return err },
		"ArtifactForUpdate":         func() error { _, err := store.ArtifactForUpdate(ctx, id, other); return err },
		"Artifacts":                 func() error { _, err := store.Artifacts(ctx, id, other, nil, nil, 1); return err },
		"SealArtifact":              func() error { return store.SealArtifact(ctx, id, other, sealing.ArtifactSeal{}) },
		"MarkUnattached":            func() error { return store.MarkUnattached(ctx, id, other, sealing.ArtifactSeal{}) },
		"LatestSealedPriceDecision": func() error { _, err := store.LatestSealedPriceDecision(ctx, id, other, id, 1); return err },
		"SealedRevisedOfferMakes":   func() error { _, err := store.SealedRevisedOfferMakes(ctx, id, other); return err },
		"InsertSubmission":          func() error { return store.InsertSubmission(ctx, sealing.Submission{}) },
		"Submission":                func() error { _, err := store.Submission(ctx, id, other); return err },
		"Submissions": func() error {
			_, err := store.Submissions(ctx, id, other, sealing.SubmissionFilter{Limit: 1})
			return err
		},
		"CurrentEnvelopes":      func() error { _, err := store.CurrentEnvelopes(ctx, id, other); return err },
		"SealedArtifacts":       func() error { _, err := store.SealedArtifacts(ctx, id, other, ids); return err },
		"DocumentVersions":      func() error { _, err := store.DocumentVersions(ctx, id, other, ids); return err },
		"DurableArtifacts":      func() error { _, err := store.DurableArtifacts(ctx, id, now, nil, 1); return err },
		"ArtifactsDueForRehash": func() error { _, err := store.ArtifactsDueForRehash(ctx, id, nil, 1); return err },
		"ArtifactsWithoutEntry": func() error { _, err := store.ArtifactsWithoutEntry(ctx, id, ids); return err },
		"ObjectsWithoutEntry":   func() error { _, err := store.ObjectsWithoutEntry(ctx, id, ids); return err },
		"PurgedTenders":         func() error { _, err := store.PurgedTenders(ctx, id, ids); return err },
	}
	for name, run := range checks {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, run(), context.Canceled, "a call on a dead connection fails, never reads as an empty answer")
		})
	}
}
