//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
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
	t.Run("the repeat of a restriction", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newRestrictionEnvWith(t, f)
			_, _, err := e.restrict("restrict", lifecycle.AccessGrant{UserID: e.kept, Level: access.LevelEdit})
			require.NoError(t, err)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.restrict("restrict", lifecycle.AccessGrant{UserID: e.kept, Level: access.LevelEdit})
				return err
			}}
		}, absorbed, mapped)
	})
}
