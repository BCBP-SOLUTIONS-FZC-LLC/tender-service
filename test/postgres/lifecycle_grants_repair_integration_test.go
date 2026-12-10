//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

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
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// crashingACL stores a grant or removes it, then answers the error a test sets, as a peer that accepted the call and
// whose answer never reached the service.
type crashingACL struct {
	*fakeACL
	grantErr, revokeErr error
	// beforeErr refuses a grant or a revoke before the peer takes it.
	beforeErr error
	// beforeRevoke runs just before a revoke reaches the peer, as a second writer acting on the grant does. It runs for
	// the first revoke only, unless everyRevoke is set.
	beforeRevoke func(*fakeACL)
	everyRevoke  bool
}

func (c *crashingACL) Grant(ctx context.Context, caller identity.Identity, tender uuid.UUID, g lifecycle.AccessGrant) (lifecycle.AccessGrant, error) {
	if c.beforeErr != nil {
		return lifecycle.AccessGrant{}, c.beforeErr
	}
	out, err := c.fakeACL.Grant(ctx, caller, tender, g)
	if err == nil && c.grantErr != nil {
		return out, c.grantErr
	}
	return out, err
}

func (c *crashingACL) Revoke(ctx context.Context, caller identity.Identity, tender, user uuid.UUID, version int64) error {
	if c.beforeErr != nil {
		return c.beforeErr
	}
	if f := c.beforeRevoke; f != nil {
		if !c.everyRevoke {
			c.beforeRevoke = nil
		}
		f(c.fakeACL)
	}
	err := c.fakeACL.Revoke(ctx, caller, tender, user, version)
	if err == nil && c.revokeErr != nil {
		return c.revokeErr
	}
	return err
}

// watchedEngine records the identity of each read of open steps, so a test can see who a repair acts as.
type watchedEngine struct {
	*fakeEngine
	mu   sync.Mutex
	seen []identity.Identity
}

func (w *watchedEngine) OpenSteps(ctx context.Context, caller identity.Identity, instanceID, assignee *uuid.UUID) ([]portlc.Step, error) {
	w.mu.Lock()
	w.seen = append(w.seen, caller)
	w.mu.Unlock()
	return w.fakeEngine.OpenSteps(ctx, caller, instanceID, assignee)
}

type grantRepairEnv struct {
	tenant, tender, user uuid.UUID
	acl                  *crashingACL
	request              *svclc.Grants
	repair               *svclc.Grants
	id                   identity.Identity
	steps                []portlc.Step
	ctx                  context.Context
	sweep                *write.Sweep
	crypto               port.Encrypter
	engine               *watchedEngine
}

func newGrantRepairEnv(t *testing.T, restricted bool) *grantRepairEnv {
	t.Helper()
	return newGrantRepairEnvWith(t, restricted, openCrypto{})
}

// newGrantRepairEnvWith builds the env with the key service the requests and the repairs both use.
func newGrantRepairEnvWith(t *testing.T, restricted bool, crypto port.Encrypter) *grantRepairEnv {
	t.Helper()
	return newGrantRepairEnvFaulty(t, restricted, crypto, nil)
}

// newGrantRepairEnvFaulty builds the env with every port of the two services wrapped by f, when f is set.
func newGrantRepairEnvFaulty(t *testing.T, restricted bool, crypto port.Encrypter, f *faults) *grantRepairEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, stage).Scan(&instance))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = $2 WHERE id = $1`, tender, restricted)
	require.NoError(t, err)
	user := uuid.New()
	unavailable := errcode.New(errcode.TenderACLUnavailable, "")
	e := &grantRepairEnv{tenant: tenant, tender: tender, user: user, ctx: asTenant(tenant), crypto: crypto,
		acl: &crashingACL{fakeACL: &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{}}, grantErr: unavailable, revokeErr: unavailable},
		id:  identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}}
	e.steps = []portlc.Step{{ID: uuid.New(), InstanceID: instance, NodeKey: "prep", Holders: []uuid.UUID{user}}}
	engine := &watchedEngine{fakeEngine: &fakeEngine{steps: e.steps}}
	e.engine = engine
	ctrl := gomock.NewController(t)
	cache := mocks.NewMockCache(ctrl)
	cache.EXPECT().Delete(gomock.Any(), gomock.Any()).AnyTimes()
	cache.EXPECT().Set(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	build := func(role string) *svclc.Grants {
		pool := tenantPool(t, role)
		tx := postgres.NewTransactor(pool)
		store := pglc.NewStore(pool)
		writes := write.NewRunner(tx, pgidem.NewStore())
		deps := svclc.GrantDeps{
			Store: store, ACL: e.acl, Engine: engine, Writes: writes, Tx: tx, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
			Cache: cache, Crypto: crypto, Log: mocks.NewMockLogger(ctrl), Lease: 30 * time.Second,
		}
		if f != nil {
			faultDeps(t, f, &deps)
			deps.Writes = write.NewRunner(deps.Tx, wrapped[port.IdempotencyStore](t, f, "Idem", mocks.NewMockIdempotencyStore, pgidem.NewStore()))
		}
		return svclc.NewGrants(deps)
	}
	e.request, e.repair = build(postgres.RoleApp), build(postgres.RoleLoop)
	e.sweep = write.NewSweep(pgidem.NewClaims(tenantPool(t, postgres.RoleLoop))).Repair(e.repair, svclc.ResultAccessGrant, svclc.ResultAccessRevoke)
	return e
}

func (e *grantRepairEnv) outbox(t *testing.T, eventType string) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = $2`,
		e.tender.String(), eventType).Scan(&n))
	return n
}

func TestStaleGrantIsFinishedWhenTheGrantIsHeld(t *testing.T) {
	e := newGrantRepairEnv(t, true)
	key := &write.Key{Value: "stale-grant", Fingerprint: "g"}
	expires := time.Now().Add(time.Hour)
	grant := lifecycle.AccessGrant{UserID: e.user, Level: access.LevelEdit, ExpiresAt: &expires}
	_, _, err := e.request.Grant(e.ctx, e.id, key, e.tender, grant)
	require.Equal(t, "TENDER_ACL_UNAVAILABLE", codeName(t, err))
	require.Contains(t, e.acl.grants, e.user, "the peer took the grant")
	require.Zero(t, e.outbox(t, "TenderAccessGranted"))
	makeStale(t, e.tenant, key.Value)

	res, err := e.sweep.Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Repaired, "the second transaction of the grant runs (§8.6)")
	assert.Equal(t, 1, e.outbox(t, "TenderAccessGranted"))
	listers, systemLists := e.acl.personListers()
	assert.Equal(t, []uuid.UUID{e.id.UserID}, listers, "the repair reads the grant list as the caller stored with the request")
	assert.Zero(t, systemLists)
	status, _ := keyRow(t, e.tenant, key.Value)
	require.NotNil(t, status)
	assert.Equal(t, 201, *status)

	e.acl.grantErr = nil
	got, replayed, err := e.request.Grant(e.ctx, e.id, key, e.tender, grant)
	require.NoError(t, err)
	assert.True(t, replayed, "the repeated key answers the repaired grant")
	assert.Equal(t, access.LevelEdit, got.Level)
	assert.Equal(t, 1, e.outbox(t, "TenderAccessGranted"), "the event is published once")
}

func TestStaleGrantIsReleasedWhenTheGrantWasNeverTaken(t *testing.T) {
	e := newGrantRepairEnv(t, true)
	key := &write.Key{Value: "never-taken", Fingerprint: "n"}
	// The first call failed before the peer took the grant: the row is pending and the list holds nothing.
	e.acl.beforeErr = errcode.New(errcode.TenderACLUnavailable, "")
	_, _, err := e.request.Grant(e.ctx, e.id, key, e.tender, lifecycle.AccessGrant{UserID: e.user, Level: access.LevelEdit})
	require.Error(t, err)
	require.Empty(t, e.acl.grants)
	makeStale(t, e.tenant, key.Value)

	res, err := e.sweep.Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Released, "the peer shows no effect: the row goes so a retry runs from the start")
	_, found := keyRow(t, e.tenant, key.Value)
	assert.False(t, found)
	assert.Zero(t, e.outbox(t, "TenderAccessGranted"))
}

func (e *grantRepairEnv) held(level access.Level) {
	e.acl.grants[e.user] = lifecycle.AccessGrant{UserID: e.user, Level: level, RecordVersion: 1}
}

func TestStaleRevokeIsFinishedWhenTheGrantIsGone(t *testing.T) {
	e := newGrantRepairEnv(t, true)
	e.held(access.LevelEdit)
	key := &write.Key{Value: "stale-revoke", Fingerprint: "r"}
	_, err := e.request.Revoke(e.ctx, e.id, key, e.tender, e.user)
	require.Equal(t, "TENDER_ACL_UNAVAILABLE", codeName(t, err))
	require.Empty(t, e.acl.grants, "the peer took the revoke")
	require.Zero(t, e.outbox(t, "TenderAccessRevoked"))
	makeStale(t, e.tenant, key.Value)

	res, err := e.sweep.Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Repaired, "the second transaction of the revoke runs (§8.6)")
	assert.Equal(t, 1, e.outbox(t, "TenderAccessRevoked"))
	assert.Equal(t, 1, e.outbox(t, "TenderGrantRequired"), "the revoked user holds an open step (§7.1.29 step 9)")
	var entries int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'GrantRevoked'`,
		e.tender).Scan(&entries))
	assert.Equal(t, 1, entries)
	status, _ := keyRow(t, e.tenant, key.Value)
	require.NotNil(t, status)
	assert.Equal(t, 204, *status)

	e.acl.revokeErr = nil
	replayed, err := e.request.Revoke(e.ctx, e.id, key, e.tender, e.user)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, 1, e.outbox(t, "TenderAccessRevoked"), "the event is published once")
}

func TestStaleRevokeIsReleasedWhenTheGrantIsStillHeld(t *testing.T) {
	e := newGrantRepairEnv(t, true)
	e.held(access.LevelEdit)
	e.acl.beforeErr = errcode.New(errcode.TenderACLUnavailable, "")
	key := &write.Key{Value: "never-revoked", Fingerprint: "n"}
	_, err := e.request.Revoke(e.ctx, e.id, key, e.tender, e.user)
	require.Error(t, err)
	makeStale(t, e.tenant, key.Value)

	res, err := e.sweep.Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Released, "the peer shows no effect: the row goes so a retry runs from the start")
	_, found := keyRow(t, e.tenant, key.Value)
	assert.False(t, found)
	assert.Zero(t, e.outbox(t, "TenderAccessRevoked"))
}

// restrictWithCrash restricts a Tender that is not restricted yet, retaining the env's user, and answers the key of the
// retained grant's row.
func (e *grantRepairEnv) restrictWithCrash(t *testing.T) string {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	store := pglc.NewStore(pool)
	ctrl := gomock.NewController(t)
	cache := mocks.NewMockCache(ctrl)
	cache.EXPECT().Delete(gomock.Any(), gomock.Any()).AnyTimes()
	cache.EXPECT().Set(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().BatchCheck(gomock.Any(), e.tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
			out := make([]access.Grant, len(pairs))
			for i, p := range pairs {
				if g, ok := e.acl.grants[p.UserID]; ok {
					out[i] = access.Grant{Level: g.Level}
				}
			}
			return out, nil
		}).AnyTimes()
	standing := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store)
	keys := pgidem.NewStore()
	writes := write.NewRunner(tx, keys)
	log := pgevidence.NewLog()
	tenders := svclc.NewTenders(standing, store, log, postgres.NewOutbox(), writes, openCrypto{})
	grantSvc := svclc.NewGrants(svclc.GrantDeps{
		Store: store, ACL: e.acl, Engine: e.engine, Writes: writes, Tx: tx, Evidence: log, Outbox: postgres.NewOutbox(),
		Cache: cache, Crypto: e.crypto, Log: mocks.NewMockLogger(ctrl), Lease: 30 * time.Second,
	})
	svc := svclc.NewRestriction(tenders, grantSvc, svclc.NewSharing(standing, tx, store, directory{}, log, postgres.NewOutbox(), cache), standing, keys)
	key := &write.Key{Value: "restrict-" + e.user.String(), Fingerprint: "r"}
	_, _, err := svc.Restrict(e.ctx, e.id, key, e.tender, []lifecycle.AccessGrant{{UserID: e.user, Level: access.LevelEdit}})
	require.NoError(t, err, "a retained grant's failure is an outcome of the answer, not an error")
	return key.Value + ":" + e.user.String()
}

func TestStaleRetainedGrantIsFinishedWhenTheGrantIsHeld(t *testing.T) {
	e := newGrantRepairEnv(t, false)
	key := e.restrictWithCrash(t)
	require.Contains(t, e.acl.grants, e.user, "the peer took the retained grant")
	require.Zero(t, e.outbox(t, "TenderAccessGranted"))
	makeStale(t, e.tenant, key)

	res, err := e.sweep.Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Repaired, "the second transaction of the retained grant runs (§7.1.27)")
	assert.Equal(t, 1, e.outbox(t, "TenderAccessGranted"))
	status, _ := keyRow(t, e.tenant, key)
	require.NotNil(t, status)
	assert.Equal(t, 201, *status)
}

func TestStaleRetainedGrantThatIsAbsentIsReleasedAndItsHolderToldToAsk(t *testing.T) {
	e := newGrantRepairEnv(t, false)
	e.acl.beforeErr = errcode.New(errcode.TenderACLUnavailable, "")
	key := e.restrictWithCrash(t)
	require.Empty(t, e.acl.grants)
	require.Zero(t, e.outbox(t, "TenderGrantRequired"))
	makeStale(t, e.tenant, key)

	res, err := e.sweep.Run(context.Background(), 100, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Released, "a retained grant that is absent has its row deleted (§7.1.27)")
	_, found := keyRow(t, e.tenant, key)
	assert.False(t, found)
	assert.Equal(t, 1, e.outbox(t, "TenderGrantRequired"), "its holder gets TenderGrantRequired")
	assert.Zero(t, e.outbox(t, "TenderAccessGranted"))
}

// boundCrypto seals a value under the binding it was sealed with, as the key service seals under the tenant's erasure
// key with the row as its context: the ciphertext shows nothing of the plaintext, and only a call that names the same
// tenant, table and row opens it.
type boundCrypto struct {
	mu         sync.Mutex
	sealed     map[string]sealedValue
	encrypts   []sealedBinding
	decrypts   []sealedBinding
	decryptErr error
	// atEncrypt runs inside each encryption, so a test can read the database at that moment.
	atEncrypt func(sealedBinding)
}

type sealedBinding struct {
	tenant uuid.UUID
	table  string
	row    uuid.UUID
}

type sealedValue struct {
	sealedBinding
	plain []byte
}

func newBoundCrypto() *boundCrypto { return &boundCrypto{sealed: map[string]sealedValue{}} }

func (c *boundCrypto) Encrypt(_ context.Context, tenant uuid.UUID, table string, row uuid.UUID, plain []byte) (string, error) {
	b := sealedBinding{tenant: tenant, table: table, row: row}
	c.mu.Lock()
	hook := c.atEncrypt
	c.mu.Unlock()
	if hook != nil {
		hook(b)
	}
	sum := sha256.Sum256(append([]byte(tenant.String()+table+row.String()), plain...))
	ciphertext := "vault:v1:" + hex.EncodeToString(sum[:])
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sealed[ciphertext] = sealedValue{sealedBinding: b, plain: bytes.Clone(plain)}
	c.encrypts = append(c.encrypts, b)
	return ciphertext, nil
}

func (c *boundCrypto) Decrypt(_ context.Context, tenant uuid.UUID, items []port.Protected) ([][]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([][]byte, len(items))
	for i, it := range items {
		b := sealedBinding{tenant: tenant, table: it.Table, row: it.RowID}
		c.decrypts = append(c.decrypts, b)
		if c.decryptErr != nil {
			return nil, c.decryptErr
		}
		v, ok := c.sealed[it.Ciphertext]
		if !ok || v.sealedBinding != b {
			return nil, errors.New("the ciphertext does not open under this tenant, table and row")
		}
		out[i] = v.plain
	}
	return out, nil
}

// encryptedFor lists the bindings the key service sealed a value under for the table and row.
func (c *boundCrypto) encryptedFor(table string, row uuid.UUID) []sealedBinding {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []sealedBinding
	for _, b := range c.encrypts {
		if b.table == table && b.row == row {
			out = append(out, b)
		}
	}
	return out
}

func (c *boundCrypto) opened() []sealedBinding {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]sealedBinding(nil), c.decrypts...)
}

func (e *grantRepairEnv) pendingRequest(t *testing.T, key string) string {
	t.Helper()
	var stored *string
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT pending_protected FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, e.tenant, key).Scan(&stored))
	require.NotNil(t, stored, "the row keeps the request for the repair")
	return *stored
}

func (e *grantRepairEnv) eventField(t *testing.T, eventType, field string) string {
	t.Helper()
	var v string
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT payload::jsonb -> 'data' ->> $3 FROM outbox_events WHERE ordering_key = $1 AND event_type = $2`,
		e.tender.String(), eventType, field).Scan(&v))
	return v
}

func TestStaleRequestIsEncryptedBeforeItsClaimAndOpenedOnlyByTheRepair(t *testing.T) {
	dept := uuid.New()
	cases := []struct {
		name       string
		restricted bool
		kind       string
		level      string
		// act makes the request stop after its peer call and answers the key of its idempotency row.
		act func(t *testing.T, e *grantRepairEnv) string
		// event and field name the outbox event the repair publishes and the person it records as the actor.
		event, field string
		stepsRead    bool
	}{
		{"a grant", true, "grant", "edit", func(t *testing.T, e *grantRepairEnv) string {
			key := &write.Key{Value: "sealed-grant", Fingerprint: "g"}
			_, _, err := e.request.Grant(e.ctx, e.id, key, e.tender, lifecycle.AccessGrant{UserID: e.user, Level: access.LevelEdit})
			require.Equal(t, "TENDER_ACL_UNAVAILABLE", codeName(t, err))
			return key.Value
		}, "TenderAccessGranted", "granted_by", false},
		{"a revoke", true, "revoke", "", func(t *testing.T, e *grantRepairEnv) string {
			e.held(access.LevelEdit)
			key := &write.Key{Value: "sealed-revoke", Fingerprint: "r"}
			_, err := e.request.Revoke(e.ctx, e.id, key, e.tender, e.user)
			require.Equal(t, "TENDER_ACL_UNAVAILABLE", codeName(t, err))
			return key.Value
		}, "TenderAccessRevoked", "revoked_by", true},
		{"a grant kept at a restriction", false, "retained", "edit", func(t *testing.T, e *grantRepairEnv) string {
			return e.restrictWithCrash(t)
		}, "TenderAccessGranted", "granted_by", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			crypto := newBoundCrypto()
			e := newGrantRepairEnvWith(t, tc.restricted, crypto)
			e.id.Departments = map[uuid.UUID]identity.Level{dept: identity.LevelApprover}
			rowsAtEncrypt := -1
			crypto.atEncrypt = func(b sealedBinding) {
				if b.table != "idempotency_key" {
					return
				}
				// The claim transaction has not begun: no row of this tenant holds the request yet.
				require.NoError(t, admin(t).QueryRow(context.Background(),
					`SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND result_id = $2`, e.tenant, e.user).Scan(&rowsAtEncrypt))
			}
			key := tc.act(t, e)

			bound := crypto.encryptedFor("idempotency_key", e.user)
			require.Len(t, bound, 1, "the request is encrypted once, with the row of the idempotency table and the user as its binding")
			assert.Equal(t, e.tenant, bound[0].tenant, "under the tenant's key")
			assert.Zero(t, rowsAtEncrypt, "before the claim transaction, because the key service is a peer")
			assert.Empty(t, crypto.opened(), "the request path never decrypts the request")

			stored := e.pendingRequest(t, key)
			sealed, ok := crypto.sealed[stored]
			require.True(t, ok, "pending_protected holds the ciphertext the key service returned")
			assert.True(t, strings.HasPrefix(stored, "vault:v1:"))
			assert.NotContains(t, stored, e.user.String(), "and shows nothing of the request")
			var req struct {
				Kind     string    `json:"kind"`
				TenderID uuid.UUID `json:"tender_id"`
				UserID   uuid.UUID `json:"user_id"`
				Level    string    `json:"level"`
				Actor    struct {
					UserID      uuid.UUID         `json:"user_id"`
					Roles       []string          `json:"roles"`
					Departments map[string]string `json:"departments"`
				} `json:"actor"`
			}
			require.NoError(t, json.Unmarshal(sealed.plain, &req))
			assert.Equal(t, tc.kind, req.Kind)
			assert.Equal(t, e.tender, req.TenderID)
			assert.Equal(t, e.user, req.UserID)
			assert.Equal(t, tc.level, req.Level)
			assert.Equal(t, e.id.UserID, req.Actor.UserID, "the request names the caller whose act it was")
			assert.Equal(t, e.id.Roles, req.Actor.Roles)
			assert.Equal(t, map[string]string{dept.String(): identity.LevelApprover.String()}, req.Actor.Departments)

			makeStale(t, e.tenant, key)
			e.engine.mu.Lock()
			e.engine.seen = nil
			e.engine.mu.Unlock()
			res, err := e.sweep.Run(context.Background(), 100, time.Minute)
			require.NoError(t, err)
			assert.Equal(t, 1, res.Repaired)
			opened := crypto.opened()
			require.Len(t, opened, 1, "the repair decrypts the request once")
			assert.Equal(t, sealedBinding{tenant: e.tenant, table: "idempotency_key", row: e.user}, opened[0], "with the binding it was sealed under")
			assert.Equal(t, e.id.UserID.String(), e.eventField(t, tc.event, tc.field), "the repair acts as the caller the request recorded")
			if tc.stepsRead {
				e.engine.mu.Lock()
				defer e.engine.mu.Unlock()
				require.NotEmpty(t, e.engine.seen, "the repair reads the holder's open steps")
				for _, who := range e.engine.seen {
					assert.Equal(t, e.tenant, who.TenantID)
					assert.Equal(t, e.id.UserID, who.UserID)
					assert.Equal(t, e.id.Roles, who.Roles)
					assert.Equal(t, e.id.Departments, who.Departments, "with the caller's departments and levels")
				}
			}
		})
	}
}

func TestStaleGrantRequestThatCannotBeOpenedLeavesItsRow(t *testing.T) {
	cases := []struct {
		name string
		// spoil makes the stored requests unopenable and answers what to undo before the second sweep.
		spoil func(t *testing.T, e *grantRepairEnv, c *boundCrypto, keys [2]string) (undo func())
		left  int
	}{
		{"the key service refuses", func(_ *testing.T, _ *grantRepairEnv, c *boundCrypto, _ [2]string) func() {
			c.decryptErr = errors.New("key service unavailable")
			return func() { c.decryptErr = nil }
		}, 2},
		{"each row holds the ciphertext sealed for another row", func(t *testing.T, e *grantRepairEnv, _ *boundCrypto, keys [2]string) func() {
			swap := func() {
				_, err := admin(t).Exec(context.Background(), `UPDATE idempotency_key k SET pending_protected = o.pending_protected
					FROM idempotency_key o WHERE k.tenant_id = $1 AND o.tenant_id = $1 AND k.idempotency_key <> o.idempotency_key
					AND k.idempotency_key = ANY($2) AND o.idempotency_key = ANY($2)`, e.tenant, keys[:])
				require.NoError(t, err)
			}
			swap()
			return swap
		}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			crypto := newBoundCrypto()
			e := newGrantRepairEnvWith(t, true, crypto)
			other := uuid.New()
			keys := [2]string{"unopenable-1", "unopenable-2"}
			for i, user := range []uuid.UUID{e.user, other} {
				_, _, err := e.request.Grant(e.ctx, e.id, &write.Key{Value: keys[i], Fingerprint: keys[i]}, e.tender,
					lifecycle.AccessGrant{UserID: user, Level: access.LevelEdit})
				require.Equal(t, "TENDER_ACL_UNAVAILABLE", codeName(t, err))
			}
			undo := tc.spoil(t, e, crypto, keys)
			makeStaleKeys(t, e.tenant, keys[:])

			res, err := e.sweep.Run(context.Background(), 100, time.Minute)
			require.Error(t, err, "a request that cannot be decrypted is an error of the run")
			assert.Equal(t, tc.left, res.Left)
			assert.Zero(t, res.Repaired+res.Released)
			for _, k := range keys {
				status, found := keyRow(t, e.tenant, k)
				assert.True(t, found, "the row stays for a later run")
				assert.Nil(t, status)
			}
			assert.Zero(t, e.outbox(t, "TenderAccessGranted"), "no repair ran on a request it could not read")

			undo()
			makeStaleKeys(t, e.tenant, keys[:])
			res, err = e.sweep.Run(context.Background(), 100, time.Minute)
			require.NoError(t, err)
			assert.Equal(t, 2, res.Repaired, "the rows are repaired once their requests can be opened")
			assert.Equal(t, 2, e.outbox(t, "TenderAccessGranted"))
		})
	}
}

// makeStaleKeys makes the lease of every named row pass and parks every other pending row for a day, because the claim reads
// all tenants.
func makeStaleKeys(t *testing.T, tenant uuid.UUID, keys []string) {
	t.Helper()
	ctx := context.Background()
	_, err := admin(t).Exec(ctx, `UPDATE idempotency_key SET lease_until = now() + interval '1 day'
		WHERE NOT (tenant_id = $1 AND idempotency_key = ANY($2)) AND response_status IS NULL AND result_type IS NOT NULL`, tenant, keys)
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `UPDATE idempotency_key SET lease_until = now() - interval '1 minute' WHERE tenant_id = $1 AND idempotency_key = ANY($2)`,
		tenant, keys)
	require.NoError(t, err)
}

func TestGrantsReturnEveryStoreAndPeerFailure(t *testing.T) {
	expires := time.Now().Add(24 * time.Hour)
	t.Run("a grant", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newGrantRepairEnvFaulty(t, true, openCrypto{}, f)
			e.acl.grantErr, e.acl.revokeErr = nil, nil
			reason := "needs to price the works"
			return failureScenario{writes: tenderWrites(t, e.tender), steps: true, run: func() error {
				_, _, err := e.request.Grant(e.ctx, e.id, &write.Key{Value: "g", Fingerprint: "g"}, e.tender,
					lifecycle.AccessGrant{UserID: e.user, Level: access.LevelEdit, ExpiresAt: &expires, Reason: &reason})
				return err
			}}
		}, nil, nil)
	})
	t.Run("a revoke of a holder with an open step", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newGrantRepairEnvFaulty(t, true, openCrypto{}, f)
			e.acl.grantErr, e.acl.revokeErr = nil, nil
			e.held(access.LevelEdit)
			return failureScenario{writes: tenderWrites(t, e.tender), steps: true, run: func() error {
				_, err := e.request.Revoke(e.ctx, e.id, &write.Key{Value: "r", Fingerprint: "r"}, e.tender, e.user)
				return err
			}}
		}, nil, nil)
	})
	t.Run("the list of grants", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newGrantRepairEnvFaulty(t, true, openCrypto{}, f)
			e.held(access.LevelEdit)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, err := e.request.List(e.ctx, e.id, e.tender, 50, 0)
				return err
			}}
		}, nil, nil)
	})
	repair := func(t *testing.T, e *grantRepairEnv, key, resultType string) failureScenario {
		return failureScenario{writes: tenderWrites(t, e.tender), steps: true, run: func() error {
			_, err := e.repair.RepairStale(context.Background(), port.StaleRow{TenantID: e.tenant, Key: key, ResultType: resultType, ResultID: e.user})
			return err
		}}
	}
	t.Run("the repair of a grant the peer holds", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newGrantRepairEnvFaulty(t, true, openCrypto{}, f)
			_, _, err := e.request.Grant(e.ctx, e.id, &write.Key{Value: "stale", Fingerprint: "s"}, e.tender, lifecycle.AccessGrant{UserID: e.user, Level: access.LevelEdit})
			require.Equal(t, "TENDER_ACL_UNAVAILABLE", codeName(t, err))
			makeStale(t, e.tenant, "stale")
			return repair(t, e, "stale", svclc.ResultAccessGrant)
		}, nil, nil)
	})
	t.Run("the repair of a revoke the peer took", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newGrantRepairEnvFaulty(t, true, openCrypto{}, f)
			e.held(access.LevelEdit)
			_, err := e.request.Revoke(e.ctx, e.id, &write.Key{Value: "stale", Fingerprint: "s"}, e.tender, e.user)
			require.Equal(t, "TENDER_ACL_UNAVAILABLE", codeName(t, err))
			makeStale(t, e.tenant, "stale")
			return repair(t, e, "stale", svclc.ResultAccessRevoke)
		}, nil, nil)
	})
}
