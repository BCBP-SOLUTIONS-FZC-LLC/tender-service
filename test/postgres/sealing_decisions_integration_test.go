//go:build integration

package postgres_test

import (
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	sealmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// decisionKeys signs with a fixed signature; decisionStamps answers a fixed token.
type decisionKeys struct {
	signs int
	// digest is the last digest signed.
	digest []byte
}

func (k *decisionKeys) Sign(_ context.Context, _ uuid.UUID, _ int, digest []byte) ([]byte, int, error) {
	k.signs++
	k.digest = digest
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

// decisionRoles answers the role of any Deliverable with the one the test sets, or with its error.
type decisionRoles struct {
	role portauth.DeliverableRole
	err  error
}

func (r *decisionRoles) DeliverableRole(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (portauth.DeliverableRole, error) {
	return r.role, r.err
}

type decisionEnv struct {
	svc *svcseal.Decisions
	// granted names the restricted Tenders the batch grant check gives approve level.
	granted map[uuid.UUID]bool
	keys    *decisionKeys
	limit   *int
	// inactive makes the tenant's entitlements answer a state that takes no new bid.
	inactive bool
	id       identity.Identity
	tender   uuid.UUID
	ctx      context.Context
	engine   *fakeEngine
	roles    *decisionRoles
	// hook runs a function just before the Tender row lock of a write, where a concurrent writer can slip in.
	hook *lockHook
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
	return newDecisionEnvWith(t, approvals, nil)
}

// newDecisionEnvWith builds the service with its ports wrapped by f, when f is set.
func newDecisionEnvWith(t *testing.T, approvals string, f *faults) *decisionEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, wrapped[port.IdempotencyStore](t, f, "idem", mocks.NewMockIdempotencyStore, pgidem.NewStore()))
	e := &decisionEnv{keys: &decisionKeys{}, roles: &decisionRoles{}, tender: tender, ctx: asTenant(tenant), granted: map[uuid.UUID]bool{},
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
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store),
		wrapped[portlc.Store](t, f, "TenderStore", lifecyclemocks.NewMockStore, portlc.Store(store)),
		wrapped[port.EvidenceLog](t, f, "TenderEvidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()),
		wrapped[port.Outbox](t, f, "TenderOutbox", mocks.NewMockOutbox, postgres.NewOutbox()), writes, openCrypto{})
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(decisionProfile(t, approvals), nil).AnyTimes()
	ents := mocks.NewMockEntitlementSource(ctrl)
	ents.EXPECT().Get(gomock.Any(), tenant).DoAndReturn(func(context.Context, uuid.UUID) (port.Entitlements, error) {
		if e.inactive {
			return port.Entitlements{State: "suspended"}, nil
		}
		return port.Entitlements{State: "active", ConcurrentTenderLimit: e.limit}, nil
	}).AnyTimes()
	e.hook = &lockHook{TenderAccess: svclc.NewGate(tenders)}
	e.svc = svcseal.NewDecisions(svcseal.DecisionDeps{
		Grants: wrapped[port.Grants](t, f, "grants", mocks.NewMockGrants, port.Grants(grants)),
		Tx:     tx, Store: wrapped[portseal.DecisionStore](t, f, "seal", sealmocks.NewMockDecisionStore, pgseal.NewStore(pool)),
		Tenders: wrapped[portlc.TenderAccess](t, f, "tenders", lifecyclemocks.NewMockTenderAccess, portlc.TenderAccess(e.hook)),
		Moves:   wrapped[portlc.DecisionMoves](t, f, "moves", lifecyclemocks.NewMockDecisionMoves, tenders),
		Roles:   wrapped[portauth.RoledDeliverables](t, f, "roles", authoringmocks.NewMockRoledDeliverables, e.roles),
		Engine:  wrapped[portlc.WorkflowEngine](t, f, "engine", lifecyclemocks.NewMockWorkflowEngine, e.engine),
		Steps:   wrapped[portlc.StepActions](t, f, "steps", lifecyclemocks.NewMockStepActions, e.engine),
		Failures: wrapped[portlc.FailureRecorder](t, f, "failures", lifecyclemocks.NewMockFailureRecorder,
			portlc.FailureRecorder(svclc.NewRecorder(store, pgevidence.NewLog(), "sealing"))),
		Cited:        wrapped[portdoc.CitedMarker](t, f, "cited", documentsmocks.NewMockCitedMarker, portdoc.CitedMarker(pgdoc.NewStore(pool))),
		Entitlements: wrapped[port.EntitlementSource](t, f, "ents", mocks.NewMockEntitlementSource, port.EntitlementSource(ents)),
		Profiles:     wrapped[port.ProfileSource](t, f, "profiles", mocks.NewMockProfileSource, port.ProfileSource(profiles)),
		Sealer:       svcseal.NewSealer(e.keys, decisionStamps{}), Crypto: wrapped[port.Encrypter](t, f, "crypto", mocks.NewMockEncrypter, port.Encrypter(openCrypto{})),
		Evidence: wrapped[port.EvidenceLog](t, f, "evidence", mocks.NewMockEvidenceLog, port.EvidenceLog(pgevidence.NewLog())),
		Outbox:   wrapped[port.Outbox](t, f, "outbox", mocks.NewMockOutbox, port.Outbox(postgres.NewOutbox())),
		Writes:   writes, Lease: 10 * time.Second,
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

// decisionTriggerProfile names the stage type a sealed bid decision triggers.
const decisionTriggerProfile = `{"version":"7","intake_flow":{"stage_types":{"post_bid_award":{"trigger":{"kind":"decision","value":"bid"}}}}}`

func TestDecisionSealedAtCreationRunsTheStageTriggerCheck(t *testing.T) {
	e := newDecisionEnv(t, "")
	e.svc.WithStageTriggers(stageTriggersOf(t, decisionTriggerProfile))

	got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	assert.Equal(t, []triggerNotice{{"post_bid_award", "decision", got.ID.String()}}, triggerNotices(t, e.tender),
		"a decision sealed at creation names the stage type its kind triggers (§7.1.34 step 2)")

	_, replayed, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Len(t, triggerNotices(t, e.tender), 1, "a replay checks nothing")
}

func TestDecisionAwaitingApprovalRunsNoStageTriggerCheck(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	e.svc.WithStageTriggers(stageTriggersOf(t, decisionTriggerProfile))

	got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionAwaiting, got.State)
	assert.Empty(t, triggerNotices(t, e.tender), "a decision that waits for approval is not sealed")
}

// subMicrosecond is an instant whose nanoseconds the database cannot keep.
var subMicrosecond = time.Date(2026, 6, 1, 12, 0, 0, 123456789, time.UTC)

// requireSealRebuilds rebuilds the canonical record from the stored decision, as a verifier does, and requires the
// hash and the digest the sealing key signed to match it.
func requireSealRebuilds(t *testing.T, e *decisionEnv, got svcseal.Decision, risk *sealing.RiskRef) {
	t.Helper()
	require.NotNil(t, got.CanonicalHash)
	rebuilt, err := sealing.Canonical(svcseal.CanonicalRecord(got.Decision, risk))
	require.NoError(t, err)
	sum := sha256.Sum256(rebuilt)
	assert.Equal(t, hex.EncodeToString(sum[:]), *got.CanonicalHash, "the stored decision reproduces the sealed bytes (§7.4.3 step 1)")
	assert.Equal(t, sum[:], e.keys.digest)
}

func TestSealedDecisionRebuildsFromItsRow(t *testing.T) {
	e := newDecisionEnv(t, "")
	e.svc.WithClock(func() time.Time { return subMicrosecond })
	e.id.AuthTime = subMicrosecond.Add(-time.Minute).Format(time.RFC3339Nano)

	got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	read, err := e.svc.Get(e.ctx, e.id, e.tender, got.ID)
	require.NoError(t, err)
	requireSealRebuilds(t, e, read, nil)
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

func TestDecisionRefusesAnApprovalEntryNamingNoDepartment(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"not-a-department","role_level":"approver"}]}`)
	_, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	assert.Equal(t, "PROFILE_UNRESOLVABLE", codeName(t, err), "an approval entry the service cannot read never seals a decision without its approver (§7.4.2 step 14)")
	assert.Equal(t, "assessing", tenderState(t, e.tender))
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
		"ArtifactsDueForRehash": func() error { _, err := store.ArtifactsDueForRehash(ctx, id, 0, nil, 1); return err },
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

func TestTakingADecisionReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newDecisionEnvWith(t, "", f)
		insertStage(t, e.id.TenantID, e.tender, "bid_no_bid", false)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			_, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", ReasonCategory: new("good_fit")})
			return err
		}}
	}, nil, nil)
}

// decisionDeliverable inserts a Deliverable of the decision's Tender, the row a price or contract decision names.
func decisionDeliverable(t *testing.T, e *decisionEnv) uuid.UUID {
	t.Helper()
	id := uuid.New()
	stage := insertStage(t, e.id.TenantID, e.tender, "bid_preparation", false)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, owning_department_id) VALUES ($1, $2, $3, $4, 'offer', 'Offer', 'v1', 'generatable', $5)`,
		id, e.id.TenantID, e.tender, stage, uuid.New())
	require.NoError(t, err)
	return id
}

func setTenderState(t *testing.T, tender uuid.UUID, state string) {
	t.Helper()
	asReplica(t, "UPDATE tender SET state = '"+state+"' WHERE id = '"+tender.String()+"'")
}

func TestDecisionRequestChecks(t *testing.T) {
	e := newDecisionEnv(t, "")
	long := strings.Repeat("a", 10001)
	_, _, err := e.take("long", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", Rationale: long})
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err), "a rationale over 10000 characters (§7.4.2 step 7)")
	_, _, err = e.svc.Take(e.ctx, e.id, &write.Key{Value: "empty", Fingerprint: "empty"}, e.tender, svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err), "no rationale")

	e.inactive = true
	_, _, err = e.take("inactive", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	assert.Equal(t, "TENANT_NOT_ACTIVE", codeName(t, err), "a bid needs an active tenant (§7.4.2 step 13)")
	assert.Equal(t, "assessing", tenderState(t, e.tender))

	_, _, err = e.svc.Cancel(e.ctx, e.id, &write.Key{Value: "nf", Fingerprint: "nf"}, e.tender, uuid.New(), 1)
	assert.Equal(t, "DECISION_NOT_FOUND", codeName(t, err), "a decision that does not exist")
	bd := e.id
	bd.Roles = []string{"tender_bd"}
	_, _, err = e.svc.Cancel(e.ctx, bd, &write.Key{Value: "bd", Fingerprint: "bd"}, e.tender, uuid.New(), 1)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))
}

func TestPriceDecisionChecksItsDeliverableAndTerms(t *testing.T) {
	e := newDecisionEnv(t, "")
	setTenderState(t, e.tender, "active")
	deliverable := decisionDeliverable(t, e)
	terms := &svcseal.PriceTerms{Margin: "10", Contingency: "5", FinalPrice: "1250.50", Currency: "AED"}
	price := func(key string, in svcseal.TakeInput) error {
		in.Kind, in.Outcome = sealing.KindPrice, "approved"
		_, _, err := e.take(key, in)
		return err
	}

	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, price("p1", svcseal.TakeInput{PriceTerms: terms})), "no Deliverable named")
	e.roles.err = authoring.ErrNotFound
	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, price("p2", svcseal.TakeInput{DeliverableID: &deliverable, PriceTerms: terms})),
		"a Deliverable of another Tender")
	down := errors.New("authoring down")
	e.roles.err = down
	assert.ErrorIs(t, price("p3", svcseal.TakeInput{DeliverableID: &deliverable, PriceTerms: terms}), down, "a failed read is not a refusal")
	e.roles.err = nil
	e.roles.role = portauth.DeliverableRole{ID: deliverable, Role: "other", StageType: "bid_preparation"}
	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, price("p4", svcseal.TakeInput{DeliverableID: &deliverable, PriceTerms: terms})),
		"a Deliverable with another role")

	e.roles.role = portauth.DeliverableRole{ID: deliverable, Role: "compiled_offer", StageType: "bid_preparation"}
	assert.Equal(t, "PRICE_TERMS_INVALID", codeName(t, price("p5", svcseal.TakeInput{DeliverableID: &deliverable})), "no price terms")
	zero := *terms
	zero.FinalPrice = "0"
	assert.Equal(t, "PRICE_TERMS_INVALID", codeName(t, price("p6", svcseal.TakeInput{DeliverableID: &deliverable, PriceTerms: &zero})),
		"a final price that is not positive")

	got, _, err := e.take("p7", svcseal.TakeInput{Kind: sealing.KindPrice, Outcome: "approved", DeliverableID: &deliverable, PriceTerms: terms})
	require.NoError(t, err)
	require.NotNil(t, got.OfferRound)
	assert.Equal(t, 1, *got.OfferRound, "the first price is offer round 1")
	assert.Equal(t, deliverable, *got.DeliverableID)
	assert.Equal(t, deliverable.String(), got.Inputs["deliverable_id"], "the Deliverable is among the inputs the seal covers")
	assert.NotNil(t, got.Inputs["price_terms"])
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderDecisionRecorded")
}

func TestContractAcceptanceNeedsAnApprovedContractReview(t *testing.T) {
	e := newDecisionEnv(t, "")
	setTenderState(t, e.tender, "won")
	deliverable := decisionDeliverable(t, e)
	accept := func(key string) error {
		_, _, err := e.take(key, svcseal.TakeInput{Kind: sealing.KindContractAcceptance, Outcome: "accept", DeliverableID: &deliverable})
		return err
	}
	e.roles.role = portauth.DeliverableRole{ID: deliverable, Role: "contract_review", StageType: "post_bid_award", State: authoring.DeliverableInPreparation}
	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, accept("c1")), "a contract review that is not approved")
	e.roles.err = errors.New("authoring down")
	assert.ErrorIs(t, accept("c2"), e.roles.err)
	e.roles.err = nil
	e.roles.role.State = authoring.DeliverableApproved
	require.NoError(t, accept("c3"))
}

func TestValidityExtensionDecisionFollowsTheCurrentRequest(t *testing.T) {
	e := newDecisionEnv(t, "")
	setTenderState(t, e.tender, "submitted")
	decide := func(key, outcome string, response *uuid.UUID) (svcseal.Decision, error) {
		got, _, err := e.take(key, svcseal.TakeInput{Kind: sealing.KindValidityExtension, Outcome: outcome, ResponseID: response})
		return got, err
	}
	other := uuid.New()
	_, err := decide("v1", "accept", &other)
	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err), "no validity extension request exists")

	request := uuid.New()
	_, err = admin(t).Exec(context.Background(), `
		INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at, recorded_by_subject_id, requested_valid_until)
		VALUES ($1, $2, $3, 'validity_extension_request', now(), $4, '2027-03-15')`, request, e.id.TenantID, e.tender, uuid.New())
	require.NoError(t, err)
	_, err = decide("v2", "accept", &other)
	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err), "the response is not the current request")
	_, err = decide("v3", "accept", nil)
	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err), "no response named")

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET offer_valid_until = '2027-04-01T00:00:00Z' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	_, err = decide("v4", "accept", &request)
	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err), "an accepted date must be after the offer validity end")

	refused, err := decide("v5", "refuse", &request)
	require.NoError(t, err, "a refusal leaves the validity as it is")
	assert.Equal(t, request.String(), refused.Inputs["response_id"])

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET offer_valid_until = '2027-03-01T00:00:00Z' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	_, err = decide("v6", "accept", &request)
	require.NoError(t, err)
	var until time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT offer_valid_until FROM tender WHERE id = $1`, e.tender).Scan(&until))
	assert.Equal(t, time.Date(2027, 3, 15, 23, 59, 59, 0, time.UTC), until.UTC(), "the validity ends at the end of the requested day")
}

func TestVendorSelectionHasNoPackageToChoose(t *testing.T) {
	e := newDecisionEnv(t, "")
	setTenderState(t, e.tender, "active")
	_, _, err := e.take("vs", svcseal.TakeInput{Kind: sealing.KindVendorSelection, Outcome: "selected"})
	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err), "no Package of the Tender is under evaluation")
}

func TestDecisionStageAndStepReferences(t *testing.T) {
	e := newDecisionEnv(t, "")
	ended := insertStage(t, e.id.TenantID, e.tender, "bid_no_bid", true)
	asReplica(t, "UPDATE stage SET ended_at = now() WHERE id = '"+ended.String()+"'")
	_, _, err := e.take("d1", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &ended})
	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err), "an ended Stage")

	_, _, err = e.take("d2", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StepKey: new("BidDecision")})
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err), "a step key needs its Stage")
	idle := insertStage(t, e.id.TenantID, e.tender, "bid_no_bid", false)
	_, _, err = e.take("d3", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &idle, StepKey: new("BidDecision")})
	assert.Equal(t, "STEP_NOT_OPEN", codeName(t, err), "a Stage with no workflow instance has no open step")
}

func TestDecisionWithARedactedRationaleHasNoText(t *testing.T) {
	e := newDecisionEnv(t, "")
	got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	asReplica(t, "UPDATE decision_record SET protected = 'redacted' WHERE id = '"+got.ID.String()+"'")
	read, err := e.svc.Get(e.ctx, e.id, e.tender, got.ID)
	require.NoError(t, err)
	assert.Nil(t, read.Rationale, "an erased rationale reads as null (§7.4.3 step 2)")
}

// completeStepAbsorbs is why the failures of the step completion that follows a committed decision are not returned: the
// decision stands and the step is repaired later (§7.4.9).
const completeStepAbsorbs = "the step is completed after the decision committed"

func TestTakingAStepDecisionReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newDecisionEnvWith(t, "", f)
		stage := insertStage(t, e.id.TenantID, e.tender, "bid_no_bid", true)
		var instance uuid.UUID
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
		e.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "BidDecision", Holders: []uuid.UUID{e.id.UserID}}}
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			_, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
			return err
		}}
	}, map[string]string{
		"steps.Task": completeStepAbsorbs, "steps.CompleteTask": completeStepAbsorbs, "seal.SetStepTask": completeStepAbsorbs,
		"seal.SetStepCompleted": completeStepAbsorbs, "tenders.Stage#3": completeStepAbsorbs, "engine.OpenSteps#2": completeStepAbsorbs,
		"TenderStore.Stage#3": completeStepAbsorbs,
	}, map[string]errcode.Code{"tenders.Stage#1": errcode.DecisionReferenceInvalid, "TenderStore.Stage#1": errcode.DecisionReferenceInvalid})
}

func TestTakingADecisionWithSlotsReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newDecisionEnvWith(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`, f)
		_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits) VALUES ($1, $2)`, e.id.TenantID,
			`[{"decision_kind":"bid","min_value":"1000000","approver_role":"board"}]`)
		require.NoError(t, err)
		_, err = admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value = 2500000, estimated_value_currency = 'AED' WHERE id = $1`, e.tender)
		require.NoError(t, err)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			_, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
			return err
		}}
	}, nil, nil)
}

func TestCancellingAndClosingOverAwaitingDecisionsReturnEveryStoreFailure(t *testing.T) {
	approvals := `{"bid":[{"department_id":"` + engDept.String() + `","role_level":"approver"}]}`
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newDecisionEnvWith(t, approvals, f)
		awaiting, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
		require.NoError(t, err)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			_, _, err := e.svc.Cancel(e.ctx, e.id, &write.Key{Value: "c", Fingerprint: "c"}, e.tender, awaiting.ID, awaiting.RecordVersion)
			return err
		}}
	}, nil, nil)
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newDecisionEnvWith(t, approvals, f)
		_, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
		require.NoError(t, err)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			_, _, err := e.take("withdraw", svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw"})
			return err
		}}
	}, nil, nil)
}

func TestReadingDecisionsReturnsEveryStoreFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newDecisionEnvWith(t, "", f)
		got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
		require.NoError(t, err)
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			if _, err := e.svc.Get(e.ctx, e.id, e.tender, got.ID); err != nil {
				return err
			}
			_, _, err := e.svc.List(e.ctx, e.id, e.tender, portseal.DecisionFilter{Limit: 5})
			return err
		}}
	}, nil, nil)
}

// decisionKinds are decisions whose sealing moves a Stage of their own beside the Tender.
var decisionKinds = []struct {
	name    string
	state   string
	stage   string
	input   svcseal.TakeInput
	tender  string
	stageTo string
}{
	{"a no-bid", "assessing", "bid_no_bid", svcseal.TakeInput{Kind: sealing.KindNoBid, Outcome: "no_bid"}, "declined", "no_bid"},
	{"a withdrawal with a bid being prepared", "active", "bid_preparation", svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw"}, "withdrawn", "withdrawn"},
	{"an approved strategy", "active", "tender_strategy", svcseal.TakeInput{Kind: sealing.KindStrategyApproval, Outcome: "approved"}, "active", "approved"},
	{"a declined expression of interest", "assessing", "expression_of_interest", svcseal.TakeInput{Kind: sealing.KindEOIResponse, Outcome: "decline"}, "declined", "declined"},
	{"a declined prequalification", "assessing", "prequalification", svcseal.TakeInput{Kind: sealing.KindPrequalificationPursue, Outcome: "decline"}, "declined", "declined"},
}

func TestSealedDecisionsMoveTheStageOfTheirKind(t *testing.T) {
	for _, k := range decisionKinds {
		t.Run(k.name, func(t *testing.T) {
			e := newDecisionEnv(t, "")
			setTenderState(t, e.tender, k.state)
			stage := insertStage(t, e.id.TenantID, e.tender, k.stage, false)
			got, _, err := e.take("d", k.input)
			require.NoError(t, err)
			assert.Equal(t, sealing.DecisionSealed, got.State)
			assert.Equal(t, k.tender, tenderState(t, e.tender))
			assert.Equal(t, k.stageTo, respStageState(t, stage), "the decision's own Stage moves to "+k.stageTo)
		})
	}
}

func TestSealingOtherDecisionKindsReturnsEveryStoreFailure(t *testing.T) {
	for _, k := range decisionKinds {
		t.Run(k.name, func(t *testing.T) {
			sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
				e := newDecisionEnvWith(t, "", f)
				setTenderState(t, e.tender, k.state)
				insertStage(t, e.id.TenantID, e.tender, k.stage, false)
				insertStage(t, e.id.TenantID, e.tender, "generic", false)
				return failureScenario{writes: tenderWrites(t, e.tender), steps: true, run: func() error {
					_, _, err := e.take("d", k.input)
					return err
				}}
			}, map[string]string{
				"steps": completeStepAbsorbs, "engine": completeStepAbsorbs, "seal.SetStepTask": completeStepAbsorbs,
				"seal.SetStepCompleted": completeStepAbsorbs, "tenders.Stage#3": completeStepAbsorbs, "TenderStore.Stage": completeStepAbsorbs,
			}, nil)
		})
	}
}
