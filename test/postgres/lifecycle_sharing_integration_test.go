//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	lifecyclehttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/orgmembership"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/peer"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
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
)

type directory map[uuid.UUID]string

func (d directory) Active(context.Context, uuid.UUID) (map[uuid.UUID]string, error) { return d, nil }
func (d directory) Names(context.Context, uuid.UUID) map[uuid.UUID]string           { return d }

func TestDepartmentSharing(t *testing.T) {
	tenant, tender := acceptedTender(t)
	roads := uuid.New()
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	ctrl := gomock.NewController(t)
	cache := mocks.NewMockCache(ctrl)
	epochs := 0
	cache.EXPECT().Set(gomock.Any(), "tnd:dashx:"+tenant.String()+":"+tender.String(), gomock.Any(), 180*time.Second).
		Do(func(context.Context, string, []byte, time.Duration) { epochs++ }).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), tenant, tender, gomock.Any(), true).Return(access.Grant{Level: access.LevelEdit}, nil).AnyTimes()
	standing := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store)
	svc := svclc.NewSharing(standing, postgres.NewTransactor(pool), store, directory{roads: "Roads"}, pgevidence.NewLog(),
		postgres.NewOutbox(), cache)
	id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(tenant)

	l, err := svc.Share(ctx, id, tender, roads)
	require.NoError(t, err)
	require.Len(t, l.Items, 1)
	assert.Equal(t, lifecycle.RelationShared, l.Items[0].Relation)
	assert.Equal(t, "Roads", *l.Items[0].Name)
	version := l.Version

	again, err := svc.Share(ctx, id, tender, roads)
	require.NoError(t, err)
	assert.Equal(t, version, again.Version, "an existing share changes nothing")

	_, err = svc.Share(ctx, id, tender, uuid.New())
	assert.Equal(t, "DEPARTMENT_NOT_ACTIVE", codeName(t, err))

	l, err = svc.Unshare(ctx, id, tender, roads)
	require.NoError(t, err)
	assert.Empty(t, l.Items)
	assert.Equal(t, version+1, l.Version)
	assert.Equal(t, 2, epochs, "each change sets the security epoch, the repeat does not")

	var payload []byte
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload FROM outbox_events
		WHERE event_type = 'TenderDepartmentsChanged' AND ordering_key = $1 ORDER BY ordering_seq DESC LIMIT 1`, tender.String()).Scan(&payload))
	var ev struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(payload, &ev))
	data := ev.Data
	if data == nil {
		require.NoError(t, json.Unmarshal(payload, &data))
	}
	assert.Equal(t, float64(version+1), data["version"])

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	_, err = svc.Share(ctx, id, tender, roads)
	assert.Equal(t, "SHARE_REFUSED_RESTRICTED", codeName(t, err))
}

func TestDepartmentShareLimit(t *testing.T) {
	tenant, tender := acceptedTender(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids =
		ARRAY(SELECT gen_random_uuid() FROM generate_series(1, 64)) WHERE id = $1`, tender)
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	extra := uuid.New()
	err = postgres.NewTransactor(pool).RunInTx(asTenant(tenant), func(ctx context.Context) error {
		_, _, err := store.ShareDepartment(ctx, tenant, tender, extra)
		return err
	})
	assert.ErrorIs(t, err, lifecycle.ErrShareLimit, "a 65th share fails the check")
}

func TestDepartmentSharingReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		tenant, tender := acceptedTender(t)
		roads := uuid.New()
		pool := tenantPool(t, postgres.RoleApp)
		store := wrapped[portlc.Store](t, f, "Store", lifecyclemocks.NewMockStore, portlc.Store(pglc.NewStore(pool)))
		ctrl := gomock.NewController(t)
		cache := mocks.NewMockCache(ctrl)
		cache.EXPECT().Set(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
		grants := mocks.NewMockGrants(ctrl)
		grants.EXPECT().Check(gomock.Any(), tenant, tender, gomock.Any(), true).Return(access.Grant{Level: access.LevelEdit}, nil).AnyTimes()
		standing := svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), wrapped[port.Grants](t, f, "Grants", mocks.NewMockGrants, port.Grants(grants)), store)
		svc := svclc.NewSharing(standing, wrapped[port.Transactor](t, f, "Tx", mocks.NewMockTransactor, port.Transactor(postgres.NewTransactor(pool))), store,
			wrapped[port.DepartmentDirectory](t, f, "Directory", mocks.NewMockDepartmentDirectory, port.DepartmentDirectory(directory{roads: "Roads"})),
			wrapped[port.EvidenceLog](t, f, "Evidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()),
			wrapped[port.Outbox](t, f, "Outbox", mocks.NewMockOutbox, postgres.NewOutbox()), cache)
		id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
		// The run shares, lists and unshares, so a failed later change leaves what the earlier one committed.
		return failureScenario{writes: tenderWrites(t, tender), steps: true, run: func() error {
			ctx := asTenant(tenant)
			if _, err := svc.Share(ctx, id, tender, roads); err != nil {
				return err
			}
			if _, err := svc.List(ctx, id, tender); err != nil {
				return err
			}
			_, err := svc.Unshare(ctx, id, tender, roads)
			return err
		}}
	}, nil, nil)
}

// lifecycleSharingStore is the real Lifecycle store with hooks on the two reads the share route repeats after its commit.
type lifecycleSharingStore struct {
	portlc.Store
	get                func(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error)
	workingDepartments func(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error)
}

func (s *lifecycleSharingStore) Get(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error) {
	if s.get != nil {
		return s.get(ctx, tenantID, id)
	}
	return s.Store.Get(ctx, tenantID, id)
}

func (s *lifecycleSharingStore) WorkingDepartments(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error) {
	if s.workingDepartments != nil {
		return s.workingDepartments(ctx, tenantID, tenderID)
	}
	return s.Store.WorkingDepartments(ctx, tenantID, tenderID)
}

// lifecycleSharingEnv is the share route over the real store, evidence log and outbox, with a Tender in assessment.
type lifecycleSharingEnv struct {
	api    *httpAPI
	tenant uuid.UUID
	tender uuid.UUID
	admin  identity.Identity
	real   *pglc.Store
	store  *lifecycleSharingStore
	// level is the grant the Tender ACL answers for every caller, read by a restricted Tender.
	level access.Level
	// aclErr fails the grant check.
	aclErr error
}

func newLifecycleSharingEnv(t *testing.T, dir port.DepartmentDirectory) *lifecycleSharingEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	real := pglc.NewStore(pool)
	e := &lifecycleSharingEnv{
		tenant: tenant, tender: tender, real: real, store: &lifecycleSharingStore{Store: real},
		admin: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}},
	}
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), tenant, tender, gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
			return access.Grant{Level: e.level}, e.aclErr
		}).AnyTimes()
	cache := &memCache{m: map[string][]byte{}}
	sharing := svclc.NewSharing(svclc.NewAccess(sysDepts, grants, e.store), postgres.NewTransactor(pool), e.store, dir, pgevidence.NewLog(),
		postgres.NewOutbox(), cache)
	e.api = newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Sharing: sharing}))
	return e
}

func (e *lifecycleSharingEnv) path(department uuid.UUID) string {
	return "/api/v1/tenders/" + e.tender.String() + "/shared-departments/" + department.String()
}

// shared is the Tender's shared departments as the database holds them.
func (e *lifecycleSharingEnv) shared(t *testing.T) []string {
	t.Helper()
	var ids []string
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT shared_department_ids::text[] FROM tender WHERE id = $1`, e.tender).Scan(&ids))
	return ids
}

func (e *lifecycleSharingEnv) changedEvents(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM outbox_events WHERE event_type = 'TenderDepartmentsChanged' AND ordering_key = $1`, e.tender.String()).Scan(&n))
	return n
}

// lifecycleSharingOrg is the real Org & Membership client over a server that lists each tenant's active departments.
func lifecycleSharingOrg(t *testing.T, active map[uuid.UUID]uuid.UUID, asked *[]string, mu *sync.Mutex) port.DepartmentDirectory {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(r.URL.Path, "/")
		tenant := parts[len(parts)-2]
		mu.Lock()
		*asked = append(*asked, tenant)
		mu.Unlock()
		items := []string{}
		for owner, dept := range active {
			if owner.String() == tenant {
				items = append(items, `{"department_id":"`+dept.String()+`","name":"Roads","is_active":true}`)
			}
		}
		_, _ = w.Write([]byte(`{"items":[` + strings.Join(items, ",") + `]}`))
	}))
	t.Cleanup(srv.Close)
	return orgmembership.NewDepartments(peer.New("org_membership", srv.URL, nil), &memCache{m: map[string][]byte{}}, time.Minute)
}

// lifecycleSharingUnreachableOrg is the real Org & Membership client over a peer that fails as the case says: the
// connection is refused, the peer answers 503, or it does not answer before the call's timeout.
func lifecycleSharingUnreachableOrg(t *testing.T, failure string) port.DepartmentDirectory {
	t.Helper()
	base, timeout := "http://127.0.0.1:1", time.Minute
	switch failure {
	case "answers 503":
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
		t.Cleanup(srv.Close)
		base = srv.URL
	case "does not answer in time":
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		t.Cleanup(srv.Close)
		base, timeout = srv.URL, 100*time.Millisecond
	}
	return orgmembership.NewDepartments(peer.New("org_membership", base, nil), &memCache{m: map[string][]byte{}}, timeout)
}

func TestShareRoute_CallerWithoutAnAdminRole_Returns403(t *testing.T) {
	roads := uuid.New()
	e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
	cases := []struct {
		name  string
		roles []string
	}{
		{name: "no role", roles: nil},
		{name: "a role that is no administrator", roles: []string{"estimator"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caller := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: tc.roles}
			e.api.do(caller, http.MethodPut, e.path(roads), nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
			assert.Empty(t, e.shared(t))
			assert.Zero(t, e.changedEvents(t))
		})
	}
}

func TestShareRoute_RestrictedTenderWithoutAnEditGrant_IsRefused(t *testing.T) {
	roads := uuid.New()
	cases := []struct {
		name   string
		level  access.Level
		status int
		code   string
	}{
		{name: "no grant", level: access.LevelNone, status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "a view grant only", level: access.LevelView, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			e.level = tc.level

			e.api.do(e.admin, http.MethodPut, e.path(roads), nil).refused(t, tc.status, tc.code)
			assert.Empty(t, e.shared(t))
			assert.Zero(t, e.changedEvents(t))

			e.api.do(e.admin, http.MethodDelete, e.path(roads), nil).refused(t, tc.status, tc.code)
			e.aclErr = errcode.New(errcode.TenderACLUnavailable, "")
			e.api.do(e.admin, http.MethodDelete, e.path(roads), nil).refused(t, http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE")
			assert.Zero(t, e.changedEvents(t))
		})
	}
}

func TestShareRoute_WorkingDepartmentAndTheSixtyFifthShare(t *testing.T) {
	roads := uuid.New()
	e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
	tenantAdmin := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}}
	e.store.workingDepartments = func(context.Context, uuid.UUID, uuid.UUID) ([]uuid.UUID, error) { return []uuid.UUID{roads}, nil }

	items := e.api.do(tenantAdmin, http.MethodPut, e.path(roads), nil).ok(t, http.StatusOK).Items(t)

	require.Len(t, items, 1, "a department both working and shared is listed once")
	assert.Equal(t, "working", items[0]["relation"])
	entries := lifecycleEntries(t, e.tender.String(), "DepartmentsShared")
	require.Len(t, entries, 1)
	assert.Equal(t, roads.String(), entries[0]["department_id"])
	events := lifecycleEvents(t, e.tender.String(), "TenderDepartmentsChanged")
	require.Len(t, events, 1)
	assert.EqualValues(t, lifecycleDepartmentsVersion(t, e.tender), events[0]["version"])
	assert.NotZero(t, events[0]["chain_seq"])

	items = e.api.do(tenantAdmin, http.MethodDelete, e.path(roads), nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, items, 1, "the department stays listed as working once its share is gone")
	assert.Equal(t, "working", items[0]["relation"])

	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids =
		ARRAY(SELECT gen_random_uuid() FROM generate_series(1, 64)) WHERE id = $1`, e.tender)
	require.NoError(t, err)
	entryCount := len(lifecycleEntries(t, e.tender.String(), "DepartmentsShared"))
	e.api.do(e.admin, http.MethodPut, e.path(roads), nil).refused(t, http.StatusConflict, "SHARE_LIMIT_REACHED")
	assert.Len(t, e.shared(t), 64)
	assert.Len(t, lifecycleEntries(t, e.tender.String(), "DepartmentsShared"), entryCount)
}

func TestShareRoute_TenderBecomesRestrictedBetweenReadAndLock_Returns409(t *testing.T) {
	roads := uuid.New()
	e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
	conn := admin(t)
	var reads atomic.Int32
	flipped := false
	e.store.get = func(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error) {
		tender, err := e.real.Get(ctx, tenantID, id)
		if reads.Add(1) == 1 {
			_, execErr := conn.Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, id)
			require.NoError(t, execErr)
			flipped = true
			require.False(t, tender.Restricted, "the first read saw an open Tender")
		}
		return tender, err
	}

	e.api.do(e.admin, http.MethodPut, e.path(roads), nil).refused(t, http.StatusConflict, "SHARE_REFUSED_RESTRICTED")
	assert.True(t, flipped, "the Tender was restricted after the first read")
	assert.Empty(t, e.shared(t))
	assert.Zero(t, e.changedEvents(t))
}

func TestShareRoute_OrgMembershipUnreachable_Returns503(t *testing.T) {
	roads := uuid.New()
	for _, failure := range []string{"refuses the connection", "answers 503", "does not answer in time"} {
		t.Run(failure, func(t *testing.T) {
			e := newLifecycleSharingEnv(t, lifecycleSharingUnreachableOrg(t, failure))

			e.api.do(e.admin, http.MethodPut, e.path(roads), nil).refused(t, http.StatusServiceUnavailable, "DEPARTMENTS_UNAVAILABLE")
			assert.Empty(t, e.shared(t))
			assert.Zero(t, e.changedEvents(t))
		})
	}
}

func TestShareRoute_MissingTenderWhileOrgMembershipIsDown_Returns404(t *testing.T) {
	e := newLifecycleSharingEnv(t, lifecycleSharingUnreachableOrg(t, "refuses the connection"))
	missing := "/api/v1/tenders/" + uuid.NewString() + "/shared-departments/" + uuid.NewString()

	e.api.do(e.admin, http.MethodPut, missing, nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

func TestShareRoute_DepartmentActiveOnlyInAnotherTenant_Returns422(t *testing.T) {
	roads, other := uuid.New(), uuid.New()
	var asked []string
	var mu sync.Mutex
	e := newLifecycleSharingEnv(t, lifecycleSharingOrg(t, map[uuid.UUID]uuid.UUID{other: roads}, &asked, &mu))
	// The server lists the department for the other tenant only; this tenant is asked and has none.
	e.api.do(e.admin, http.MethodPut, e.path(roads), nil).refused(t, http.StatusUnprocessableEntity, "DEPARTMENT_NOT_ACTIVE")
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{e.tenant.String()}, asked, "the read is for the caller's tenant")
	assert.Empty(t, e.shared(t))
	assert.Zero(t, e.changedEvents(t))
}

func TestShareRoute_SixtyFourthSharedDepartment_Returns200WithSixtyFourItems(t *testing.T) {
	roads := uuid.New()
	e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids =
		ARRAY(SELECT gen_random_uuid() FROM generate_series(1, 63)) WHERE id = $1`, e.tender)
	require.NoError(t, err)

	got := e.api.do(e.admin, http.MethodPut, e.path(roads), nil).ok(t, http.StatusOK).JSON(t)
	assert.Len(t, got["items"], 64)
	assert.Contains(t, e.shared(t), roads.String())
	assert.Len(t, e.shared(t), 64)
}

func TestShareRoute_TenderReadFails_Returns500(t *testing.T) {
	roads := uuid.New()
	e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
	var reads atomic.Int32
	e.store.get = func(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error) {
		if reads.Add(1) == 1 {
			return lifecycle.Tender{}, assert.AnError
		}
		return e.real.Get(ctx, tenantID, id)
	}

	e.api.do(e.admin, http.MethodPut, e.path(roads), nil).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	assert.EqualValues(t, 1, reads.Load(), "the failed read is the Tender read of the request")
	assert.Empty(t, e.shared(t))
	assert.Zero(t, e.changedEvents(t))
}

// lifecycleSeedShares sets the departments a Tender is shared with without a change, so a test starts from a known
// share and counts only the events its own call wrote.
func lifecycleSeedShares(t *testing.T, tender uuid.UUID, departments ...uuid.UUID) {
	t.Helper()
	ids := make([]string, len(departments))
	for i, d := range departments {
		ids[i] = d.String()
	}
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = $2::uuid[] WHERE id = $1`, tender, ids)
	require.NoError(t, err)
}

func lifecycleDepartmentsVersion(t *testing.T, tender uuid.UUID) int64 {
	t.Helper()
	var v int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT departments_version FROM tender WHERE id = $1`, tender).Scan(&v))
	return v
}

func TestUnshareRoute_DepartmentNotShared_Returns200WithTheCurrentListAndWritesNothing(t *testing.T) {
	roads, other := uuid.New(), uuid.New()
	cases := []struct {
		name       string
		department uuid.UUID
	}{
		{name: "an active department the Tender is not shared with", department: other},
		{name: "a department that never existed", department: uuid.New()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleSharingEnv(t, directory{roads: "Roads", other: "Other"})
			lifecycleSeedShares(t, e.tender, roads)
			version := lifecycleDepartmentsVersion(t, e.tender)

			got := e.api.do(e.admin, http.MethodDelete, e.path(tc.department), nil).ok(t, http.StatusOK).JSON(t)

			assert.EqualValues(t, version, got["version"])
			items, _ := got["items"].([]any)
			require.Len(t, items, 1)
			assert.Equal(t, roads.String(), items[0].(map[string]any)["department_id"])
			assert.Equal(t, []string{roads.String()}, e.shared(t))
			assert.Equal(t, version, lifecycleDepartmentsVersion(t, e.tender))
			assert.Zero(t, e.changedEvents(t))
		})
	}
}

func TestUnshareRoute_CallerWithoutAnAdminRole_Returns403(t *testing.T) {
	roads := uuid.New()
	cases := []struct {
		name  string
		roles []string
	}{
		{name: "no role", roles: nil},
		{name: "a role that is no administrator", roles: []string{"estimator"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
			lifecycleSeedShares(t, e.tender, roads)
			caller := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: tc.roles}

			e.api.do(caller, http.MethodDelete, e.path(roads), nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

			assert.Equal(t, []string{roads.String()}, e.shared(t))
			assert.Zero(t, e.changedEvents(t))
		})
	}
}

func TestUnshareRoute_AdminOfAnotherTenant_Returns404AndLeavesTheShare(t *testing.T) {
	roads := uuid.New()
	e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
	lifecycleSeedShares(t, e.tender, roads)
	version := lifecycleDepartmentsVersion(t, e.tender)
	stranger := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}

	e.api.do(stranger, http.MethodDelete, e.path(roads), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	assert.Equal(t, []string{roads.String()}, e.shared(t))
	assert.Equal(t, version, lifecycleDepartmentsVersion(t, e.tender))
	assert.Zero(t, e.changedEvents(t))
}

func TestUnshareRoute_RestrictedTenderWithAnEditGrant_Returns200AndWritesNothing(t *testing.T) {
	roads := uuid.New()
	e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	e.level = access.LevelEdit
	version := lifecycleDepartmentsVersion(t, e.tender)

	got := e.api.do(e.admin, http.MethodDelete, e.path(roads), nil).ok(t, http.StatusOK).JSON(t)

	assert.EqualValues(t, version, got["version"])
	assert.Empty(t, got["items"])
	assert.NotNil(t, got["items"], "the empty list is an array")
	assert.Empty(t, e.shared(t))
	assert.Zero(t, e.changedEvents(t))
}

func TestUnshareRoute_PostCommitReadFails_Returns500AfterTheShareWasRemoved(t *testing.T) {
	roads := uuid.New()
	cases := []struct {
		name string
		fail func(e *lifecycleSharingEnv, reads *atomic.Int32)
	}{
		{name: "the Tender read", fail: func(e *lifecycleSharingEnv, reads *atomic.Int32) {
			e.store.get = func(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error) {
				// The first read is the standing check before the change, the second the one after the commit.
				if reads.Add(1) == 2 {
					return lifecycle.Tender{}, assert.AnError
				}
				return e.real.Get(ctx, tenantID, id)
			}
		}},
		{name: "the working-department read", fail: func(e *lifecycleSharingEnv, reads *atomic.Int32) {
			e.store.workingDepartments = func(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error) {
				// The first read is the event's, inside the transaction, the second the list after the commit.
				if reads.Add(1) == 2 {
					return nil, assert.AnError
				}
				return e.real.WorkingDepartments(ctx, tenantID, tenderID)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
			lifecycleSeedShares(t, e.tender, roads)
			var reads atomic.Int32
			tc.fail(e, &reads)

			e.api.do(e.admin, http.MethodDelete, e.path(roads), nil).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")

			assert.EqualValues(t, 2, reads.Load(), "the failed read is the one after the commit")
			assert.Empty(t, e.shared(t), "the share was removed before the read failed")
			assert.Equal(t, 1, e.changedEvents(t))
		})
	}
}

func TestUnshareRoute_TwoSimultaneousRemovalsOfTheSameShare_BothReturn200AndOneChangesIt(t *testing.T) {
	roads := uuid.New()
	e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
	lifecycleSeedShares(t, e.tender, roads)
	version := lifecycleDepartmentsVersion(t, e.tender)

	// Neither call starts its change until both have read the Tender, so the two overlap on the row lock.
	var loads atomic.Int32
	bothLoaded := make(chan struct{})
	e.store.get = func(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error) {
		tender, err := e.real.Get(ctx, tenantID, id)
		n := loads.Add(1)
		if n > 2 {
			return tender, err
		}
		if n == 2 {
			close(bothLoaded)
		}
		select {
		case <-bothLoaded:
			return tender, err
		case <-time.After(30 * time.Second):
			return tender, assert.AnError
		}
	}

	var wg sync.WaitGroup
	answers := make([]*apiResponse, 2)
	for i := range answers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = e.api.do(e.admin, http.MethodDelete, e.path(roads), nil)
		}()
	}
	wg.Wait()

	select {
	case <-bothLoaded:
	default:
		require.Fail(t, "the two calls never overlapped")
	}
	for _, a := range answers {
		got := a.ok(t, http.StatusOK).JSON(t)
		assert.EqualValues(t, version+1, got["version"])
		assert.Empty(t, got["items"])
	}
	assert.Empty(t, e.shared(t))
	assert.Equal(t, version+1, lifecycleDepartmentsVersion(t, e.tender))
	assert.Equal(t, 1, e.changedEvents(t), "one call changed the share, the other found it gone")
}

func TestUnshareRoute_TenderNotOpen_Returns200(t *testing.T) {
	roads := uuid.New()
	cases := []struct {
		name  string
		state string
	}{
		{name: "withdrawn", state: "withdrawn"},
		{name: "declined", state: "declined"},
		{name: "on hold", state: "on_hold"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
			lifecycleSeedShares(t, e.tender, roads)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, e.tender, tc.state)
			require.NoError(t, err)

			got := e.api.do(e.admin, http.MethodDelete, e.path(roads), nil).ok(t, http.StatusOK).JSON(t)

			assert.Empty(t, got["items"])
			assert.Empty(t, e.shared(t))
			assert.Equal(t, 1, e.changedEvents(t))

			e.api.do(e.admin, http.MethodPut, e.path(roads), nil).ok(t, http.StatusOK)
			assert.Equal(t, []string{roads.String()}, e.shared(t), "a share is added in the same states")
		})
	}
}

func TestUnshareRoute_SystemDepartmentCatalogueDown_Returns200ForAnAdministrator(t *testing.T) {
	roads := uuid.New()
	cases := []struct {
		name  string
		roles []string
	}{
		{name: "a Tender Admin", roles: []string{identity.RoleTenderAdmin}},
		{name: "a Tenant Admin", roles: []string{identity.RoleTenantAdmin}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
			lifecycleSeedShares(t, e.tender, roads)
			ctrl := gomock.NewController(t)
			var resolved atomic.Int32
			sysDepts := mocks.NewMockSystemDepartments(ctrl)
			sysDepts.EXPECT().Resolve(gomock.Any(), gomock.Any()).DoAndReturn(
				func(context.Context, uuid.UUID) (access.SystemDepartments, error) {
					resolved.Add(1)
					return access.SystemDepartments{}, assert.AnError
				}).AnyTimes()
			sharing := svclc.NewSharing(svclc.NewAccess(sysDepts, mocks.NewMockGrants(ctrl), e.real),
				postgres.NewTransactor(tenantPool(t, postgres.RoleApp)), e.real, directory{roads: "Roads"}, pgevidence.NewLog(),
				postgres.NewOutbox(), &memCache{m: map[string][]byte{}})
			api := newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Sharing: sharing}))
			caller := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Roles: tc.roles}

			got := api.do(caller, http.MethodDelete, e.path(roads), nil).ok(t, http.StatusOK).JSON(t)

			assert.Empty(t, got["items"])
			assert.Empty(t, e.shared(t))
			assert.Zero(t, resolved.Load(), "the catalogue is never asked for an administrator")
		})
	}
}

func (e *lifecycleSharingEnv) listPath() string {
	return "/api/v1/tenders/" + e.tender.String() + "/departments"
}

// lifecycleNamesByDepartment maps each listed department to its name, nil where the answer carries none.
func lifecycleNamesByDepartment(items []map[string]any) map[string]any {
	out := map[string]any{}
	for _, it := range items {
		out[it["department_id"].(string)] = it["name"]
	}
	return out
}

// lifecycleCountingDirectory counts the name lookups a list makes.
type lifecycleCountingDirectory struct {
	names atomic.Int32
}

func (d *lifecycleCountingDirectory) Active(context.Context, uuid.UUID) (map[uuid.UUID]string, error) {
	return nil, nil
}

func (d *lifecycleCountingDirectory) Names(context.Context, uuid.UUID) map[uuid.UUID]string {
	d.names.Add(1)
	return nil
}

func TestListDepartmentsRoute_DirectoryHasNoNameForADepartment_Returns200WithANullName(t *testing.T) {
	roads, old, removed := uuid.New(), uuid.New(), uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"items":[{"department_id":"` + roads.String() + `","name":"Roads","is_active":true},` +
			`{"department_id":"` + old.String() + `","name":"Old","is_active":false}]}`))
	}))
	t.Cleanup(srv.Close)
	dir := orgmembership.NewDepartments(peer.New("org_membership", srv.URL, nil), &memCache{m: map[string][]byte{}}, time.Minute)
	e := newLifecycleSharingEnv(t, dir)
	lifecycleSeedShares(t, e.tender, roads, old, removed)

	items := e.api.do(e.admin, http.MethodGet, e.listPath(), nil).ok(t, http.StatusOK).Items(t)

	assert.Equal(t, map[string]any{roads.String(): "Roads", old.String(): nil, removed.String(): nil}, lifecycleNamesByDepartment(items),
		"an inactive department and one the directory never listed both answer a null name")
}

func TestListDepartmentsRoute_TenderMatchesNoneInTheCallersTenant_Returns404(t *testing.T) {
	e := newLifecycleSharingEnv(t, directory{})
	stranger := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	cases := []struct {
		name   string
		caller identity.Identity
		path   string
	}{
		{name: "an unknown id", caller: e.admin, path: "/api/v1/tenders/" + uuid.NewString() + "/departments"},
		{name: "a Tender of another tenant", caller: stranger, path: e.listPath()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e.api.do(tc.caller, http.MethodGet, tc.path, nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
		})
	}
	e.api.do(e.admin, http.MethodGet, e.listPath(), nil).ok(t, http.StatusOK)
}

func TestListDepartmentsRoute_TenderReadFails_Returns500(t *testing.T) {
	e := newLifecycleSharingEnv(t, directory{})
	var reads atomic.Int32
	e.store.get = func(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) {
		reads.Add(1)
		return lifecycle.Tender{}, assert.AnError
	}

	e.api.do(e.admin, http.MethodGet, e.listPath(), nil).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")

	assert.EqualValues(t, 1, reads.Load(), "the failed read is the Tender read of the request")
}

func TestListDepartmentsRoute_AccessOrTenderReadRefuses_Returns404AndReadsNoDepartments(t *testing.T) {
	cases := []struct {
		name       string
		restricted bool
		path       func(e *lifecycleSharingEnv) string
	}{
		{name: "a restricted Tender without a grant", restricted: true, path: func(e *lifecycleSharingEnv) string { return e.listPath() }},
		{name: "a Tender that does not exist", path: func(*lifecycleSharingEnv) string { return "/api/v1/tenders/" + uuid.NewString() + "/departments" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := &lifecycleCountingDirectory{}
			e := newLifecycleSharingEnv(t, dir)
			if tc.restricted {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
				require.NoError(t, err)
			}
			e.level = access.LevelNone
			var working atomic.Int32
			e.store.workingDepartments = func(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error) {
				working.Add(1)
				return e.real.WorkingDepartments(ctx, tenantID, tenderID)
			}

			e.api.do(e.admin, http.MethodGet, tc.path(e), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

			assert.Zero(t, working.Load(), "no working department is read before standing")
			assert.Zero(t, dir.names.Load(), "no name is looked up before standing")

			if tc.restricted {
				e.level = access.LevelView
				e.api.do(e.admin, http.MethodGet, tc.path(e), nil).ok(t, http.StatusOK)
			}
		})
	}
}

func TestListDepartmentsRoute_NonAdminMemberOfTenderBDWithNoOverlap_Returns200(t *testing.T) {
	roads, bd := uuid.New(), uuid.New()
	e := newLifecycleSharingEnv(t, directory{roads: "Roads"})
	lifecycleSeedShares(t, e.tender, roads)
	ctrl := gomock.NewController(t)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), e.tenant).Return(access.SystemDepartments{TenderBD: bd}, nil).AnyTimes()
	sharing := svclc.NewSharing(svclc.NewAccess(sysDepts, mocks.NewMockGrants(ctrl), e.real),
		postgres.NewTransactor(tenantPool(t, postgres.RoleApp)), e.real, directory{roads: "Roads"}, pgevidence.NewLog(),
		postgres.NewOutbox(), &memCache{m: map[string][]byte{}})
	api := newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Sharing: sharing}))
	member := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{bd: identity.LevelPreparator}}
	outsider := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelPreparator}}

	items := api.do(member, http.MethodGet, e.listPath(), nil).ok(t, http.StatusOK).Items(t)

	assert.Equal(t, map[string]any{roads.String(): "Roads"}, lifecycleNamesByDepartment(items))
	api.do(outsider, http.MethodGet, e.listPath(), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

func TestListDepartmentsRoute_CorruptCachedNamesAndDirectoryDown_Returns200WithNullNames(t *testing.T) {
	roads, other := uuid.New(), uuid.New()
	cache := &memCache{m: map[string][]byte{}}
	dir := orgmembership.NewDepartments(peer.New("org_membership", "http://127.0.0.1:1", nil), cache, time.Minute)
	e := newLifecycleSharingEnv(t, dir)
	lifecycleSeedShares(t, e.tender, roads, other)
	key := "tnd:dept:" + e.tenant.String()
	cache.Set(context.Background(), key, []byte("{not json"), time.Minute)

	items := e.api.do(e.admin, http.MethodGet, e.listPath(), nil).ok(t, http.StatusOK).Items(t)

	assert.Equal(t, map[string]any{roads.String(): nil, other.String(): nil}, lifecycleNamesByDepartment(items))
	raw, _ := cache.Get(context.Background(), key)
	assert.Equal(t, "{not json", string(raw), "the corrupt entry is left as it was")
}
