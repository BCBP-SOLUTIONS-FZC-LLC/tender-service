//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	lifecyclehttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const (
	httpDelegation = "cluster.local/ns/delegation/sa/delegation"
	httpOperator   = "cluster.local/ns/ops/sa/tooling"
)

// lifecycleHTTPProfile is the assignment profile with the Regimes and Structures a person may classify a Tender as and
// the outcomes a person may complete a bid-preparation step with.
var lifecycleHTTPProfile = strings.Replace(strings.Replace(assignmentProfile,
	`{"version":"v7",`, `{"version":"v7","classification_rules":{"regimes":[{"key":"public"},{"key":"private"}],"structures":[{"key":"design_build"}]},`, 1),
	`"bid_preparation":{`, `"bid_preparation":{"step_outcomes":[{"outcome":"done"},{"outcome":"failed"}],`, 1)

// httpCatalog is the workflow catalog the module reads: one published workflow and one that has no published version.
type httpCatalog struct {
	published, draft uuid.UUID
	version          uuid.UUID
}

func (c httpCatalog) Workflow(_ context.Context, _ identity.Identity, id uuid.UUID) (portlc.Workflow, error) {
	switch id {
	case c.published:
		return portlc.Workflow{ID: id, PublishedVersion: &c.version}, nil
	case c.draft:
		return portlc.Workflow{ID: id}, nil
	}
	return portlc.Workflow{}, errcode.New(errcode.WorkflowNotFound, "")
}

func (c httpCatalog) Nodes(context.Context, identity.Identity, uuid.UUID, uuid.UUID) ([]portlc.Node, error) {
	return []portlc.Node{
		{Key: "Eng/Prep", DepartmentID: &engDept, Tier: "prepare"},
		{Key: "Eng/Review", DepartmentID: &engDept, Tier: "review"},
		{Key: "Fin/Ask", DepartmentID: &finDept, Tier: "participation"},
	}, nil
}

// noteAddenda stands in for the documents module's addendum flag and the authoring module's required-document check.
type noteAddenda struct{}

func (noteAddenda) FlagLatest(context.Context, identity.Identity, lifecycle.Tender, string) error {
	return nil
}
func (noteAddenda) CheckRequiredDocuments(context.Context, identity.Identity, uuid.UUID) error {
	return nil
}

// httpACL is the Tender ACL fake with two switches: a grant list that has a next page, and users whose grant it refuses.
type httpACL struct {
	*fakeACL
	more   bool
	refuse map[uuid.UUID]error
}

func (a *httpACL) Grants(ctx context.Context, caller identity.Identity, tenderID uuid.UUID, limit, offset int) ([]lifecycle.AccessGrant, bool, error) {
	out, _, err := a.fakeACL.Grants(ctx, caller, tenderID, limit, offset)
	return out, a.more, err
}

func (a *httpACL) Grant(ctx context.Context, caller identity.Identity, tenderID uuid.UUID, g lifecycle.AccessGrant) (lifecycle.AccessGrant, error) {
	if err, refused := a.refuse[g.UserID]; refused {
		return lifecycle.AccessGrant{}, err
	}
	return a.fakeACL.Grant(ctx, caller, tenderID, g)
}

// stepActions is the engine's task actions with a switch that leaves a completed task open, as an engine does while
// other holders of the same task have not finished.
type stepActions struct {
	*fakeEngine
	keepOpen bool
}

func (a *stepActions) CompleteTask(ctx context.Context, caller identity.Identity, task portlc.Task, result map[string]any, key string) error {
	if a.keepOpen {
		return nil
	}
	return a.fakeEngine.CompleteTask(ctx, caller, task, result, key)
}

// lcHTTP is the Lifecycle module's real services behind the real router.
type lcHTTP struct {
	api       *httpAPI
	admin     identity.Identity
	engine    *fakeEngine
	acl       *httpACL
	actions   *stepActions
	store     *pglc.Store
	tx        *postgres.Transactor
	catalog   httpCatalog
	workflow  uuid.UUID
	directory directory
	roads     uuid.UUID

	mu        sync.Mutex
	rejected  []string
	rejectErr error
}

func newLCHTTP(t *testing.T) *lcHTTP {
	t.Helper()
	tenant := uuid.New()
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	tx, store := postgres.NewTransactor(pool), pglc.NewStore(pool)
	log, outbox := pgevidence.NewLog(), postgres.NewOutbox()
	acl := &httpACL{fakeACL: &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{}}, refuse: map[uuid.UUID]error{}}
	engine := &fakeEngine{starts: map[uuid.UUID]error{}, started: map[uuid.UUID]uuid.UUID{}}
	ok := error(nil)
	engine.every = &ok

	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	level := func(u uuid.UUID) access.Grant {
		if g, found := acl.grants[u]; found {
			return access.Grant{Level: g.Level}
		}
		return access.Grant{}
	}
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _, user uuid.UUID, _ bool) (access.Grant, error) { return level(user), nil }).AnyTimes()
	grants.EXPECT().BatchCheck(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
			out := make([]access.Grant, len(pairs))
			for i, p := range pairs {
				out[i] = level(p.UserID)
			}
			return out, nil
		}).AnyTimes()
	standing := svclc.NewAccess(sysDepts, grants, store)
	keys := pgidem.NewStore()
	writes := write.NewRunner(tx, keys)
	cache := &memCache{m: map[string][]byte{}}
	prof, err := profile.Parse([]byte(lifecycleHTTPProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(prof, nil).AnyTimes()
	ents := mocks.NewMockEntitlementSource(ctrl)
	ents.EXPECT().Get(gomock.Any(), tenant).Return(port.Entitlements{State: "active"}, nil).AnyTimes()
	logger := mocks.NewMockLogger(ctrl)
	logger.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()

	tenders := svclc.NewTenders(standing, store, log, outbox, writes, openCrypto{})
	stages := svcauth.NewStages(pgauth.NewStore(pool), svclc.NewGate(tenders), log, outbox)
	retry := svclc.NewStageRetry(svclc.StageRetryConfig{
		Policy: lifecycle.RetryPolicy{Base: 15 * time.Second, Cap: 15 * time.Minute, Jitter: 0.2, MaxTries: 24},
		Lease:  2 * time.Minute, Batch: 50,
	}, tx, store, engine, log, outbox, logger).WithDeliverables(stages)
	tenders.WithEngine(retry).WithDeliverables(stages).WithClassification(profiles, noteAddenda{}, noteAddenda{})
	catalog := httpCatalog{published: uuid.New(), draft: uuid.New(), version: uuid.New()}
	roads := uuid.New()
	dir := directory{roads: "Roads"}
	grantSvc := svclc.NewGrants(svclc.GrantDeps{
		Store: store, ACL: acl, Engine: engine, Writes: writes, Tx: tx, Evidence: log, Outbox: outbox, Cache: cache, Crypto: openCrypto{},
		Log: logger, Lease: 30 * time.Second,
	})
	sharing := svclc.NewSharing(standing, tx, store, dir, log, outbox, cache)
	actions := &stepActions{fakeEngine: engine}
	env := &lcHTTP{
		admin:  identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin, identity.RoleTenantAdmin}},
		engine: engine, acl: acl, actions: actions, store: store, tx: tx, catalog: catalog, workflow: catalog.published, directory: dir, roads: roads,
	}
	routes := lifecyclehttp.Routes(lifecyclehttp.Services{
		Tenders:     tenders,
		Assignment:  svclc.NewAssignment(tenders, store, catalog, profiles, ents, stages, retry, 10*time.Second),
		Bindings:    svclc.NewBindings(tx, store, catalog, log),
		Failures:    svclc.NewFailures(standing, store, writes, log, openCrypto{}),
		Sharing:     sharing,
		Grants:      grantSvc,
		Restriction: svclc.NewRestriction(tenders, grantSvc, sharing, standing, keys),
		Internal:    svclc.NewInternal(tx, store, outbox),
		Dashboard:   svclc.NewDashboard(standing, store, engine, cache),
		Steps:       svclc.NewSteps(tenders, engine, actions, nil, profiles, cache, 0),
		Reject: func(ctx context.Context, id identity.Identity, _ *write.Key, tenderID uuid.UUID, rationale string, category *string) error {
			env.mu.Lock()
			defer env.mu.Unlock()
			if env.rejectErr != nil {
				return env.rejectErr
			}
			env.rejected = append(env.rejected, rationale)
			if category != nil {
				env.rejected = append(env.rejected, *category)
			}
			_, err := admin(t).Exec(ctx, `UPDATE tender SET state = 'rejected' WHERE id = $1`, tenderID)
			return err
		},
		Callers: lifecyclehttp.Callers{Delegation: httpDelegation, Operator: httpOperator},
	})
	env.api = newHTTPAPI(t, routes)
	return env
}

func (e *lcHTTP) person(roles ...string) identity.Identity {
	return identity.Identity{TenantID: e.admin.TenantID, UserID: uuid.New(), Roles: roles}
}

// create files a Tender through the route and answers its id.
func (e *lcHTTP) create(t *testing.T, title string) string {
	t.Helper()
	got := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders", map[string]any{"title": title}).ok(t, http.StatusCreated).JSON(t)
	return got["id"].(string)
}

// accepted files a Tender and accepts it, so it is in assessment.
func (e *lcHTTP) accepted(t *testing.T, title string) string {
	t.Helper()
	id := e.create(t, title)
	e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/acceptance", map[string]any{}).ok(t, http.StatusOK)
	return id
}

// classified classifies an accepted Tender and binds the workflow to the bid-preparation Stage type.
func (e *lcHTTP) classified(t *testing.T, id string) {
	t.Helper()
	e.api.do(e.admin, http.MethodPut, "/api/v1/tenders/"+id+"/classification",
		map[string]any{"regime": "public", "structure": "design_build"}).ok(t, http.StatusOK)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO stage_workflow_binding (id, tenant_id, workflow_id, stage_type) VALUES ($1, $2, $3, 'bid_preparation')
		ON CONFLICT DO NOTHING`, uuid.New(), e.admin.TenantID, e.workflow)
	require.NoError(t, err)
}

// staged is an accepted Tender with a classified Regime and a started bid-preparation Stage; it answers the Tender id and the Stage.
func (e *lcHTTP) staged(t *testing.T, title string) (string, map[string]any) {
	t.Helper()
	id := e.accepted(t, title)
	e.classified(t, id)
	got := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/workflows", map[string]any{"workflow_id": e.workflow}).ok(t, http.StatusCreated).JSON(t)
	return id, got["stage"].(map[string]any)
}

func TestTenderRoutesCreateReadEditAndList(t *testing.T) {
	e := newLCHTTP(t)
	client := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch)
		VALUES ($1, $2, 'Ministry of Works', 'owner', 1, 1)`, client, e.admin.TenantID)
	require.NoError(t, err)

	// A filing is a command: it needs a key, and the same key replays the same Tender.
	body := map[string]any{"title": "Bridge works", "client_id": client, "client_reference": "ITT-7", "estimated_value": "125000.00",
		"estimated_value_currency": "AED", "win_probability_pct": 40, "sector": "roads", "region": "north"}
	e.api.do(e.admin, http.MethodPost, "/api/v1/tenders", body).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	key := uuid.NewString()
	created := e.api.do(e.admin, http.MethodPost, "/api/v1/tenders", body, "Idempotency-Key", key).ok(t, http.StatusCreated)
	tender := created.JSON(t)
	id := tender["id"].(string)
	assert.Equal(t, "/api/v1/tenders/"+id, created.Header.Get("Location"))
	assert.Equal(t, "received", tender["state"])
	assert.Equal(t, "Bridge works", tender["title"])
	assert.Equal(t, client.String(), tender["client_id"])
	assert.EqualValues(t, 40, tender["win_probability_pct"])
	assert.Equal(t, "roads", tender["sector"])
	assert.Empty(t, tender["live_stages"], "a Tender just filed runs no Stage")
	replay := e.api.do(e.admin, http.MethodPost, "/api/v1/tenders", body, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, id, replay["id"], "the same key answers the same Tender")
	e.api.do(e.admin, http.MethodPost, "/api/v1/tenders", map[string]any{"title": "Other"}, "Idempotency-Key", key).
		refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
	e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders", map[string]any{"title": "Bridge works", "bogus": 1}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.keyed(e.person(), http.MethodPost, "/api/v1/tenders", map[string]any{"title": "No role"}).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

	got := e.api.do(e.admin, http.MethodGet, "/api/v1/tenders/"+id, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, tender["record_version"], got["record_version"])
	assert.Equal(t, "ITT-7", got["client_reference"])
	e.api.do(e.admin, http.MethodGet, "/api/v1/tenders/"+uuid.NewString(), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	e.api.do(e.admin, http.MethodGet, "/api/v1/tenders/not-a-uuid", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	// An edit names the record version it read and changes only the fields it sends.
	edited := e.api.do(e.admin, http.MethodPatch, "/api/v1/tenders/"+id, map[string]any{
		"record_version": tender["record_version"], "title": "Bridge works, phase 2", "sector": nil, "win_probability_pct": 55,
	}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "Bridge works, phase 2", edited["title"])
	assert.Nil(t, edited["sector"], "a null clears the field")
	assert.EqualValues(t, 55, edited["win_probability_pct"])
	assert.Equal(t, "north", edited["region"], "a field the edit leaves out stays")
	assert.Greater(t, edited["record_version"], tender["record_version"])
	e.api.do(e.admin, http.MethodPatch, "/api/v1/tenders/"+id, map[string]any{"record_version": tender["record_version"], "title": "Stale"}).
		refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	e.api.do(e.admin, http.MethodPatch, "/api/v1/tenders/"+id, map[string]any{"title": "No version"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	// The cost of the bid is a separate record that names the version too.
	cost := e.api.do(e.admin, http.MethodPut, "/api/v1/tenders/"+id+"/bid-cost",
		map[string]any{"record_version": edited["record_version"], "hours": "120.5", "amount": "9000.00", "currency": "AED"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "120.50", cost["bid_cost_hours"])
	assert.Equal(t, "9000.00", cost["bid_cost_amount"])
	assert.Equal(t, "AED", cost["bid_cost_currency"])
	e.api.do(e.admin, http.MethodPut, "/api/v1/tenders/"+id+"/bid-cost", map[string]any{"hours": "1"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	// The list is newest first and filters by state, client and title.
	other := e.create(t, "Tunnel inspection")
	all := e.api.do(e.admin, http.MethodGet, "/api/v1/tenders", nil).ok(t, http.StatusOK)
	assert.Len(t, all.Items(t), 2)
	page := e.api.do(e.admin, http.MethodGet, "/api/v1/tenders?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	assert.Equal(t, other, page.Items(t)[0]["id"], "the newest Tender comes first")
	require.NotEmpty(t, page.Next(t))
	next := e.api.do(e.admin, http.MethodGet, "/api/v1/tenders?limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, next.Items(t), 1)
	assert.Equal(t, id, next.Items(t)[0]["id"])
	assert.Empty(t, next.Next(t))
	byTitle := e.api.do(e.admin, http.MethodGet, "/api/v1/tenders?q=tunnel", nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, byTitle, 1)
	assert.Equal(t, other, byTitle[0]["id"])
	assert.Len(t, e.api.do(e.admin, http.MethodGet, "/api/v1/tenders?client_id="+client.String(), nil).ok(t, http.StatusOK).Items(t), 1)
	assert.Empty(t, e.api.do(e.admin, http.MethodGet, "/api/v1/tenders?state=won&state=lost", nil).ok(t, http.StatusOK).Items(t))
	for _, q := range []string{"state=pending", "client_id=x", "bd_owner_user_id=x", "q=a", "limit=0"} {
		e.api.do(e.admin, http.MethodGet, "/api/v1/tenders?"+q, nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	}
	e.api.do(e.admin, http.MethodGet, "/api/v1/tenders?cursor=@@", nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")
}

func TestTenderRoutesClassifyAndAccept(t *testing.T) {
	e := newLCHTTP(t)
	id := e.create(t, "Port expansion")
	path := "/api/v1/tenders/" + id

	e.api.do(e.admin, http.MethodPut, path+"/classification", map[string]any{}).refused(t, http.StatusUnprocessableEntity, "CLASSIFICATION_EMPTY")
	e.api.do(e.admin, http.MethodPut, path+"/classification", map[string]any{"regime": "military"}).
		refused(t, http.StatusUnprocessableEntity, "PROFILE_CLASSIFICATION_UNKNOWN")
	e.api.do(e.admin, http.MethodPut, path+"/classification", map[string]any{"regime": ""}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.admin, http.MethodPut, path+"/classification", map[string]any{"regime": "public", "extra": 1}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	classified := e.api.do(e.admin, http.MethodPut, path+"/classification",
		map[string]any{"regime": "public", "structure": "design_build", "note": "as the invitation says"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "public", classified["regime"])
	assert.Equal(t, "design_build", classified["structure"])
	assert.NotNil(t, classified["record_version"])

	e.api.do(e.admin, http.MethodPost, path+"/acceptance", map[string]any{}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	e.api.keyed(e.admin, http.MethodPost, path+"/acceptance", map[string]any{"note": "\x01"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.keyed(e.person(), http.MethodPost, path+"/acceptance", map[string]any{}).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	key := uuid.NewString()
	accepted := e.api.do(e.admin, http.MethodPost, path+"/acceptance", map[string]any{"note": "within our scope"}, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "assessing", accepted["state"])
	assert.Equal(t, "assessing", e.api.do(e.admin, http.MethodPost, path+"/acceptance", map[string]any{"note": "within our scope"}, "Idempotency-Key", key).
		ok(t, http.StatusOK).JSON(t)["state"], "a replay answers the same Tender")
	e.api.keyed(e.admin, http.MethodPost, path+"/acceptance", map[string]any{}).refused(t, http.StatusConflict, "ACCEPTANCE_NOT_RECEIVED")
}

func TestTenderRoutesMoves(t *testing.T) {
	e := newLCHTTP(t)
	id := e.accepted(t, "Substation")
	path := "/api/v1/tenders/" + id

	e.api.keyed(e.admin, http.MethodPost, path+"/hold", map[string]any{"reason": ""}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.admin, http.MethodPost, path+"/hold", map[string]any{"reason": "client asked"}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	key := uuid.NewString()
	held := e.api.do(e.admin, http.MethodPost, path+"/hold", map[string]any{"reason": "client asked", "at_counterparty_request": true},
		"Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	tender := held["tender"].(map[string]any)
	assert.Equal(t, "on_hold", tender["state"])
	assert.Equal(t, "assessing", tender["held_from_state"])
	assert.EqualValues(t, 0, held["engine_calls_pending"], "no Stage runs, so no engine call waits")
	replay := e.api.do(e.admin, http.MethodPost, path+"/hold", map[string]any{"reason": "client asked", "at_counterparty_request": true},
		"Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "on_hold", replay["tender"].(map[string]any)["state"])

	e.api.keyed(e.admin, http.MethodPost, path+"/resume", map[string]any{}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	resumed := e.api.keyed(e.admin, http.MethodPost, path+"/resume", map[string]any{"reason": "client is ready"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "assessing", resumed["tender"].(map[string]any)["state"])
	e.api.keyed(e.admin, http.MethodPost, path+"/resume", map[string]any{"reason": "again"}).refused(t, http.StatusConflict, "TENDER_STATE_CONFLICT")

	e.api.keyed(e.admin, http.MethodPost, path+"/counterparty-withdrawal", map[string]any{"party": "Client"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	withdrawn := e.api.keyed(e.admin, http.MethodPost, path+"/counterparty-withdrawal",
		map[string]any{"party": "Client", "reason": "budget cut", "reason_category": "budget"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "withdrawn", withdrawn["tender"].(map[string]any)["state"])
	assert.NotNil(t, withdrawn["tender"].(map[string]any)["terminal_at"])

	lapsing := e.accepted(t, "Depot")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET lapse_proposed_at = clock_timestamp(), submission_deadline = '2020-01-01T00:00:00Z' WHERE id = $1`, lapsing)
	require.NoError(t, err)
	lapsed := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+lapsing+"/lapse", map[string]any{"reason": "the offer period ended"}).
		ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "lapsed", lapsed["tender"].(map[string]any)["state"])
	e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+lapsing+"/lapse", map[string]any{"reason": ""}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	won := e.accepted(t, "Plant")
	for _, s := range []string{"active", "submitted", "won"} {
		_, err = admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, won, s)
		require.NoError(t, err)
	}
	contract := "/api/v1/tenders/" + won + "/contract-execution"
	e.api.keyed(e.admin, http.MethodPost, contract, map[string]any{}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.keyed(e.admin, http.MethodPost, contract, map[string]any{"executed_on": "01/12/2026"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	contracted := e.api.keyed(e.admin, http.MethodPost, contract, map[string]any{"executed_on": "2026-12-01", "note": "signed"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "contracted", contracted["tender"].(map[string]any)["state"])
	assert.Equal(t, "2026-12-01", contracted["tender"].(map[string]any)["contract_executed_on"])
}

func TestTenderRoutesRejection(t *testing.T) {
	e := newLCHTTP(t)
	id := e.create(t, "Out of scope")
	path := "/api/v1/tenders/" + id + "/rejection"

	stale := e.api.do(e.admin, http.MethodPost, path, map[string]any{"rationale": "Not our trade."}, "Idempotency-Key", uuid.NewString(),
		"x-auth-time", harnessClock.Add(-24*time.Hour).Format(time.RFC3339))
	stale.refused(t, http.StatusUnauthorized, "FRESH_AUTHENTICATION_REQUIRED")
	assert.Empty(t, e.rejected, "a stale sign-in reaches no decision")
	e.api.keyed(e.admin, http.MethodPost, path, map[string]any{}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.admin, http.MethodPost, path, map[string]any{"rationale": "x"}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	got := e.api.keyed(e.admin, http.MethodPost, path, map[string]any{"rationale": "Not our trade.", "reason_category": "scope"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "rejected", got["state"], "the answer is the Tender after the sealing module took the rejection")
	assert.Equal(t, []string{"Not our trade.", "scope"}, e.rejected)
}

func TestStageRoutes(t *testing.T) {
	e := newLCHTTP(t)
	id, stage := e.staged(t, "Bridge works")
	base := "/api/v1/tenders/" + id + "/workflows"

	assert.Equal(t, "bid_preparation", stage["stage_type"])
	assert.Equal(t, e.workflow.String(), stage["workflow_id"])
	assert.NotNil(t, stage["workflow_instance_id"], "the engine took the start inline")
	assert.Equal(t, e.admin.UserID.String(), stage["started_by_subject_id"])

	list := e.api.do(e.admin, http.MethodGet, base, nil).ok(t, http.StatusOK)
	require.Len(t, list.Items(t), 1)
	assert.Equal(t, stage["id"], list.Items(t)[0]["id"])
	assert.Len(t, e.api.do(e.admin, http.MethodGet, base+"?live=true&limit=1", nil).ok(t, http.StatusOK).Items(t), 1)
	e.api.do(e.admin, http.MethodGet, base+"?live=maybe", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.admin, http.MethodGet, base+"?cursor=@@", nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")
	e.api.do(e.admin, http.MethodGet, "/api/v1/tenders/"+uuid.NewString()+"/workflows", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	got := e.api.do(e.admin, http.MethodGet, base+"/"+stage["id"].(string), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, stage["id"], got["id"])
	e.api.do(e.admin, http.MethodGet, base+"/"+uuid.NewString(), nil).refused(t, http.StatusNotFound, "STAGE_NOT_FOUND")
	e.api.do(e.admin, http.MethodGet, base+"/not-a-uuid", nil).refused(t, http.StatusNotFound, "STAGE_NOT_FOUND")

	e.api.keyed(e.admin, http.MethodPost, base, map[string]any{"workflow_id": e.workflow}).refused(t, http.StatusConflict, "STAGE_ALREADY_LIVE")
	e.api.keyed(e.admin, http.MethodPost, base, map[string]any{}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.admin, http.MethodPost, base, map[string]any{"workflow_id": e.workflow}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")

	// A Stage the engine cannot start yet is accepted as pending and left to the retry job.
	late := e.accepted(t, "Tunnel")
	e.classified(t, late)
	down := error(&portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"})
	e.engine.every = &down
	pending := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+late+"/workflows", map[string]any{"workflow_id": e.workflow}).
		ok(t, http.StatusAccepted).JSON(t)
	assert.Equal(t, "pending", pending["engine_start"])
	assert.Nil(t, pending["stage"].(map[string]any)["workflow_instance_id"])

	cancel := base + "/" + stage["id"].(string) + "/cancel"
	e.api.keyed(e.admin, http.MethodPost, cancel, map[string]any{}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.admin, http.MethodPost, cancel, map[string]any{"reason": "wrong workflow"}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	cancelled := e.api.keyed(e.admin, http.MethodPost, cancel, map[string]any{"reason": "wrong workflow"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "cancelled", cancelled["state"])
	assert.NotNil(t, cancelled["ended_at"])
}

func TestStepRoutes(t *testing.T) {
	e := newLCHTTP(t)
	id, stage := e.staged(t, "Bridge works")
	instance := uuid.MustParse(stage["workflow_instance_id"].(string))
	step := portlc.Step{ID: uuid.New(), InstanceID: instance, NodeKey: "Ops/Check", Status: "READY", RecordVersion: 4, Holders: []uuid.UUID{e.admin.UserID}}
	e.engine.steps = []portlc.Step{step}
	base := "/api/v1/tenders/" + id + "/workflows/" + stage["id"].(string) + "/steps"

	list := e.api.do(e.admin, http.MethodGet, base, nil).ok(t, http.StatusOK)
	require.Len(t, list.Items(t), 1)
	assert.Equal(t, step.ID.String(), list.Items(t)[0]["step_id"])
	assert.Equal(t, "Ops/Check", list.Items(t)[0]["node_key"])
	assert.Equal(t, []any{e.admin.UserID.String()}, list.Items(t)[0]["assignee_user_ids"])
	e.api.do(e.admin, http.MethodGet, "/api/v1/tenders/"+id+"/workflows/"+uuid.NewString()+"/steps", nil).refused(t, http.StatusNotFound, "STAGE_NOT_FOUND")

	other := e.person(identity.RoleTenderAdmin)
	complete := base + "/" + step.ID.String() + "/completion"
	e.api.keyed(other, http.MethodPost, complete, map[string]any{"outcome": "done", "record_version": 4}).refused(t, http.StatusForbidden, "NOT_STEP_HOLDER")
	e.api.keyed(e.admin, http.MethodPost, complete, map[string]any{"outcome": "maybe", "record_version": 4}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.keyed(e.admin, http.MethodPost, complete, map[string]any{"outcome": "done"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.admin, http.MethodPost, complete, map[string]any{"outcome": "done", "record_version": 4}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	e.api.keyed(e.admin, http.MethodPost, base+"/not-a-uuid/completion", map[string]any{"outcome": "done", "record_version": 4}).refused(t, http.StatusNotFound, "STEP_NOT_FOUND")

	override := base + "/" + step.ID.String() + "/assignee-override"
	next := uuid.New()
	e.api.keyed(e.admin, http.MethodPost, override, map[string]any{"record_version": 4}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.keyed(e.admin, http.MethodPost, override, map[string]any{"new_user_id": next}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	handed := e.api.keyed(e.admin, http.MethodPost, override, map[string]any{"new_user_id": next, "reason": "on leave", "record_version": 4}).
		ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, step.ID.String(), handed["step_id"])
	assert.Equal(t, e.admin.UserID.String(), handed["previous_user_id"])
	assert.Equal(t, next.String(), handed["new_user_id"])
	e.api.keyed(e.admin, http.MethodPost, override, map[string]any{"new_user_id": next, "record_version": 4}).ok(t, http.StatusOK)

	// The step now belongs to the new holder; the original holder cannot complete it.
	e.api.keyed(e.admin, http.MethodPost, complete, map[string]any{"outcome": "done", "record_version": 4}).refused(t, http.StatusForbidden, "NOT_STEP_HOLDER")
	holder := e.person(identity.RoleTenderAdmin)
	holder.UserID = next
	key := uuid.NewString()
	done := e.api.do(holder, http.MethodPost, complete, map[string]any{"outcome": "done", "result": map[string]any{"note": "checked"}, "record_version": 4},
		"Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, done["completed"])
	assert.Equal(t, "COMPLETED", done["step"].(map[string]any)["status"])
	assert.Equal(t, step.ID.String(), done["step"].(map[string]any)["step_id"])
	replay := e.api.do(holder, http.MethodPost, complete, map[string]any{"outcome": "done", "result": map[string]any{"note": "checked"}, "record_version": 4},
		"Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, replay["completed"], "a repeated key answers the completed step")
}

func TestStageBindingRoutes(t *testing.T) {
	e := newLCHTTP(t)
	bind := func(workflow any) string { return "/api/v1/stage-bindings/" + workflow.(string) }
	published := e.catalog.published.String()

	assert.Empty(t, e.api.do(e.admin, http.MethodGet, "/api/v1/stage-bindings", nil).ok(t, http.StatusOK).Items(t))
	e.api.do(e.person(), http.MethodGet, "/api/v1/stage-bindings", nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

	put := e.api.do(e.admin, http.MethodPut, bind(published), map[string]any{"stage_type": "bid_preparation"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, published, put["workflow_id"])
	assert.Equal(t, "bid_preparation", put["stage_type"])
	assert.Equal(t, false, put["per_package"])
	list := e.api.do(e.admin, http.MethodGet, "/api/v1/stage-bindings", nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, list, 1)
	assert.Equal(t, published, list[0]["workflow_id"])

	e.api.do(e.admin, http.MethodPut, bind(published), map[string]any{"per_package": true}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.admin, http.MethodPut, bind(published), map[string]any{"stage_type": "nonsense"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.admin, http.MethodPut, bind(published), map[string]any{"stage_type": "bid_preparation", "per_package": true}).
		refused(t, http.StatusUnprocessableEntity, "WORKFLOW_BINDING_INVALID")
	e.api.do(e.admin, http.MethodPut, bind(e.catalog.draft.String()), map[string]any{"stage_type": "bid_preparation"}).
		refused(t, http.StatusConflict, "WORKFLOW_NOT_PUBLISHED")
	e.api.do(e.admin, http.MethodPut, bind(uuid.NewString()), map[string]any{"stage_type": "bid_preparation"}).refused(t, http.StatusNotFound, "WORKFLOW_NOT_FOUND")
	e.api.do(e.admin, http.MethodPut, bind("not-a-uuid"), map[string]any{"stage_type": "bid_preparation"}).refused(t, http.StatusNotFound, "WORKFLOW_NOT_FOUND")
	e.api.do(e.admin, http.MethodPut, bind(published), `x`, "Content-Type", "text/plain").refused(t, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE")
	e.api.do(e.admin, http.MethodPut, bind(published), map[string]any{"stage_type": "bid_preparation", "extra": 1}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.person(identity.RoleTenderAdmin), http.MethodPut, bind(published), map[string]any{"stage_type": "bid_preparation"}).
		refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

	e.api.do(e.person(identity.RoleTenderAdmin), http.MethodDelete, bind(published), nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	assert.Equal(t, http.StatusNoContent, e.api.do(e.admin, http.MethodDelete, bind(published), nil).Status)
	assert.Empty(t, e.api.do(e.admin, http.MethodGet, "/api/v1/stage-bindings", nil).ok(t, http.StatusOK).Items(t))
	assert.Equal(t, http.StatusNoContent, e.api.do(e.admin, http.MethodDelete, bind(published), nil).Status, "removing a binding that is gone is a success")
	assert.Equal(t, http.StatusNoContent, e.api.do(e.admin, http.MethodDelete, bind("not-a-uuid"), nil).Status, "a malformed workflow id has no binding to remove")
	e.api.do(e.person(identity.RoleTenderAdmin), http.MethodDelete, bind("not-a-uuid"), nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
}

func TestTerminalFailureRoutes(t *testing.T) {
	e := newLCHTTP(t)
	id, stage := e.staged(t, "Bridge works")
	tender, stageID := uuid.MustParse(id), uuid.MustParse(stage["id"].(string))
	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET engine_next_attempt_at = 'infinity', engine_attempts = 24 WHERE id = $1`, stageID)
	require.NoError(t, err)
	stageFailure := insertFailure(t, e.tx, e.store, e.admin.TenantID, &tender, &stageID, "stage_start")
	archiveFailure := insertFailure(t, e.tx, e.store, e.admin.TenantID, &tender, nil, "archive_expansion")

	open := e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures?tender_id="+id+"&operation=stage_start", nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, open, 1)
	assert.Equal(t, stageFailure.String(), open[0]["id"])
	assert.Equal(t, "stage_start", open[0]["operation"])
	assert.Equal(t, "UNAVAILABLE", open[0]["error_code"])
	assert.EqualValues(t, 24, open[0]["attempts"])
	assert.NotContains(t, open[0], "inputs", "the list leaves the inputs to the read of one failure")
	assert.Nil(t, open[0]["resolved_at"])
	page := e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	require.NotEmpty(t, page.Next(t))
	next := e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures?limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, next.Items(t), 1)
	assert.NotEqual(t, page.Items(t)[0]["id"], next.Items(t)[0]["id"])
	for _, q := range []string{"state=pending", "tender_id=x", "operation=" + strings.Repeat("o", 65), "limit=0"} {
		e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures?"+q, nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	}
	e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures?cursor=@@", nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")

	got := e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures/"+stageFailure.String(), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, stageFailure.String(), got["id"])
	assert.Equal(t, id, got["tender_id"])
	assert.JSONEq(t, `{"stage_type":"bid_preparation"}`, mustJSON(t, got["inputs"]))
	e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures/"+uuid.NewString(), nil).refused(t, http.StatusNotFound, "TERMINAL_FAILURE_NOT_FOUND")
	e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures/not-a-uuid", nil).refused(t, http.StatusNotFound, "TERMINAL_FAILURE_NOT_FOUND")

	replay := "/api/v1/terminal-failures/" + stageFailure.String() + "/replay"
	e.api.do(e.admin, http.MethodPost, replay, map[string]any{}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	e.api.keyed(e.admin, http.MethodPost, replay, map[string]any{"note": ""}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	replayed := e.api.keyed(e.admin, http.MethodPost, replay, map[string]any{"note": "binding fixed"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, lifecycle.ResolutionReplayed, replayed["resolution"])
	assert.NotNil(t, replayed["resolved_at"])
	assert.Equal(t, e.admin.UserID.String(), replayed["resolved_by_subject_id"])
	e.api.keyed(e.admin, http.MethodPost, replay, map[string]any{}).refused(t, http.StatusConflict, "TERMINAL_FAILURE_RESOLVED")
	e.api.keyed(e.admin, http.MethodPost, "/api/v1/terminal-failures/"+archiveFailure.String()+"/replay", map[string]any{}).
		refused(t, http.StatusUnprocessableEntity, "REPLAY_NOT_SUPPORTED")

	dismissed := e.api.keyed(e.admin, http.MethodPost, "/api/v1/terminal-failures/"+archiveFailure.String()+"/dismiss", map[string]any{}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, lifecycle.ResolutionDismissed, dismissed["resolution"])
	e.api.keyed(e.admin, http.MethodPost, "/api/v1/terminal-failures/not-a-uuid/dismiss", map[string]any{}).refused(t, http.StatusNotFound, "TERMINAL_FAILURE_NOT_FOUND")
	assert.Empty(t, e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures", nil).ok(t, http.StatusOK).Items(t), "open is the default view")
	assert.Len(t, e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures?state=all", nil).ok(t, http.StatusOK).Items(t), 2)
}

func TestDepartmentSharingRoutes(t *testing.T) {
	e := newLCHTTP(t)
	id := e.accepted(t, "Bridge works")
	shared := "/api/v1/tenders/" + id + "/shared-departments/"

	listed := e.api.do(e.admin, http.MethodGet, "/api/v1/tenders/"+id+"/departments", nil).ok(t, http.StatusOK).JSON(t)
	assert.Empty(t, listed["items"])
	version := listed["version"]

	got := e.api.do(e.admin, http.MethodPut, shared+e.roads.String(), nil).ok(t, http.StatusOK).JSON(t)
	items := got["items"].([]any)
	require.Len(t, items, 1)
	assert.Equal(t, e.roads.String(), items[0].(map[string]any)["department_id"])
	assert.Equal(t, "Roads", items[0].(map[string]any)["name"])
	assert.Equal(t, "shared", items[0].(map[string]any)["relation"])
	assert.Greater(t, got["version"], version, "a share announces the working departments again")
	e.api.do(e.admin, http.MethodPut, shared+uuid.NewString(), nil).refused(t, http.StatusUnprocessableEntity, "DEPARTMENT_NOT_ACTIVE")
	e.api.do(e.admin, http.MethodPut, shared+"not-a-uuid", nil).refused(t, http.StatusUnprocessableEntity, "DEPARTMENT_NOT_ACTIVE")
	e.api.do(e.admin, http.MethodGet, "/api/v1/tenders/not-a-uuid/departments", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	gone := e.api.do(e.admin, http.MethodDelete, shared+e.roads.String(), nil).ok(t, http.StatusOK).JSON(t)
	assert.Empty(t, gone["items"])
	e.api.do(e.admin, http.MethodDelete, shared+"not-a-uuid", nil).refused(t, http.StatusUnprocessableEntity, "DEPARTMENT_NOT_ACTIVE")
}

func TestRestrictionAndAccessGrantRoutes(t *testing.T) {
	e := newLCHTTP(t)
	id, stage := e.staged(t, "Bridge works")
	kept, left := uuid.New(), uuid.New()
	e.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: uuid.MustParse(stage["workflow_instance_id"].(string)), NodeKey: "prep",
		Status: "READY", Holders: []uuid.UUID{kept, left}}}
	e.api.do(e.admin, http.MethodPut, "/api/v1/tenders/"+id+"/shared-departments/"+e.roads.String(), nil).ok(t, http.StatusOK)
	restriction := "/api/v1/tenders/" + id + "/restriction"
	grants := "/api/v1/tenders/" + id + "/access-grants"

	state := e.api.do(e.admin, http.MethodGet, restriction, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, false, state["restricted"])
	assert.Len(t, state["shared_departments"], 1)
	assert.Len(t, state["open_step_holders"], 2)
	assert.Equal(t, true, state["open_step_holders_complete"])
	e.api.do(e.admin, http.MethodGet, "/api/v1/tenders/not-a-uuid/restriction", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	e.api.do(e.admin, http.MethodPut, restriction, map[string]any{}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	e.api.keyed(e.admin, http.MethodPut, restriction, map[string]any{"retained_grants": []any{map[string]any{"user_id": kept}}}).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.keyed(e.admin, http.MethodPut, restriction, map[string]any{"retained_grants": []any{map[string]any{"user_id": kept, "access_level": "edit", "reason": ""}}}).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.keyed(e.admin, http.MethodPut, restriction, map[string]any{"retained_grants": make([]any, 101)}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	key := uuid.NewString()
	body := map[string]any{"retained_grants": []any{map[string]any{"user_id": kept, "access_level": "edit", "reason": "prices the works"}}}
	restricted := e.api.do(e.admin, http.MethodPut, restriction, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, restricted["tender"].(map[string]any)["restricted"])
	require.Len(t, restricted["grants"], 1)
	assert.Equal(t, "granted", restricted["grants"].([]any)[0].(map[string]any)["status"])
	assert.Equal(t, []any{left.String()}, restricted["holders_without_grant"])
	replay := e.api.do(e.admin, http.MethodPut, restriction, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, restricted["grants"], replay["grants"], "a replay reads the outcomes back")

	state = e.api.do(e.admin, http.MethodGet, restriction, nil).ok(t, http.StatusOK).JSON(t)
	has := map[any]any{}
	for _, h := range state["open_step_holders"].([]any) {
		has[h.(map[string]any)["user_id"]] = h.(map[string]any)["has_grant"]
	}
	assert.Equal(t, map[any]any{kept.String(): true, left.String(): false}, has)

	// The grants of a restricted Tender are listed, added and revoked one person at a time.
	list := e.api.do(e.admin, http.MethodGet, grants, nil).ok(t, http.StatusOK)
	require.Len(t, list.Items(t), 1)
	assert.Equal(t, kept.String(), list.Items(t)[0]["user_id"])
	assert.Equal(t, "edit", list.Items(t)[0]["access_level"])
	assert.Equal(t, "prices the works", list.Items(t)[0]["reason"])
	assert.Empty(t, list.Next(t))
	e.api.do(e.admin, http.MethodGet, grants+"?cursor=@@", nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")
	e.api.do(e.admin, http.MethodGet, grants+"?limit=0", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.admin, http.MethodGet, "/api/v1/tenders/not-a-uuid/access-grants", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	e.api.keyed(e.admin, http.MethodPost, grants, map[string]any{}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.keyed(e.admin, http.MethodPost, grants, map[string]any{"user_id": left, "access_level": "owner"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.keyed(e.admin, http.MethodPost, grants, map[string]any{"user_id": left, "access_level": "view", "reason": ""}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.admin, http.MethodPost, grants, map[string]any{"user_id": left, "access_level": "view"}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	expires := harnessClock.Add(30 * 24 * time.Hour).Format(time.RFC3339)
	granted := e.api.keyed(e.admin, http.MethodPost, grants, map[string]any{"user_id": left, "access_level": "view", "reason": "reads the offer", "expires_at": expires})
	granted.ok(t, http.StatusCreated)
	assert.Equal(t, left.String(), granted.JSON(t)["user_id"])
	assert.Equal(t, "view", granted.JSON(t)["access_level"])
	assert.Equal(t, e.admin.UserID.String(), granted.JSON(t)["granted_by"])
	assert.NotNil(t, granted.JSON(t)["expires_at"])
	e.api.keyed(e.admin, http.MethodPost, grants, map[string]any{"user_id": left, "access_level": "view"}).ok(t, http.StatusCreated)
	e.api.keyed(e.admin, http.MethodPost, grants, map[string]any{"user_id": left, "access_level": "approve"}).refused(t, http.StatusConflict, "GRANT_DUPLICATE")

	e.api.do(e.admin, http.MethodDelete, grants+"/"+left.String(), nil).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	e.api.keyed(e.admin, http.MethodDelete, grants+"/not-a-uuid", nil).refused(t, http.StatusNotFound, "GRANT_NOT_FOUND")
	e.api.keyed(e.admin, http.MethodDelete, "/api/v1/tenders/not-a-uuid/access-grants/"+left.String(), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.Equal(t, http.StatusNoContent, e.api.keyed(e.admin, http.MethodDelete, grants+"/"+left.String(), nil).Status)
	e.api.keyed(e.admin, http.MethodDelete, grants+"/"+left.String(), nil).refused(t, http.StatusNotFound, "GRANT_NOT_FOUND")
}

func TestDashboardBatchRoute(t *testing.T) {
	e := newLCHTTP(t)
	id, stage := e.staged(t, "Bridge works")
	other := e.create(t, "Tunnel inspection")
	step := portlc.Step{ID: uuid.New(), InstanceID: uuid.MustParse(stage["workflow_instance_id"].(string)), NodeKey: "Ops/Check", Status: "READY",
		Holders: []uuid.UUID{e.admin.UserID}}
	e.engine.steps = []portlc.Step{step}

	got := e.api.do(e.admin, http.MethodGet, "/api/v1/tenders:batch?ids="+id+","+other+","+id+",not-a-uuid,"+uuid.NewString(), nil).ok(t, http.StatusOK).JSON(t)
	assert.NotEmpty(t, got["as_of"])
	items := map[string]map[string]any{}
	for _, it := range got["items"].([]any) {
		items[it.(map[string]any)["tender_id"].(string)] = it.(map[string]any)
	}
	require.Len(t, items, 2, "a duplicate, a malformed id and an unknown Tender add nothing")
	assert.Equal(t, "Bridge works", items[id]["title"])
	assert.Equal(t, "assessing", items[id]["state"])
	assert.Len(t, items[id]["live_stages"], 1)
	open := items[id]["my_open_steps"].([]any)
	require.Len(t, open, 1)
	assert.Equal(t, step.ID.String(), open[0].(map[string]any)["step_id"])
	assert.Equal(t, true, items[id]["my_open_steps_complete"])
	assert.Equal(t, "received", items[other]["state"])
	assert.Empty(t, items[other]["my_open_steps"])

	e.api.do(e.admin, http.MethodGet, "/api/v1/tenders:batch", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	many := make([]string, 51)
	for i := range many {
		many[i] = uuid.NewString()
	}
	e.api.do(e.admin, http.MethodGet, "/api/v1/tenders:batch?ids="+strings.Join(many, ","), nil).refused(t, http.StatusBadRequest, "BATCH_TOO_LARGE")
}

func TestInternalLifecycleRoutes(t *testing.T) {
	e := newLCHTTP(t)
	id := e.accepted(t, "Bridge works")
	system := func(principal string) http.Header {
		h := userHeaders(e.admin)
		h.Set("x-user-id", identity.SystemUser)
		h.Set("x-tenant-roles", identity.SystemUser)
		h.Set("x-forwarded-client-cert", "By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://"+principal)
		return h
	}
	base := "/api/v1/internal/tenants/" + e.admin.TenantID.String()

	exists := e.api.send(system(httpDelegation), http.MethodGet, base+"/tenders/"+id+"/exists", nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, exists["exists"])
	assert.Equal(t, true, exists["live"])
	missing := e.api.send(system(httpDelegation), http.MethodGet, base+"/tenders/"+uuid.NewString()+"/exists", nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, map[string]any{"exists": false, "live": false}, missing)
	malformed := e.api.send(system(httpDelegation), http.MethodGet, base+"/tenders/not-a-uuid/exists", nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, map[string]any{"exists": false, "live": false}, malformed)
	e.api.send(system(httpOperator), http.MethodGet, base+"/tenders/"+id+"/exists", nil).refused(t, http.StatusForbidden, "CALLER_NOT_ADMITTED")
	e.api.send(userHeaders(e.admin), http.MethodGet, base+"/tenders/"+id+"/exists", nil).refused(t, http.StatusUnauthorized, "IDENTITY_MISSING")
	other := system(httpDelegation)
	other.Set("x-tenant-id", uuid.NewString())
	e.api.send(other, http.MethodGet, base+"/tenders/"+id+"/exists", nil).refused(t, http.StatusForbidden, "TENANT_PATH_MISMATCH")

	republish := base + "/restrictions:republish"
	e.api.send(system(httpOperator), http.MethodPost, republish, nil).ok(t, http.StatusAccepted)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, id)
	require.NoError(t, err)
	counted := e.api.send(system(httpOperator), http.MethodPost, republish, nil).ok(t, http.StatusAccepted).JSON(t)
	assert.EqualValues(t, 1, counted["tender_count"], "the restricted Tender is announced again")
	e.api.send(system(httpDelegation), http.MethodPost, republish, nil).refused(t, http.StatusForbidden, "CALLER_NOT_ADMITTED")
}

func TestLifecycleRoutesAnswerAnUnknownTender(t *testing.T) {
	e := newLCHTTP(t)
	ghost := "/api/v1/tenders/" + uuid.NewString()
	stage, step := uuid.NewString(), uuid.NewString()
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPatch, ghost, map[string]any{"record_version": 1, "title": "x"}},
		{http.MethodPut, ghost + "/bid-cost", map[string]any{"record_version": 1}},
		{http.MethodPut, ghost + "/classification", map[string]any{"regime": "public"}},
		{http.MethodPost, ghost + "/acceptance", map[string]any{}},
		{http.MethodPost, ghost + "/hold", map[string]any{"reason": "x"}},
		{http.MethodPost, ghost + "/resume", map[string]any{"reason": "x"}},
		{http.MethodPost, ghost + "/counterparty-withdrawal", map[string]any{"party": "Client", "reason": "x"}},
		{http.MethodPost, ghost + "/lapse", map[string]any{}},
		{http.MethodPost, ghost + "/contract-execution", map[string]any{"executed_on": "2026-12-01"}},
		{http.MethodPost, ghost + "/workflows", map[string]any{"workflow_id": e.workflow}},
		{http.MethodPost, ghost + "/workflows/" + stage + "/cancel", map[string]any{"reason": "x"}},
		{http.MethodGet, ghost + "/workflows/" + stage, nil},
		{http.MethodGet, ghost + "/workflows/" + stage + "/steps", nil},
		{http.MethodPost, ghost + "/workflows/" + stage + "/steps/" + step + "/completion", map[string]any{"outcome": "done", "record_version": 1}},
		{http.MethodPost, ghost + "/workflows/" + stage + "/steps/" + step + "/assignee-override", map[string]any{"new_user_id": uuid.New(), "record_version": 1}},
		{http.MethodGet, ghost + "/restriction", nil},
		{http.MethodPut, ghost + "/restriction", map[string]any{}},
		{http.MethodGet, ghost + "/access-grants", nil},
		{http.MethodPost, ghost + "/access-grants", map[string]any{"user_id": uuid.New(), "access_level": "view"}},
		{http.MethodDelete, ghost + "/access-grants/" + uuid.NewString(), nil},
		{http.MethodGet, ghost + "/departments", nil},
		{http.MethodPut, ghost + "/shared-departments/" + e.roads.String(), nil},
		{http.MethodDelete, ghost + "/shared-departments/" + e.roads.String(), nil},
	} {
		t.Run(c.method+" "+strings.TrimPrefix(c.path, ghost), func(t *testing.T) {
			e.api.keyed(e.admin, c.method, c.path, c.body).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
		})
	}
	e.api.keyed(e.admin, http.MethodPost, ghost+"/rejection", map[string]any{"rationale": "Not our trade."}).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

func TestLifecycleRoutesAnswerServiceRefusals(t *testing.T) {
	e := newLCHTTP(t)
	id, stage := e.staged(t, "Bridge works")

	e.api.do(e.admin, http.MethodPut, "/api/v1/tenders/"+id+"/bid-cost", map[string]any{"record_version": 1}).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	assert.Empty(t, e.api.do(e.admin, http.MethodGet, "/api/v1/tenders?bd_owner_user_id="+uuid.NewString(), nil).ok(t, http.StatusOK).Items(t))
	assert.Empty(t, e.api.do(e.admin, http.MethodGet, "/api/v1/tenders/"+id+"/access-grants", nil).ok(t, http.StatusOK).Items(t), "an unrestricted Tender holds no grants")

	// A Stage that has ended cannot be cancelled again.
	cancel := "/api/v1/tenders/" + id + "/workflows/" + stage["id"].(string) + "/cancel"
	e.api.keyed(e.admin, http.MethodPost, cancel, map[string]any{"reason": "wrong workflow"}).ok(t, http.StatusOK)
	e.api.keyed(e.admin, http.MethodPost, cancel, map[string]any{"reason": "again"}).refused(t, http.StatusConflict, "STAGE_ENDED")
	e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/workflows/"+uuid.NewString()+"/cancel", map[string]any{"reason": "gone"}).
		refused(t, http.StatusNotFound, "STAGE_NOT_FOUND")

	e.rejectErr = errcode.New(errcode.TenderStateConflict, "")
	e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/rejection", map[string]any{"rationale": "Not our trade."}).refused(t, http.StatusConflict, "TENDER_STATE_CONFLICT")
}

func TestRestrictedTenderGrantRoutesPageAndReportRefusals(t *testing.T) {
	e := newLCHTTP(t)
	id := e.accepted(t, "Bridge works")
	grants := "/api/v1/tenders/" + id + "/access-grants"
	refused, kept := uuid.New(), uuid.New()
	e.acl.refuse[refused] = errcode.New(errcode.GrantNotFound, "")

	restricted := e.api.keyed(e.admin, http.MethodPut, "/api/v1/tenders/"+id+"/restriction", map[string]any{"retained_grants": []any{
		map[string]any{"user_id": kept, "access_level": "view"}, map[string]any{"user_id": refused, "access_level": "edit"}}}).ok(t, http.StatusOK).JSON(t)
	status := map[any]map[string]any{}
	for _, g := range restricted["grants"].([]any) {
		status[g.(map[string]any)["user_id"]] = g.(map[string]any)
	}
	assert.Equal(t, "granted", status[kept.String()]["status"])
	assert.Equal(t, "failed", status[refused.String()]["status"], "one grant the ACL refuses does not undo the others")
	assert.Equal(t, "GRANT_NOT_FOUND", status[refused.String()]["error_code"])

	e.acl.more = true
	page := e.api.do(e.admin, http.MethodGet, grants+"?limit=1", nil).ok(t, http.StatusOK)
	next := page.Next(t)
	require.NotEmpty(t, next, "a page the ACL says has more names the next offset")
	raw, err := base64.RawURLEncoding.DecodeString(next)
	require.NoError(t, err)
	assert.Equal(t, "1", string(raw))
}

func TestStepCompletionOfATaskOthersStillHold(t *testing.T) {
	e := newLCHTTP(t)
	id, stage := e.staged(t, "Bridge works")
	step := portlc.Step{ID: uuid.New(), InstanceID: uuid.MustParse(stage["workflow_instance_id"].(string)), NodeKey: "Ops/Check", Status: "READY",
		RecordVersion: 4, Holders: []uuid.UUID{e.admin.UserID, uuid.New()}}
	e.engine.steps = []portlc.Step{step}
	e.actions.keepOpen = true
	base := "/api/v1/tenders/" + id + "/workflows/" + stage["id"].(string) + "/steps/" + step.ID.String()

	got := e.api.keyed(e.admin, http.MethodPost, base+"/completion", map[string]any{"outcome": "done", "record_version": 4}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, false, got["completed"], "the engine still has the task open")
	assert.Len(t, got["step"].(map[string]any)["assignee_user_ids"], 2, "both holders still hold it")

	e.engine.overrideErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "OVERRIDE_NO_OP"}
	e.api.keyed(e.admin, http.MethodPost, base+"/assignee-override", map[string]any{"new_user_id": e.admin.UserID, "record_version": 4}).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
}

func TestTerminalFailureReadShowsThePeerMessage(t *testing.T) {
	e := newLCHTTP(t)
	id := e.accepted(t, "Bridge works")
	tender := uuid.MustParse(id)
	failure := insertFailure(t, e.tx, e.store, e.admin.TenantID, &tender, nil, "archive_expansion")
	sealed, err := openCrypto{}.Encrypt(context.Background(), e.admin.TenantID, "terminal_failure", failure, []byte("the peer said no"))
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE terminal_failure SET protected = $2 WHERE id = $1`, failure, sealed)
	require.NoError(t, err)

	got := e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures/"+failure.String(), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "the peer said no", got["peer_message"])
	listed := e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures?tender_id="+id, nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, listed, 1)
	assert.NotContains(t, listed[0], "peer_message", "the list never carries the peer's message")
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}
