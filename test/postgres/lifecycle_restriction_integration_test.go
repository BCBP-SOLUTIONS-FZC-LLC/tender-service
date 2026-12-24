//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	lifecyclehttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/tenderacl"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// restrictionEnv is a Tender with a shared department and an open step held by two people, the service that restricts it
// and the Tender ACL fake its grants go to.
type restrictionEnv struct {
	tenant, tender, kept, left uuid.UUID
	svc                        *svclc.Restriction
	acl                        *fakeACL
	id                         identity.Identity
	ctx                        context.Context
	pool                       *pgcommon.Pool
}

func newRestrictionEnv(t *testing.T, hooks ...svclc.RestrictedHook) *restrictionEnv {
	t.Helper()
	return newRestrictionEnvWith(t, nil, hooks...)
}

// newRestrictionEnvWith builds the services with every port they depend on wrapped by f, when f is set.
func newRestrictionEnvWith(t *testing.T, f *faults, hooks ...svclc.RestrictedHook) *restrictionEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = ARRAY[$2::uuid] WHERE id = $1`, tender, uuid.New())
	require.NoError(t, err)
	stage := insertStage(t, tenant, tender, "bid_preparation", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
	kept, left := uuid.New(), uuid.New()
	acl := &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{}}
	engine := &fakeEngine{steps: []portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "prep", Holders: []uuid.UUID{kept, left}}}}

	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	store := pglc.NewStore(pool)
	ctrl := gomock.NewController(t)
	cache := mocks.NewMockCache(ctrl)
	cache.EXPECT().Delete(gomock.Any(), gomock.Any()).AnyTimes()
	cache.EXPECT().Set(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().BatchCheck(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
			out := make([]access.Grant, len(pairs))
			for i, p := range pairs {
				if g, ok := acl.grants[p.UserID]; ok {
					out[i] = access.Grant{Level: g.Level}
				}
			}
			return out, nil
		}).AnyTimes()
	wstore := wrapped[portlc.Store](t, f, "Store", lifecyclemocks.NewMockStore, portlc.Store(store))
	standing := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), wrapped[port.Grants](t, f, "Grants", mocks.NewMockGrants, port.Grants(grants)), wstore)
	keys := wrapped[port.IdempotencyStore](t, f, "Idem", mocks.NewMockIdempotencyStore, pgidem.NewStore())
	writes := write.NewRunner(tx, keys)
	log := wrapped[port.EvidenceLog](t, f, "Evidence", mocks.NewMockEvidenceLog, pgevidence.NewLog())
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("vault:v1:request", nil).AnyTimes()
	tenders := svclc.NewTenders(standing, wstore, log, wrapped[port.Outbox](t, f, "Outbox", mocks.NewMockOutbox, postgres.NewOutbox()), writes, crypto)
	grantDeps := svclc.GrantDeps{
		Store: store, ACL: acl, Engine: engine, Writes: writes, Tx: tx, Evidence: log, Outbox: postgres.NewOutbox(),
		Cache: cache, Crypto: crypto, Log: mocks.NewMockLogger(ctrl), Lease: 30 * time.Second,
	}
	if f != nil {
		faultDeps(t, f, &grantDeps)
	}
	grantSvc := svclc.NewGrants(grantDeps)
	sharing := svclc.NewSharing(standing, tx, wstore, directory{}, log, postgres.NewOutbox(), cache)
	return &restrictionEnv{
		tenant: tenant, tender: tender, kept: kept, left: left, acl: acl, pool: pool, ctx: asTenant(tenant),
		svc: svclc.NewRestriction(tenders, grantSvc, sharing, standing, keys, hooks...),
		id:  identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}},
	}
}

func (e *restrictionEnv) restrict(key string, retained ...lifecycle.AccessGrant) (svclc.RestrictionResult, bool, error) {
	return e.svc.Restrict(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, retained)
}

// count reads one number of the Tender's rows.
func (e *restrictionEnv) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func TestRestriction(t *testing.T) {
	env := newRestrictionEnv(t)
	tenant, tender, kept, left := env.tenant, env.tender, env.kept, env.left
	svc, id, ctx := env.svc, env.id, env.ctx

	before, err := svc.State(ctx, id, tender)
	require.NoError(t, err)
	assert.False(t, before.Restricted)
	assert.Len(t, before.Shared, 1)
	assert.Len(t, before.Holders, 2)
	assert.True(t, before.Complete)

	retained := []lifecycle.AccessGrant{{UserID: kept, Level: access.LevelEdit}}
	key := &write.Key{Value: "restrict", Fingerprint: "r"}
	res, replayed, err := svc.Restrict(ctx, id, key, tender, retained)
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.True(t, res.Tender.Restricted)
	assert.Empty(t, res.Tender.SharedDepartmentIDs, "the restriction clears the shares")
	assert.Equal(t, []svclc.GrantOutcome{{UserID: kept, Granted: true}}, res.Grants)
	assert.Equal(t, []uuid.UUID{left}, res.HoldersWithoutGrant)

	again, replayed, err := svc.Restrict(ctx, id, key, tender, retained)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, res.Grants, again.Grants, "a replay reads the outcomes from the grant list")

	after, err := svc.State(ctx, id, tender)
	require.NoError(t, err)
	has := map[uuid.UUID]bool{}
	for _, h := range after.Holders {
		has[h.UserID] = h.HasGrant
	}
	assert.Equal(t, map[uuid.UUID]bool{kept: true, left: false}, has)

	entries := map[string]int{}
	rows, err := admin(t).Query(context.Background(), `SELECT entry_type FROM evidence_log WHERE chain_key = $1`, tender)
	require.NoError(t, err)
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		entries[s]++
	}
	assert.Equal(t, 1, entries["RestrictionApplied"])
	assert.Equal(t, 1, entries["DepartmentsUnshared"], "one per department that held a share")
	assert.Equal(t, 1, entries["GrantRequested"])

	events := map[string]int{}
	rows, err = admin(t).Query(context.Background(), `SELECT event_type FROM outbox_events WHERE ordering_key = $1`, tender.String())
	require.NoError(t, err)
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		events[s]++
	}
	for _, e := range []string{"TenderRestricted", "TenderDepartmentsChanged", "TenderAccessGranted", "TenderGrantRequired"} {
		assert.Equal(t, 1, events[e], e)
	}

	changed := lifecycleEvents(t, tender.String(), "TenderDepartmentsChanged")
	require.Len(t, changed, 1)
	assert.Empty(t, changed[0]["departments"], "no department works on the Tender, and the event of a restriction carries no shared one")

	var completed bool
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT response_status IS NOT NULL FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, tenant, "restrict:"+kept.String()).Scan(&completed))
	assert.True(t, completed, "each retained grant completes its own key row")
}

func TestRestrictionOfARestrictedTenderMintsNoGrantAndAnswersTheCurrentState(t *testing.T) {
	e := newRestrictionEnv(t)
	first, _, err := e.restrict("restrict-first", lifecycle.AccessGrant{UserID: e.kept, Level: access.LevelEdit})
	require.NoError(t, err)
	require.Equal(t, []svclc.GrantOutcome{{UserID: e.kept, Granted: true}}, first.Grants)
	mints := e.acl.calls
	applied := e.count(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestrictionApplied'`, e.tender)
	requested := e.count(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'GrantRequested'`, e.tender)
	events := e.count(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1`, e.tender.String())
	version := e.count(t, `SELECT departments_version FROM tender WHERE id = $1`, e.tender)
	require.Equal(t, 1, applied)

	// A second request under another key finds the Tender restricted, so it is no replay of the first.
	stranger := uuid.New()
	res, replayed, err := e.restrict("restrict-second",
		lifecycle.AccessGrant{UserID: e.kept, Level: access.LevelEdit}, lifecycle.AccessGrant{UserID: stranger, Level: access.LevelView})
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.True(t, res.Tender.Restricted, "the answer is the Tender's current state")
	assert.Equal(t, []svclc.GrantOutcome{
		{UserID: e.kept, Granted: true},
		{UserID: stranger, ErrorCode: "GRANT_NOT_FOUND"},
	}, res.Grants, "each retained grant is read from the list, and one that was never minted is reported as missing")
	assert.Equal(t, []uuid.UUID{e.left}, res.HoldersWithoutGrant)

	assert.Equal(t, mints, e.acl.calls, "no grant is minted")
	assert.NotContains(t, e.acl.grants, stranger)
	assert.Equal(t, applied, e.count(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestrictionApplied'`, e.tender),
		"the Tender matches no row, so it gets no second entry")
	assert.Equal(t, requested, e.count(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'GrantRequested'`, e.tender))
	assert.Equal(t, events, e.count(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1`, e.tender.String()), "and no event")
	assert.Equal(t, version, e.count(t, `SELECT departments_version FROM tender WHERE id = $1`, e.tender), "the department list does not change")
	assert.Zero(t, e.count(t, `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key LIKE 'restrict-second:%'`, e.tenant),
		"no grant row is claimed for the second request")
}

// restrictedHook is another module's effect of a restriction. It records each call with what the restricting
// transaction holds at that moment: the Tender's flag as the transaction reads it and as another connection reads it.
type restrictedHook struct {
	t         *testing.T
	store     *pglc.Store
	err       error
	calls     []hookCall
	inTx      []bool
	outsideTx []bool
}

type hookCall struct {
	tenant, tender uuid.UUID
	chainSeq       int64
}

func (h *restrictedHook) OnTenderRestricted(ctx context.Context, tenantID, tenderID uuid.UUID, chainSeq int64) error {
	h.calls = append(h.calls, hookCall{tenant: tenantID, tender: tenderID, chainSeq: chainSeq})
	read, err := h.store.Get(ctx, tenantID, tenderID)
	require.NoError(h.t, err)
	h.inTx = append(h.inTx, read.Restricted)
	var outside bool
	require.NoError(h.t, admin(h.t).QueryRow(context.Background(), `SELECT restricted FROM tender WHERE id = $1`, tenderID).Scan(&outside))
	h.outsideTx = append(h.outsideTx, outside)
	return h.err
}

func TestRestrictionRunsTheRegisteredHooksInTheRestrictingTransaction(t *testing.T) {
	cases := []struct {
		name    string
		hookErr error
		// restricted is whether the Tender ends up restricted; attempts is how many times it is restricted, each under its
		// own key; calls is how many times the hook runs.
		restricted bool
		attempts   int
		calls      int
	}{
		{"the hook runs once, with the chain position of the restriction, before the commit", nil, true, 1, 1},
		{"a Tender already restricted runs no hook", nil, true, 2, 1},
		{"a hook that fails undoes the restriction", errors.New("outcome record unavailable"), false, 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hook := &restrictedHook{t: t, err: tc.hookErr}
			e := newRestrictionEnv(t, hook)
			hook.store = pglc.NewStore(e.pool)

			var err error
			for i := range tc.attempts {
				_, _, err = e.restrict(fmt.Sprintf("restrict-%d", i), lifecycle.AccessGrant{UserID: e.kept, Level: access.LevelEdit})
			}
			if tc.hookErr != nil {
				require.ErrorIs(t, err, tc.hookErr)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, hook.calls, tc.calls)
			call := hook.calls[0]
			assert.Equal(t, e.tenant, call.tenant)
			assert.Equal(t, e.tender, call.tender)
			assert.True(t, hook.inTx[0], "the hook runs after the restricting statement")
			assert.False(t, hook.outsideTx[0], "in the restricting transaction, which has not committed yet")

			restricted := e.count(t, `SELECT count(*) FROM tender WHERE id = $1 AND restricted`, e.tender)
			assert.Equal(t, map[bool]int{true: 1, false: 0}[tc.restricted], restricted)
			applied := e.count(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestrictionApplied'`, e.tender)
			if !tc.restricted {
				assert.Zero(t, applied, "the entry goes with the transaction")
				assert.Zero(t, e.count(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderRestricted'`, e.tender.String()))
				return
			}
			var seq int64
			require.NoError(t, admin(t).QueryRow(context.Background(),
				`SELECT seq FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestrictionApplied'`, e.tender).Scan(&seq))
			assert.Equal(t, seq, call.chainSeq, "the hook is told the position of the RestrictionApplied entry")
		})
	}
}

func TestRestrictionReturnsEveryStoreAndPeerFailure(t *testing.T) {
	const outcome = "a grant that cannot be minted is reported in the outcomes, with the holder left without a grant (§7.1.27)"
	absorbed := map[string]string{"ACL.Grant": outcome, "ACL.Grants": outcome, "Tx.RunInTx": outcome, "Store.GetForUpdate#2": outcome,
		"Outbox.Enqueue#2": outcome, "Idem.Complete#2": outcome}
	mapped := map[string]errcode.Code{"Engine.OpenSteps": errcode.WorkflowEngineUnavailable}
	t.Run("the state of the Tender", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newRestrictionEnvWith(t, f)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, err := e.svc.State(e.ctx, e.id, e.tender)
				return err
			}}
		}, absorbed, mapped)
	})
	t.Run("a restriction that keeps one holder's grant", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newRestrictionEnvWith(t, f)
			return failureScenario{writes: tenderWrites(t, e.tender), steps: true, run: func() error {
				_, _, err := e.restrict("restrict", lifecycle.AccessGrant{UserID: e.kept, Level: access.LevelEdit})
				return err
			}}
		}, absorbed, mapped)
	})
	const bestEffort = "a repeat reads the open steps only to name the holders without a grant, and a failed read leaves them empty (§7.1.27)"
	repeatAbsorbed := map[string]string{"Store.Stages#1": bestEffort, "Engine.OpenSteps#1": bestEffort}
	for k, v := range absorbed {
		repeatAbsorbed[k] = v
	}
	t.Run("the repeat of a restriction", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newRestrictionEnvWith(t, f)
			_, _, err := e.restrict("restrict", lifecycle.AccessGrant{UserID: e.kept, Level: access.LevelEdit})
			require.NoError(t, err)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.restrict("restrict", lifecycle.AccessGrant{UserID: e.kept, Level: access.LevelEdit})
				return err
			}}
		}, repeatAbsorbed, nil)
	})
}

// lifecycleACLServer is the Tender ACL Service as the real client reaches it over HTTP: one Tender's grant list, paged
// by limit and offset, and the grant route. The routes answer concurrent calls.
type lifecycleACLServer struct {
	srv *httptest.Server
	// onGrant, when set before the first request, runs at the start of every grant call, outside the server's lock.
	onGrant func()

	mu         sync.Mutex
	entries    []lifecycleACLEntry
	refused    map[uuid.UUID]string
	listStatus int
	offsets    []int
}

type lifecycleACLEntry struct {
	UserID        uuid.UUID `json:"user_id"`
	AccessLevel   string    `json:"access_level"`
	GrantedBy     uuid.UUID `json:"granted_by"`
	CreatedAt     time.Time `json:"created_at"`
	RecordVersion int64     `json:"record_version"`
}

func newLifecycleACLServer(t *testing.T) *lifecycleACLServer {
	t.Helper()
	s := &lifecycleACLServer{refused: map[uuid.UUID]string{}}
	s.srv = httptest.NewServer(s)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *lifecycleACLServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		s.mu.Lock()
		defer s.mu.Unlock()
		s.offsets = append(s.offsets, offset)
		if s.listStatus != 0 {
			w.WriteHeader(s.listStatus)
			return
		}
		start := min(offset, len(s.entries))
		end := min(start+limit, len(s.entries))
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": s.entries[start:end], "has_more": end < len(s.entries)})
		return
	}
	var req struct {
		UserID      uuid.UUID `json:"user_id"`
		AccessLevel string    `json:"access_level"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if s.onGrant != nil {
		s.onGrant()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if code, ok := s.refused[req.UserID]; ok {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]string{"errorCode": code})
		return
	}
	for _, e := range s.entries {
		if e.UserID == req.UserID {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"errorCode": "DUPLICATE_GRANT"})
			return
		}
	}
	entry := lifecycleACLEntry{UserID: req.UserID, AccessLevel: req.AccessLevel, GrantedBy: uuid.New(), CreatedAt: time.Now().UTC(), RecordVersion: 1}
	s.entries = append(s.entries, entry)
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(entry)
}

// seed adds a grant to the list as it stands before the request under test.
func (s *lifecycleACLServer) seed(user uuid.UUID, level string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, lifecycleACLEntry{UserID: user, AccessLevel: level, GrantedBy: uuid.New(), CreatedAt: time.Now().UTC(), RecordVersion: 1})
}

func (s *lifecycleACLServer) refuse(user uuid.UUID, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused[user] = code
}

func (s *lifecycleACLServer) failList(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listStatus = status
}

// held is the level the list holds for the user, empty when it holds none.
func (s *lifecycleACLServer) held(user uuid.UUID) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		if e.UserID == user {
			return e.AccessLevel
		}
	}
	return ""
}

func (s *lifecycleACLServer) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// listOffsets are the offsets of the list pages read so far, in the order of the reads.
func (s *lifecycleACLServer) listOffsets() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.offsets...)
}

// lifecycleEngine is the workflow engine with an open-step read that fails for the instances it is told to.
type lifecycleEngine struct {
	*fakeEngine
	failing map[uuid.UUID]bool
}

func (e *lifecycleEngine) OpenSteps(ctx context.Context, caller identity.Identity, instanceID, assignee *uuid.UUID) ([]portlc.Step, error) {
	if instanceID != nil && e.failing[*instanceID] {
		return nil, errors.New("engine unavailable")
	}
	return e.fakeEngine.OpenSteps(ctx, caller, instanceID, assignee)
}

// lifecycleLockProbe counts the Tender row locks a service takes through the store, and how many ran in a transaction. It
// fails them all when err is set.
type lifecycleLockProbe struct {
	portlc.Store
	locks, inTx atomic.Int64
	err         error
}

func (p *lifecycleLockProbe) GetForUpdate(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error) {
	p.locks.Add(1)
	if _, ok := postgres.TxFrom(ctx); ok {
		p.inTx.Add(1)
	}
	if p.err != nil {
		return lifecycle.Tender{}, p.err
	}
	return p.Store.GetForUpdate(ctx, tenantID, id)
}

// lifecycleRestrictFixture is an accepted Tender with live Stages whose open step is held by two people, the Restriction
// service over the real stores and the real Tender ACL client, and the real router in front of it.
type lifecycleRestrictFixture struct {
	tenant, tender, kept, left uuid.UUID
	admin                      identity.Identity
	svc                        *svclc.Restriction
	api                        *httpAPI
	acl                        *lifecycleACLServer
	cache                      *memCache
	locks                      *lifecycleLockProbe
	keys                       port.IdempotencyStore
	tx                         *postgres.Transactor
	path                       string
}

type lifecycleRestrictOpts struct {
	// stages is the number of live Stages with an instance, one when zero. The open-step read of the first engineFails
	// of them fails; the others hold one step with both people.
	stages, engineFails int
}

func newLifecycleRestrictFixture(t *testing.T, opts lifecycleRestrictOpts) *lifecycleRestrictFixture {
	t.Helper()
	tenant, tender := acceptedTender(t)
	stageTypes := []string{"bid_preparation", "expression_of_interest", "prequalification"}
	instances := make([]uuid.UUID, max(opts.stages, 1))
	for i := range instances {
		stage := insertStage(t, tenant, tender, stageTypes[i], true)
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instances[i]))
	}
	kept, left := uuid.New(), uuid.New()
	var steps []portlc.Step
	failing := map[uuid.UUID]bool{}
	for i, instance := range instances {
		if i < opts.engineFails {
			failing[instance] = true
			continue
		}
		steps = append(steps, portlc.Step{ID: uuid.New(), InstanceID: instance, NodeKey: "prep", Holders: []uuid.UUID{kept, left}})
	}
	engine := &lifecycleEngine{fakeEngine: &fakeEngine{steps: steps}, failing: failing}
	acl := newLifecycleACLServer(t)

	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	store := pglc.NewStore(pool)
	probe := &lifecycleLockProbe{Store: store}
	ctrl := gomock.NewController(t)
	cache := &memCache{m: map[string][]byte{}}
	standing := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), mocks.NewMockGrants(ctrl), store)
	keys := pgidem.NewStore()
	writes := write.NewRunner(tx, keys)
	log, outbox := pgevidence.NewLog(), postgres.NewOutbox()
	tenders := svclc.NewTenders(standing, store, log, outbox, writes, openCrypto{})
	grantSvc := svclc.NewGrants(svclc.GrantDeps{
		Store: probe, ACL: tenderacl.New(peer.New("tender_acl", acl.srv.URL, nil), time.Minute, time.Minute, time.Minute), Engine: engine,
		Writes: writes, Tx: tx, Evidence: log, Outbox: outbox, Cache: cache, Crypto: openCrypto{}, Log: mocks.NewMockLogger(ctrl), Lease: 30 * time.Second,
	})
	sharing := svclc.NewSharing(standing, tx, store, directory{}, log, outbox, cache)
	svc := svclc.NewRestriction(tenders, grantSvc, sharing, standing, keys)
	routes := lifecyclehttp.Routes(lifecyclehttp.Services{
		Restriction: svc, Callers: lifecyclehttp.Callers{Delegation: httpDelegation, Operator: httpOperator},
	})
	return &lifecycleRestrictFixture{
		tenant: tenant, tender: tender, kept: kept, left: left, svc: svc, api: newHTTPAPI(t, routes), acl: acl, cache: cache, locks: probe,
		keys: keys, tx: tx, path: "/api/v1/tenders/" + tender.String() + "/restriction",
		admin: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}},
	}
}

// put restricts the Tender as the administrator under a fresh key.
func (f *lifecycleRestrictFixture) put(body any) *apiResponse {
	return f.putAs(f.admin, uuid.NewString(), body)
}

func (f *lifecycleRestrictFixture) putAs(caller identity.Identity, key string, body any) *apiResponse {
	return f.api.do(caller, http.MethodPut, f.path, body, "Idempotency-Key", key)
}

func lifecycleRetain(user uuid.UUID, level string) map[string]any {
	return map[string]any{"user_id": user, "access_level": level}
}

func lifecycleRetained(grants ...map[string]any) map[string]any {
	return map[string]any{"retained_grants": grants}
}

// lifecycleOutcomes is the grants of a 200 answer, in the order of the request.
func lifecycleOutcomes(t *testing.T, r *apiResponse) []map[string]any {
	t.Helper()
	raw, ok := r.JSON(t)["grants"].([]any)
	require.True(t, ok, "grants is a list: %s", r.Body)
	out := make([]map[string]any, len(raw))
	for i, g := range raw {
		out[i] = g.(map[string]any)
	}
	return out
}

func lifecycleRestricted(t *testing.T, r *apiResponse) bool {
	t.Helper()
	return r.JSON(t)["tender"].(map[string]any)["restricted"].(bool)
}

func lifecycleCount(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func TestRestrictionRouteAnswersTheBodyShapes(t *testing.T) {
	hundred := make([]map[string]any, 100)
	for i := range hundred {
		hundred[i] = lifecycleRetain(uuid.New(), "view")
	}
	cases := []struct {
		name string
		body any
		// grants is the number of outcomes the answer lists.
		grants int
	}{
		{name: "exactly 100 retained grants pass the count check and are minted", body: map[string]any{"retained_grants": hundred}, grants: 100},
		{name: "an empty object restricts with no retained grant", body: `{}`},
		{name: "a null retained_grants restricts with no retained grant", body: `{"retained_grants":null}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
			got := f.put(tc.body).ok(t, http.StatusOK)
			assert.True(t, lifecycleRestricted(t, got))
			outcomes := lifecycleOutcomes(t, got)
			require.Len(t, outcomes, tc.grants)
			for _, o := range outcomes {
				assert.Equal(t, "granted", o["status"])
			}
			assert.Equal(t, tc.grants, f.acl.size(), "one grant is minted for each retained grant")
			if tc.grants == 0 {
				assert.ElementsMatch(t, []any{f.kept.String(), f.left.String()}, got.JSON(t)["holders_without_grant"].([]any))
			}
		})
	}
}

func TestRestrictionRouteRefusesACallerWithoutAccessToTheTender(t *testing.T) {
	cases := []struct {
		name   string
		caller func(f *lifecycleRestrictFixture) identity.Identity
		tender func(f *lifecycleRestrictFixture) string
		status int
		code   string
	}{
		{name: "a caller with neither role is refused",
			caller: func(f *lifecycleRestrictFixture) identity.Identity {
				return identity.Identity{TenantID: f.tenant, UserID: uuid.New()}
			},
			tender: func(f *lifecycleRestrictFixture) string { return f.tender.String() },
			status: http.StatusForbidden, code: "ROLE_INSUFFICIENT"},
		{name: "an unknown Tender",
			caller: func(f *lifecycleRestrictFixture) identity.Identity { return f.admin },
			tender: func(*lifecycleRestrictFixture) string { return uuid.NewString() },
			status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "a Tender of another tenant",
			caller: func(*lifecycleRestrictFixture) identity.Identity {
				return identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
			},
			tender: func(f *lifecycleRestrictFixture) string { return f.tender.String() },
			status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
			path := "/api/v1/tenders/" + tc.tender(f) + "/restriction"
			f.api.do(tc.caller(f), http.MethodPut, path, lifecycleRetained(lifecycleRetain(f.kept, "edit")), "Idempotency-Key", uuid.NewString()).
				refused(t, tc.status, tc.code)
			assert.Zero(t, lifecycleCount(t, `SELECT count(*) FROM tender WHERE id = $1 AND restricted`, f.tender), "the refusal restricts nothing")
			assert.Zero(t, f.acl.size(), "and mints nothing")
		})
	}
}

func TestRestrictionRouteGoesOnWhenTheEngineAnswersForSomeStages(t *testing.T) {
	f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{stages: 2, engineFails: 1})
	got := f.put(lifecycleRetained(lifecycleRetain(f.kept, "edit"))).ok(t, http.StatusOK)
	assert.True(t, lifecycleRestricted(t, got))
	assert.Equal(t, []any{f.left.String()}, got.JSON(t)["holders_without_grant"], "the steps of the Stage that answered name the holders left without a grant")
	assert.Equal(t, 1, lifecycleCount(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderGrantRequired'`, f.tender.String()),
		"one holder of the one step read is announced")
}

func TestRestrictionRouteReportsWhetherTheOpenStepReadWasComplete(t *testing.T) {
	cases := []struct {
		name string
		opts lifecycleRestrictOpts
		want bool
	}{
		{name: "every Stage answered", opts: lifecycleRestrictOpts{stages: 2}, want: true},
		{name: "one Stage did not answer", opts: lifecycleRestrictOpts{stages: 2, engineFails: 1}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleRestrictFixture(t, tc.opts)
			got := f.put(lifecycleRetained(lifecycleRetain(f.kept, "edit"))).ok(t, http.StatusOK)
			assert.Equal(t, tc.want, got.JSON(t)["open_step_holders_complete"])
		})
	}
}

// lifecycleReplayEngine reads the open steps of the fixture's Stage until down is set.
type lifecycleReplayEngine struct {
	*fakeEngine
	down  atomic.Bool
	reads atomic.Int64
}

func (e *lifecycleReplayEngine) OpenSteps(ctx context.Context, caller identity.Identity, instanceID, assignee *uuid.UUID) ([]portlc.Step, error) {
	e.reads.Add(1)
	if e.down.Load() {
		return nil, errors.New("engine unavailable")
	}
	return e.fakeEngine.OpenSteps(ctx, caller, instanceID, assignee)
}

// lifecycleReplayCrypto seals until down is set, and counts the seals.
type lifecycleReplayCrypto struct {
	openCrypto
	down    atomic.Bool
	encrypt atomic.Int64
}

func (c *lifecycleReplayCrypto) Encrypt(ctx context.Context, tenantID uuid.UUID, keyName string, entryID uuid.UUID, plain []byte) (string, error) {
	c.encrypt.Add(1)
	if c.down.Load() {
		return "", errors.New("transit engine unavailable")
	}
	return c.openCrypto.Encrypt(ctx, tenantID, keyName, entryID, plain)
}

func TestRestrictionReplayOfACompletedKeyNeedsNeitherTheEngineNorTheTransitEngine(t *testing.T) {
	cases := []struct {
		name       string
		engineDown bool
		wantHolder []uuid.UUID
		wantFull   bool
	}{
		{name: "the engine answers", wantFull: true},
		{name: "the engine is down", engineDown: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
			var instance uuid.UUID
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE tender_id = $1`, f.tender).Scan(&instance))
			engine := &lifecycleReplayEngine{fakeEngine: &fakeEngine{steps: []portlc.Step{
				{ID: uuid.New(), InstanceID: instance, NodeKey: "prep", Holders: []uuid.UUID{f.kept, f.left}},
			}}}
			crypto := &lifecycleReplayCrypto{}
			ctrl := gomock.NewController(t)
			standing := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), mocks.NewMockGrants(ctrl), f.locks)
			log, outbox := pgevidence.NewLog(), postgres.NewOutbox()
			writes := write.NewRunner(f.tx, f.keys)
			tenders := svclc.NewTenders(standing, f.locks, log, outbox, writes, crypto)
			grantSvc := svclc.NewGrants(svclc.GrantDeps{
				Store: f.locks, ACL: tenderacl.New(peer.New("tender_acl", f.acl.srv.URL, nil), time.Minute, time.Minute, time.Minute), Engine: engine,
				Writes: writes, Tx: f.tx, Evidence: log, Outbox: outbox, Cache: f.cache, Crypto: crypto, Log: mocks.NewMockLogger(ctrl), Lease: 30 * time.Second,
			})
			sharing := svclc.NewSharing(standing, f.tx, f.locks, directory{}, log, outbox, f.cache)
			svc := svclc.NewRestriction(tenders, grantSvc, sharing, standing, f.keys)

			ctx := asTenant(f.tenant)
			key := &write.Key{Value: "replay-" + uuid.NewString(), Fingerprint: "fp"}
			retained := []lifecycle.AccessGrant{{UserID: f.kept, Level: access.LevelEdit}}
			first, replayed, err := svc.Restrict(ctx, f.admin, key, f.tender, retained)
			require.NoError(t, err)
			require.False(t, replayed)
			require.True(t, first.Grants[0].Granted)

			engine.down.Store(tc.engineDown)
			crypto.down.Store(true)
			sealed := crypto.encrypt.Load()
			got, replayed, err := svc.Restrict(ctx, f.admin, key, f.tender, retained)
			require.NoError(t, err, "the replay is answered from the stored key")
			assert.True(t, replayed)
			assert.Equal(t, sealed, crypto.encrypt.Load(), "a replay seals nothing")
			assert.True(t, got.Tender.Restricted)
			require.Len(t, got.Grants, 1)
			assert.True(t, got.Grants[0].Granted, "the grant is read from the ACL list")
			if tc.engineDown {
				assert.Empty(t, got.HoldersWithoutGrant, "a failed best-effort read leaves the holders empty")
			} else {
				assert.Equal(t, []uuid.UUID{f.left}, got.HoldersWithoutGrant)
			}
			assert.Equal(t, tc.wantFull, got.OpenStepHoldersComplete)
		})
	}
}

func TestRestrictionRouteRefusesARepeatedRetainedUser(t *testing.T) {
	f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
	f.put(lifecycleRetained(lifecycleRetain(f.kept, "edit"), lifecycleRetain(f.kept, "view"))).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Zero(t, lifecycleCount(t, `SELECT count(*) FROM tender WHERE id = $1 AND restricted`, f.tender), "nothing is written")
	assert.Zero(t, f.acl.size(), "and nothing is minted")
}

func TestRestrictionRouteListsEachHolderLeftWithoutAGrantOnce(t *testing.T) {
	f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{stages: 2})
	f.acl.refuse(f.kept, "GRANTEE_NOT_ACTIVE_MEMBER")

	got := f.put(lifecycleRetained(lifecycleRetain(f.kept, "edit"))).ok(t, http.StatusOK)

	assert.ElementsMatch(t, []any{f.kept.String(), f.left.String()}, got.JSON(t)["holders_without_grant"].([]any),
		"a retained holder whose grant failed is listed, and a holder of two steps is listed once")
}

func TestRestrictionRouteRefusesMalformedRetainedGrants(t *testing.T) {
	over := make([]map[string]any, 101)
	for i := range over {
		over[i] = lifecycleRetain(uuid.New(), "view")
	}
	one := func(extra map[string]any) map[string]any {
		g := map[string]any{"user_id": uuid.New(), "access_level": "view"}
		maps.Copy(g, extra)
		return lifecycleRetained(g)
	}
	cases := []struct {
		name, field string
		body        any
	}{
		{"101 grants", "retained_grants", map[string]any{"retained_grants": over}},
		{"no level", "retained_grants", lifecycleRetained(map[string]any{"user_id": uuid.New()})},
		{"a null level", "retained_grants", one(map[string]any{"access_level": nil})},
		{"an unknown level", "retained_grants", one(map[string]any{"access_level": "owner"})},
		{"an empty reason", "reason", one(map[string]any{"reason": ""})},
		{"a reason with a control character", "reason", one(map[string]any{"reason": "a\u0007b"})},
		{"a reason of 501 characters", "reason", one(map[string]any{"reason": strings.Repeat("é", 501)})},
	}
	f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := f.put(tc.body)
			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			assert.Contains(t, string(got.Body), tc.field)
		})
	}
	assert.Zero(t, lifecycleCount(t, `SELECT count(*) FROM tender WHERE id = $1 AND restricted`, f.tender))
	assert.Zero(t, f.acl.size())

	f.put(one(map[string]any{"reason": strings.Repeat("é", 500)})).ok(t, http.StatusOK)
}

func TestRestrictionRouteReportsEachGrantThatCannotBeMinted(t *testing.T) {
	cases := []struct {
		name string
		// arrange sets the ACL and answers the retained grants and the outcome of each.
		arrange func(f *lifecycleRestrictFixture) (retained []map[string]any, want []map[string]any)
	}{
		{name: "a peer refusal fails that grant and the others are granted",
			arrange: func(f *lifecycleRestrictFixture) ([]map[string]any, []map[string]any) {
				other := uuid.New()
				f.acl.refuse(f.kept, "GRANTEE_NOT_ACTIVE_MEMBER")
				return []map[string]any{lifecycleRetain(f.kept, "edit"), lifecycleRetain(other, "view")},
					[]map[string]any{{"user_id": f.kept.String(), "status": "failed", "error_code": "GRANTEE_NOT_ACTIVE_MEMBER"},
						{"user_id": other.String(), "status": "granted"}}
			}},
		{name: "a holder that already holds the same level is granted and one that holds another level fails",
			arrange: func(f *lifecycleRestrictFixture) ([]map[string]any, []map[string]any) {
				f.acl.seed(f.kept, "edit")
				f.acl.seed(f.left, "edit")
				return []map[string]any{lifecycleRetain(f.kept, "edit"), lifecycleRetain(f.left, "approve")},
					[]map[string]any{{"user_id": f.kept.String(), "status": "granted"},
						{"user_id": f.left.String(), "status": "failed", "error_code": "GRANT_DUPLICATE"}}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
			retained, want := tc.arrange(f)
			got := f.put(lifecycleRetained(retained...)).ok(t, http.StatusOK)
			assert.True(t, lifecycleRestricted(t, got), "the restriction stands whatever the grants answer")
			assert.Equal(t, want, lifecycleOutcomes(t, got))
		})
	}
}

func TestRestrictionRouteMintsAtMostFiveGrantsAtOnce(t *testing.T) {
	const grants, limit = 8, 5
	f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
	var inFlight, peak atomic.Int64
	full := make(chan struct{})
	var once sync.Once
	// The first five calls wait for each other, so five are certainly in flight together; a sixth could only start by
	// exceeding the bound.
	f.acl.onGrant = func() {
		n := inFlight.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		if n == limit {
			once.Do(func() { close(full) })
		}
		select {
		case <-full:
		case <-time.After(30 * time.Second):
		}
		inFlight.Add(-1)
	}
	retained := make([]map[string]any, grants)
	for i := range retained {
		retained[i] = lifecycleRetain(uuid.New(), "view")
	}
	got := f.put(lifecycleRetained(retained...)).ok(t, http.StatusOK)
	for _, o := range lifecycleOutcomes(t, got) {
		assert.Equal(t, "granted", o["status"])
	}
	assert.EqualValues(t, limit, peak.Load(), "five calls ran together and no more")
	assert.EqualValues(t, grants, f.locks.locks.Load(), "each grant locks the Tender")
	assert.EqualValues(t, grants, f.locks.inTx.Load(), "each in a transaction of its own")
}

func TestRestrictionRouteClearsTheCachesOfTheHoldersAndGrantees(t *testing.T) {
	f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
	ctx := context.Background()
	extra, stranger := uuid.New(), uuid.New()
	for _, u := range []uuid.UUID{f.kept, f.left, extra, stranger} {
		f.cache.Set(ctx, svclc.DashboardKey(f.tenant, u), []byte("cached"), time.Minute)
	}
	f.put(lifecycleRetained(lifecycleRetain(f.kept, "edit"), lifecycleRetain(extra, "view"))).ok(t, http.StatusOK)

	for name, user := range map[string]uuid.UUID{"a holder with a grant": f.kept, "a holder without one": f.left, "a grantee who holds no step": extra} {
		_, cached := f.cache.Get(ctx, svclc.DashboardKey(f.tenant, user))
		assert.False(t, cached, name)
	}
	_, cached := f.cache.Get(ctx, svclc.DashboardKey(f.tenant, stranger))
	assert.True(t, cached, "a person the restriction does not touch keeps the dashboard")
	_, epoch := f.cache.Get(ctx, "tnd:dashx:"+f.tenant.String()+":"+f.tender.String())
	assert.True(t, epoch, "the Tender's security epoch is set")
}

func TestRestrictionRouteReadsTheGrantsFromTheACLWhenItAppliesNothing(t *testing.T) {
	cases := []struct {
		name string
		// fillers are the grants of other people the list holds before the Tender is restricted, so the holder's grant
		// lands after them.
		fillers int
		replay  bool
		// failList makes every list read answer this status.
		failList int
		// absent asks for a person the ACL never granted.
		absent  bool
		want    map[string]any
		offsets []int
	}{
		{name: "a replay finds the grant on the second page", fillers: 600, replay: true,
			want: map[string]any{"status": "granted"}, offsets: []int{0, 500}},
		{name: "an already restricted Tender finds the grant on the second page", fillers: 600,
			want: map[string]any{"status": "granted"}, offsets: []int{0, 500}},
		{name: "a person missing from the last page has no grant", fillers: 600, absent: true,
			want: map[string]any{"status": "failed", "error_code": "GRANT_NOT_FOUND"}, offsets: []int{0, 500}},
		{name: "a replay with the list unavailable reports the grant failed", replay: true, failList: http.StatusServiceUnavailable,
			want: map[string]any{"status": "failed", "error_code": "TENDER_ACL_UNAVAILABLE"}},
		{name: "an already restricted Tender with the list unavailable reports the grant failed", failList: http.StatusServiceUnavailable,
			want: map[string]any{"status": "failed", "error_code": "TENDER_ACL_UNAVAILABLE"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
			for range tc.fillers {
				f.acl.seed(uuid.New(), "view")
			}
			key := uuid.NewString()
			first := lifecycleRetained(lifecycleRetain(f.kept, "edit"))
			f.putAs(f.admin, key, first).ok(t, http.StatusOK)
			require.Equal(t, "edit", f.acl.held(f.kept))

			user, again, againKey := f.kept, first, uuid.NewString()
			if tc.absent {
				user = uuid.New()
				again = lifecycleRetained(lifecycleRetain(user, "edit"))
			}
			if tc.replay {
				againKey = key
			}
			read := len(f.acl.listOffsets())
			f.acl.failList(tc.failList)
			got := f.putAs(f.admin, againKey, again).ok(t, http.StatusOK)

			want := map[string]any{"user_id": user.String()}
			for k, v := range tc.want {
				want[k] = v
			}
			assert.Equal(t, []map[string]any{want}, lifecycleOutcomes(t, got))
			assert.True(t, lifecycleRestricted(t, got))
			if tc.offsets != nil {
				assert.Equal(t, tc.offsets, f.acl.listOffsets()[read:], "the list is read page by page")
			}
			assert.Equal(t, tc.fillers+1, f.acl.size(), "nothing is minted on the second request")
		})
	}
}

func TestRestrictionRouteNeverAnswersNotRestricted(t *testing.T) {
	f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
	for _, state := range []string{"an unrestricted Tender", "a Tender already restricted"} {
		got := f.put(`{}`).ok(t, http.StatusOK)
		assert.True(t, lifecycleRestricted(t, got), state)
	}
}

func TestRestrictionRouteRefusesAKeyReusedWithAnotherBody(t *testing.T) {
	f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
	key := uuid.NewString()
	f.putAs(f.admin, key, `{}`).ok(t, http.StatusOK)
	f.putAs(f.admin, key, lifecycleRetained(lifecycleRetain(f.kept, "edit"))).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
	assert.Zero(t, f.acl.size(), "the refused request mints nothing")
}

func TestRestrictionRefusesAKeyStillInFlight(t *testing.T) {
	cases := []struct{ name string }{
		{name: "the earlier request has not finished and its lease has not passed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
			ctx := asTenant(f.tenant)
			key := "in-flight-" + uuid.NewString()
			lease := time.Now().Add(time.Hour)
			require.NoError(t, f.tx.RunInTx(ctx, func(ctx context.Context) error {
				_, err := f.keys.Claim(ctx, f.tenant, key, "fp", &lease)
				return err
			}))

			_, _, err := f.svc.Restrict(ctx, f.admin, &write.Key{Value: key, Fingerprint: "fp"}, f.tender, nil)
			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, errcode.IdempotencyKeyInFlight, e.Code)
			assert.Equal(t, http.StatusConflict, e.Code.Status())
			assert.Zero(t, lifecycleCount(t, `SELECT count(*) FROM tender WHERE id = $1 AND restricted`, f.tender))
		})
	}
}

func TestRestrictionRouteReportsAGrantWhoseSecondTransactionFails(t *testing.T) {
	f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
	f.locks.err = errors.New("the lock failed")
	got := f.put(lifecycleRetained(lifecycleRetain(f.kept, "edit"))).ok(t, http.StatusOK)
	assert.True(t, lifecycleRestricted(t, got))
	assert.Equal(t, []map[string]any{{"user_id": f.kept.String(), "status": "failed", "error_code": "INTERNAL_ERROR"}}, lifecycleOutcomes(t, got))
	assert.Equal(t, "edit", f.acl.held(f.kept), "the ACL granted it before the transaction failed")
	assert.Zero(t, lifecycleCount(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderAccessGranted'`, f.tender.String()))
	assert.Equal(t, 1, lifecycleCount(t, `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key LIKE '%:' || $2 AND response_status IS NULL`,
		f.tenant, f.kept.String()), "the grant's key row stays leased for the sweep")
}

func TestRestrictionRouteAppliesOnceForTwoConcurrentCallers(t *testing.T) {
	f := newLifecycleRestrictFixture(t, lifecycleRestrictOpts{})
	users := []uuid.UUID{uuid.New(), uuid.New()}
	answers := make([]*apiResponse, len(users))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, u := range users {
		body, err := json.Marshal(lifecycleRetained(lifecycleRetain(u, "view")))
		require.NoError(t, err)
		wg.Go(func() {
			<-start
			answers[i] = f.api.do(f.admin, http.MethodPut, f.path, string(body), "Idempotency-Key", uuid.NewString())
		})
	}
	close(start)
	wg.Wait()

	granted := 0
	for i, a := range answers {
		a.ok(t, http.StatusOK)
		assert.True(t, lifecycleRestricted(t, a))
		out := lifecycleOutcomes(t, a)
		require.Len(t, out, 1)
		assert.Equal(t, users[i].String(), out[0]["user_id"])
		if out[0]["status"] == "granted" {
			granted++
			continue
		}
		assert.Equal(t, "GRANT_NOT_FOUND", out[0]["error_code"], "the request that applied nothing finds no grant for its person")
	}
	assert.Equal(t, 1, granted, "only the request that applied the restriction mints its grants")
	assert.Equal(t, 1, f.acl.size())
	assert.Equal(t, 1, lifecycleCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'RestrictionApplied'`, f.tender))
	assert.Equal(t, 1, lifecycleCount(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderRestricted'`, f.tender.String()))
}

// lifecycleStateEngine answers the open-step reads of the instances it is not told to fail, and records which instances it
// was asked for.
type lifecycleStateEngine struct {
	*fakeEngine
	failing map[uuid.UUID]bool
	mu      sync.Mutex
	asked   []uuid.UUID
}

func (e *lifecycleStateEngine) OpenSteps(ctx context.Context, caller identity.Identity, instanceID, assignee *uuid.UUID) ([]portlc.Step, error) {
	if instanceID != nil {
		e.mu.Lock()
		e.asked = append(e.asked, *instanceID)
		e.mu.Unlock()
		if e.failing[*instanceID] {
			return nil, errors.New("engine unavailable")
		}
	}
	return e.fakeEngine.OpenSteps(ctx, caller, instanceID, assignee)
}

func (e *lifecycleStateEngine) askedFor() []uuid.UUID {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]uuid.UUID(nil), e.asked...)
}

// lifecycleBatchACL is the Tender ACL Service's batch grant check over the grants it is told people hold.
type lifecycleBatchACL struct {
	srv     *httptest.Server
	mu      sync.Mutex
	held    map[uuid.UUID]string
	sizes   []int
	tenders map[uuid.UUID]bool
	// expires is the expiry answered with a user's grant, and down fails every check.
	expires map[uuid.UUID]time.Time
	down    bool
}

func newLifecycleBatchACL(t *testing.T) *lifecycleBatchACL {
	t.Helper()
	s := &lifecycleBatchACL{held: map[uuid.UUID]string{}, tenders: map[uuid.UUID]bool{}}
	s.srv = httptest.NewServer(s)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *lifecycleBatchACL) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Items []struct {
			TenderID uuid.UUID `json:"tender_id"`
			UserID   uuid.UUID `json:"user_id"`
		} `json:"items"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sizes = append(s.sizes, len(req.Items))
	if s.down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	results := make([]map[string]any, len(req.Items))
	for i, it := range req.Items {
		s.tenders[it.TenderID] = true
		level, ok := s.held[it.UserID]
		results[i] = map[string]any{"has_access": ok, "access_level": level}
		if at, expiring := s.expires[it.UserID]; expiring {
			results[i]["expires_at"] = at.Format(time.RFC3339)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
}

func (s *lifecycleBatchACL) grant(user uuid.UUID, level string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held[user] = level
}

// batches are the sizes of the batch checks asked so far, in the order of the calls.
func (s *lifecycleBatchACL) batches() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.sizes...)
}

func (s *lifecycleBatchACL) askedTenders() map[uuid.UUID]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[uuid.UUID]bool{}
	for k := range s.tenders {
		out[k] = true
	}
	return out
}

// lifecycleStateFixture is an accepted Tender, the Restriction service over the real stores and the real Tender ACL client,
// and the real router in front of it. The test adds the Stages and sets the engine's open steps.
type lifecycleStateFixture struct {
	tenant, tender uuid.UUID
	admin          identity.Identity
	api            *httpAPI
	engine         *lifecycleStateEngine
	acl            *lifecycleBatchACL
	path           string
}

func newLifecycleStateFixture(t *testing.T, restricted bool) *lifecycleStateFixture {
	t.Helper()
	tenant, tender := acceptedTender(t)
	if restricted {
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
		require.NoError(t, err)
	}
	engine := &lifecycleStateEngine{fakeEngine: &fakeEngine{}, failing: map[uuid.UUID]bool{}}
	acl := newLifecycleBatchACL(t)

	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	store := pglc.NewStore(pool)
	ctrl := gomock.NewController(t)
	cache := &memCache{m: map[string][]byte{}}
	client := tenderacl.New(peer.New("tender_acl", acl.srv.URL, nil), time.Minute, time.Minute, time.Minute)
	standing := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), client, store)
	keys := pgidem.NewStore()
	writes := write.NewRunner(tx, keys)
	log, outbox := pgevidence.NewLog(), postgres.NewOutbox()
	tenders := svclc.NewTenders(standing, store, log, outbox, writes, openCrypto{})
	grantSvc := svclc.NewGrants(svclc.GrantDeps{
		Store: store, ACL: client, Engine: engine, Writes: writes, Tx: tx, Evidence: log, Outbox: outbox, Cache: cache,
		Crypto: openCrypto{}, Log: mocks.NewMockLogger(ctrl), Lease: 30 * time.Second,
	})
	sharing := svclc.NewSharing(standing, tx, store, directory{}, log, outbox, cache)
	routes := lifecyclehttp.Routes(lifecyclehttp.Services{
		Restriction: svclc.NewRestriction(tenders, grantSvc, sharing, standing, keys),
		Callers:     lifecyclehttp.Callers{Delegation: httpDelegation, Operator: httpOperator},
	})
	return &lifecycleStateFixture{
		tenant: tenant, tender: tender, engine: engine, acl: acl, api: newHTTPAPI(t, routes),
		path:  "/api/v1/tenders/" + tender.String() + "/restriction",
		admin: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}},
	}
}

func (f *lifecycleStateFixture) get(caller identity.Identity) *apiResponse {
	return f.api.do(caller, http.MethodGet, f.path, nil)
}

// stage inserts a live Stage with an instance and answers the Stage and the instance.
func (f *lifecycleStateFixture) stage(t *testing.T, stageType string) (stage, instance uuid.UUID) {
	t.Helper()
	stage = insertStage(t, f.tenant, f.tender, stageType, true)
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
	return stage, instance
}

// lifecycleHolders reads the open_step_holders of a 200 answer.
func lifecycleHolders(t *testing.T, r *apiResponse) []map[string]any {
	t.Helper()
	raw, ok := r.JSON(t)["open_step_holders"].([]any)
	require.True(t, ok, "open_step_holders is a list, not null: %s", r.Body)
	out := make([]map[string]any, len(raw))
	for i, h := range raw {
		out[i] = h.(map[string]any)
	}
	return out
}

func TestRestrictionStateRouteListsNoHolderWithoutALiveStageToRead(t *testing.T) {
	cases := []struct {
		name string
		// arrange adds the Stage under test, if any, and answers the instance it holds, if any.
		arrange func(t *testing.T, f *lifecycleStateFixture) *uuid.UUID
	}{
		{name: "a Tender with no Stage", arrange: func(*testing.T, *lifecycleStateFixture) *uuid.UUID { return nil }},
		{name: "only an ended Stage", arrange: func(t *testing.T, f *lifecycleStateFixture) *uuid.UUID {
			stage, instance := f.stage(t, "bid_preparation")
			_, err := admin(t).Exec(context.Background(), `UPDATE stage SET ended_at = now() WHERE id = $1`, stage)
			require.NoError(t, err)
			return &instance
		}},
		{name: "only a Stage without an instance", arrange: func(t *testing.T, f *lifecycleStateFixture) *uuid.UUID {
			insertStage(t, f.tenant, f.tender, "bid_preparation", false)
			return nil
		}},
		{name: "only a Stage whose engine run has ended", arrange: func(t *testing.T, f *lifecycleStateFixture) *uuid.UUID {
			stage, instance := f.stage(t, "bid_preparation")
			_, err := admin(t).Exec(context.Background(), `UPDATE stage SET engine_ended_at = now() WHERE id = $1`, stage)
			require.NoError(t, err)
			return &instance
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleStateFixture(t, false)
			if instance := tc.arrange(t, f); instance != nil {
				f.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: *instance, NodeKey: "prep", Holders: []uuid.UUID{uuid.New()}}}
			}
			got := f.get(f.admin).ok(t, http.StatusOK)
			assert.Empty(t, lifecycleHolders(t, got))
			assert.Equal(t, true, got.JSON(t)["open_step_holders_complete"])
			assert.Empty(t, f.engine.askedFor(), "no Stage is a live one with an instance to read")
		})
	}
}

func TestRestrictionStateRouteChecksTheCaller(t *testing.T) {
	cases := []struct {
		name   string
		caller func(f *lifecycleStateFixture) identity.Identity
		tender func(f *lifecycleStateFixture) string
		status int
		code   string
	}{
		{name: "a caller with neither role is refused",
			caller: func(f *lifecycleStateFixture) identity.Identity {
				return identity.Identity{TenantID: f.tenant, UserID: uuid.New()}
			},
			status: http.StatusForbidden, code: "ROLE_INSUFFICIENT"},
		{name: "a caller with another role is refused",
			caller: func(f *lifecycleStateFixture) identity.Identity {
				return identity.Identity{TenantID: f.tenant, UserID: uuid.New(), Roles: []string{"tender_reader"}}
			},
			status: http.StatusForbidden, code: "ROLE_INSUFFICIENT"},
		{name: "a Tender Admin is admitted",
			caller: func(f *lifecycleStateFixture) identity.Identity { return f.admin },
			status: http.StatusOK},
		{name: "a Tenant Admin without the Tender Admin role is admitted",
			caller: func(f *lifecycleStateFixture) identity.Identity {
				return identity.Identity{TenantID: f.tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}}
			},
			status: http.StatusOK},
		{name: "a Tender that does not exist",
			caller: func(f *lifecycleStateFixture) identity.Identity { return f.admin },
			tender: func(*lifecycleStateFixture) string { return uuid.NewString() },
			status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "a Tender of another tenant",
			caller: func(*lifecycleStateFixture) identity.Identity {
				return identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
			},
			status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleStateFixture(t, false)
			_, instance := f.stage(t, "bid_preparation")
			f.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "prep", Holders: []uuid.UUID{uuid.New()}}}
			path := f.path
			if tc.tender != nil {
				path = "/api/v1/tenders/" + tc.tender(f) + "/restriction"
			}
			got := f.api.do(tc.caller(f), http.MethodGet, path, nil)
			if tc.status == http.StatusOK {
				got.ok(t, http.StatusOK)
				assert.Len(t, lifecycleHolders(t, got), 1)
				return
			}
			got.refused(t, tc.status, tc.code)
			assert.Empty(t, f.engine.askedFor(), "a refused caller reads nothing from the engine")
		})
	}
}

func TestRestrictionStateRouteGoesOnWhenTheEngineAnswersForSomeStages(t *testing.T) {
	f := newLifecycleStateFixture(t, false)
	failed, failedInstance := f.stage(t, "bid_preparation")
	answered, answeredInstance := f.stage(t, "expression_of_interest")
	holder := uuid.New()
	f.engine.failing[failedInstance] = true
	f.engine.steps = []portlc.Step{
		{ID: uuid.New(), InstanceID: failedInstance, NodeKey: "lost", Holders: []uuid.UUID{uuid.New()}},
		{ID: uuid.New(), InstanceID: answeredInstance, NodeKey: "prep", Holders: []uuid.UUID{holder}},
	}

	got := f.get(f.admin).ok(t, http.StatusOK)
	assert.Equal(t, false, got.JSON(t)["open_step_holders_complete"], "the list is marked incomplete")
	holders := lifecycleHolders(t, got)
	require.Len(t, holders, 1, "the Stage that answered still names its holder")
	assert.Equal(t, holder.String(), holders[0]["user_id"])
	assert.Equal(t, answered.String(), holders[0]["stage_id"])
	assert.NotEqual(t, failed.String(), holders[0]["stage_id"])
	assert.ElementsMatch(t, []uuid.UUID{failedInstance, answeredInstance}, f.engine.askedFor(), "both Stages were asked")
}

func TestRestrictionStateRouteChecksGrantsInBatchesOfFifty(t *testing.T) {
	const holders = 120
	f := newLifecycleStateFixture(t, true)
	_, instance := f.stage(t, "bid_preparation")
	users := make([]uuid.UUID, holders)
	want := map[string]bool{}
	for i := range users {
		users[i] = uuid.New()
		// The holders at the edges of each batch hold a view grant; every third of the rest holds one that is below view level.
		switch {
		case i == 0 || i == 49 || i == 50 || i == 99 || i == 100 || i == holders-1:
			f.acl.grant(users[i], "view")
			want[users[i].String()] = true
		case i%3 == 0:
			f.acl.grant(users[i], "none")
		}
	}
	f.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "prep", Holders: users}}

	got := f.get(f.admin).ok(t, http.StatusOK)
	assert.Equal(t, []int{50, 50, 20}, f.acl.batches(), "the holders are checked 50 at a time")
	assert.Equal(t, map[uuid.UUID]bool{f.tender: true}, f.acl.askedTenders(), "each pair names this Tender")
	list := lifecycleHolders(t, got)
	require.Len(t, list, holders)
	for _, h := range list {
		assert.Equal(t, want[h["user_id"].(string)], h["has_grant"], "holder %s", h["user_id"])
	}
}

func TestRestrictionStateRoute_LiveGrantsSharedDepartmentsAndAccessServiceDown(t *testing.T) {
	f := newLifecycleStateFixture(t, false)
	stage, instance := f.stage(t, "bid_preparation")
	working, shared := uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = ARRAY[$2, $3]::uuid[] WHERE id = $1`, f.tender, working, shared)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version,
		eligibility, owning_department_id) VALUES ($1, $2, $3, $4, 'method_statement', 'Method statement', 'v1', 'not_generatable', $5)`,
		uuid.New(), f.tenant, f.tender, stage, working)
	require.NoError(t, err)
	live, expired := uuid.New(), uuid.New()
	f.acl.grant(live, "view")
	f.acl.grant(expired, "edit")
	f.acl.expires = map[uuid.UUID]time.Time{expired: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	f.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "prep", Holders: []uuid.UUID{live, expired}}}

	departments, err := json.Marshal(f.get(f.admin).ok(t, http.StatusOK).JSON(t)["shared_departments"])
	require.NoError(t, err)
	assert.Contains(t, string(departments), shared.String())
	assert.NotContains(t, string(departments), working.String(), "a working department is not listed as shared")

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = '{}', restricted = true WHERE id = $1`, f.tender)
	require.NoError(t, err)
	// The caller of a restricted Tender needs a grant too.
	f.acl.grant(f.admin.UserID, "view")

	got := f.get(f.admin).ok(t, http.StatusOK)

	has := map[string]any{}
	for _, h := range lifecycleHolders(t, got) {
		has[h["user_id"].(string)] = h["has_grant"]
	}
	assert.Equal(t, map[string]any{live.String(): true, expired.String(): false}, has)
	f.acl.down = true
	f.get(f.admin).refused(t, http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE")
}

func TestRestrictionStateRouteAsksNoGrantCheckWithoutHolders(t *testing.T) {
	f := newLifecycleStateFixture(t, true)
	_, instance := f.stage(t, "bid_preparation")
	f.engine.steps = []portlc.Step{
		{ID: uuid.New(), InstanceID: instance, NodeKey: "unassigned"},
		{ID: uuid.New(), InstanceID: instance, NodeKey: "empty", Holders: []uuid.UUID{}},
	}

	got := f.get(f.admin).ok(t, http.StatusOK)
	assert.Empty(t, lifecycleHolders(t, got))
	assert.Equal(t, true, got.JSON(t)["restricted"])
	assert.Equal(t, true, got.JSON(t)["open_step_holders_complete"])
	assert.Empty(t, f.acl.batches(), "no grant check is asked when no step has a holder")
}

func TestRestrictionStateRouteReadsOnlyTheFirstThousandStages(t *testing.T) {
	const stages = 1001
	f := newLifecycleStateFixture(t, false)
	instances := make([]string, stages)
	for i := range instances {
		instances[i] = uuid.NewString()
	}
	// Stage i was created i seconds before the database's now, so the last of them is the oldest and the one beyond the limit.
	_, err := admin(t).Exec(context.Background(), `
		INSERT INTO stage (id, tenant_id, tender_id, stage_type, workflow_id, workflow_version_id, started_by_subject_id,
		                   workflow_instance_id, engine_applied, created_at)
		SELECT gen_random_uuid(), $1, $2, 'generic', gen_random_uuid(), gen_random_uuid(), gen_random_uuid(),
		       u.inst::uuid, 'running', now() - make_interval(secs => u.ord)
		FROM unnest($3::text[]) WITH ORDINALITY AS u(inst, ord)`, f.tenant, f.tender, instances)
	require.NoError(t, err)
	newest, oldest := uuid.MustParse(instances[0]), uuid.MustParse(instances[stages-1])
	inRange, beyond := uuid.New(), uuid.New()
	f.engine.steps = []portlc.Step{
		{ID: uuid.New(), InstanceID: newest, NodeKey: "prep", Holders: []uuid.UUID{inRange}},
		{ID: uuid.New(), InstanceID: oldest, NodeKey: "prep", Holders: []uuid.UUID{beyond}},
	}

	got := f.get(f.admin).ok(t, http.StatusOK)
	asked := f.engine.askedFor()
	assert.Len(t, asked, stages-1, "one open-step read for each of the first thousand Stages")
	assert.NotContains(t, asked, oldest)
	holders := lifecycleHolders(t, got)
	require.Len(t, holders, 1)
	assert.Equal(t, inRange.String(), holders[0]["user_id"], "the holder of the Stage beyond the limit is not listed")
	assert.Equal(t, true, got.JSON(t)["open_step_holders_complete"])
}
