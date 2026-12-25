//go:build integration

package postgres_test

import (
	"cmp"
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	platformseal "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/seal"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	lchttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	sealmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// decisionKeys signs with a fixed signature; decisionStamps answers a fixed token.
type decisionKeys struct {
	signs int
	// digest is the last digest signed.
	digest []byte
	// down fails every signature.
	down error
	// onSign runs once, at the start of a signature, between the claim of the key and the effect.
	onSign func()
}

func (k *decisionKeys) Sign(_ context.Context, _ uuid.UUID, _ int, digest []byte) ([]byte, int, error) {
	if f := k.onSign; f != nil {
		k.onSign = nil
		f()
	}
	if k.down != nil {
		return nil, 0, k.down
	}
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

// releaseHook runs after once, when a transaction that released an idempotency key has committed.
type releaseHook struct {
	port.Transactor
	port.IdempotencyStore
	after    func()
	released bool
}

func (h *releaseHook) Release(ctx context.Context, tenantID uuid.UUID, key string) error {
	err := h.IdempotencyStore.Release(ctx, tenantID, key)
	h.released = err == nil
	return err
}

func (h *releaseHook) RunInTx(ctx context.Context, fn func(context.Context) error) error {
	err := h.Transactor.RunInTx(ctx, fn)
	if f := h.after; err == nil && h.released && f != nil {
		h.after = nil
		f()
	}
	return err
}

type decisionEnv struct {
	svc      *svcseal.Decisions
	released *releaseHook
	// granted names the restricted Tenders the batch grant check gives approve level.
	granted map[uuid.UUID]bool
	// grantAt, when set, is the level those Tenders' grant has instead of approve.
	grantAt access.Level
	// grantUntil, when set, is when those Tenders' grant expires.
	grantUntil *time.Time
	keys       *decisionKeys
	limit      *int
	// onEntitlements runs once, while the checks of a bid read the entitlements and before its key is claimed.
	onEntitlements func()
	// inactive makes the tenant's entitlements answer a state that takes no new bid.
	inactive bool
	id       identity.Identity
	tender   uuid.UUID
	ctx      context.Context
	engine   *fakeEngine
	roles    *decisionRoles
	// hook runs a function just before the Tender row lock of a write, where a concurrent writer can slip in.
	hook *lockHook
	// acl is the grant list a restricted Tender's recipients are read from.
	acl *fakeACL
	// tenders and lcStore are the lifecycle service and store the decision service moves the Tender through.
	tenders *svclc.Tenders
	lcStore *pglc.Store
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

// limitsUpsert and limitsAndBaseUpsert let a test's own limits replace the empty list its env gave the tenant.
const (
	limitsUpsert        = ` ON CONFLICT (tenant_id) DO UPDATE SET approval_limits = EXCLUDED.approval_limits`
	limitsAndBaseUpsert = limitsUpsert + `, base_currency = EXCLUDED.base_currency`
)

// noApprovalLimits gives the tenant a settings row with no approval limits, so a decision needs only the approvals the
// test sets: a tenant without a row has the default limits (LLD §7.6.14 step 1).
func noApprovalLimits(t *testing.T, tenant uuid.UUID) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits) VALUES ($1, '[]')`+limitsUpsert, tenant)
	require.NoError(t, err)
}

func newDecisionEnv(t *testing.T, approvals string) *decisionEnv {
	t.Helper()
	return newDecisionEnvWith(t, approvals, nil)
}

// newDecisionEnvWith builds the service with its ports wrapped by f, when f is set.
func newDecisionEnvWith(t *testing.T, approvals string, f *faults) *decisionEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	withEstimate(t, tender)
	noApprovalLimits(t, tenant)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	released := &releaseHook{Transactor: tx, IdempotencyStore: pgidem.NewStore()}
	writes := write.NewRunner(released, wrapped[port.IdempotencyStore](t, f, "idem", mocks.NewMockIdempotencyStore, port.IdempotencyStore(released)))
	e := &decisionEnv{released: released, keys: &decisionKeys{}, roles: &decisionRoles{}, tender: tender, ctx: asTenant(tenant), granted: map[uuid.UUID]bool{},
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
					out[i] = access.Grant{Level: cmp.Or(e.grantAt, access.LevelApprove), ExpiresAt: e.grantUntil}
				}
			}
			return out, nil
		}).AnyTimes()
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store),
		wrapped[portlc.Store](t, f, "TenderStore", lifecyclemocks.NewMockStore, portlc.Store(store)),
		wrapped[port.EvidenceLog](t, f, "TenderEvidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()),
		wrapped[port.Outbox](t, f, "TenderOutbox", mocks.NewMockOutbox, postgres.NewOutbox()), writes, openCrypto{})
	e.acl = &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{}}
	tenders.WithGrantList(e.acl)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(decisionProfile(t, approvals), nil).AnyTimes()
	ents := mocks.NewMockEntitlementSource(ctrl)
	ents.EXPECT().Get(gomock.Any(), tenant).DoAndReturn(func(context.Context, uuid.UUID) (port.Entitlements, error) {
		if f := e.onEntitlements; f != nil {
			e.onEntitlements = nil
			f()
		}
		if e.inactive {
			return port.Entitlements{State: "suspended"}, nil
		}
		return port.Entitlements{State: "active", ConcurrentTenderLimit: e.limit}, nil
	}).AnyTimes()
	e.hook = &lockHook{TenderAccess: svclc.NewGate(tenders)}
	e.svc = svcseal.NewDecisions(svcseal.DecisionDeps{
		Grants: wrapped[port.Grants](t, f, "grants", mocks.NewMockGrants, port.Grants(grants)), Refs: pgseal.NewStore(pool),
		Tx: tx, Store: wrapped[portseal.DecisionStore](t, f, "seal", sealmocks.NewMockDecisionStore, pgseal.NewStore(pool)),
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
		Sealer:       newRecordSealer(e.keys, decisionStamps{}), Crypto: wrapped[port.Encrypter](t, f, "crypto", mocks.NewMockEncrypter, port.Encrypter(openCrypto{})),
		Evidence: wrapped[port.EvidenceLog](t, f, "evidence", mocks.NewMockEvidenceLog, port.EvidenceLog(pgevidence.NewLog())),
		Outbox:   wrapped[port.Outbox](t, f, "outbox", mocks.NewMockOutbox, port.Outbox(postgres.NewOutbox())),
		Writes:   writes, Lease: 10 * time.Second,
	})
	tenders.WithDecisions(e.svc)
	e.tenders, e.lcStore = tenders, store
	return e
}

// withEstimate gives the Tender the estimated value a bid decision needs (§7.4.2 step 13).
func withEstimate(t *testing.T, tender uuid.UUID) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value = 100000, estimated_value_currency = 'AED' WHERE id = $1`, tender)
	require.NoError(t, err)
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
	version, profile := sealColumns(t, "decision_record", got.ID)
	assert.Equal(t, 1, version, "the seal's format version is stored")
	assert.Equal(t, "platform", profile, "the seal's timestamp authority profile is stored")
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
	rebuilt, err := platformseal.Canonical(svcseal.CanonicalRecord(got.Decision, risk))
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

func TestBidLimitCountsActiveAndHeldFromActiveOnly(t *testing.T) {
	e := newDecisionEnv(t, "")
	one := 1
	e.limit = &one
	db := admin(t)
	seedTender(t, db, e.id.TenantID, "submitted", nil)
	heldFromSubmitted := seedTender(t, db, e.id.TenantID, "submitted", nil)
	_, err := db.Exec(context.Background(), `UPDATE tender SET state = 'on_hold' WHERE id = $1`, heldFromSubmitted)
	require.NoError(t, err)

	_, _, err = e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err, "Submitted Tenders, held or not, do not count toward the limit (§2.1.5)")
	assert.Equal(t, "active", tenderState(t, e.tender))
}

func TestBidLimitCountsATenderHeldFromActive(t *testing.T) {
	e := newDecisionEnv(t, "")
	one := 1
	e.limit = &one
	seedTender(t, admin(t), e.id.TenantID, "on_hold", nil)

	_, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	assert.Equal(t, "TENDER_LIMIT_REACHED", codeName(t, err), "a Tender held from Active keeps its place in the count (§2.1.5)")
	assert.Equal(t, "assessing", tenderState(t, e.tender))
}

func TestBidDecisionNeedsAnEstimate(t *testing.T) {
	e := newDecisionEnv(t, "")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value = NULL, estimated_value_currency = NULL WHERE id = $1`, e.tender)
	require.NoError(t, err)

	_, _, err = e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	assert.Equal(t, "ESTIMATE_REQUIRED", codeName(t, err), "a bid decision needs an estimated value, with or without a limit (§7.4.2 step 13)")
	assert.Equal(t, "assessing", tenderState(t, e.tender))

	_, _, err = e.take("no-bid", svcseal.TakeInput{Kind: sealing.KindNoBid, Outcome: "no_bid"})
	require.NoError(t, err, "a no-bid decision needs no estimate")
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

func TestRejectionRefusesAnApprovalEntryNamingNoDepartment(t *testing.T) {
	e := newDecisionEnv(t, `{"reject":[{"department_id":"not-a-department","role_level":"approver"}]}`)
	setTenderState(t, e.tender, "received")
	err := e.svc.Reject(e.ctx, e.id, &write.Key{Value: "r0", Fingerprint: "r0"}, e.tender, "Out of scope.", new("not_our_sector"))
	assert.Equal(t, "PROFILE_UNRESOLVABLE", codeName(t, err), "a rejection is never sealed without the approver it cannot read (§7.4.2 step 14)")
	assert.Equal(t, "received", tenderState(t, e.tender))
	assert.Zero(t, sealingKeyRows(t, e.id.TenantID, "r0"), "the refusal comes before the key is claimed")
}

func TestDecisionRefusesAnApprovalEntryWithAnUnknownRoleLevel(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"director"}]}`)
	_, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	assert.Equal(t, "PROFILE_UNRESOLVABLE", codeName(t, err), "an approval entry whose level is not preparator, reviewer or approver cannot make a slot (§7.4.2 step 14)")
	assert.Equal(t, "assessing", tenderState(t, e.tender))
}

func TestDecisionWithSlotsAwaitsApproval(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits, base_currency) VALUES ($1, $2, 'AED')`+limitsAndBaseUpsert, e.id.TenantID,
		`[{"decision_kind":"bid","min_value":"1000000","approver_role":"board"},{"decision_kind":"price","min_value":"1","approver_role":"cfo"}]`)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value = 2500000, estimated_value_currency = 'AED' WHERE id = $1`, e.tender)
	require.NoError(t, err)

	got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionAwaiting, got.State)
	assert.Equal(t, "2500000.00", got.Inputs["compared_value"], "the value the limits compared (§7.4.2 step 15)")
	assert.Equal(t, "AED", got.Inputs["compared_value_currency"])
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
	conflict, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, got.RecordVersion, conflict.Extensions["current_record_version"], "§10.3")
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

func TestBidValueLimitRefusesAValueItCannotCompare(t *testing.T) {
	cases := []struct {
		name, base, currency, want string
	}{
		{"no base currency set", "NULL", "AED", "CURRENCY_RATE_UNAVAILABLE"},
		{"an estimate in another currency", "'AED'", "USD", "CURRENCY_RATE_UNAVAILABLE"},
		{"an estimate in the base currency below the limit", "'AED'", "AED", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionEnv(t, "")
			_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits, base_currency) VALUES ($1, $2, `+tc.base+`)`+limitsAndBaseUpsert,
				e.id.TenantID, `[{"decision_kind":"bid","min_value":"1000000","approver_role":"board"}]`)
			require.NoError(t, err)
			_, err = admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value_currency = $2 WHERE id = $1`, e.tender, tc.currency)
			require.NoError(t, err)

			got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
			if tc.want != "" {
				assert.Equal(t, tc.want, codeName(t, err), "a value limit is never skipped (§2.12.2)")
				assert.Equal(t, "assessing", tenderState(t, e.tender))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, sealing.DecisionSealed, got.State, "an estimate below the limit makes no slot")
		})
	}
}

func TestContractRiskBandsAreRiskScoreLimits(t *testing.T) {
	cases := []struct {
		score string
		want  []string
	}{
		{"40.00", nil},
		{"40.01", []string{"director"}},
		{"60.00", []string{"director"}},
		{"60.01", []string{"director", "managing_director"}},
	}
	for _, tc := range cases {
		t.Run("score "+tc.score, func(t *testing.T) {
			e := newDecisionEnv(t, "")
			_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits) VALUES ($1, $2)`+limitsUpsert, e.id.TenantID,
				`[{"decision_kind":"bid","min_risk_score":40,"approver_role":"director"},{"decision_kind":"bid","min_risk_score":60,"approver_role":"managing_director"}]`)
			require.NoError(t, err)
			insertRiskProfile(t, e.id.TenantID, e.tender, tc.score)

			got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
			require.NoError(t, err, "risk-score limits need no base currency")
			var roles []string
			for _, s := range got.Slots {
				roles = append(roles, *s.ApproverRole)
			}
			assert.Equal(t, tc.want, roles, "40 or below acceptable, above 40 a Director, above 60 the Managing Director too (§2.12.5)")
		})
	}
}

func TestBidAboveTheValueAndTheRiskLimits_OneDirectorAndOneManagingDirectorApprove_Seals(t *testing.T) {
	e := newDecisionEnv(t, "")
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits, base_currency) VALUES ($1, $2, 'AED')`+limitsAndBaseUpsert,
		e.id.TenantID, `[{"decision_kind":"bid","min_value":"5000000","approver_role":"director"},{"decision_kind":"bid","min_value":"20000000","approver_role":"managing_director"},
			{"decision_kind":"bid","min_risk_score":40,"approver_role":"director"},{"decision_kind":"bid","min_risk_score":60,"approver_role":"managing_director"}]`)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value = 25000000, estimated_value_currency = 'AED' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	insertRiskProfile(t, e.id.TenantID, e.tender, "65.00")

	d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	require.Len(t, d.Slots, 2, "two limits that name one approver make one slot (§7.4.2 step 14)")
	first, err := e.approve(e.approver([]string{"director"}, identity.LevelNone), "director", d, nil)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionAwaiting, first.State)
	got, err := e.approve(e.approver([]string{"managing_director"}, identity.LevelNone), "managing", d, nil)

	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionSealed, got.State, "a company with one Managing Director can approve its largest bids")
}

func TestBidInAnotherCurrencyIsComparedAtTheCompanysRate(t *testing.T) {
	cases := []struct {
		name, rate, converted string
		slots                 int
	}{
		{"50 million rupees worth 2.2 million dirhams", "0.044", "2200000.00", 0},
		{"50 million rupees worth exactly the limit", "0.1", "5000000.00", 0},
		{"50 million rupees worth more than the limit", "0.1001", "5005000.00", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionEnv(t, "")
			valueLimit(t, e, "bid", "5000000")
			_, err := admin(t).Exec(context.Background(), `UPDATE tenant_settings SET exchange_rates = $2::jsonb WHERE tenant_id = $1`, e.id.TenantID,
				`[{"currency":"INR","rate":"`+tc.rate+`","as_of":"2026-12-01","source":"Finance"}]`)
			require.NoError(t, err)
			_, err = admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value = 50000000, estimated_value_currency = 'INR' WHERE id = $1`, e.tender)
			require.NoError(t, err)

			got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
			require.NoError(t, err)
			assert.Len(t, got.Slots, tc.slots, "a Director limit of AED 5,000,000 compares dirhams with dirhams (§2.12.2)")
			assert.Equal(t, "50000000.00", got.Inputs["compared_value"])
			assert.Equal(t, "INR", got.Inputs["compared_value_currency"])
			assert.Equal(t, tc.converted, got.Inputs["converted_value"])
			assert.Equal(t, "AED", got.Inputs["converted_value_currency"])
			stored, err := e.svc.Get(e.ctx, e.id, e.tender, got.ID)
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"currency": "INR", "rate": tc.rate, "as_of": "2026-12-01", "source": "Finance"}, stored.Inputs["exchange_rate"],
				"the decision keeps the rate it was taken with")
		})
	}
}

// sealingCancelBid takes a bid decision that waits for the engineering approver alone.
func sealingCancelBid(t *testing.T, f *faults) (*decisionEnv, svcseal.Decision) {
	t.Helper()
	e := newDecisionEnvWith(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`, f)
	d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionAwaiting, d.State)
	return e, d
}

func (e *decisionEnv) sealingCancel(key string, d svcseal.Decision) (svcseal.Decision, bool, error) {
	return e.svc.Cancel(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, d.ID, d.RecordVersion)
}

// sealingDecisionColumns reads the stored state and protected column of a decision.
func sealingDecisionColumns(t *testing.T, id uuid.UUID) (state, protected string) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, protected FROM decision_record WHERE id = $1`, id).Scan(&state, &protected))
	return state, protected
}

func sealingEntryCount(t *testing.T, tender uuid.UUID, entryType string) int {
	t.Helper()
	n := 0
	for _, got := range entryTypes(t, tender) {
		if got == entryType {
			n++
		}
	}
	return n
}

func sealingKeyRows(t *testing.T, tenant uuid.UUID, key string) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key).Scan(&n))
	return n
}

func TestDecisionCancel_AwaitingDecision_AppendsTheEvidenceEntryInTheCancelTransaction(t *testing.T) {
	f := newFaults()
	e, d := sealingCancelBid(t, f)
	f.armed = true

	got, replayed, err := e.sealingCancel("cancel", d)
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, sealing.DecisionCancelled, got.State)

	assert.Equal(t, 1, sealingEntryCount(t, e.tender, sealing.EntryDecisionCancelled), "one entry on the Tender chain (§7.4.7 step 3)")
	var decisionID, reason, actor string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload ->> 'decision_id', payload ->> 'reason', actor_subject_id::text
		FROM evidence_log WHERE chain_key = $1 AND entry_type = $2`, e.tender, sealing.EntryDecisionCancelled).Scan(&decisionID, &reason, &actor))
	assert.Equal(t, d.ID.String(), decisionID)
	assert.Equal(t, sealing.CancelByAuthor, reason)
	assert.Equal(t, e.id.UserID.String(), actor)

	inTx := map[string]bool{}
	for _, c := range f.calls {
		inTx[c.id] = c.inTx
	}
	require.Contains(t, inTx, "seal.CancelByAuthor#1")
	require.Contains(t, inTx, "evidence.Append#1")
	assert.True(t, inTx["seal.CancelByAuthor#1"], "the cancel update runs in the transaction")
	assert.True(t, inTx["evidence.Append#1"], "the evidence entry is appended in the same transaction")
}

func TestDecisionCancel_StoredRationale_AnswersTheDecryptedText(t *testing.T) {
	f := newFaults()
	e, d := sealingCancelBid(t, f)
	_, stored := sealingDecisionColumns(t, d.ID)
	require.NotEqual(t, "Strong fit with our pipeline.", stored, "the column holds the ciphertext")
	f.armed = true

	got, _, err := e.sealingCancel("cancel", d)
	require.NoError(t, err)
	require.NotNil(t, got.Rationale)
	assert.Equal(t, "Strong fit with our pipeline.", *got.Rationale, "§16.16 rule 5")
	assert.True(t, sealingCalled(f, "crypto.Decrypt"))
}

func TestDecisionCancel_DecisionOfAnotherTenderOrTenant_AnswersNotFound(t *testing.T) {
	rules := `{"bid":[{"department_id":"` + engDept.String() + `","role_level":"approver"}]}`
	t.Run("a decision of another Tender of the tenant", func(t *testing.T) {
		e := newDecisionEnv(t, rules)
		other := uuid.New()
		require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), other, e.id.TenantID))
		setTenderState(t, other, "assessing")
		withEstimate(t, other)
		foreign, _, err := e.svc.Take(e.ctx, e.id, &write.Key{Value: "o1", Fingerprint: "o1"}, other,
			svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", Rationale: "Fit."})
		require.NoError(t, err)
		require.Equal(t, sealing.DecisionAwaiting, foreign.State)

		_, _, err = e.svc.Cancel(e.ctx, e.id, &write.Key{Value: "m1", Fingerprint: "m1"}, e.tender, foreign.ID, foreign.RecordVersion)
		assert.Equal(t, "DECISION_NOT_FOUND", codeName(t, err), "the decision is of another Tender (§7.4.7 step 1)")
		state, _ := sealingDecisionColumns(t, foreign.ID)
		assert.Equal(t, string(sealing.DecisionAwaiting), state, "the other Tender's decision is untouched")
		assert.Zero(t, sealingEntryCount(t, other, sealing.EntryDecisionCancelled))
	})
	t.Run("a decision of another tenant", func(t *testing.T) {
		e, rival := newDecisionEnv(t, rules), newDecisionEnv(t, rules)
		foreign, _, err := rival.take("o1", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
		require.NoError(t, err)

		_, _, err = e.svc.Cancel(e.ctx, e.id, &write.Key{Value: "m2", Fingerprint: "m2"}, e.tender, foreign.ID, foreign.RecordVersion)
		assert.Equal(t, "DECISION_NOT_FOUND", codeName(t, err), "row-level security hides the other tenant's decision")
		state, _ := sealingDecisionColumns(t, foreign.ID)
		assert.Equal(t, string(sealing.DecisionAwaiting), state)
	})
}

func TestDecisionCancel_SealedDecision_RefusesNotAwaitingApproval(t *testing.T) {
	e := newDecisionEnv(t, "")
	sealed, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionSealed, sealed.State)

	_, _, err = e.sealingCancel("cancel", sealed)
	assert.Equal(t, "DECISION_NOT_AWAITING_APPROVAL", codeName(t, err), "§7.4.7 step 2")
	state, _ := sealingDecisionColumns(t, sealed.ID)
	assert.Equal(t, string(sealing.DecisionSealed), state)
	assert.Zero(t, sealingEntryCount(t, e.tender, sealing.EntryDecisionCancelled))
	assert.Zero(t, sealingKeyRows(t, e.id.TenantID, "cancel"), "the refusal released the key")
}

func TestDecisionCancel_RacingRival_LoserAnswers409(t *testing.T) {
	cases := []struct {
		name string
		// rival runs just before the cancel takes the Tender lock.
		rival   func(t *testing.T, e *decisionEnv, d svcseal.Decision)
		code    string
		state   string
		cancels int
	}{
		{"a second cancel wins", func(t *testing.T, e *decisionEnv, d svcseal.Decision) {
			_, _, err := e.sealingCancel("rival", d)
			require.NoError(t, err)
		}, "DECISION_NOT_AWAITING_APPROVAL", "cancelled", 1},
		{"an approval of the last slot wins", func(t *testing.T, e *decisionEnv, d svcseal.Decision) {
			_, err := e.approve(e.approver(nil, identity.LevelApprover), "rival", d, nil)
			require.NoError(t, err)
		}, "DECISION_NOT_AWAITING_APPROVAL", "sealed", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, d := sealingCancelBid(t, nil)
			ran := false
			e.hook.before = func() {
				ran = true
				tc.rival(t, e, d)
			}

			_, _, err := e.sealingCancel("cancel", d)
			require.True(t, ran, "the rival finished between the cancel's checks and its lock")
			assert.Equal(t, tc.code, codeName(t, err), "the locked read decides (§7.4.7 step 2, §10.3 rule 4)")
			state, _ := sealingDecisionColumns(t, d.ID)
			assert.Equal(t, tc.state, state, "the rival's outcome stands")
			assert.Equal(t, tc.cancels, sealingEntryCount(t, e.tender, sealing.EntryDecisionCancelled))
			assert.Zero(t, sealingKeyRows(t, e.id.TenantID, "cancel"), "the loser's key claim rolled back")
		})
	}
}

func TestDecisionCancel_FailingCall_ReturnsThePlainErrorAndCommitsAsTheCallOrderSays(t *testing.T) {
	cases := []struct {
		name   string
		target string
		// committed is whether the cancel had committed when the call failed.
		committed bool
	}{
		{"the Tender lock fails", "tenders.Lock#1", false},
		{"the decision read fails", "seal.Decision#1", false},
		{"the cancel update fails", "seal.CancelByAuthor#1", false},
		{"the evidence append fails", "evidence.Append#1", false},
		{"the response re-read fails", "seal.Decision#2", true},
		{"the rationale decryption fails", "crypto.Decrypt#1", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFaults()
			e, d := sealingCancelBid(t, f)
			f.target, f.armed = tc.target, true

			_, _, err := e.sealingCancel("cancel", d)
			require.ErrorIs(t, err, errInjected)
			_, coded := errcode.As(err)
			assert.False(t, coded, "a plain error carries no code of its own, so the route answers 500 INTERNAL_ERROR")
			wantState, wantEntries, wantKeyRows := string(sealing.DecisionAwaiting), 0, 0
			if tc.committed {
				wantState, wantEntries, wantKeyRows = string(sealing.DecisionCancelled), 1, 1
			}
			state, _ := sealingDecisionColumns(t, d.ID)
			assert.Equal(t, wantState, state)
			assert.Equal(t, wantEntries, sealingEntryCount(t, e.tender, sealing.EntryDecisionCancelled))
			assert.Equal(t, wantKeyRows, sealingKeyRows(t, e.id.TenantID, "cancel"), "the key claim commits or rolls back with the cancel")
		})
	}
}

// sealingRereadHook runs a function just before the at-th Tender load, which is the response re-read of a cancel.
type sealingRereadHook struct {
	portlc.TenderAccess
	at, loads int
	before    func()
}

func (h *sealingRereadHook) Load(ctx context.Context, id identity.Identity, tenderID uuid.UUID, need access.Level, strong bool) (lifecycle.Tender, error) {
	h.loads++
	if h.loads == h.at && h.before != nil {
		h.before()
	}
	return h.TenderAccess.Load(ctx, id, tenderID, need, strong)
}

func TestDecisionCancel_ResponseRereadFindsNoDecisionOfTheTender_Answers404AfterTheCommit(t *testing.T) {
	cases := []struct {
		name   string
		damage func(id uuid.UUID) string
	}{
		{"the decision is gone", func(id uuid.UUID) string { return "DELETE FROM decision_record WHERE id = '" + id.String() + "'" }},
		{"the decision moved to another Tender", func(id uuid.UUID) string {
			return "UPDATE decision_record SET tender_id = '" + uuid.NewString() + "' WHERE id = '" + id.String() + "'"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, d := sealingCancelBid(t, nil)
			hook := &sealingRereadHook{TenderAccess: e.hook.TenderAccess, at: 2}
			hook.before = func() { asReplica(t, tc.damage(d.ID)) }
			e.hook.TenderAccess = hook

			_, _, err := e.sealingCancel("cancel", d)
			require.Equal(t, 2, hook.loads, "the re-read loaded the Tender again")
			assert.Equal(t, "DECISION_NOT_FOUND", codeName(t, err), "§7.4.23 step 1")
			assert.Equal(t, 1, sealingEntryCount(t, e.tender, sealing.EntryDecisionCancelled), "the cancel committed before the re-read")
		})
	}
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
	assert.Equal(t, "DECISION_NOT_ALLOWED_IN_STATE", codeName(t, err), "a revised offer needs Submitted (§7.4.2 step 9)")
	_, _, err = e.take("ro-bad", svcseal.TakeInput{Kind: sealing.KindRevisedOffer, Outcome: "approved"})
	assert.Equal(t, "DECISION_OUTCOME_INVALID", codeName(t, err), "an outcome the kind does not have is refused first")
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

func TestStageStepIsDecidedWhileADecisionNamesItAndIsNotCancelled(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	stage := insertStage(t, e.id.TenantID, e.tender, "bid_no_bid", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
	e.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "BidDecision", Holders: []uuid.UUID{e.id.UserID}}}
	store := pgseal.NewStore(tenantPool(t, postgres.RoleApp))
	decided := func(stage uuid.UUID, key string) bool {
		got, err := store.StepDecided(e.ctx, e.id.TenantID, e.tender, stage, key)
		require.NoError(t, err)
		return got
	}
	assert.False(t, decided(stage, "BidDecision"), "no decision names the step yet")

	got, _, err := e.take("d1", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")})
	require.NoError(t, err)
	assert.True(t, decided(stage, "BidDecision"), "a decision awaiting approval holds its step")
	assert.False(t, decided(stage, "Other"), "another step of the Stage is free")
	assert.False(t, decided(uuid.New(), "BidDecision"), "the same key on another Stage is free")

	_, _, err = e.svc.Cancel(e.ctx, e.id, &write.Key{Value: "c1", Fingerprint: "c1"}, e.tender, got.ID, got.RecordVersion)
	require.NoError(t, err)
	assert.False(t, decided(stage, "BidDecision"), "a cancelled decision frees its step")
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

// sealingRejectGrants answers every caller on every Tender with the grant or the error the test sets.
type sealingRejectGrants struct {
	grant access.Grant
	err   error
}

func (g *sealingRejectGrants) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return g.grant, g.err
}

func (g *sealingRejectGrants) BatchCheck(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
	out := make([]access.Grant, len(pairs))
	for i := range out {
		out[i] = g.grant
	}
	return out, g.err
}

// sealingRejectKeys counts the signatures asked of it. before runs at the start of each, with its number, where a
// rival request can slip in between the key claim and the effect; its error fails the signature.
type sealingRejectKeys struct {
	*decisionKeys
	calls  int
	before func(n int) error
}

func (k *sealingRejectKeys) Sign(ctx context.Context, tenantID uuid.UUID, version int, digest []byte) ([]byte, int, error) {
	k.calls++
	if k.before != nil {
		if err := k.before(k.calls); err != nil {
			return nil, 0, err
		}
	}
	return k.decisionKeys.Sign(ctx, tenantID, version, digest)
}

// sealingRejectStamps answers a fixed token, or its error.
type sealingRejectStamps struct{ err error }

func (s sealingRejectStamps) Stamp(context.Context, []byte) ([]byte, time.Time, error) {
	if s.err != nil {
		return nil, time.Time{}, s.err
	}
	return []byte("token"), time.Now(), nil
}

// sealingRejectTriggers records the sealed decisions the stage trigger check was asked about.
type sealingRejectTriggers struct{ decisions []string }

func (s *sealingRejectTriggers) DocumentRole(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string) {
}

func (s *sealingRejectTriggers) KeyFields(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, []portlc.KeyFieldValue) {
}

func (s *sealingRejectTriggers) Decision(_ context.Context, _, _, decisionID uuid.UUID, kind string) {
	s.decisions = append(s.decisions, kind+":"+decisionID.String())
}

type sealingRejectOpts struct {
	keys     *sealingRejectKeys
	stamps   port.Timestamps
	grants   *sealingRejectGrants
	faults   *faults
	triggers portlc.StageTriggers
	// approvals is the profile's approvers by decision kind; crypto replaces the pass-through cipher.
	approvals string
	crypto    *sealingCrypto
}

// sealingRejectEnv is the intake rejection route over the real Tender and Decisions services, on a Received Tender.
type sealingRejectEnv struct {
	svc    *svcseal.Decisions
	api    *httpAPI
	hook   *lockHook
	keys   *sealingRejectKeys
	grants *sealingRejectGrants
	id     identity.Identity
	tender uuid.UUID
}

func newSealingRejectEnv(t *testing.T, o sealingRejectOpts) *sealingRejectEnv {
	t.Helper()
	if o.keys == nil {
		o.keys = &sealingRejectKeys{decisionKeys: &decisionKeys{}}
	}
	if o.stamps == nil {
		o.stamps = sealingRejectStamps{}
	}
	if o.grants == nil {
		o.grants = &sealingRejectGrants{grant: access.Grant{Level: access.LevelApprove}}
	}
	if o.crypto == nil {
		o.crypto = &sealingCrypto{}
	}
	tenant, tender := acceptedTender(t)
	noApprovalLimits(t, tenant)
	asReplica(t, "UPDATE tender SET state = 'received' WHERE id = '"+tender.String()+"'")
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	f := o.faults
	store := pglc.NewStore(pool)
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, o.grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), writes, openCrypto{})
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(decisionProfile(t, o.approvals), nil).AnyTimes()
	ents := mocks.NewMockEntitlementSource(ctrl)
	ents.EXPECT().Get(gomock.Any(), tenant).Return(port.Entitlements{State: "active"}, nil).AnyTimes()
	engine := &fakeEngine{starts: map[uuid.UUID]error{}, started: map[uuid.UUID]uuid.UUID{}}
	e := &sealingRejectEnv{keys: o.keys, grants: o.grants, tender: tender, hook: &lockHook{TenderAccess: svclc.NewGate(tenders)},
		id: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}}
	e.svc = svcseal.NewDecisions(svcseal.DecisionDeps{
		Grants: o.grants, Tx: tx, Tenders: portlc.TenderAccess(e.hook), Roles: &decisionRoles{}, Engine: engine, Steps: engine,
		Store:    wrapped[portseal.DecisionStore](t, f, "seal", sealmocks.NewMockDecisionStore, portseal.DecisionStore(pgseal.NewStore(pool))),
		Moves:    wrapped[portlc.DecisionMoves](t, f, "moves", lifecyclemocks.NewMockDecisionMoves, portlc.DecisionMoves(tenders)),
		Failures: svclc.NewRecorder(store, pgevidence.NewLog(), "sealing"), Cited: pgdoc.NewStore(pool), Entitlements: ents, Profiles: profiles,
		Sealer: newRecordSealer(o.keys, o.stamps), Crypto: o.crypto,
		Evidence: wrapped[port.EvidenceLog](t, f, "evidence", mocks.NewMockEvidenceLog, port.EvidenceLog(pgevidence.NewLog())),
		Outbox:   wrapped[port.Outbox](t, f, "outbox", mocks.NewMockOutbox, port.Outbox(postgres.NewOutbox())),
		Writes:   writes, Lease: 10 * time.Minute,
	})
	tenders.WithDecisions(e.svc)
	if o.triggers != nil {
		e.svc.WithStageTriggers(o.triggers)
	}
	e.api = newHTTPAPI(t, lchttp.Routes(lchttp.Services{Tenders: tenders, Reject: e.svc.Reject}))
	return e
}

func sealingRejectBody() map[string]any {
	return map[string]any{"rationale": "Not our trade.", "reason_category": "scope"}
}

func (e *sealingRejectEnv) post(caller identity.Identity, tender uuid.UUID, key string, body map[string]any) *apiResponse {
	return e.api.do(caller, http.MethodPost, "/api/v1/tenders/"+tender.String()+"/rejection", body, "Idempotency-Key", key)
}

func (e *sealingRejectEnv) reject(key string) *apiResponse {
	return e.post(e.id, e.tender, key, sealingRejectBody())
}

func (e *sealingRejectEnv) restrict(t *testing.T) {
	t.Helper()
	asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
}

// sealingRejectState puts the Tender in the state the way a replica would, with the columns the state's checks tie to it.
func sealingRejectState(t *testing.T, tender uuid.UUID, state string) {
	t.Helper()
	held, terminal := "NULL", "NULL"
	switch state {
	case "on_hold":
		held = "'received'"
	case "rejected", "declined", "lost", "lapsed", "withdrawn":
		terminal = "now()"
	}
	asReplica(t, "UPDATE tender SET state = '"+state+"', held_from_state = "+held+", terminal_at = "+terminal+" WHERE id = '"+tender.String()+"'")
}

func sealingRejectRows(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM decision_record WHERE tender_id = $1`, tender).Scan(&n))
	return n
}

// sealingRejectKeyRow counts the key's rows, and those of them with an answer stored.
func sealingRejectKeyRow(t *testing.T, tenant uuid.UUID, key string) (rows, answered int) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*), count(response_status) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, key).Scan(&rows, &answered))
	return rows, answered
}

// requireSealingRejectUntouched requires that a refused rejection left the Tender in its state with no decision and no key row.
func requireSealingRejectUntouched(t *testing.T, e *sealingRejectEnv, state, key string) {
	t.Helper()
	assert.Equal(t, state, tenderState(t, e.tender))
	assert.Zero(t, sealingRejectRows(t, e.tender), "no decision was written")
	rows, _ := sealingRejectKeyRow(t, e.id.TenantID, key)
	assert.Zero(t, rows, "no key row was claimed")
	assert.Zero(t, e.keys.calls, "nothing was sealed")
}

func TestRejectionRoute_CallerWithoutTenderAdminRole_Answers403(t *testing.T) {
	cases := []struct {
		name  string
		roles []string
	}{
		{"no role", nil},
		{"a tenant admin who is not a tender admin", []string{identity.RoleTenantAdmin}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newSealingRejectEnv(t, sealingRejectOpts{})
			caller := e.id
			caller.Roles = tc.roles
			key := uuid.NewString()
			e.post(caller, e.tender, key, sealingRejectBody()).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
			requireSealingRejectUntouched(t, e, "received", key)
		})
	}
}

func TestRejectionRoute_ReasonCategoryNotAToken_Answers422(t *testing.T) {
	for name, category := range map[string]string{"empty": "", "of 65 characters": "a" + strings.Repeat("b", 64), "not snake case": "Not-A-Token", "a control character": "bad\u0001token"} {
		t.Run(name, func(t *testing.T) {
			e := newSealingRejectEnv(t, sealingRejectOpts{})
			key := uuid.NewString()
			e.post(e.id, e.tender, key, map[string]any{"rationale": "Not our trade.", "reason_category": category}).
				refused(t, http.StatusUnprocessableEntity, "REASON_CATEGORY_INVALID")
			requireSealingRejectUntouched(t, e, "received", key)
		})
	}
}

func TestRejectionRoute_TenderTheCallerCannotSee_Answers404(t *testing.T) {
	cases := []struct {
		name   string
		target func(t *testing.T, e *sealingRejectEnv) uuid.UUID
	}{
		{"a Tender that does not exist", func(*testing.T, *sealingRejectEnv) uuid.UUID { return uuid.New() }},
		{"a Tender of another tenant", func(t *testing.T, _ *sealingRejectEnv) uuid.UUID {
			_, other := acceptedTender(t)
			return other
		}},
		{"a restricted Tender the caller has no grant on", func(t *testing.T, e *sealingRejectEnv) uuid.UUID {
			e.restrict(t)
			e.grants.grant = access.Grant{}
			return e.tender
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newSealingRejectEnv(t, sealingRejectOpts{})
			target := tc.target(t, e)
			stateOf := func() string {
				var s string
				require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT coalesce(max(state::text), '') FROM tender WHERE id = $1`, target).Scan(&s))
				return s
			}
			stateBefore := stateOf()
			key := uuid.NewString()
			e.post(e.id, target, key, sealingRejectBody()).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			assert.Equal(t, stateBefore, stateOf(), "the Tender is left as it was")
			assert.Zero(t, sealingRejectRows(t, target), "no decision was written")
			rows, _ := sealingRejectKeyRow(t, e.id.TenantID, key)
			assert.Zero(t, rows, "no key row was claimed")
			assert.Zero(t, e.keys.calls, "nothing was sealed")
		})
	}
}

func TestRejectionRoute_RestrictedTenderGrantBelowApprove_Answers403(t *testing.T) {
	cases := []struct {
		name  string
		level access.Level
	}{
		{"a view grant", access.LevelView},
		{"an edit grant", access.LevelEdit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newSealingRejectEnv(t, sealingRejectOpts{})
			e.restrict(t)
			e.grants.grant = access.Grant{Level: tc.level}
			key := uuid.NewString()
			e.reject(key).refused(t, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT")
			requireSealingRejectUntouched(t, e, "received", key)
		})
	}
}

func TestRejectionRoute_RestrictedTenderACLServiceDown_Answers503(t *testing.T) {
	e := newSealingRejectEnv(t, sealingRejectOpts{})
	e.restrict(t)
	e.grants.err = errcode.New(errcode.TenderACLUnavailable, "")
	key := uuid.NewString()
	e.reject(key).refused(t, http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE")
	requireSealingRejectUntouched(t, e, "received", key)
}

func TestRejectionRoute_TenderNotReceived_Answers409AcceptanceNotReceived(t *testing.T) {
	for _, state := range []string{"rejected", "declined", "lost", "lapsed", "withdrawn", "on_hold"} {
		t.Run(state, func(t *testing.T) {
			e := newSealingRejectEnv(t, sealingRejectOpts{})
			sealingRejectState(t, e.tender, state)
			key := uuid.NewString()
			e.reject(key).refused(t, http.StatusConflict, "ACCEPTANCE_NOT_RECEIVED")
			requireSealingRejectUntouched(t, e, state, key)
		})
	}
}

func TestRejectionRoute_TenderLeavesReceivedBeforeTheLock_Answers409AndFreesTheKey(t *testing.T) {
	cases := []struct{ name, state string }{
		{"the Tender is closed", "withdrawn"},
		{"the Tender is put on hold", "on_hold"},
		{"the Tender moves on", "assessing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newSealingRejectEnv(t, sealingRejectOpts{})
			ran := false
			e.hook.before = func() {
				ran = true
				sealingRejectState(t, e.tender, tc.state)
			}
			key := uuid.NewString()
			e.reject(key).refused(t, http.StatusConflict, "ACCEPTANCE_NOT_RECEIVED")
			require.True(t, ran, "the state changed between the pre-check and the lock")
			assert.Equal(t, 1, e.keys.calls, "the seal call had already run")
			assert.Zero(t, sealingRejectRows(t, e.tender), "no decision is written")
			rows, _ := sealingRejectKeyRow(t, e.id.TenantID, key)
			assert.Zero(t, rows, "the refusal released the key")

			sealingRejectState(t, e.tender, "received")
			got := e.reject(key).ok(t, http.StatusOK).JSON(t)
			assert.Equal(t, "rejected", got["state"], "the same key runs again from the start")
			assert.Equal(t, 2, e.keys.calls)
		})
	}
}

func TestRejectionRoute_KeyReusedForAnotherRequest_Answers422(t *testing.T) {
	e := newSealingRejectEnv(t, sealingRejectOpts{})
	key := uuid.NewString()
	e.reject(key).ok(t, http.StatusOK)

	cases := []struct {
		name   string
		tender uuid.UUID
		body   map[string]any
	}{
		{"another rationale", e.tender, map[string]any{"rationale": "Another reason.", "reason_category": "scope"}},
		{"another category", e.tender, map[string]any{"rationale": "Not our trade.", "reason_category": "capacity"}},
		{"another Tender", uuid.New(), sealingRejectBody()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e.post(e.id, tc.tender, key, tc.body).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
			assert.Equal(t, 1, sealingRejectRows(t, e.tender), "the first rejection stands alone")
			assert.Equal(t, 1, e.keys.calls, "nothing was sealed again")
		})
	}
}

func TestRejectionRoute_KeyInFlight_Answers409(t *testing.T) {
	keys := &sealingRejectKeys{decisionKeys: &decisionKeys{}}
	e := newSealingRejectEnv(t, sealingRejectOpts{keys: keys})
	key := uuid.NewString()
	var second *apiResponse
	keys.before = func(n int) error {
		if n == 1 {
			second = e.reject(key)
		}
		return nil
	}

	first := e.reject(key)
	require.NotNil(t, second, "the second request was sent while the first was in its seal call")
	second.refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")
	first.ok(t, http.StatusOK)
	assert.Equal(t, 1, keys.calls, "the second request sealed nothing")
	assert.Equal(t, 1, sealingRejectRows(t, e.tender))
}

func TestRejectionRoute_SealCallFails_Answers503AndLeavesNoEffect(t *testing.T) {
	cases := []struct {
		name      string
		signErr   error
		stampErr  error
		errorCode string
	}{
		{"the signing service is down", errcode.New(errcode.SealingUnavailable, ""), nil, "SEALING_UNAVAILABLE"},
		{"the timestamp authority is down", nil, errcode.New(errcode.TimestampUnavailable, ""), "TIMESTAMP_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keys := &sealingRejectKeys{decisionKeys: &decisionKeys{}, before: func(int) error { return tc.signErr }}
			e := newSealingRejectEnv(t, sealingRejectOpts{keys: keys, stamps: sealingRejectStamps{err: tc.stampErr}})
			writes := tenderWrites(t, e.tender)
			written := writes()
			key := uuid.NewString()

			e.reject(key).refused(t, http.StatusServiceUnavailable, tc.errorCode)
			assert.Equal(t, "received", tenderState(t, e.tender), "no move")
			assert.Zero(t, sealingRejectRows(t, e.tender), "no decision")
			assert.Equal(t, written, writes(), "no evidence entry and no event")
			rows, answered := sealingRejectKeyRow(t, e.id.TenantID, key)
			assert.Equal(t, 1, rows, "the key row stays until its lease runs out")
			assert.Zero(t, answered)
			e.reject(key).refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")
		})
	}
}

func TestRejectionRoute_KeyWhoseLeaseExpired_TakesItOverAndCompletes(t *testing.T) {
	keys := &sealingRejectKeys{decisionKeys: &decisionKeys{}, before: func(n int) error {
		if n == 1 {
			return errcode.New(errcode.SealingUnavailable, "")
		}
		return nil
	}}
	e := newSealingRejectEnv(t, sealingRejectOpts{keys: keys})
	key := uuid.NewString()
	e.reject(key).refused(t, http.StatusServiceUnavailable, "SEALING_UNAVAILABLE")
	_, err := admin(t).Exec(context.Background(), `UPDATE idempotency_key SET lease_until = now() - interval '1 minute' WHERE tenant_id = $1 AND idempotency_key = $2`,
		e.id.TenantID, key)
	require.NoError(t, err)

	got := e.reject(key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "rejected", got["state"])
	assert.Equal(t, 2, keys.calls, "the seal call ran again")
	assert.Equal(t, 1, sealingRejectRows(t, e.tender))
	rows, answered := sealingRejectKeyRow(t, e.id.TenantID, key)
	assert.Equal(t, 1, rows)
	assert.Equal(t, 1, answered, "the key is completed")

	e.reject(key).ok(t, http.StatusOK)
	assert.Equal(t, 2, keys.calls, "a repeat replays")
	assert.Equal(t, 1, sealingRejectRows(t, e.tender))
}

func TestRejectionRoute_LeaseTakenOverDuringTheSealCall_ReplaysTheWinnerAndRunsNoTrigger(t *testing.T) {
	triggers := &sealingRejectTriggers{}
	keys := &sealingRejectKeys{decisionKeys: &decisionKeys{}}
	e := newSealingRejectEnv(t, sealingRejectOpts{keys: keys, triggers: triggers})
	key := uuid.NewString()
	var winner *apiResponse
	keys.before = func(n int) error {
		if n != 1 {
			return nil
		}
		_, err := admin(t).Exec(context.Background(), `UPDATE idempotency_key SET lease_until = now() - interval '1 minute' WHERE tenant_id = $1 AND idempotency_key = $2`,
			e.id.TenantID, key)
		require.NoError(t, err)
		winner = e.reject(key)
		return nil
	}

	loser := e.reject(key)
	require.NotNil(t, winner, "a second request took the key over during the first one's seal call")
	winner.ok(t, http.StatusOK)
	loser.ok(t, http.StatusOK)
	assert.Equal(t, 2, keys.calls, "both requests sealed")
	assert.Equal(t, 1, sealingRejectRows(t, e.tender), "one decision")
	require.Len(t, triggers.decisions, 1, "only the request that committed the decision ran the stage trigger check")
	assert.Equal(t, "rejected", loser.JSON(t)["state"])
}

func TestRejectionRoute_CompletedKeyAfterCallerLostStanding_Answers404(t *testing.T) {
	e := newSealingRejectEnv(t, sealingRejectOpts{})
	e.restrict(t)
	key := uuid.NewString()
	e.reject(key).ok(t, http.StatusOK)

	e.grants.grant = access.Grant{}
	e.reject(key).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.Equal(t, 1, sealingRejectRows(t, e.tender), "no second decision")
	assert.Equal(t, 1, e.keys.calls, "nothing was sealed again")
}

func TestRejectionRoute_SealedRejection_RunsTheStageTriggerCheckOnceAndNotOnReplay(t *testing.T) {
	triggers := &sealingRejectTriggers{}
	e := newSealingRejectEnv(t, sealingRejectOpts{triggers: triggers})
	key := uuid.NewString()
	e.reject(key).ok(t, http.StatusOK)
	var decision uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id FROM decision_record WHERE tender_id = $1`, e.tender).Scan(&decision))
	assert.Equal(t, []string{"reject:" + decision.String()}, triggers.decisions, "the check is asked once, about the sealed reject decision")

	e.reject(key).ok(t, http.StatusOK)
	assert.Len(t, triggers.decisions, 1, "a replay runs no check")
}

func TestRejectionRoute_Success_CommitsEveryWriteTogether(t *testing.T) {
	e := newSealingRejectEnv(t, sealingRejectOpts{})
	key := uuid.NewString()
	e.reject(key).ok(t, http.StatusOK)

	assert.Equal(t, "rejected", tenderState(t, e.tender))
	var kind, state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT kind::text, state::text FROM decision_record WHERE tender_id = $1`, e.tender).Scan(&kind, &state))
	assert.Equal(t, "reject", kind)
	assert.Equal(t, "sealed", state)
	entries := entryTypes(t, e.tender)
	require.GreaterOrEqual(t, len(entries), 2)
	assert.Equal(t, []string{"DecisionRecorded", "TenderMoved"}, entries[len(entries)-2:])
	events := outboxTypes(t, e.tender.String())
	assert.Subset(t, events, []string{"TenderDecisionRecorded", "TenderRejected"})
	rows, answered := sealingRejectKeyRow(t, e.id.TenantID, key)
	assert.Equal(t, 1, rows)
	assert.Equal(t, 1, answered, "the key is completed in the same commit")
}

func TestRejectionRoute_FailureInTheEffect_RollsBackEveryWrite(t *testing.T) {
	cases := []struct{ name, target string }{
		{"the decision insert", "seal.InsertDecision#1"},
		{"the evidence entry", "evidence.Append#1"},
		{"the Tender move", "moves.ApplyDecision#1"},
		{"the decision event", "outbox.Enqueue#1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFaults()
			e := newSealingRejectEnv(t, sealingRejectOpts{faults: f})
			writes := tenderWrites(t, e.tender)
			written := writes()
			f.mu.Lock()
			f.target, f.armed = tc.target, true
			f.mu.Unlock()
			key := uuid.NewString()

			e.reject(key).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
			assert.Equal(t, "received", tenderState(t, e.tender), "the Tender did not move")
			assert.Zero(t, sealingRejectRows(t, e.tender), "no decision row remains")
			assert.Equal(t, written, writes(), "no evidence entry and no event remain")
			rows, answered := sealingRejectKeyRow(t, e.id.TenantID, key)
			assert.Equal(t, 1, rows, "an error that is not a refusal keeps the key claimed")
			assert.Zero(t, answered, "and not completed")
		})
	}
}

func TestRejectionRoute_Success_EmitsTheDecisionEventAndTheMove(t *testing.T) {
	e := newSealingRejectEnv(t, sealingRejectOpts{})
	key := uuid.NewString()
	e.reject(key).ok(t, http.StatusOK)
	signed := e.keys.calls
	again := e.reject(key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "rejected", again["state"], "a repeat answers the Tender as it is now")
	assert.Equal(t, signed, e.keys.calls, "a repeat seals nothing")
	var decisions int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM decision_record WHERE tender_id = $1`, e.tender).Scan(&decisions))
	assert.Equal(t, 1, decisions)

	var decision, hash string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id::text, canonical_hash FROM decision_record WHERE tender_id = $1`, e.tender).Scan(&decision, &hash))
	var kind, outcome, state, gotHash, gotDecision, accountable, tender string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload->'data'->>'kind', payload->'data'->>'outcome', payload->'data'->>'state',
		payload->'data'->>'canonical_hash', payload->'data'->>'decision_id', payload->'data'->>'accountable_user_id', payload->'data'->>'tender_id'
		FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDecisionRecorded'`, e.tender.String()).
		Scan(&kind, &outcome, &state, &gotHash, &gotDecision, &accountable, &tender))
	assert.Equal(t, "reject", kind)
	assert.Equal(t, "reject", outcome)
	assert.Equal(t, "sealed", state)
	assert.Equal(t, hash, gotHash, "the event carries the hash the seal covers")
	assert.Equal(t, decision, gotDecision)
	assert.Equal(t, e.id.UserID.String(), accountable)
	assert.Equal(t, e.tender.String(), tender)
	assert.Len(t, outboxOf(t, e.tender.String(), "TenderRejected"), 1, "the move emits its own event")
}

func TestRejectionRoute_ProfileNamesApprovers_WaitsForThemAndLeavesTheTenderReceived(t *testing.T) {
	e := newSealingRejectEnv(t, sealingRejectOpts{approvals: `{"reject":[{"department_id":"` + engDept.String() + `","role_level":"approver"}]}`})

	got := e.reject(uuid.NewString()).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "received", got["state"], "the Tender moves when the rejection is sealed (§7.1.6 step 11)")
	assert.Equal(t, "received", tenderState(t, e.tender))
	var state string
	var hash *string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, canonical_hash FROM decision_record WHERE tender_id = $1`,
		e.tender).Scan(&state, &hash))
	assert.Equal(t, "awaiting_approval", state)
	assert.Nil(t, hash)
	assert.Zero(t, e.keys.calls, "nothing is sealed")
}

func TestRejectionRoute_RationaleCannotBeReadAfterTheCommit_Answers503AndTheRetryAnswers200(t *testing.T) {
	crypto := &sealingCrypto{decryptErr: errcode.New(errcode.EncryptionUnavailable, "")}
	e := newSealingRejectEnv(t, sealingRejectOpts{crypto: crypto})
	key := uuid.NewString()

	e.reject(key).refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")
	assert.Equal(t, "rejected", tenderState(t, e.tender), "the rejection committed before the read")

	crypto.decryptErr = nil
	e.reject(key).ok(t, http.StatusOK)
	assert.Equal(t, 1, sealingRejectRows(t, e.tender))
}

func TestRejectionRoute_ClientRowGone_Answers200WithNullClientName(t *testing.T) {
	e := newSealingRejectEnv(t, sealingRejectOpts{})
	gone := uuid.New()
	asReplica(t, "UPDATE tender SET client_id = '"+gone.String()+"' WHERE id = '"+e.tender.String()+"'")

	got := e.reject(uuid.NewString()).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "rejected", got["state"])
	assert.Equal(t, gone.String(), got["client_id"])
	require.Contains(t, got, "client_name")
	assert.Nil(t, got["client_name"], "a client that cannot be read leaves the name null")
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

func decisionRows(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM decision_record WHERE tender_id = $1`, tender).Scan(&n))
	return n
}

// §7.2.22 step 18: a decision's inputs are checked when it is taken.
func TestDecisionTakesOnlyCleanInputs(t *testing.T) {
	take := func(e *decisionEnv, doc uuid.UUID) error {
		_, _, err := e.take("withdraw", svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw",
			InputRefs: []svcseal.InputRef{{Kind: "document_version", ID: doc}}})
		return err
	}
	for state, code := range uncleanStates {
		t.Run(state, func(t *testing.T) {
			e := newDecisionEnv(t, "")
			doc := insertDocumentVersion(t, e.id.TenantID, e.tender)
			setScan(t, doc, state)

			assert.Equal(t, code, codeName(t, take(e, doc)))
			assert.Zero(t, decisionRows(t, e.tender))
			assert.Zero(t, e.keys.signs)
		})
	}
	t.Run("blocked after the first check", func(t *testing.T) {
		e := newDecisionEnv(t, "")
		doc := insertDocumentVersion(t, e.id.TenantID, e.tender)
		e.hook.before = func() { setScan(t, doc, "infected") }

		assert.Equal(t, "DOCUMENT_BLOCKED", codeName(t, take(e, doc)))
		assert.Nil(t, e.hook.before)
		assert.Zero(t, decisionRows(t, e.tender))
	})
}

// otherTender is a second Tender of the environment's tenant.
func otherTender(t *testing.T, e *decisionEnv) uuid.UUID {
	t.Helper()
	other := uuid.New()
	require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), other, e.id.TenantID))
	return other
}

func TestDecision_InputRefNamingAVersionOfAnotherTender_AnswersReferenceInvalidAndCitesNothing(t *testing.T) {
	e := newDecisionEnv(t, "")
	foreign := insertDocumentVersion(t, e.id.TenantID, otherTender(t, e))

	_, _, err := e.take("withdraw", svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw", InputRefs: []svcseal.InputRef{
		{Kind: "document_version", ID: foreign}}})

	assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err))
	assert.False(t, documentCited(t, foreign), "a version of another Tender is never marked cited")
}

func TestMarkCited_VersionOfAnotherTender_IsLeftUncited(t *testing.T) {
	e := newDecisionEnv(t, "")
	own, foreign := insertDocumentVersion(t, e.id.TenantID, e.tender), insertDocumentVersion(t, e.id.TenantID, otherTender(t, e))

	err := pgdoc.NewStore(tenantPool(t, postgres.RoleApp)).MarkCited(e.ctx, e.id.TenantID, e.tender, []uuid.UUID{own, foreign})

	require.NoError(t, err)
	assert.True(t, documentCited(t, own))
	assert.False(t, documentCited(t, foreign), "the update reaches only versions of the Tender")
}

func TestCountWaitingOnMe_SlotsOutOfTheWaitingSet_AreNotCounted(t *testing.T) {
	cases := []struct {
		name    string
		endWith func(t *testing.T, e *decisionEnv, d svcseal.Decision, caller identity.Identity)
		want    int
	}{
		{name: "open slots of an awaiting decision", endWith: func(*testing.T, *decisionEnv, svcseal.Decision, identity.Identity) {}, want: 2},
		{name: "a slot already approved", endWith: func(t *testing.T, e *decisionEnv, d svcseal.Decision, caller identity.Identity) {
			_, err := e.approve(caller, "k1", d, &d.Slots[0].ID)
			require.NoError(t, err)
		}, want: 1},
		{name: "a sealed decision", endWith: func(t *testing.T, e *decisionEnv, d svcseal.Decision, caller identity.Identity) {
			_, err := e.approve(caller, "k1", d, &d.Slots[0].ID)
			require.NoError(t, err)
			e.singleSeniorApprover(t, true)
			got, err := e.approve(caller, "k2", d, &d.Slots[1].ID)
			require.NoError(t, err)
			require.Equal(t, sealing.DecisionSealed, got.State)
		}, want: 0},
		{name: "a cancelled decision", endWith: func(t *testing.T, e *decisionEnv, d svcseal.Decision, _ identity.Identity) {
			got, _, err := e.svc.Cancel(e.ctx, e.id, &write.Key{Value: "c1", Fingerprint: "c1"}, e.tender, d.ID, d.RecordVersion)
			require.NoError(t, err)
			require.Equal(t, sealing.DecisionCancelled, got.State)
		}, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, d := twoSlotBid(t)
			caller := e.approver([]string{"board"}, identity.LevelApprover)
			n, err := e.svc.CountWaitingOnMe(e.ctx, caller)
			require.NoError(t, err)
			require.Equal(t, 2, n, "the caller matches both open slots before anything changes")

			tc.endWith(t, e, d, caller)
			n, err = e.svc.CountWaitingOnMe(e.ctx, caller)
			require.NoError(t, err)
			assert.Equal(t, tc.want, n, "§7.4.8 steps 5 and 7: only open slots of awaiting decisions count")
		})
	}
}

func TestCountWaitingOnMe_TwoOpenSlotsOfOneDecision_CountsBoth(t *testing.T) {
	e := newDecisionEnv(t, `{"withdraw":[{"department_id":"`+engDept.String()+`","role_level":"approver"},`+
		`{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	d, _, err := e.take("w", svcseal.TakeInput{Kind: sealing.KindWithdraw, Outcome: "withdraw"})
	require.NoError(t, err)
	require.Len(t, d.Slots, 2)

	n, err := e.svc.CountWaitingOnMe(e.ctx, e.approver(nil, identity.LevelApprover))
	require.NoError(t, err)
	assert.Equal(t, 2, n, "the badge is the number of open slots, not of decisions (§7.4.8 step 7)")
}

func TestCountWaitingOnMe_RoleSlotAndCallerWithOnlyADepartment_IsNotCounted(t *testing.T) {
	e := newDecisionEnv(t, "")
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits) VALUES ($1, $2)`+limitsUpsert, e.id.TenantID,
		`[{"decision_kind":"bid","min_risk_score":0,"approver_role":"board"}]`)
	require.NoError(t, err)
	insertRiskProfile(t, e.id.TenantID, e.tender, "40.00")
	d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	require.Len(t, d.Slots, 1)
	require.NotNil(t, d.Slots[0].ApproverRole, "the only slot is the board's role slot")

	n, err := e.svc.CountWaitingOnMe(e.ctx, e.approver(nil, identity.LevelApprover))
	require.NoError(t, err)
	assert.Zero(t, n, "a department level never fills a role slot (§7.4.6 step 6)")
	n, err = e.svc.CountWaitingOnMe(e.ctx, e.approver([]string{"board"}, identity.LevelNone))
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the role holder is counted")
}

func TestCountWaitingOnMe_MatchingSlotsInAnotherTenant_AreNotCounted(t *testing.T) {
	approvals := `{"bid":[{"department_id":"` + engDept.String() + `","role_level":"reviewer"}]}`
	mine := newDecisionEnv(t, approvals)
	envs := []*decisionEnv{mine, newDecisionEnv(t, approvals), newDecisionEnv(t, approvals)}
	for _, e := range envs {
		d, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
		require.NoError(t, err)
		require.Len(t, d.Slots, 1)
	}
	require.NotEqual(t, envs[0].id.TenantID, envs[1].id.TenantID)

	n, err := mine.svc.CountWaitingOnMe(mine.ctx, mine.approver(nil, identity.LevelApprover))
	require.NoError(t, err)
	assert.Equal(t, 1, n, "only the caller's tenant counts, though the department id is the same elsewhere (§7.4.8 step 7)")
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

func TestLimitSettingsOfATenantWithNoSettingsRowAreTheDefaults(t *testing.T) {
	tenant := uuid.New()
	store := pgseal.NewStore(tenantPool(t, postgres.RoleApp))
	got, err := store.LimitSettings(asTenant(tenant), tenant)
	require.NoError(t, err)
	assert.Len(t, got.Limits, 6, "a decision before the first settings read meets the default limits (§2.18.9 item 15)")
	assert.Nil(t, got.BaseCurrency)
	assert.Empty(t, got.Rates)
	assert.False(t, got.SingleSeniorApprover)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id) VALUES ($1)`, tenant)
	require.NoError(t, err)
	stored, err := store.LimitSettings(asTenant(tenant), tenant)
	require.NoError(t, err)
	assert.Equal(t, got.Limits, stored.Limits, "the defaults with no row are the defaults a new row takes")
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
		"StepDecided":               func() error { _, err := store.StepDecided(ctx, id, other, id, "node"); return err },
		"LatestRiskProfile":         func() error { _, err := store.LatestRiskProfile(ctx, id, other); return err },
		"RiskProfile":               func() error { _, err := store.RiskProfile(ctx, id, other, id); return err },
		"LimitSettings":             func() error { _, err := store.LimitSettings(ctx, id); return err },
		"ShareSettingsVersion":      func() error { _, err := store.ShareSettingsVersion(ctx, id); return err },
		"FavourableAwardValue":      func() error { _, err := store.FavourableAwardValue(ctx, id, other); return err },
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
	for i, change := range []func(*svcseal.PriceTerms){
		func(p *svcseal.PriceTerms) { p.Margin = "" },
		func(p *svcseal.PriceTerms) { p.Contingency = "" },
		func(p *svcseal.PriceTerms) { p.Margin = "ten" },
		func(p *svcseal.PriceTerms) { p.Contingency = "5.125" },
		func(p *svcseal.PriceTerms) { p.FinalPrice = "1/3" },
		func(p *svcseal.PriceTerms) { p.FinalPrice = "1e5" },
	} {
		bad := *terms
		change(&bad)
		assert.Equal(t, "PRICE_TERMS_INVALID", codeName(t, price(fmt.Sprintf("bad%d", i), svcseal.TakeInput{DeliverableID: &deliverable, PriceTerms: &bad})),
			"an amount that is missing or not Money: %+v", bad)
	}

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

// valueLimit gives the tenant one value limit of the kind, in AED, that adds the cfo.
func valueLimit(t *testing.T, e *decisionEnv, kind, min string) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits, base_currency) VALUES ($1, $2, 'AED')`+limitsAndBaseUpsert,
		e.id.TenantID, `[{"decision_kind":"`+kind+`","min_value":"`+min+`","approver_role":"cfo"}]`)
	require.NoError(t, err)
}

func TestPriceDecisionComparesItsFinalPrice(t *testing.T) {
	e := newDecisionEnv(t, "")
	setTenderState(t, e.tender, "active")
	deliverable := decisionDeliverable(t, e)
	e.roles.role = portauth.DeliverableRole{ID: deliverable, Role: "compiled_offer", StageType: "bid_preparation"}
	valueLimit(t, e, "price", "500000")
	price := func(key, final, currency string) (svcseal.Decision, error) {
		got, _, err := e.take(key, svcseal.TakeInput{Kind: sealing.KindPrice, Outcome: "approved", DeliverableID: &deliverable,
			PriceTerms: &svcseal.PriceTerms{Margin: "10", Contingency: "5", FinalPrice: final, Currency: currency}})
		return got, err
	}

	_, err := price("p1", "600000", "USD")
	assert.Equal(t, "CURRENCY_RATE_UNAVAILABLE", codeName(t, err), "a final price in another currency than the base (§2.12.2)")
	got, err := price("p2", "600000", "")
	require.NoError(t, err, "terms with no currency take the estimate's, AED")
	require.Len(t, got.Slots, 1, "the final price, not the estimate of 100000, reaches the limit")
	assert.Equal(t, "cfo", *got.Slots[0].ApproverRole)
	assert.Equal(t, "600000", got.Inputs["compared_value"])
	assert.Equal(t, "AED", got.Inputs["compared_value_currency"])
}

func TestPriceThatGrewPastTheLimitNeedsTheDirector(t *testing.T) {
	e := newDecisionEnv(t, "")
	setTenderState(t, e.tender, "active")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET estimated_value = 3000000, estimated_value_currency = 'AED' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	deliverable := decisionDeliverable(t, e)
	e.roles.role = portauth.DeliverableRole{ID: deliverable, Role: "compiled_offer", StageType: "bid_preparation"}
	valueLimit(t, e, "price", "5000000")

	got, _, err := e.take("p", svcseal.TakeInput{Kind: sealing.KindPrice, Outcome: "approved", DeliverableID: &deliverable,
		PriceTerms: &svcseal.PriceTerms{Margin: "10", Contingency: "5", FinalPrice: "8000000", Currency: "AED"}})
	require.NoError(t, err)
	assert.Len(t, got.Slots, 1, "an estimate of 3 million that becomes a price of 8 million (§2.12.4)")
}

// acceptanceEnv is a Won Tender whose approved contract review a contract acceptance names, with a value limit of
// 500000 AED on contract acceptance.
func acceptanceEnv(t *testing.T) (*decisionEnv, func(key string) (svcseal.Decision, error)) {
	t.Helper()
	e := newDecisionEnv(t, "")
	setTenderState(t, e.tender, "won")
	deliverable := decisionDeliverable(t, e)
	e.roles.role = portauth.DeliverableRole{ID: deliverable, Role: "contract_review", StageType: "post_bid_award", State: authoring.DeliverableApproved}
	valueLimit(t, e, "contract_acceptance", "500000")
	return e, func(key string) (svcseal.Decision, error) {
		got, _, err := e.take(key, svcseal.TakeInput{Kind: sealing.KindContractAcceptance, Outcome: "accept", DeliverableID: &deliverable})
		return got, err
	}
}

func TestContractAcceptanceComparesTheAwardValue(t *testing.T) {
	e, accept := acceptanceEnv(t)

	_, err := accept("c1")
	assert.Equal(t, "CONTRACT_VALUE_REQUIRED", codeName(t, err), "the estimate never stands in for the contract value (§2.12.2)")

	_, err = admin(t).Exec(context.Background(), `INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at,
		recorded_by_subject_id, favourable, award_kind, awarded_on, contract_value, currency)
		VALUES ($1, $2, $3, 'award', now(), $4, true, 'letter_of_award', '2026-12-01', 750000, 'AED')`, uuid.New(), e.id.TenantID, e.tender, uuid.New())
	require.NoError(t, err)
	got, err := accept("c2")
	require.NoError(t, err)
	require.Len(t, got.Slots, 1, "the award's contract value reaches the limit")
	assert.Equal(t, "750000.00", got.Inputs["compared_value"])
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

func TestValidityExtensionMoveNamesItsRecipients(t *testing.T) {
	accept := func(t *testing.T, e *decisionEnv) {
		t.Helper()
		setTenderState(t, e.tender, "submitted")
		request := uuid.New()
		_, err := admin(t).Exec(context.Background(), `
			INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at, recorded_by_subject_id, requested_valid_until)
			VALUES ($1, $2, $3, 'validity_extension_request', now(), $4, '2027-03-15')`, request, e.id.TenantID, e.tender, uuid.New())
		require.NoError(t, err)
		_, err = admin(t).Exec(context.Background(), `UPDATE tender SET offer_valid_until = '2027-03-01T00:00:00Z' WHERE id = $1`, e.tender)
		require.NoError(t, err)
		_, _, err = e.take("v", svcseal.TakeInput{Kind: sealing.KindValidityExtension, Outcome: "accept", ResponseID: &request})
		require.NoError(t, err)
	}

	t.Run("an ordinary Tender names its working departments", func(t *testing.T) {
		e := newDecisionEnv(t, "")
		department := workingDepartment(t, e.id.TenantID, e.tender)
		accept(t, e)
		assert.Equal(t, []string{"department:" + department.String()}, recipientsOf(t, e.tender, "TenderDeadlineMoved"))
	})
	t.Run("a restricted Tender names its grant holders but not the person who decided", func(t *testing.T) {
		e := newDecisionEnv(t, "")
		holder := uuid.New()
		e.acl.grants = map[uuid.UUID]lifecycle.AccessGrant{
			holder:      {UserID: holder, Level: access.LevelView},
			e.id.UserID: {UserID: e.id.UserID, Level: access.LevelApprove},
		}
		e.granted[e.tender] = true
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
		require.NoError(t, err)
		accept(t, e)
		assert.Equal(t, []string{"user:" + holder.String()}, recipientsOf(t, e.tender, "TenderDeadlineMoved"))
	})
}

// revisedEnv is a Submitted Tender with a current revised-offer request and an Approved offer Deliverable in its
// earlier bid preparation Stage, whose decision service starts the new round under the tenant's binding.
type revisedEnv struct {
	*decisionEnv
	request, offer, oldStage uuid.UUID
	// principalErr makes the automation principal read fail.
	principalErr error
}

func newRevisedEnv(t *testing.T, binding bool) *revisedEnv {
	t.Helper()
	return newRevisedEnvWith(t, binding, "")
}

// newRevisedEnvWith builds the revised-offer environment under a profile naming approvals.
func newRevisedEnvWith(t *testing.T, binding bool, approvals string) *revisedEnv {
	t.Helper()
	e := &revisedEnv{decisionEnv: newDecisionEnv(t, approvals), request: uuid.New(), offer: uuid.New()}
	ctx, tenant := context.Background(), e.id.TenantID
	_, err := admin(t).Exec(ctx, `UPDATE tender SET regime = 'public', structure = 'design_build' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	setTenderState(t, e.tender, "submitted")
	_, err = admin(t).Exec(ctx, `INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at, recorded_by_subject_id)
		VALUES ($1, $2, $3, 'revised_offer_request', now(), $4)`, e.request, tenant, e.tender, uuid.New())
	require.NoError(t, err)
	e.oldStage = insertStage(t, tenant, e.tender, "bid_preparation", false)
	_, err = admin(t).Exec(ctx, `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version,
		eligibility, owning_department_id, prepare_node_key) VALUES ($1, $2, $3, $4, 'offer', 'Offer', 'v7', 'generatable', $5, 'Old/Prep')`,
		e.offer, tenant, e.tender, e.oldStage, engDept)
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `UPDATE deliverable SET state = 'approved' WHERE id = $1`, e.offer)
	require.NoError(t, err)
	e.roles.role = portauth.DeliverableRole{ID: e.offer, Key: "offer", StageID: e.oldStage, StageType: "bid_preparation",
		State: authoring.DeliverableApproved}
	workflow, version := uuid.New(), uuid.New()
	if binding {
		_, err = admin(t).Exec(ctx, `INSERT INTO stage_workflow_binding (id, tenant_id, workflow_id, stage_type, per_package)
			VALUES ($1, $2, $3, 'bid_preparation', false)`, uuid.New(), tenant, workflow)
		require.NoError(t, err)
	}
	ctrl := gomock.NewController(t)
	catalog := lifecyclemocks.NewMockWorkflowCatalog(ctrl)
	catalog.EXPECT().Workflow(gomock.Any(), gomock.Any(), workflow).Return(portlc.Workflow{ID: workflow, PublishedVersion: &version}, nil).AnyTimes()
	catalog.EXPECT().Nodes(gomock.Any(), gomock.Any(), workflow, version).Return([]portlc.Node{
		{Key: "New/Prep", DepartmentID: &engDept, Tier: "prepare"}, {Key: "New/Review", DepartmentID: &engDept, Tier: "review"},
		{Key: "Fin/Ask", DepartmentID: &finDept, Tier: authoring.NodeTierParticipation},
	}, nil).AnyTimes()
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(decisionProfile(t, ""), nil).AnyTimes()
	principals := authoringmocks.NewMockPrincipals(ctrl)
	principals.EXPECT().Principal(gomock.Any(), tenant).DoAndReturn(func(context.Context, uuid.UUID) (portauth.Principal, error) {
		return portauth.Principal{ID: uuid.New(), Status: "active"}, e.principalErr
	}).AnyTimes()
	pool := tenantPool(t, postgres.RoleApp)
	stages := svcauth.NewStages(pgauth.NewStore(pool), svclc.NewGate(e.tenders), pgevidence.NewLog(), postgres.NewOutbox())
	assign := svclc.NewAssignment(e.tenders, e.lcStore, catalog, profiles, mocks.NewMockEntitlementSource(ctrl), stages, nil, 0)
	e.svc.WithStageStarts(svclc.NewServiceStages(assign, principals, svclc.NewRecorder(e.lcStore, pgevidence.NewLog(), "sealing")))
	return e
}

func (e *revisedEnv) make(key string, deadline time.Time, reopen ...uuid.UUID) (svcseal.Decision, error) {
	got, _, err := e.take(key, svcseal.TakeInput{Kind: sealing.KindRevisedOffer, Outcome: "make", ResponseID: &e.request,
		SubmissionDeadline: &deadline, ReopenedDeliverableIDs: reopen})
	return got, err
}

func TestRevisedOfferMakeStartsANewRoundOfTheNamedDeliverables(t *testing.T) {
	e := newRevisedEnv(t, true)
	deadline := time.Now().Add(240 * time.Hour).UTC().Truncate(time.Second)

	got, err := e.make("r1", deadline, e.offer)

	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionSealed, got.State, "no approval limit applies to a revised offer (§7.4.2 step 14)")
	assert.Equal(t, e.request.String(), got.Inputs["response_id"])
	assert.Equal(t, "active", tenderState(t, e.tender), "a make moves the Tender Submitted to Active (§7.4.5)")
	var submission time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT submission_deadline FROM tender WHERE id = $1`, e.tender).Scan(&submission))
	assert.True(t, deadline.Equal(submission), "the submission deadline moves to the decision's")
	events := outboxTypes(t, e.tender.String())
	assert.Contains(t, events, "TenderRevisionStarted")
	var source string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload->'data'->>'source' FROM outbox_events WHERE ordering_key = $1
		AND event_type = 'TenderDeadlineMoved' AND payload->'data'->>'deadline_kind' = 'submission_deadline'`, e.tender.String()).Scan(&source))
	assert.Equal(t, "revised_offer", source)
	var faults []string
	rows, err := admin(t).Query(context.Background(), `SELECT error_code FROM terminal_failure WHERE tender_id = $1`, e.tender)
	require.NoError(t, err)
	for rows.Next() {
		var c string
		require.NoError(t, rows.Scan(&c))
		faults = append(faults, c)
	}
	require.Empty(t, faults, "the Stage start records no failure")
	var stage uuid.UUID
	var byService bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id, started_by_service FROM stage WHERE tender_id = $1
		AND stage_type = 'bid_preparation' AND id <> $2`, e.tender, e.oldStage).Scan(&stage, &byService))
	assert.True(t, byService, "the service starts the new bid preparation Stage (§7.1.22 step 1)")
	var stageOf uuid.UUID
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT stage_id, state::text FROM deliverable WHERE id = $1`, e.offer).Scan(&stageOf, &state))
	assert.Equal(t, []any{stage, "in_preparation"}, []any{stageOf, state}, "the reopened Deliverable starts its new round (§7.3.30)")
}

func TestRevisedOfferMakeWithNoBindingStillSealsAndMovesTheTender(t *testing.T) {
	e := newRevisedEnv(t, false)

	_, err := e.make("r1", time.Now().Add(240*time.Hour), e.offer)

	require.NoError(t, err)
	assert.Equal(t, "active", tenderState(t, e.tender))
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM stage WHERE tender_id = $1 AND id <> $2`,
		e.tender, e.oldStage).Scan(&n))
	assert.Zero(t, n, "no Stage is inserted (§7.4.5)")
	var state, code string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM deliverable WHERE id = $1`, e.offer).Scan(&state))
	assert.Equal(t, "approved", state, "no Deliverable is reopened")
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT error_code FROM terminal_failure WHERE tender_id = $1
		AND operation = 'stage_start'`, e.tender).Scan(&code))
	assert.Equal(t, "STAGE_BINDING_MISSING", code)
}

func TestRevisedOfferRefusals(t *testing.T) {
	future := time.Now().Add(240 * time.Hour)
	t.Run("a response that is not the current revised-offer request", func(t *testing.T) {
		e := newRevisedEnv(t, true)
		other := uuid.New()
		_, _, err := e.take("r", svcseal.TakeInput{Kind: sealing.KindRevisedOffer, Outcome: "make", ResponseID: &other,
			SubmissionDeadline: &future, ReopenedDeliverableIDs: []uuid.UUID{e.offer}})
		assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err))
	})
	t.Run("a past deadline", func(t *testing.T) {
		e := newRevisedEnv(t, true)
		_, err := e.make("r", time.Now().Add(-time.Hour), e.offer)
		assert.Equal(t, "VALIDATION_FAILED", codeName(t, err), "§7.4.2 step 11")
	})
	t.Run("no reopened Deliverable", func(t *testing.T) {
		e := newRevisedEnv(t, true)
		_, err := e.make("r", future)
		assert.Equal(t, "VALIDATION_FAILED", codeName(t, err))
	})
	t.Run("a Deliverable that is not Approved", func(t *testing.T) {
		e := newRevisedEnv(t, true)
		e.roles.role.State = authoring.DeliverableInPreparation
		_, err := e.make("r", future, e.offer)
		assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err))
	})
	t.Run("a Deliverable of another Stage type", func(t *testing.T) {
		e := newRevisedEnv(t, true)
		e.roles.role.StageType = "generic"
		_, err := e.make("r", future, e.offer)
		assert.Equal(t, "DECISION_REFERENCE_INVALID", codeName(t, err))
	})
	t.Run("a revoked automation principal", func(t *testing.T) {
		e := newRevisedEnv(t, true)
		e.principalErr = errcode.New(errcode.AutomationPrincipalRevoked, "")
		_, err := e.make("r", future, e.offer)
		assert.Equal(t, "AUTOMATION_PRINCIPAL_REVOKED", codeName(t, err), "the route writes nothing (§7.1.22 step 3)")
		assert.Equal(t, "submitted", tenderState(t, e.tender))
	})
	t.Run("a decline changes nothing", func(t *testing.T) {
		e := newRevisedEnv(t, true)
		_, _, err := e.take("r", svcseal.TakeInput{Kind: sealing.KindRevisedOffer, Outcome: "decline", ResponseID: &e.request})
		require.NoError(t, err)
		assert.Equal(t, "submitted", tenderState(t, e.tender))
	})
}

func TestPriceDecisionAfterARevisedOfferCoversTheNextRound(t *testing.T) {
	e := newRevisedEnv(t, true)
	_, err := e.make("r1", time.Now().Add(240*time.Hour), e.offer)
	require.NoError(t, err)
	e.roles.role = portauth.DeliverableRole{ID: e.offer, Key: "offer", StageType: "bid_preparation", Role: "compiled_offer",
		State: authoring.DeliverableInPreparation}

	got, _, err := e.take("p1", svcseal.TakeInput{Kind: sealing.KindPrice, Outcome: "approved", DeliverableID: &e.offer,
		PriceTerms: &svcseal.PriceTerms{Margin: "0.1", Contingency: "0.05", FinalPrice: "900000", Currency: "AED"}})

	require.NoError(t, err)
	require.NotNil(t, got.OfferRound)
	assert.Equal(t, 2, *got.OfferRound, "1 plus the sealed revised offers with outcome make (§2.12.4 item 2)")
}

// sealingForceState moves the Tender to any state the way a replica would, with the columns the state's checks tie to it.
func sealingForceState(t *testing.T, tender uuid.UUID, state string) {
	t.Helper()
	held, terminal := "NULL", "NULL"
	switch state {
	case "on_hold":
		held = "'assessing'"
	case "withdrawn":
		terminal = "now()"
	}
	asReplica(t, "UPDATE tender SET state = '"+state+"', held_from_state = "+held+", terminal_at = "+terminal+" WHERE id = '"+tender.String()+"'")
}

func TestDecisionTake_ClosedTenderWithLiveBid_RefusesAsClosed(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	live, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	require.Equal(t, sealing.DecisionAwaiting, live.State)

	sealingForceState(t, e.tender, "withdrawn")
	_, _, err = e.take("again", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "the state refusal comes before the live-decision check (§7.4.2 steps 8 to 10)")

	sealingForceState(t, e.tender, "assessing")
	_, _, err = e.take("third", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	assert.Equal(t, "DECISION_ALREADY_TAKEN", codeName(t, err), "the live decision is there, so only the order made the first answer")
}

func TestDecisionTake_ValidityExtensionAcceptedWithNoOfferEnd_Seals(t *testing.T) {
	e := newDecisionEnv(t, "")
	setTenderState(t, e.tender, "submitted")
	var unset bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT offer_valid_until IS NULL FROM tender WHERE id = $1`, e.tender).Scan(&unset))
	require.True(t, unset)
	request := uuid.New()
	_, err := admin(t).Exec(context.Background(), `
		INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at, recorded_by_subject_id, requested_valid_until)
		VALUES ($1, $2, $3, 'validity_extension_request', now(), $4, '2027-03-15')`, request, e.id.TenantID, e.tender, uuid.New())
	require.NoError(t, err)

	got, _, err := e.take("accept", svcseal.TakeInput{Kind: sealing.KindValidityExtension, Outcome: "accept", ResponseID: &request})
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionSealed, got.State)
	var until time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT offer_valid_until FROM tender WHERE id = $1`, e.tender).Scan(&until))
	assert.Equal(t, time.Date(2027, 3, 15, 23, 59, 59, 0, time.UTC), until.UTC(), "any requested date is accepted when no end is set")
}

func TestDecisionTake_ApprovalEntryWithStageType_RecordsItInTheSlotProvenance(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[`+
		`{"department_id":"`+engDept.String()+`","role_level":"approver","stage_type":"bid_no_bid"},`+
		`{"department_id":"`+engDept.String()+`","role_level":"reviewer"},`+
		`{"department_id":"`+engDept.String()+`","role_level":"reviewer","stage_type":"tender_strategy"}]}`)
	stage := insertStage(t, e.id.TenantID, e.tender, "bid_no_bid", false)

	got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage})
	require.NoError(t, err)
	require.Len(t, got.Slots, 2, "the entry of another Stage type is left out")
	slots, ok := got.Inputs["slots"].([]any)
	require.True(t, ok, "inputs: %v", got.Inputs)
	require.Len(t, slots, 2)
	named, open := slots[0].(map[string]any), slots[1].(map[string]any)
	assert.Equal(t, "profile_approval", named["source"])
	assert.Equal(t, "bid", named["decision_kind"])
	assert.Equal(t, "bid_no_bid", named["stage_type"], "an entry that names a Stage type records it (§7.4.2 step 15)")
	assert.NotContains(t, open, "stage_type", "an entry with no Stage type applies to every type and records none")
}

func TestDecisionTake_RacingBidsWithDifferentKeys_SecondIsRefusedAndItsKeyReleased(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	var rival svcseal.Decision
	var rivalErr error
	ran := false
	e.hook.before = func() {
		ran = true
		rival, _, rivalErr = e.take("rival", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	}

	_, _, err := e.take("first", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.True(t, ran, "the rival bid was taken between the first one's checks and its lock")
	require.NoError(t, rivalErr)
	assert.Equal(t, "DECISION_ALREADY_TAKEN", codeName(t, err), "the locked re-check finds the live decision (§7.4.2 step 18)")
	assert.Equal(t, 1, sealingDecisionRows(t, e.tender), "exactly one decision exists")

	_, _, err = e.svc.Cancel(e.ctx, e.id, &write.Key{Value: "cancel", Fingerprint: "cancel"}, e.tender, rival.ID, rival.RecordVersion)
	require.NoError(t, err)
	retry, replayed, err := e.take("first", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err, "the refused key was released, so the same key runs again")
	assert.False(t, replayed)
	assert.NotEqual(t, rival.ID, retry.ID)
}

func TestDecisionTake_TenderChangesBeforeTheLock_CommitRefuses(t *testing.T) {
	cases := []struct{ name, state, code string }{
		{"the Tender is closed", "withdrawn", "TENDER_CLOSED"},
		{"the Tender is put on hold", "on_hold", "TENDER_ON_HOLD"},
		{"the Tender moves to a state with no bid decision", "active", "DECISION_NOT_ALLOWED_IN_STATE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
			ran := false
			e.hook.before = func() {
				ran = true
				sealingForceState(t, e.tender, tc.state)
			}
			_, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
			require.True(t, ran, "the state changed between the pre-check and the lock")
			assert.Equal(t, tc.code, codeName(t, err), "the lock re-checks the state (§7.4.2 step 18)")
			assert.Zero(t, sealingDecisionRows(t, e.tender), "no decision row is written")

			sealingForceState(t, e.tender, "assessing")
			got, replayed, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
			require.NoError(t, err, "the refusal released the key, so a retry runs again")
			assert.False(t, replayed)
			assert.Equal(t, sealing.DecisionAwaiting, got.State)
		})
	}
}

// changeSettings writes the tenant's settings row from another connection, as a Tenant Admin's committed update does.
func changeSettings(t *testing.T, e *decisionEnv, set string, args ...any) {
	t.Helper()
	tag, err := admin(t).Exec(context.Background(), `UPDATE tenant_settings SET `+set+` WHERE tenant_id = $1`, append([]any{e.id.TenantID}, args...)...)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

func TestDecisionTake_LimitsChangeBeforeTheLock_TheNewLimitsNameTheApprovers(t *testing.T) {
	e := newDecisionEnv(t, "")
	valueLimit(t, e, "bid", "1000000")
	ran := false
	e.hook.before = func() {
		ran = true
		changeSettings(t, e, `approval_limits = $2::jsonb`, `[{"decision_kind":"bid","min_value":"50000","approver_role":"board"}]`)
	}

	got, replayed, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.True(t, ran, "the limits changed between the checks and the lock")
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, sealing.DecisionAwaiting, got.State, "the bid was about to seal with no approver (§7.4.2 step 18)")
	require.Len(t, got.Slots, 1)
	assert.Equal(t, "board", *got.Slots[0].ApproverRole)
	assert.Equal(t, 1, sealingDecisionRows(t, e.tender), "the dropped attempt wrote nothing")
	assert.Equal(t, "assessing", tenderState(t, e.tender))

	again, replayed, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err)
	assert.True(t, replayed, "the same key answers the decision the second attempt committed")
	assert.Equal(t, got.ID, again.ID)
}

func TestDecisionTake_BaseCurrencyChangesBeforeTheLock_TheValueIsNotComparedInTheOldOne(t *testing.T) {
	e := newDecisionEnv(t, "")
	valueLimit(t, e, "bid", "1000000")
	ran := false
	e.hook.before = func() {
		ran = true
		changeSettings(t, e, `base_currency = 'USD'`)
	}

	_, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.True(t, ran, "the base currency changed between the checks and the lock")
	require.Error(t, err)
	assert.Equal(t, "CURRENCY_RATE_UNAVAILABLE", codeName(t, err), "an estimate in dirhams has no rate into the new base currency")
	assert.Zero(t, sealingDecisionRows(t, e.tender))
	assert.Zero(t, sealingKeyRows(t, e.id.TenantID, "bid"), "the refused request leaves no key")
}

func TestDecisionTake_SettingsChangeAtEveryAttempt_RefusesAfterThreeAndReleasesTheKey(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	attempts := 0
	var change func()
	change = func() {
		attempts++
		changeSettings(t, e, `handover_hold_days = $2`, 20+attempts)
		e.hook.before = change
	}
	e.hook.before = change

	_, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.Error(t, err)
	assert.Equal(t, "DECISION_SETTINGS_CHANGED", codeName(t, err))
	assert.Equal(t, 3, attempts, "a decision is attempted three times (§7.4.2 step 18)")
	assert.Zero(t, sealingDecisionRows(t, e.tender))
	assert.Zero(t, sealingKeyRows(t, e.id.TenantID, "bid"))

	e.hook.before = nil
	_, replayed, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NoError(t, err, "the same key runs again once the settings are still")
	assert.False(t, replayed)
}

func TestDecisionTake_DuplicateCommitsBetweenTwoAttempts_ReplaysItsDecision(t *testing.T) {
	e := newDecisionEnv(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	e.hook.before = func() { changeSettings(t, e, `handover_hold_days = 21`) }
	var duplicate svcseal.Decision
	e.released.after = func() {
		var err error
		duplicate, _, err = e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
		require.NoError(t, err)
	}

	got, replayed, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.NotEqual(t, uuid.Nil, duplicate.ID, "the duplicate request committed once the key was released")
	require.NoError(t, err, "each attempt looks for a completed key first (§7.4.2 step 18)")
	assert.True(t, replayed)
	assert.Equal(t, duplicate.ID, got.ID)
	assert.Equal(t, 1, sealingDecisionRows(t, e.tender))
}

func TestDecisionTake_KeyReleaseFailsAfterASettingsChange_MakesNoSecondAttempt(t *testing.T) {
	f := newFaults()
	f.target = "idem.Release#1"
	e := newDecisionEnvWith(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`, f)
	e.hook.before = func() { changeSettings(t, e, `handover_hold_days = 21`) }
	f.armed = true

	_, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
	require.ErrorIs(t, err, errInjected, "the failed release is answered, not hidden by a second attempt")
	assert.Equal(t, "DECISION_SETTINGS_CHANGED", codeName(t, err))
	assert.Equal(t, 1, e.hook.locks, "a second attempt would meet its own unreleased key")
	assert.Zero(t, sealingDecisionRows(t, e.tender))
}

func TestDecisionTake_KindWithoutLimits_IgnoresASettingsChange(t *testing.T) {
	e := newDecisionEnv(t, "")
	ran := false
	e.hook.before = func() {
		ran = true
		changeSettings(t, e, `handover_hold_days = 21`)
	}

	got, _, err := e.take("no-bid", svcseal.TakeInput{Kind: sealing.KindNoBid, Outcome: "no_bid"})
	require.True(t, ran)
	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionSealed, got.State)
	assert.Equal(t, 1, e.keys.signs, "only bid, price and contract_acceptance consult the settings, so nothing is signed again")
}

func TestDecisionTake_TenantWithNoSettingsRow_TakesTheDecisionOnTheDefaults(t *testing.T) {
	e := newDecisionEnv(t, "")
	setTenderState(t, e.tender, "active")
	deliverable := decisionDeliverable(t, e)
	e.roles.role = portauth.DeliverableRole{ID: deliverable, Role: "compiled_offer", StageType: "bid_preparation"}
	_, err := admin(t).Exec(context.Background(), `DELETE FROM tenant_settings WHERE tenant_id = $1`, e.id.TenantID)
	require.NoError(t, err)

	_, _, err = e.take("price", svcseal.TakeInput{Kind: sealing.KindPrice, Outcome: "approved", DeliverableID: &deliverable,
		PriceTerms: &svcseal.PriceTerms{Margin: "10", Contingency: "5", FinalPrice: "600000", Currency: "AED"}})
	require.NoError(t, err, "the default limits name no price")
	assert.Equal(t, 1, e.keys.signs, "the row the decision creates holds the version its checks assumed")
	var rows int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM tenant_settings WHERE tenant_id = $1`, e.id.TenantID).Scan(&rows))
	assert.Equal(t, 1, rows, "the decision had a row to lock")
}

func TestShareSettingsVersion_HoldsASettingsWriteUntilTheDecisionCommits(t *testing.T) {
	e := newDecisionEnv(t, "")
	pool := tenantPool(t, postgres.RoleApp)
	store, conn := pgseal.NewStore(pool), admin(t)
	lock := func() error {
		_, err := conn.Exec(context.Background(), `SELECT 1 FROM tenant_settings WHERE tenant_id = $1 FOR UPDATE NOWAIT`, e.id.TenantID)
		return err
	}

	require.NoError(t, postgres.NewTransactor(pool).RunInTx(e.ctx, func(ctx context.Context) error {
		if _, err := store.ShareSettingsVersion(ctx, e.id.TenantID); err != nil {
			return err
		}
		assert.ErrorContains(t, lock(), "55P03", "a settings write waits for the decision")
		return nil
	}))
	assert.NoError(t, lock(), "the write goes on once the decision has committed")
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
		"steps.Task": completeStepAbsorbs, "steps.CompleteTaskAs": completeStepAbsorbs, "seal.SetStepTask": completeStepAbsorbs,
		"seal.SetStepCompleted": completeStepAbsorbs, "tenders.Stage#3": completeStepAbsorbs, "engine.OpenSteps#2": completeStepAbsorbs,
		"TenderStore.Stage#3": completeStepAbsorbs,
		"engine.Instance":     completeStepAbsorbs, "engine.SystemTask": completeStepAbsorbs,
	}, nil)
}

func TestTakingADecisionWithSlotsReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newDecisionEnvWith(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`, f)
		_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits, base_currency) VALUES ($1, $2, 'AED')`+limitsAndBaseUpsert, e.id.TenantID,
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

// decisionRecipients reads the recipients of every TenderDecisionRecorded of the Tender, oldest first, as "kind:id".
func decisionRecipients(t *testing.T, tender uuid.UUID) [][]string {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT payload->'data'->'recipients' FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderDecisionRecorded' ORDER BY ordering_seq`, tender.String())
	require.NoError(t, err)
	defer rows.Close()
	out := [][]string{}
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		var entries []struct{ Kind, ID string }
		require.NoError(t, json.Unmarshal(raw, &entries), "the recipients are a list, never null")
		names := []string{}
		for _, r := range entries {
			names = append(names, r.Kind+":"+r.ID)
		}
		out = append(out, names)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestDecisionRecordedNamesItsRecipients(t *testing.T) {
	t.Run("a decision waiting for approval names the department of each open slot and no tenant role", func(t *testing.T) {
		e, _ := twoSlotBid(t)
		assert.Equal(t, [][]string{{"department:" + engDept.String()}}, decisionRecipients(t, e.tender),
			"the engineering slot names its department; the board slot is a tenant role and adds no one")
	})
	t.Run("a decision sealed at creation names no one on an ordinary Tender", func(t *testing.T) {
		e := newDecisionEnv(t, "")
		_, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
		require.NoError(t, err)
		assert.Equal(t, [][]string{{}}, decisionRecipients(t, e.tender))
	})

	restricted := func(t *testing.T, approvals string) (*decisionEnv, uuid.UUID, uuid.UUID) {
		t.Helper()
		e := newDecisionEnv(t, approvals)
		holder, viewer := uuid.New(), uuid.New()
		e.acl.grants = map[uuid.UUID]lifecycle.AccessGrant{
			holder:      {UserID: holder, Level: access.LevelEdit},
			viewer:      {UserID: viewer, Level: access.LevelView},
			e.id.UserID: {UserID: e.id.UserID, Level: access.LevelApprove},
		}
		e.granted[e.tender] = true
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
		require.NoError(t, err)
		return e, holder, viewer
	}
	bid := svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"}
	engineering := `{"bid":[{"department_id":"` + engDept.String() + `","role_level":"approver"}]}`

	t.Run("a restricted Tender names its grant holders but not the person taking the decision", func(t *testing.T) {
		e, holder, viewer := restricted(t, engineering)
		_, _, err := e.take("bid", bid)
		require.NoError(t, err)
		got := decisionRecipients(t, e.tender)
		require.Len(t, got, 1)
		assert.ElementsMatch(t, []string{"user:" + holder.String(), "user:" + viewer.String()}, got[0])
		_, systemLists := e.acl.personListers()
		assert.Equal(t, 1, systemLists, "one system list, read before the transaction")
	})
	t.Run("a decision sealed at creation names no one on a restricted Tender", func(t *testing.T) {
		e, _, _ := restricted(t, "")
		_, _, err := e.take("bid", bid)
		require.NoError(t, err)
		assert.Equal(t, [][]string{{}}, decisionRecipients(t, e.tender),
			"Notification tells the accountable user of a sealed decision, so the list is empty")
	})
	t.Run("a grant list that cannot be read leaves no one named, and the decision is taken", func(t *testing.T) {
		e, _, _ := restricted(t, engineering)
		e.acl.listErr = errors.New("tender ACL service down")
		_, _, err := e.take("bid", bid)
		require.NoError(t, err)
		assert.Equal(t, [][]string{{}}, decisionRecipients(t, e.tender))
	})
}

// vselPick is a Package under evaluation of the Tender, with its live evaluation Stage and an offer to select.
type vselPick struct {
	pkg, inv, stage uuid.UUID
}

// vselWire gives the decision service its Procurement side and makes the Tender Active with a Package to choose.
func vselWire(t *testing.T, e *decisionEnv) vselPick {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	log := pgevidence.NewLog()
	invitations := svccomm.NewInvitations(svccomm.InvitationDeps{Store: pgcomm.NewStore(pool), Evidence: log})
	e.svc.WithSelector(svcproc.NewPackages(svcproc.PackageDeps{Store: pgproc.NewStore(pool), Invitations: invitations, Evidence: log}))
	setTenderState(t, e.tender, "active")
	p := vselPick{pkg: uuid.New(), inv: uuid.New()}
	vendor := uuid.New()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id, offer_due_at)
			VALUES ($1, $2, $3, 1, 'Steelwork', $4, '2099-01-01')`, []any{p.pkg, e.id.TenantID, e.tender, engDept}},
		{`UPDATE package SET state = 'issued' WHERE id = $1`, []any{p.pkg}},
		{`UPDATE package SET state = 'offers_received' WHERE id = $1`, []any{p.pkg}},
		{`UPDATE package SET state = 'under_evaluation' WHERE id = $1`, []any{p.pkg}},
		{`INSERT INTO vendor_copy (id, tenant_id, name, source_version, restore_epoch) VALUES ($1, $2, 'Vendor', 1, 0)`,
			[]any{vendor, e.id.TenantID}},
		{`INSERT INTO invitation (id, tenant_id, package_id, vendor_id, round) VALUES ($1, $2, $3, $4, 1)`,
			[]any{p.inv, e.id.TenantID, p.pkg, vendor}},
		{`UPDATE invitation SET status = 'offer_received', offer_amount = 980, offer_currency = 'AED' WHERE id = $1`, []any{p.inv}},
	} {
		_, err := admin(t).Exec(context.Background(), q.sql, q.args...)
		require.NoError(t, err)
	}
	p.stage = insertStage(t, e.id.TenantID, e.tender, "vendor_bid_evaluation", false)
	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET package_id = $2 WHERE id = $1`, p.stage, p.pkg)
	require.NoError(t, err)
	return p
}

func (p vselPick) input() svcseal.TakeInput {
	return svcseal.TakeInput{Kind: sealing.KindVendorSelection, Outcome: "selected", PackageID: &p.pkg, InvitationID: &p.inv}
}

func TestVendorSelectionSealedAtCreationSelectsTheOffer(t *testing.T) {
	e := newDecisionEnv(t, "")
	p := vselWire(t, e)

	got, _, err := e.take("vs", p.input())

	require.NoError(t, err)
	assert.Equal(t, sealing.DecisionSealed, got.State)
	assert.Equal(t, p.pkg, *got.PackageID)
	assert.Equal(t, p.inv, *got.InvitationID)
	assert.Equal(t, "selected", mvsText(t, `SELECT state::text FROM package WHERE id = $1`, p.pkg), "§7.4.5")
	assert.Equal(t, 1, mvsCount(t, `SELECT count(*) FROM invitation i JOIN decision_record d ON d.invitation_id = i.id
		WHERE i.id = $1 AND i.selected_at = d.sealed_at`, p.inv), "the selection time is the seal time")
	assert.Equal(t, "selected", mvsText(t, `SELECT state::text FROM stage WHERE id = $1`, p.stage), "the Package's evaluation Stage")
	assert.Equal(t, "active", tenderState(t, e.tender), "a selection leaves the Tender where it is")
	assert.Equal(t, []string{"DecisionRecorded", "PackageMoved", "StageMoved"}, entryTypes(t, e.tender)[len(entryTypes(t, e.tender))-3:])
}

func TestVendorSelectionReferenceRefusals(t *testing.T) {
	cases := []struct {
		name string
		in   func(p vselPick) svcseal.TakeInput
		want string
	}{
		{"no invitation named", func(p vselPick) svcseal.TakeInput {
			in := p.input()
			in.InvitationID = nil
			return in
		}, "DECISION_REFERENCE_INVALID"},
		{"a Package of no Tender", func(p vselPick) svcseal.TakeInput {
			in := p.input()
			other := uuid.New()
			in.PackageID = &other
			return in
		}, "DECISION_REFERENCE_INVALID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionEnv(t, "")
			p := vselWire(t, e)

			_, _, err := e.take("vs", tc.in(p))

			assert.Equal(t, tc.want, codeName(t, err))
			assert.Equal(t, "under_evaluation", mvsText(t, `SELECT state::text FROM package WHERE id = $1`, p.pkg))
		})
	}
}

// sealingDecisionEvents are the data of the Tender's TenderDecisionRecorded events, oldest first.
func sealingDecisionEvents(t *testing.T, tender uuid.UUID) []map[string]any {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT (payload::jsonb -> 'data')::text FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderDecisionRecorded' ORDER BY (payload::jsonb -> 'data' ->> 'chain_seq')::bigint`, tender.String())
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		require.NoError(t, rows.Scan(&raw))
		var data map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &data))
		out = append(out, data)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestDecisionRecordKeepsWhatTheDecisionRestedOn(t *testing.T) {
	e := newDecisionEnv(t, "")
	risk := insertRiskProfile(t, e.id.TenantID, e.tender, "40.00")
	stage := insertStage(t, e.id.TenantID, e.tender, "bid_no_bid", true)
	ref := svcseal.InputRef{Kind: "clarification", ID: uuid.New()}

	got, _, err := e.take("record", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", Rationale: "A sealed reason.",
		StageID: &stage, ReasonCategory: new("strategic"), InputRefs: []svcseal.InputRef{ref}})
	require.NoError(t, err)

	require.NotNil(t, got.RiskProfileID, "the latest Risk Profile is recorded when the request names none (§7.4.2 step 15)")
	assert.Equal(t, risk, *got.RiskProfileID)
	require.NotNil(t, got.StageID)
	assert.Equal(t, stage, *got.StageID)
	raw, err := json.Marshal(got.Inputs)
	require.NoError(t, err)
	var inputs map[string]any
	require.NoError(t, json.Unmarshal(raw, &inputs))
	assert.Equal(t, risk.String(), inputs["risk_profile_id"])
	assert.NotEmpty(t, inputs["risk_score"])
	assert.Equal(t, "r1", inputs["rule_version"])
	assert.Equal(t, stage.String(), inputs["stage_id"])
	assert.Equal(t, "strategic", inputs["reason_category"])
	assert.NotEmpty(t, inputs["estimated_value"])
	assert.Equal(t, "AED", inputs["estimated_value_currency"])
	assert.Equal(t, []any{map[string]any{"kind": "clarification", "id": ref.ID.String()}}, inputs["input_refs"])
	for _, absent := range []string{"deliverable_id", "price_terms", "pricing_handoff_id", "cost_build_up", "response_id"} {
		assert.NotContains(t, inputs, absent, "an input the decision did not rest on is left out")
	}

	state, protected := sealingDecisionColumns(t, got.ID)
	assert.Equal(t, string(sealing.DecisionSealed), state)
	assert.NotContains(t, protected, "A sealed reason.", "the rationale is stored encrypted")
	require.NotNil(t, got.Rationale)
	assert.Equal(t, "A sealed reason.", *got.Rationale)

	events := sealingDecisionEvents(t, e.tender)
	require.Len(t, events, 1)
	ev := events[0]
	assert.Equal(t, got.ID.String(), ev["decision_id"])
	assert.Equal(t, "bid", ev["kind"])
	assert.Equal(t, "bid", ev["outcome"])
	assert.Equal(t, "sealed", ev["state"])
	assert.Equal(t, e.id.UserID.String(), ev["accountable_user_id"])
	assert.Equal(t, risk.String(), ev["risk_profile_id"])
	assert.Equal(t, stage.String(), ev["stage_id"])
	assert.NotEmpty(t, ev["sealed_at"])
	assert.Equal(t, *got.CanonicalHash, ev["canonical_hash"])
	assert.NotZero(t, ev["chain_seq"])
}

func TestPriceDecisionTakenRecordsTheReturnedPricingHandoff(t *testing.T) {
	returned := &commercial.Handoff{ID: uuid.New(), DirectCost: new("100.00"), Currency: new("AED")}
	cases := []struct {
		name   string
		wired  bool
		latest *commercial.Handoff
	}{
		{"the latest returned hand-off", true, returned},
		{"no returned hand-off", true, nil},
		{"no Commercial side", false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionEnv(t, "")
			setTenderState(t, e.tender, "active")
			deliverable := decisionDeliverable(t, e)
			e.roles.role = portauth.DeliverableRole{ID: deliverable, Role: "compiled_offer", StageType: "bid_preparation"}
			if tc.wired {
				reads := commercialmocks.NewMockPricingReads(gomock.NewController(t))
				reads.EXPECT().LatestReturned(gomock.Any(), e.id.TenantID, e.tender).Return(tc.latest, nil)
				e.svc.WithPricing(reads)
			}

			got, _, err := e.take("price", svcseal.TakeInput{Kind: sealing.KindPrice, Outcome: "approved", DeliverableID: &deliverable,
				PriceTerms: &svcseal.PriceTerms{Margin: "10", Contingency: "5", FinalPrice: "1250.50", Currency: "AED"}})

			require.NoError(t, err)
			if tc.latest == nil {
				assert.NotContains(t, got.Inputs, "pricing_handoff_id")
				assert.NotContains(t, got.Inputs, "cost_build_up")
				return
			}
			assert.Equal(t, returned.ID.String(), got.Inputs["pricing_handoff_id"])
			assert.Equal(t, map[string]any{"direct_cost": "100.00", "currency": "AED"}, got.Inputs["cost_build_up"])
		})
	}
}

func TestDecisionWhoseSealFails_AnswersItsCodeAndKeepsOnlyTheLeasedKey(t *testing.T) {
	cases := []struct {
		name string
		code errcode.Code
	}{
		{"the signing service is down", errcode.SealingUnavailable},
		{"the timestamp authority is down", errcode.TimestampUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionEnv(t, "")
			e.keys.down = errcode.New(tc.code, "")

			_, _, err := e.take("seal", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})

			assert.Equal(t, tc.code.Name(), codeName(t, err))
			assert.Zero(t, sealingRejectRows(t, e.tender), "no decision is stored")
			assert.Equal(t, 1, sealingKeyRows(t, e.id.TenantID, "seal"), "the leased key row stays until its lease ends (§10.3 rule 10)")
			assert.Equal(t, "assessing", tenderState(t, e.tender))
		})
	}
}

func TestDecisionTakenForAnotherKind_HoldsNoPricingHandoff(t *testing.T) {
	e := newDecisionEnv(t, "")
	e.svc.WithPricing(commercialmocks.NewMockPricingReads(gomock.NewController(t)))

	got, _, err := e.take("bid", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})

	require.NoError(t, err, "no pricing read is expected, so any call fails the test")
	assert.NotContains(t, got.Inputs, "pricing_handoff_id")
	assert.NotContains(t, got.Inputs, "cost_build_up")
}

// countingTriggers counts the stage trigger checks a decision runs.
type countingTriggers struct {
	portlc.StageTriggers
	decisions int
}

func (c *countingTriggers) Decision(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string) {
	c.decisions++
}

func TestDecisionTake_PeerCompletesTheKeyBeforeTheClaim_ReplaysItAndRunsNothingAfter(t *testing.T) {
	e := newDecisionEnv(t, "")
	stage, _ := openDecisionStep(t, e)
	triggers := &countingTriggers{}
	e.svc.WithStageTriggers(triggers)
	in := svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid", StageID: &stage, StepKey: new("BidDecision")}
	var peer svcseal.Decision
	e.onEntitlements = func() {
		// The peer's completion fails, so a completion by the replaying call would show on the decision.
		e.engine.completeErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
		var err error
		peer, _, err = e.take("bid", in)
		require.NoError(t, err)
		e.engine.completeErr = nil
	}

	got, replayed, err := e.take("bid", in)

	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, peer.ID, "the peer committed between the replay lookup and the claim")
	assert.True(t, replayed)
	assert.Equal(t, peer.ID, got.ID)
	assert.Nil(t, got.StepCompletedAt, "the replaying call completes no step")
	assert.Equal(t, 1, triggers.decisions, "only the peer's seal runs the stage trigger check")
	assert.Equal(t, 1, sealingDecisionRows(t, e.tender))
}

func TestDecisionRefusedByItsChecks_SignsNothingAndLeavesTheKeyFree(t *testing.T) {
	cases := []struct {
		name   string
		code   string
		refuse func(t *testing.T, e *decisionEnv)
		mend   func(t *testing.T, e *decisionEnv)
	}{
		{"a closed Tender", "TENDER_CLOSED",
			func(t *testing.T, e *decisionEnv) { closeTender(t, e.tender) },
			nil},
		{"a risk-score limit with no Risk Profile", "RISK_PROFILE_REQUIRED",
			func(t *testing.T, e *decisionEnv) {
				changeSettings(t, e, `approval_limits = '[{"decision_kind":"bid","min_risk_score":0,"approver_role":"board"}]'`)
			},
			func(t *testing.T, e *decisionEnv) { changeSettings(t, e, `approval_limits = '[]'`) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionEnv(t, "")
			tc.refuse(t, e)

			_, _, err := e.take("again", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})

			require.Equal(t, tc.code, codeName(t, err))
			assert.Zero(t, e.keys.signs, "nothing is signed")
			assert.Zero(t, sealingRejectRows(t, e.tender))
			assert.Zero(t, sealingKeyRows(t, e.id.TenantID, "again"), "a refusal before the claim leaves no row")
			if tc.mend != nil {
				tc.mend(t, e)
				_, _, err = e.take("again", svcseal.TakeInput{Kind: sealing.KindBid, Outcome: "bid"})
				require.NoError(t, err, "the same key runs again")
			}
		})
	}
}
