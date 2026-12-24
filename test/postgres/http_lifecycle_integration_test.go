//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"slices"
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
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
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
	httpRouter     = "cluster.local/ns/notification/sa/notification-router"
	httpDispatcher = "cluster.local/ns/notification/sa/notification-dispatcher"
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
func (noteAddenda) PrepareRequiredDocuments(context.Context, uuid.UUID, *string) (profile.RequiredDocumentsInput, error) {
	return profile.RequiredDocumentsInput{}, nil
}
func (noteAddenda) CheckRequiredDocuments(context.Context, identity.Identity, uuid.UUID, profile.RequiredDocumentsInput) error {
	return nil
}

// httpACL is the Tender ACL fake with three switches: a grant list that has a next page, users whose grant it refuses,
// and users whose grant check finds the service unavailable.
type httpACL struct {
	*fakeACL
	more        bool
	refuse      map[uuid.UUID]error
	unavailable map[uuid.UUID]bool
	// departmentsErr is what the department catalogue answers, and batches the size of each batch grant check.
	departmentsErr error
	batches        []int
	// noGrantOn are Tenders the batch check finds no grant on, whatever the user holds elsewhere.
	noGrantOn map[uuid.UUID]bool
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

// lifecycleHashCache is a memCache that also keeps hashes, which the dashboard caches its items in.
type lifecycleHashCache struct {
	*memCache
	hashes map[string]map[string][]byte
}

func (c *lifecycleHashCache) HashGet(_ context.Context, key string, fields []string) map[string][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string][]byte{}
	for _, f := range fields {
		if v, ok := c.hashes[key][f]; ok {
			out[f] = v
		}
	}
	return out
}

func (c *lifecycleHashCache) HashSet(_ context.Context, key string, values map[string][]byte, _ time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hashes[key] == nil {
		c.hashes[key] = map[string][]byte{}
	}
	maps.Copy(c.hashes[key], values)
}

// stepActions is the engine's task actions with a switch that leaves a completed task open, as an engine does while
// other holders of the same task have not finished.
type stepActions struct {
	*fakeEngine
	keepOpen bool
	// finished are the holders whose assignment the engine completed while it left the task open.
	finished map[uuid.UUID]bool
}

func (a *stepActions) Task(ctx context.Context, caller identity.Identity, taskID uuid.UUID) (portlc.Task, error) {
	task, err := a.fakeEngine.Task(ctx, caller, taskID)
	if err == nil && a.finished[caller.UserID] {
		for i := range task.Assignments {
			if task.Assignments[i].UserID == caller.UserID {
				task.Assignments[i].CompletedAt = new(time.Now())
			}
		}
	}
	return task, err
}

func (a *stepActions) CompleteTask(ctx context.Context, caller identity.Identity, task portlc.Task, result map[string]any, key string) error {
	if a.keepOpen {
		if a.finished == nil {
			a.finished = map[uuid.UUID]bool{}
		}
		a.finished[caller.UserID] = true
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
	bd        uuid.UUID
	cache     *memCache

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
	acl := &httpACL{fakeACL: &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{}}, refuse: map[uuid.UUID]error{}, unavailable: map[uuid.UUID]bool{}}
	engine := &fakeEngine{starts: map[uuid.UUID]error{}, started: map[uuid.UUID]uuid.UUID{}}
	ok := error(nil)
	engine.every = &ok

	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	bd := uuid.New()
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).DoAndReturn(func(context.Context, uuid.UUID) (access.SystemDepartments, error) {
		return access.SystemDepartments{TenderBD: bd}, acl.departmentsErr
	}).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	level := func(u uuid.UUID) access.Grant {
		if g, found := acl.grants[u]; found {
			return access.Grant{Level: g.Level, ExpiresAt: g.ExpiresAt}
		}
		return access.Grant{}
	}
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _, user uuid.UUID, _ bool) (access.Grant, error) {
			if acl.unavailable[user] {
				return access.Grant{}, errcode.New(errcode.TenderACLUnavailable, "")
			}
			return level(user), nil
		}).AnyTimes()
	grants.EXPECT().BatchCheck(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
			acl.batches = append(acl.batches, len(pairs))
			out := make([]access.Grant, len(pairs))
			for i, p := range pairs {
				if acl.unavailable[p.UserID] {
					return nil, errcode.New(errcode.TenderACLUnavailable, "")
				}
				if !acl.noGrantOn[p.TenderID] {
					out[i] = level(p.UserID)
				}
			}
			return out, nil
		}).AnyTimes()
	standing := svclc.NewAccess(sysDepts, grants, store).WithSteps(engine)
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
	tenders.WithEngine(retry).WithDeliverables(stages).WithClassification(profiles, noteAddenda{}, noteAddenda{}).WithCitations(pgdoc.NewStore(pool))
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
		bd: bd, cache: cache,
	}
	routes := lifecyclehttp.Routes(lifecyclehttp.Services{
		Tenders:     tenders,
		Assignment:  svclc.NewAssignment(tenders, store, catalog, profiles, ents, stages, retry, 10*time.Second),
		Bindings:    svclc.NewBindings(tx, store, catalog, log),
		Failures:    svclc.NewFailures(standing, store, writes, log, openCrypto{}),
		Sharing:     sharing,
		Grants:      grantSvc,
		Restriction: svclc.NewRestriction(tenders, grantSvc, sharing, standing, keys),
		Internal:    svclc.NewInternal(tx, store, outbox, grants),
		Dashboard:   svclc.NewDashboard(standing, store, engine, &lifecycleHashCache{memCache: cache, hashes: map[string]map[string][]byte{}}),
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
		Callers: lifecyclehttp.Callers{
			Delegation: httpDelegation, Operator: httpOperator, NotificationRouter: httpRouter, NotificationDispatcher: httpDispatcher,
		},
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
		map[string]any{"record_version": edited["record_version"], "hours": "120.5", "currency": "AED",
			"categories": map[string]any{"staff_time": "7000.00", "consultants": "2000.00"}}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "120.50", cost["bid_cost_hours"])
	assert.Equal(t, "9000.00", cost["bid_cost_amount"], "the amount is the sum of the categories")
	assert.Equal(t, "AED", cost["bid_cost_currency"])
	assert.Equal(t, map[string]any{"staff_time": "7000.00", "consultants": "2000.00"}, cost["categories"])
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

// lifecycleResumeHeld files and accepts a Tender and holds it, so a resume is due.
func lifecycleResumeHeld(t *testing.T, e *lcHTTP) string {
	t.Helper()
	id := e.accepted(t, "Substation")
	e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/hold", map[string]any{"reason": "client asked"}).ok(t, http.StatusOK)
	return id
}

func lifecycleResumeState(t *testing.T, id string) string {
	t.Helper()
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM tender WHERE id = $1`, id).Scan(&state))
	return state
}

func TestResumeRoute_RestrictedTenderWithoutAnEditGrant_IsRefused(t *testing.T) {
	cases := []struct {
		name   string
		level  access.Level
		status int
		code   string
	}{
		{name: "no grant", level: access.LevelNone, status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "a view grant only", level: access.LevelView, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newLCHTTP(t)
			id := lifecycleResumeHeld(t, e)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, id)
			require.NoError(t, err)
			if c.level != access.LevelNone {
				e.acl.grants[e.admin.UserID] = lifecycle.AccessGrant{UserID: e.admin.UserID, Level: c.level}
			}

			e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/resume", map[string]any{"reason": "client is back"}).refused(t, c.status, c.code)
			assert.Equal(t, "on_hold", lifecycleResumeState(t, id))
		})
	}
}

func TestResumeRoute_UnknownTenderOrAnotherTenantsTender_Returns404(t *testing.T) {
	owner, other := newLCHTTP(t), newLCHTTP(t)
	held := lifecycleResumeHeld(t, owner)
	cases := []struct {
		name string
		env  *lcHTTP
		id   string
	}{
		{name: "an id no Tender has", env: owner, id: uuid.NewString()},
		{name: "a Tender of another tenant", env: other, id: held},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.env.api.keyed(c.env.admin, http.MethodPost, "/api/v1/tenders/"+c.id+"/resume", map[string]any{"reason": "client is back"}).
				refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			assert.Equal(t, "on_hold", lifecycleResumeState(t, held))
		})
	}
}

func TestResumeRoute_Idempotency(t *testing.T) {
	resume := func(e *lcHTTP, id, reason, key string) *apiResponse {
		return e.api.do(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/resume", map[string]any{"reason": reason}, "Idempotency-Key", key)
	}
	cases := []struct {
		name string
		run  func(t *testing.T, e *lcHTTP)
	}{
		{name: "a repeat after success moves, records and publishes nothing again", run: func(t *testing.T, e *lcHTTP) {
			id := lifecycleResumeHeld(t, e)
			key := uuid.NewString()
			first := resume(e, id, "client is back", key).ok(t, http.StatusOK).JSON(t)
			writes := tenderWrites(t, uuid.MustParse(id))
			before := writes()

			replay := resume(e, id, "client is back", key).ok(t, http.StatusOK).JSON(t)
			assert.Equal(t, first, replay)
			assert.Equal(t, before, writes(), "no second entry or event")
		}},
		{name: "a repeat after the Tender was held again answers the current detail", run: func(t *testing.T, e *lcHTTP) {
			id := lifecycleResumeHeld(t, e)
			key := uuid.NewString()
			resume(e, id, "client is back", key).ok(t, http.StatusOK)
			e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/hold", map[string]any{"reason": "again"}).ok(t, http.StatusOK)

			replay := resume(e, id, "client is back", key).ok(t, http.StatusOK).JSON(t)
			assert.Equal(t, "on_hold", replay["tender"].(map[string]any)["state"])
			assert.Equal(t, "on_hold", lifecycleResumeState(t, id))
		}},
		{name: "a used key with another reason or on another Tender is refused", run: func(t *testing.T, e *lcHTTP) {
			id, second := lifecycleResumeHeld(t, e), lifecycleResumeHeld(t, e)
			key := uuid.NewString()
			resume(e, id, "client is back", key).ok(t, http.StatusOK)

			resume(e, id, "another reason", key).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
			resume(e, second, "client is back", key).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
			assert.Equal(t, "on_hold", lifecycleResumeState(t, second))
		}},
		{name: "a refused resume keeps no key, so a retry after the hold succeeds", run: func(t *testing.T, e *lcHTTP) {
			id := e.accepted(t, "Substation")
			key := uuid.NewString()
			resume(e, id, "client is back", key).refused(t, http.StatusConflict, "TENDER_STATE_CONFLICT")
			e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/hold", map[string]any{"reason": "client asked"}).ok(t, http.StatusOK)

			retry := resume(e, id, "client is back", key).ok(t, http.StatusOK).JSON(t)
			assert.Equal(t, "assessing", retry["tender"].(map[string]any)["state"])
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.run(t, newLCHTTP(t)) })
	}
}

func TestResumeRoute_TwoSimultaneousResumes_OneSucceedsAndTheOtherConflicts(t *testing.T) {
	e := newLCHTTP(t)
	id := lifecycleResumeHeld(t, e)
	start := make(chan struct{})
	answers := make([]*apiResponse, 2)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Go(func() {
			<-start
			answers[i] = e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/resume", map[string]any{"reason": "client is back"})
		})
	}
	close(start)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the resumes did not finish")
	}

	statuses := []int{answers[0].Status, answers[1].Status}
	require.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, statuses, "bodies: %s %s", answers[0].Body, answers[1].Body)
	for _, a := range answers {
		if a.Status == http.StatusConflict {
			assert.Equal(t, "TENDER_STATE_CONFLICT", a.Code())
		}
	}
	assert.Equal(t, "assessing", lifecycleResumeState(t, id))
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

	other := newLCHTTP(t)
	assert.Empty(t, other.api.do(other.admin, http.MethodGet, "/api/v1/stage-bindings", nil).ok(t, http.StatusOK).Items(t),
		"another tenant sees none of the bindings")

	entries := func() int {
		return lifecycleCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'StageBindingChanged'`, e.admin.TenantID)
	}
	assert.Equal(t, 1, entries(), "a refused binding records nothing")
	again := e.api.do(e.admin, http.MethodPut, bind(published), map[string]any{"stage_type": "bid_preparation"}).ok(t, http.StatusOK).JSON(t)
	assert.EqualValues(t, 2, again["record_version"], "a binding put again is written again")
	for i, stageType := range []string{"vendor_bid_evaluation", "subcontractor_procurement"} {
		moved := e.api.do(e.admin, http.MethodPut, bind(published), map[string]any{"stage_type": stageType, "per_package": true}).
			ok(t, http.StatusOK).JSON(t)
		assert.Equal(t, published, moved["workflow_id"])
		assert.Equal(t, stageType, moved["stage_type"])
		assert.Equal(t, true, moved["per_package"])
		assert.EqualValues(t, 3+i, moved["record_version"])
	}
	assert.Equal(t, 4, entries())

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

func TestTerminalFailureRoutes_AnswerByTheGrantOnARestrictedTender(t *testing.T) {
	e, other := newLCHTTP(t), newLCHTTP(t)
	id := e.accepted(t, "Depot")
	tender := uuid.MustParse(id)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	hidden := insertFailure(t, e.tx, e.store, e.admin.TenantID, &tender, nil, "archive_expansion")
	plain := insertFailure(t, e.tx, e.store, e.admin.TenantID, nil, nil, "archive_expansion")
	none, viewer, down := e.person(identity.RoleTenderAdmin), e.person(identity.RoleTenderAdmin), e.person(identity.RoleTenderAdmin)
	e.acl.grants[viewer.UserID] = lifecycle.AccessGrant{UserID: viewer.UserID, Level: access.LevelView}
	e.acl.unavailable[down.UserID] = true
	path := "/api/v1/terminal-failures/" + hidden.String()
	routes := func(caller identity.Identity, status int, code string) {
		e.api.do(caller, http.MethodGet, path, nil).refused(t, status, code)
		for _, verb := range []string{"/replay", "/dismiss"} {
			e.api.keyed(caller, http.MethodPost, path+verb, map[string]any{}).refused(t, status, code)
		}
	}
	listed := func(caller identity.Identity, query string) []any {
		var ids []any
		for _, item := range e.api.do(caller, http.MethodGet, "/api/v1/terminal-failures"+query, nil).ok(t, http.StatusOK).Items(t) {
			ids = append(ids, item["id"])
		}
		return ids
	}

	routes(none, http.StatusNotFound, "TERMINAL_FAILURE_NOT_FOUND")
	routes(other.admin, http.StatusNotFound, "TERMINAL_FAILURE_NOT_FOUND")
	routes(down, http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE")
	routes(e.person(identity.RoleTenantAdmin), http.StatusForbidden, "ROLE_INSUFFICIENT")
	assert.Equal(t, []any{plain.String()}, listed(none, ""), "a failure of no Tender is never hidden")
	assert.Empty(t, listed(other.admin, "?state=all"))
	e.api.do(down, http.MethodGet, "/api/v1/terminal-failures", nil).refused(t, http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE")
	for _, q := range []string{"limit=101", "limit=abc"} {
		r := e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures?"+q, nil)
		r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
		assert.Contains(t, string(r.Body), `"field":"limit"`)
	}
	e.api.do(e.admin, http.MethodGet, "/api/v1/terminal-failures?limit=0&cursor=e30", nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")

	assert.ElementsMatch(t, []any{hidden.String(), plain.String()}, listed(viewer, "?limit=100"))
	assert.Equal(t, []any{hidden.String()}, listed(viewer, "?tender_id="+id))
	e.api.do(viewer, http.MethodGet, path, nil).ok(t, http.StatusOK)
	e.api.keyed(viewer, http.MethodPost, path+"/replay", map[string]any{}).refused(t, http.StatusUnprocessableEntity, "REPLAY_NOT_SUPPORTED")
	e.api.keyed(viewer, http.MethodPost, path+"/dismiss", map[string]any{}).ok(t, http.StatusOK)
	e.api.keyed(viewer, http.MethodPost, path+"/dismiss", map[string]any{}).refused(t, http.StatusConflict, "TERMINAL_FAILURE_RESOLVED")

	for _, item := range e.api.do(viewer, http.MethodGet, "/api/v1/terminal-failures?state=all", nil).ok(t, http.StatusOK).Items(t) {
		if item["id"] == hidden.String() {
			assert.Equal(t, lifecycle.ResolutionDismissed, item["resolution"])
		} else {
			assert.Contains(t, item, "resolution")
			assert.Nil(t, item["resolution"], "an open record has no resolution")
		}
	}
}

func TestTenderCreateRoute_ValuesAtTheirBounds(t *testing.T) {
	e := newLCHTTP(t)
	long := func(n int) string { return strings.Repeat("é", n) }
	created := func(extra map[string]any) *apiResponse {
		body := map[string]any{"title": "Bridge works"}
		maps.Copy(body, extra)
		return e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders", body)
	}
	for name, c := range map[string]struct {
		body  map[string]any
		field string
	}{
		"a title of 301 characters":            {map[string]any{"title": long(301)}, "title"},
		"a control character in the title":     {map[string]any{"title": "a\u0000b"}, "title"},
		"a control character in the reference": {map[string]any{"client_reference": "a\u0007b"}, "client_reference"},
		"a control character in the sector":    {map[string]any{"sector": "a\u0007b"}, "sector"},
		"a control character in the region":    {map[string]any{"region": "a\u0007b"}, "region"},
		"a sector of 65 characters":            {map[string]any{"sector": long(65)}, "sector"},
		"a region of 65 characters":            {map[string]any{"region": long(65)}, "region"},
		"an empty client reference":            {map[string]any{"client_reference": ""}, "client_reference"},
		"a client reference of 201 characters": {map[string]any{"client_reference": long(201)}, "client_reference"},
		"a day that does not exist":            {map[string]any{"expected_issue_date": "2027-02-30"}, "expected_issue_date"},
		"a date with slashes":                  {map[string]any{"expected_issue_date": "01/02/2027"}, "expected_issue_date"},
		"a timestamp for a date":               {map[string]any{"expected_issue_date": "2027-02-01T00:00:00Z"}, "expected_issue_date"},
		"a currency without a value":           {map[string]any{"estimated_value_currency": "AED"}, "estimated_value"},
		"a probability below 0":                {map[string]any{"win_probability_pct": -1}, "win_probability_pct"},
		"a probability above 100":              {map[string]any{"win_probability_pct": 101}, "win_probability_pct"},
	} {
		r := created(c.body)
		r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
		assert.Contains(t, string(r.Body), `"field":"`+c.field+`"`, name)
	}
	for _, key := range []string{strings.Repeat("k", 256), "a\u0001b"} {
		e.api.do(e.admin, http.MethodPost, "/api/v1/tenders", map[string]any{"title": "T"}, "Idempotency-Key", key).
			refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	}
	assert.Zero(t, lifecycleCount(t, `SELECT count(*) FROM tender WHERE tenant_id = $1`, e.admin.TenantID), "a refused request files nothing")

	for _, body := range []map[string]any{
		{"title": "  " + long(300) + "  ", "client_reference": long(200), "win_probability_pct": 100},
		{"client_reference": "r", "win_probability_pct": 0, "expected_issue_date": "2000-01-01"},
		{"client_reference": nil, "expected_issue_date": nil, "win_probability_pct": nil},
	} {
		created(body).ok(t, http.StatusCreated)
	}
	e.api.do(e.admin, http.MethodPost, "/api/v1/tenders", map[string]any{"title": "T"}, "Idempotency-Key", strings.Repeat("k", 255)).
		ok(t, http.StatusCreated)
	created(map[string]any{"sector": long(64), "region": long(64)}).ok(t, http.StatusCreated)

	client := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch)
		VALUES ($1, $2, 'Ministry of Works', 'owner', 1, 1)`, client, e.admin.TenantID)
	require.NoError(t, err)
	body, key := map[string]any{"title": "Depot", "client_id": client}, uuid.NewString()
	first := e.api.do(e.admin, http.MethodPost, "/api/v1/tenders", body, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	_, err = admin(t).Exec(context.Background(), `UPDATE client_copy SET archived_at = now() WHERE id = $1`, client)
	require.NoError(t, err)
	replay := e.api.do(e.admin, http.MethodPost, "/api/v1/tenders", body, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, first["id"], replay["id"], "a completed key replays before the client is checked")
	e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders", body).refused(t, http.StatusUnprocessableEntity, "CLIENT_ARCHIVED")
}

func TestTenderListRoute_OrderFiltersAndPageBounds(t *testing.T) {
	e := newLCHTTP(t)
	client, owner := uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch)
		VALUES ($1, $2, 'Client', 'owner', 1, 0)`, client, e.admin.TenantID)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at, client_id, bd_owner_user_id)
		SELECT gen_random_uuid(), $1, 'Seed ' || n, '2026-01-01T00:00:00Z',
			CASE WHEN n <= 3 THEN $2::uuid END, CASE WHEN n <= 2 THEN $3::uuid END
		FROM generate_series(1, 51) n`, e.admin.TenantID, client, owner)
	require.NoError(t, err)
	list := func(query string) []map[string]any {
		return e.api.do(e.admin, http.MethodGet, "/api/v1/tenders"+query, nil).ok(t, http.StatusOK).Items(t)
	}
	ids := func(items []map[string]any) []string {
		var out []string
		for _, i := range items {
			out = append(out, i["id"].(string))
		}
		return out
	}

	all := ids(list("?limit=100"))
	require.Len(t, all, 51)
	assert.True(t, slices.IsSortedFunc(all, func(a, b string) int { return strings.Compare(b, a) }), "equal received_at is broken by id, descending")
	for _, q := range []string{"", "?limit=", "?cursor="} {
		assert.Equal(t, all[:50], ids(list(q)), "the default page of %q", q)
	}
	assert.Len(t, list("?limit=1"), 1)
	assert.Len(t, list("?client_id="+client.String()), 3)
	assert.Len(t, list("?client_id="+client.String()+"&bd_owner_user_id="+owner.String()), 2)
	assert.Len(t, list("?state=received&state=assessing&client_id="+client.String()), 3)
	assert.Empty(t, list("?state=assessing&client_id="+client.String()))
	list("?q=" + url.QueryEscape(strings.Repeat("é", 2)))
	list("?q=" + url.QueryEscape(strings.Repeat("é", 100)))

	cursor := func(raw string) string { return "?cursor=" + base64.RawURLEncoding.EncodeToString([]byte(raw)) }
	for query, code := range map[string]string{
		"?limit=0": "VALIDATION_FAILED", "?limit=101": "VALIDATION_FAILED", "?q=a": "VALIDATION_FAILED",
		"?q=" + url.QueryEscape(strings.Repeat("é", 101)): "VALIDATION_FAILED",
		cursor("abc"): "INVALID_CURSOR", cursor("{}"): "INVALID_CURSOR",
		cursor(`{"r":"2026-01-01T00:00:00Z","i":"` + uuid.Nil.String() + `"}`): "INVALID_CURSOR",
		cursor(`{"r":"0001-01-01T00:00:00Z","i":"` + uuid.NewString() + `"}`):  "INVALID_CURSOR",
	} {
		e.api.do(e.admin, http.MethodGet, "/api/v1/tenders"+query, nil).refused(t, http.StatusBadRequest, code)
	}
}

func TestLifecycleRoutes_RefuseMalformedValues(t *testing.T) {
	e := newLCHTTP(t)
	id := e.create(t, "Bridge works")
	tender := "/api/v1/tenders/" + id
	cursor := func(raw string) string { return "?cursor=" + base64.RawURLEncoding.EncodeToString([]byte(raw)) }

	for _, query := range []string{cursor("abc"), cursor(`{"r":"2026-01-01T00:00:00Z","i":"` + uuid.Nil.String() + `"}`), cursor("{}")} {
		e.api.do(e.admin, http.MethodGet, tender+"/workflows"+query, nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")
	}
	for _, query := range []string{"?cursor=!!!", cursor("abc"), cursor("-1"), cursor("99999999999999999999")} {
		e.api.do(e.admin, http.MethodGet, tender+"/access-grants"+query, nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")
	}
	for _, query := range []string{"?limit=0", "?limit=101", "?limit=-1", "?limit=abc"} {
		r := e.api.do(e.admin, http.MethodGet, tender+"/access-grants"+query, nil)
		r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
		assert.Contains(t, string(r.Body), `"field":"limit"`, query)
	}
	for field, body := range map[string]string{
		"user_id":    `{"user_id":"abc","access_level":"view"}`,
		"expires_at": `{"user_id":"` + uuid.NewString() + `","access_level":"view","expires_at":"tomorrow"}`,
	} {
		r := e.api.keyed(e.admin, http.MethodPost, tender+"/access-grants", json.RawMessage(body))
		r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
		assert.Contains(t, string(r.Body), `"field":"`+field+`"`)
	}
	override := tender + "/workflows/" + uuid.NewString() + "/steps/" + uuid.NewString() + "/assignee-override"
	r := e.api.keyed(e.admin, http.MethodPost, override, map[string]any{"new_user_id": "not-a-uuid", "record_version": 1})
	r.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Contains(t, string(r.Body), `"field":"new_user_id"`)

	accept := func(tender, body string) *apiResponse {
		return e.api.do(e.admin, http.MethodPost, "/api/v1/tenders/"+tender+"/acceptance", body, "Idempotency-Key", uuid.NewString())
	}
	for _, body := range []string{"", "x", `{} {}`, `{"note":1}`} {
		accept(id, body).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	}
	assert.Equal(t, "received", lifecycleTenderState(t, uuid.MustParse(id)))
	for _, body := range []string{`null`, `{"note":null}`} {
		accepted := e.create(t, "Accepted")
		accept(accepted, body).ok(t, http.StatusOK)
		assert.NotContains(t, lifecycleEntries(t, accepted, "TenderMoved")[0], "text_sha256", body)
	}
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

func TestDashboardBatchRoute_ShowsByStepOrStandingAndRechecksAfterASecurityChange(t *testing.T) {
	e, other := newLCHTTP(t), newLCHTTP(t)
	id, stage := e.staged(t, "Bridge works")
	noStep := e.create(t, "Tunnel inspection")
	foreign := other.create(t, "Elsewhere")
	holder := e.person()
	due := time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC)
	e.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: uuid.MustParse(stage["workflow_instance_id"].(string)), NodeKey: "Ops/Check",
		Status: "READY", DueAt: &due, Holders: []uuid.UUID{holder.UserID}}}
	items := func(t *testing.T, caller identity.Identity, ids ...string) []map[string]any {
		t.Helper()
		return e.api.do(caller, http.MethodGet, "/api/v1/tenders:batch?ids="+strings.Join(ids, ","), nil).ok(t, http.StatusOK).Items(t)
	}

	got := items(t, holder, id, noStep, foreign)
	require.Len(t, got, 1, "a Tender of another tenant and one with no standing and no step are left out")
	assert.Equal(t, id, got[0]["tender_id"])
	open := got[0]["my_open_steps"].([]any)[0].(map[string]any)
	assert.Equal(t, "2027-03-01T09:00:00Z", open["due_at"])
	assert.Equal(t, "Ops/Check", open["node_key"])
	assert.Equal(t, stage["id"], open["stage_id"])
	require.Len(t, items(t, e.admin, id, foreign), 1)

	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, id)
	require.NoError(t, err)
	assert.Len(t, items(t, holder, id), 1, "a fresh cached item is served")
	e.cache.Set(context.Background(), "tnd:dashx:"+e.admin.TenantID.String()+":"+id, []byte("9999999999999"), time.Minute)
	assert.Empty(t, items(t, holder, id), "an item older than the security epoch is rebuilt, and the holder has no grant now")

	stranger := e.person(identity.RoleTenderAdmin)
	e.acl.unavailable[stranger.UserID] = true
	e.api.do(stranger, http.MethodGet, "/api/v1/tenders:batch?ids="+id, nil).refused(t, http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE")
	assert.Len(t, items(t, stranger, noStep), 1, "a page with no restricted Tender asks for no grant")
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
	dismissed := e.api.keyed(e.admin, http.MethodPost, "/api/v1/terminal-failures/"+failure.String()+"/dismiss", map[string]any{}).
		ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "the peer said no", dismissed["peer_message"], "the answer of a dismiss carries it")
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

// lifecycleWonTender files a Tender from body, accepts it and moves it to won, the state contract execution needs.
func lifecycleWonTender(t *testing.T, e *lcHTTP, body map[string]any) uuid.UUID {
	t.Helper()
	id := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders", body).ok(t, http.StatusCreated).JSON(t)["id"].(string)
	e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/acceptance", map[string]any{}).ok(t, http.StatusOK)
	for _, s := range []string{"active", "submitted", "won"} {
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, id, s)
		require.NoError(t, err)
	}
	return uuid.MustParse(id)
}

func lifecycleContractPath(tender uuid.UUID) string {
	return "/api/v1/tenders/" + tender.String() + "/contract-execution"
}

func lifecycleTenderState(t *testing.T, tender uuid.UUID) string {
	t.Helper()
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM tender WHERE id = $1`, tender).Scan(&state))
	return state
}

type lifecycleStageRow struct {
	State, Wanted string
	Ended         bool
}

func lifecycleReadStage(t *testing.T, stage uuid.UUID) lifecycleStageRow {
	t.Helper()
	var r lifecycleStageRow
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT state::text, engine_wanted::text, ended_at IS NOT NULL FROM stage WHERE id = $1`, stage).Scan(&r.State, &r.Wanted, &r.Ended))
	return r
}

// lifecycleStageMoves is the cause of each StageMoved entry of the Tender's chain, by Stage and target state.
func lifecycleStageMoves(t *testing.T, tender uuid.UUID) map[string]string {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT payload->>'stage_id', payload->>'to_state', payload->>'cause' FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'StageMoved'`, tender)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var stage, to, cause string
		require.NoError(t, rows.Scan(&stage, &to, &cause))
		out[stage+" "+to] = cause
	}
	require.NoError(t, rows.Err())
	return out
}

func lifecycleKeyRows(t *testing.T, tenant uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1`, tenant).Scan(&n))
	return n
}

func lifecycleContractedEntries(t *testing.T, tender uuid.UUID) (entries, events int) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'TenderMoved' AND payload->>'to_state' = 'contracted'),
		(SELECT count(*) FROM outbox_events WHERE ordering_key = $1::text AND event_type = 'TenderContracted')`, tender).Scan(&entries, &events))
	return entries, events
}

func TestContractExecutionRoute_WonTender_RecordsContractAndLeavesEngineCallsPending(t *testing.T) {
	e := newLCHTTP(t)
	client := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch)
		VALUES ($1, $2, 'Ministry of Works', 'owner', 1, 1)`, client, e.admin.TenantID)
	require.NoError(t, err)
	tender := lifecycleWonTender(t, e, map[string]any{"title": "Plant", "client_id": client})
	postBid := insertStage(t, e.admin.TenantID, tender, "post_bid_award", true)
	strategy := insertStage(t, e.admin.TenantID, tender, "tender_strategy", true)

	key := uuid.NewString()
	got := e.api.do(e.admin, http.MethodPost, lifecycleContractPath(tender), map[string]any{"executed_on": "2026-12-01"}, "Idempotency-Key", key).
		ok(t, http.StatusOK).JSON(t)

	body := got["tender"].(map[string]any)
	assert.Equal(t, "contracted", body["state"])
	assert.Equal(t, "2026-12-01", body["contract_executed_on"])
	assert.NotNil(t, body["terminal_at"])
	assert.Equal(t, client.String(), body["client_id"])
	assert.Equal(t, "Ministry of Works", body["client_name"])
	live, _ := body["live_stages"].([]any)
	require.Len(t, live, 1, "only the post-bid Stage is still live")
	assert.Equal(t, postBid.String(), live[0].(map[string]any)["stage_id"])
	assert.Equal(t, "contracted", live[0].(map[string]any)["state"])
	assert.EqualValues(t, 1, got["engine_calls_pending"], "the cancelled Stage's instance is not settled inline (§7.1.13 step 7)")
	assert.Equal(t, lifecycleStageRow{State: "cancelled", Wanted: "cancelled", Ended: true}, lifecycleReadStage(t, strategy))

	var cause, from string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload->>'cause', payload->>'from_state' FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'TenderMoved' AND payload->>'to_state' = 'contracted'`, tender).Scan(&cause, &from))
	assert.Equal(t, "contract_executed", cause)
	assert.Equal(t, "won", from)
	var executedOn, versionType string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload::jsonb->'data'->>'executed_on', jsonb_typeof(payload::jsonb->'data'->'document_version_id')
		FROM outbox_events WHERE ordering_key = $1::text AND event_type = 'TenderContracted'`, tender).Scan(&executedOn, &versionType))
	assert.Equal(t, "2026-12-01", executedOn)
	assert.Equal(t, "null", versionType, "no document version was named")
	var status int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT response_status FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`,
		e.admin.TenantID, key).Scan(&status))
	assert.Equal(t, http.StatusOK, status, "the key is completed with the answer")
}

func TestContractExecutionRoute_DocumentVersionAndNote_RecordedOnEntryAndEvent(t *testing.T) {
	e := newLCHTTP(t)
	tender := lifecycleWonTender(t, e, map[string]any{"title": "Plant"})
	doc := insertClientDocument(t, e.admin.TenantID, tender, "unknown")
	setScan(t, doc, "clean")

	e.api.keyed(e.admin, http.MethodPost, lifecycleContractPath(tender),
		map[string]any{"executed_on": "2026-12-01", "document_version_id": doc, "note": "Signed copy filed."}).ok(t, http.StatusOK)

	var version, hash string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload->>'document_version_id', payload->>'text_sha256' FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'TenderMoved' AND payload->>'to_state' = 'contracted'`, tender).Scan(&version, &hash))
	assert.Equal(t, doc.String(), version)
	assert.Len(t, hash, 64, "the entry binds the note by its digest")
	var texts int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_entry_text WHERE chain_key = $1`, tender).Scan(&texts))
	assert.Equal(t, 1, texts, "the note is stored encrypted beside the entry")
	var eventVersion string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload::jsonb->'data'->>'document_version_id' FROM outbox_events
		WHERE ordering_key = $1::text AND event_type = 'TenderContracted'`, tender).Scan(&eventVersion))
	assert.Equal(t, doc.String(), eventVersion)
}

func TestContractExecutionRoute_LiveStages_EndedByStageTypeAndState(t *testing.T) {
	for _, from := range []string{"in_progress", "awarded", "contracted"} {
		t.Run(from, func(t *testing.T) {
			e := newLCHTTP(t)
			tender := lifecycleWonTender(t, e, map[string]any{"title": "Plant"})
			postBid := insertStage(t, e.admin.TenantID, tender, "post_bid_award", true)
			if from != "in_progress" {
				_, err := admin(t).Exec(context.Background(), `UPDATE stage SET state = $2::stage_state WHERE id = $1`, postBid, from)
				require.NoError(t, err)
			}
			preparation := insertStage(t, e.admin.TenantID, tender, "bid_preparation", true)
			strategy := insertStage(t, e.admin.TenantID, tender, "tender_strategy", false)

			e.api.keyed(e.admin, http.MethodPost, lifecycleContractPath(tender), map[string]any{"executed_on": "2026-12-01"}).ok(t, http.StatusOK)

			moves := lifecycleStageMoves(t, tender)
			for _, other := range []uuid.UUID{preparation, strategy} {
				assert.Equal(t, lifecycleStageRow{State: "cancelled", Wanted: "cancelled", Ended: true}, lifecycleReadStage(t, other),
					"a Stage of another type is cancelled (§7.1.13 step 2) and its instance is told to cancel")
				assert.Equal(t, "tender_closed", moves[other.String()+" cancelled"])
			}
			post := lifecycleReadStage(t, postBid)
			assert.Equal(t, "contracted", post.State)
			assert.False(t, post.Ended, "the post-bid Stage keeps running (§7.1.12 step 5)")
			assert.Equal(t, "running", post.Wanted)
			if from == "contracted" {
				assert.NotContains(t, moves, postBid.String()+" contracted", "a post-bid Stage already Contracted is left untouched")
				assert.Len(t, moves, 2)
				return
			}
			assert.Equal(t, "contract_executed", moves[postBid.String()+" contracted"], "§7.1.12 step 7")
			assert.Len(t, moves, 3)
		})
	}
}

func TestContractExecutionRoute_TenderNotWon_RefusedWithStateConflict(t *testing.T) {
	for _, tc := range []struct {
		name   string
		states []string
	}{
		{"on hold", []string{"active", "submitted", "won", "on_hold"}},
		{"lost", []string{"active", "submitted", "lost"}},
		{"withdrawn", []string{"withdrawn"}},
		{"lapsed", []string{"lapsed"}},
		{"already contracted", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLCHTTP(t)
			var tender uuid.UUID
			if tc.states == nil {
				tender = lifecycleWonTender(t, e, map[string]any{"title": "Plant"})
				e.api.keyed(e.admin, http.MethodPost, lifecycleContractPath(tender), map[string]any{"executed_on": "2026-12-01"}).ok(t, http.StatusOK)
			} else {
				tender = uuid.MustParse(e.accepted(t, "Plant"))
				for _, s := range tc.states {
					_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, tender, s)
					require.NoError(t, err)
				}
			}
			before := lifecycleTenderState(t, tender)
			writes := tenderWrites(t, tender)
			written := writes()

			e.api.keyed(e.admin, http.MethodPost, lifecycleContractPath(tender), map[string]any{"executed_on": "2026-12-02"}).
				refused(t, http.StatusConflict, "TENDER_STATE_CONFLICT")

			assert.Equal(t, before, lifecycleTenderState(t, tender))
			assert.Equal(t, written, writes(), "a refused move writes no entry or event")
		})
	}
}

func TestContractExecutionRoute_OtherTenantsTender_NotFoundAndNothingWritten(t *testing.T) {
	e, other := newLCHTTP(t), newLCHTTP(t)
	foreign := lifecycleWonTender(t, other, map[string]any{"title": "Plant"})
	writes := tenderWrites(t, foreign)
	written := writes()

	for name, id := range map[string]uuid.UUID{"another tenant's Tender": foreign, "no Tender": uuid.New()} {
		t.Run(name, func(t *testing.T) {
			e.api.keyed(e.admin, http.MethodPost, lifecycleContractPath(id), map[string]any{"executed_on": "2026-12-01"}).
				refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
		})
	}
	assert.Equal(t, "won", lifecycleTenderState(t, foreign))
	assert.Equal(t, written, writes())
	assert.Zero(t, lifecycleKeyRows(t, e.admin.TenantID), "the refusal leaves no key row")
}

func TestContractExecutionRoute_RestrictedTender_GrantBelowEditRefused(t *testing.T) {
	e := newLCHTTP(t)
	tender := lifecycleWonTender(t, e, map[string]any{"title": "Plant"})
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	body := map[string]any{"executed_on": "2026-12-01"}
	keys := lifecycleKeyRows(t, e.admin.TenantID)

	e.api.keyed(e.admin, http.MethodPost, lifecycleContractPath(tender), body).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	e.acl.grants[e.admin.UserID] = lifecycle.AccessGrant{UserID: e.admin.UserID, Level: access.LevelView}
	e.api.keyed(e.admin, http.MethodPost, lifecycleContractPath(tender), body).refused(t, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT")

	assert.Equal(t, "won", lifecycleTenderState(t, tender))
	assert.Equal(t, keys, lifecycleKeyRows(t, e.admin.TenantID), "a refusal leaves no key row")
}

func TestContractExecutionRoute_SameKeyReplayed_AnswersCurrentTenderWithoutSecondMove(t *testing.T) {
	e := newLCHTTP(t)
	tender := lifecycleWonTender(t, e, map[string]any{"title": "Plant"})
	body := map[string]any{"executed_on": "2026-12-01"}
	key := uuid.NewString()

	first := e.api.do(e.admin, http.MethodPost, lifecycleContractPath(tender), body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	writes := tenderWrites(t, tender)
	written := writes()
	replay := e.api.do(e.admin, http.MethodPost, lifecycleContractPath(tender), body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, first["tender"], replay["tender"], "the same Tender detail comes back")
	assert.Equal(t, written, writes(), "no second entry or event")
	entries, events := lifecycleContractedEntries(t, tender)
	assert.Equal(t, 1, entries)
	assert.Equal(t, 1, events)
	assert.Equal(t, "contracted", replay["tender"].(map[string]any)["state"], "a replay after the move answers 200, not a state conflict (§10.3 rule 8)")
	e.api.keyed(e.admin, http.MethodPost, lifecycleContractPath(tender), body).refused(t, http.StatusConflict, "TENDER_STATE_CONFLICT")
}

func TestContractExecutionRoute_TwoCallsOnOneTender_OneContractsOtherConflicts(t *testing.T) {
	e := newLCHTTP(t)
	tender := lifecycleWonTender(t, e, map[string]any{"title": "Plant"})
	ctx := context.Background()

	holder, watcher := admin(t), admin(t)
	var holderPID int
	require.NoError(t, holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID))
	hold, err := holder.Begin(ctx)
	require.NoError(t, err)
	_, err = hold.Exec(ctx, `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE`, tender)
	require.NoError(t, err)

	results := make(chan *apiResponse, 2)
	var wg sync.WaitGroup
	defer func() {
		_ = hold.Rollback(ctx)
		wg.Wait()
	}()
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- e.api.keyed(e.admin, http.MethodPost, lifecycleContractPath(tender), `{"executed_on":"2026-12-01"}`)
		}()
	}
	require.Eventually(t, func() bool {
		var waiting int
		err := watcher.QueryRow(ctx, `WITH RECURSIVE w(pid) AS (
				SELECT pid FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid))
				UNION
				SELECT a.pid FROM pg_stat_activity a JOIN w ON w.pid = ANY(pg_blocking_pids(a.pid)))
			SELECT count(*) FROM w`, holderPID).Scan(&waiting)
		return err == nil && waiting >= 2
	}, 30*time.Second, 5*time.Millisecond, "both calls wait on the Tender row")
	require.NoError(t, hold.Rollback(ctx))

	var statuses []int
	var conflict *apiResponse
	for range 2 {
		select {
		case r := <-results:
			statuses = append(statuses, r.Status)
			if r.Status == http.StatusConflict {
				conflict = r
			}
		case <-time.After(30 * time.Second):
			t.Fatal("a contract execution did not finish")
		}
	}
	assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, statuses)
	require.NotNil(t, conflict)
	assert.Equal(t, "TENDER_STATE_CONFLICT", conflict.Code())
	entries, events := lifecycleContractedEntries(t, tender)
	assert.Equal(t, 1, entries, "only the winner writes the entry")
	assert.Equal(t, 1, events)
}

// lifecycleFaultAPI is the Tender routes over the real stores with every port wrapped by f.
func lifecycleFaultAPI(t *testing.T, f *faults) (*httpAPI, *svclc.Tenders) {
	t.Helper()
	svc := tenderServiceWith(t, f)
	return newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Tenders: svc})), svc
}

// lifecycleContractFailure is the problem a contract execution answers with when a call inside it fails: 500 with the
// generic internal problem and no detail of the failure (§7.1.0 step 8).
func lifecycleContractFailure(t *testing.T, r *apiResponse) {
	t.Helper()
	require.Equal(t, http.StatusInternalServerError, r.Status, "body: %s", r.Body)
	problem := r.JSON(t)
	assert.Equal(t, "INTERNAL_ERROR", r.Code())
	assert.NotContains(t, string(r.Body), errInjected.Error())
	assert.Empty(t, problem["detail"])
}

// lifecycleClosedHook records the closed-state calls it receives and answers err.
type lifecycleClosedHook struct {
	err    error
	states []lifecycle.State
	inTx   []bool
}

func (h *lifecycleClosedHook) OnTenderClosed(ctx context.Context, t lifecycle.Tender) error {
	_, inTx := postgres.TxFrom(ctx)
	h.states = append(h.states, t.State)
	h.inTx = append(h.inTx, inTx)
	return h.err
}

func TestContractExecution_ClosedHooks_RunInClosingTransactionAndAFailureRollsItBack(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"a hook that succeeds", nil}, {"a hook that fails", assert.AnError}} {
		t.Run(tc.name, func(t *testing.T) {
			hook := &lifecycleClosedHook{err: tc.err}
			svc := tenderService(t).WithDecisions(hook)
			id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
			tender := movedTender(t, svc, id, "assessing", "active", "submitted", "won")
			stage := insertStage(t, id.TenantID, tender, "tender_strategy", true)
			keys := lifecycleKeyRows(t, id.TenantID)
			writes := tenderWrites(t, tender)
			written := writes()

			res, _, err := svc.RecordContractExecution(asTenant(id.TenantID), id, &write.Key{Value: "hook", Fingerprint: "h"}, tender,
				svclc.ContractExecution{ExecutedOn: "2026-12-01"})

			assert.Equal(t, []lifecycle.State{lifecycle.StateContracted}, hook.states, "the hook sees the closed Tender (§7.1.13 step 5)")
			assert.Equal(t, []bool{true}, hook.inTx, "it runs inside the closing transaction")
			if tc.err == nil {
				require.NoError(t, err)
				assert.Equal(t, lifecycle.StateContracted, res.State)
				return
			}
			require.ErrorIs(t, err, tc.err)
			assert.Equal(t, "won", lifecycleTenderState(t, tender), "the hook's failure fails the whole move")
			assert.Equal(t, "in_progress", lifecycleReadStage(t, stage).State)
			assert.Equal(t, written, writes())
			assert.Equal(t, keys, lifecycleKeyRows(t, id.TenantID))
		})
	}
}

func TestContractExecutionRoute_DocumentVersionLookupFails_AnswersInternalAndKeepsTenderWon(t *testing.T) {
	f := newFaults()
	f.target = "Store.IsLiveDocumentVersion#1"
	api, svc := lifecycleFaultAPI(t, f)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	tender := movedTender(t, svc, id, "assessing", "active", "submitted", "won")
	doc := insertClientDocument(t, id.TenantID, tender, "unknown")
	setScan(t, doc, "clean")
	keys := lifecycleKeyRows(t, id.TenantID)
	writes := tenderWrites(t, tender)
	written := writes()

	f.armed = true
	r := api.keyed(id, http.MethodPost, lifecycleContractPath(tender), map[string]any{"executed_on": "2026-12-01", "document_version_id": doc})

	lifecycleContractFailure(t, r)
	assert.Equal(t, 1, f.counts["Store.IsLiveDocumentVersion"], "the lookup is the call that failed")
	assert.Equal(t, "won", lifecycleTenderState(t, tender))
	assert.Equal(t, written, writes(), "no entry or event is kept")
	assert.Equal(t, keys, lifecycleKeyRows(t, id.TenantID), "the refusal under the Tender lock rolls the key back")
}

func lifecycleWithdrawalPath(tender string) string {
	return "/api/v1/tenders/" + tender + "/counterparty-withdrawal"
}

func lifecycleWithdrawalState(t *testing.T, tender string) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM tender WHERE id = $1`, tender).Scan(&s))
	return s
}

func TestWithdrawalRoute_StagedTender_AnswersDetailWithoutLiveStagesAndLeavesEngineCallsPending(t *testing.T) {
	e := newLCHTTP(t)
	tender, _ := e.staged(t, "Depot")

	got := e.api.keyed(e.admin, http.MethodPost, lifecycleWithdrawalPath(tender), map[string]any{"party": "Client", "reason": "budget cut"}).
		ok(t, http.StatusOK).JSON(t)

	detail := got["tender"].(map[string]any)
	assert.Equal(t, "withdrawn", detail["state"])
	assert.Equal(t, tender, detail["id"])
	assert.NotNil(t, detail["terminal_at"], "the move stamps the terminal state")
	assert.Equal(t, []any{}, detail["live_stages"], "every Stage was cancelled, and the list is present and empty")
	assert.EqualValues(t, 1, got["engine_calls_pending"], "the cancelled instance is left to the job, not sent inside the request (§7.1.10)")
}

func TestWithdrawalRoute_RepeatedKey_ReplaysTheFirstAnswerWithoutASecondMove(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Depot")
	body := map[string]any{"party": "Client", "reason": "budget cut"}
	key := uuid.NewString()

	first := e.api.do(e.admin, http.MethodPost, lifecycleWithdrawalPath(tender), body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	writes := tenderWrites(t, uuid.MustParse(tender))
	written := writes()
	replay := e.api.do(e.admin, http.MethodPost, lifecycleWithdrawalPath(tender), body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "withdrawn", replay["tender"].(map[string]any)["state"], "a replay after the move answers 200, not TENDER_CLOSED (§10.3 rule 8)")
	assert.Equal(t, first["tender"], replay["tender"])
	assert.Equal(t, written, writes(), "no second entry or event")
	entries, events := lifecycleWithdrawalWrites(t, uuid.MustParse(tender))
	assert.Equal(t, 1, entries)
	assert.Equal(t, 1, events)
}

func TestWithdrawalRoute_KeyUsedOnAnotherTender_Returns422(t *testing.T) {
	e := newLCHTTP(t)
	first, second := e.accepted(t, "Depot"), e.accepted(t, "Plant")
	body := map[string]any{"party": "Client", "reason": "budget cut"}
	key := uuid.NewString()

	e.api.do(e.admin, http.MethodPost, lifecycleWithdrawalPath(first), body, "Idempotency-Key", key).ok(t, http.StatusOK)
	e.api.do(e.admin, http.MethodPost, lifecycleWithdrawalPath(second), body, "Idempotency-Key", key).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")

	assert.Equal(t, "assessing", lifecycleWithdrawalState(t, second), "the second Tender is not withdrawn")
}

func TestWithdrawalRoute_OtherTenantsTender_NotFoundAndNothingWritten(t *testing.T) {
	e, other := newLCHTTP(t), newLCHTTP(t)
	foreign := other.accepted(t, "Plant")
	writes := tenderWrites(t, uuid.MustParse(foreign))
	written := writes()
	body := map[string]any{"party": "Client", "reason": "budget cut"}

	for name, id := range map[string]string{"another tenant's Tender": foreign, "no Tender": uuid.NewString()} {
		t.Run(name, func(t *testing.T) {
			e.api.keyed(e.admin, http.MethodPost, lifecycleWithdrawalPath(id), body).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
		})
	}
	assert.Equal(t, "assessing", lifecycleWithdrawalState(t, foreign))
	assert.Equal(t, written, writes())
	var keys int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1`, e.admin.TenantID).Scan(&keys))
	assert.Zero(t, keys, "the refusals leave no key row")
}

func TestWithdrawalRoute_ClosedHookFails_Answers500AndRollsBackTheWholeMove(t *testing.T) {
	var seen []string
	svc := lifecycleMoveService(t, nil, nil).WithDecisions(lifecycleWithdrawalHook{name: "decisions", seen: &seen, err: errInjected})
	api := newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Tenders: svc}))
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	tender := movedTender(t, svc, id, "assessing")
	stage := insertStage(t, id.TenantID, tender, "bid_preparation", true)
	writes := tenderWrites(t, tender)
	written := writes()
	key := uuid.NewString()

	r := api.do(id, http.MethodPost, lifecycleWithdrawalPath(tender.String()), map[string]any{"party": "Client", "reason": "budget cut"}, "Idempotency-Key", key)

	require.Equal(t, http.StatusInternalServerError, r.Status, "body: %s", r.Body)
	assert.Equal(t, "INTERNAL_ERROR", r.Code())
	assert.NotContains(t, string(r.Body), errInjected.Error(), "the problem carries no detail of the failure")
	require.Len(t, seen, 1, "the hook ran after the move and the Stage moves it then undid")
	assert.Equal(t, "assessing", lifecycleWithdrawalState(t, tender.String()))
	var stageState string
	var keys int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM stage WHERE id = $1`, stage).Scan(&stageState))
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, id.TenantID, key).Scan(&keys))
	assert.NotEqual(t, "cancelled", stageState)
	assert.Equal(t, written, writes(), "no entry and no event were kept")
	assert.Zero(t, keys, "the key row went with the transaction")
}

func TestWithdrawalRoute_ClientRowNotReadable_Answers200WithNullClientName(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Depot")
	// The foreign key does not bind the client to the Tender's tenant, so a client of another tenant is one this tenant cannot read.
	client := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch)
		VALUES ($1, $2, 'Ministry of Works', 'owner', 1, 1)`, client, uuid.New())
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET client_id = $2 WHERE id = $1`, tender, client)
	require.NoError(t, err)

	got := e.api.keyed(e.admin, http.MethodPost, lifecycleWithdrawalPath(tender), map[string]any{"party": "Client", "reason": "budget cut"}).
		ok(t, http.StatusOK).JSON(t)

	detail := got["tender"].(map[string]any)
	assert.Equal(t, "withdrawn", detail["state"])
	assert.Equal(t, client.String(), detail["client_id"])
	assert.Contains(t, detail, "client_name")
	assert.Nil(t, detail["client_name"])
}

func TestWithdrawalRoute_RestrictedTenderWithoutGrant_NotFound(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Plant")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	writes := tenderWrites(t, uuid.MustParse(tender))
	written := writes()

	e.api.keyed(e.admin, http.MethodPost, lifecycleWithdrawalPath(tender), map[string]any{"party": "Client", "reason": "budget cut"}).
		refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	assert.Equal(t, "assessing", lifecycleWithdrawalState(t, tender))
	assert.Equal(t, written, writes())
}

func TestWithdrawalRoute_RestrictedTenderWithViewGrant_Refused(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Plant")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	writes := tenderWrites(t, uuid.MustParse(tender))
	written := writes()
	body := map[string]any{"party": "Client", "reason": "budget cut"}

	e.acl.grants[e.admin.UserID] = lifecycle.AccessGrant{UserID: e.admin.UserID, Level: access.LevelView}
	e.api.keyed(e.admin, http.MethodPost, lifecycleWithdrawalPath(tender), body).refused(t, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT")
	assert.Equal(t, "assessing", lifecycleWithdrawalState(t, tender))
	assert.Equal(t, written, writes())

	e.acl.grants[e.admin.UserID] = lifecycle.AccessGrant{UserID: e.admin.UserID, Level: access.LevelEdit}
	e.api.keyed(e.admin, http.MethodPost, lifecycleWithdrawalPath(tender), body).ok(t, http.StatusOK)
	assert.Equal(t, "withdrawn", lifecycleWithdrawalState(t, tender), "edit is the level the route asks for")
}

func TestContractExecutionRoute_FailureInsideTransaction_AnswersInternalAndKeepsTenderWon(t *testing.T) {
	postCommit := map[string]string{
		"Store.Get#2": "the detail read after the commit", "Store.LiveStages": "the detail read after the commit",
		"Store.PendingEngineCalls": "the pending-call count after the commit",
	}
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		doc := uuid.New()
		api, svc := lifecycleFaultAPI(t, f)
		id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
		tender := movedTender(t, svc, id, "assessing", "active", "submitted", "won")
		insertStage(t, id.TenantID, tender, "post_bid_award", true)
		insertStage(t, id.TenantID, tender, "tender_strategy", true)
		_, err := admin(t).Exec(context.Background(), `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key,
			content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, scan_state, scan_completed_at)
			VALUES ($1, $2, $3, $4, 1, 'k', 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'clean', now())`, doc, id.TenantID, tender, uuid.New())
		require.NoError(t, err)
		return failureScenario{writes: tenderWrites(t, tender), run: func() error {
			r := api.keyed(id, http.MethodPost, lifecycleContractPath(tender),
				map[string]any{"executed_on": "2026-12-01", "document_version_id": doc, "note": "Signed."})
			if r.Status == http.StatusOK {
				return nil
			}
			lifecycleContractFailure(t, r)
			return errInjected
		}}
	}, postCommit, nil)
}

func lifecycleHoldPath(tender string) string { return "/api/v1/tenders/" + tender + "/hold" }

// lifecycleHoldWrites counts the TenderMoved entries into on_hold and the TenderHeld events of a Tender.
func lifecycleHoldWrites(t *testing.T, tender string) (entries, events int) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'TenderMoved' AND payload->>'to_state' = 'on_hold'),
		(SELECT count(*) FROM outbox_events WHERE ordering_key = $1::text AND event_type = 'TenderHeld')`, tender).Scan(&entries, &events))
	return entries, events
}

func TestHoldRoute_UnknownTenderOrAnotherTenantsTender_Returns404(t *testing.T) {
	owner, other := newLCHTTP(t), newLCHTTP(t)
	foreign := owner.accepted(t, "Substation")
	writes := tenderWrites(t, uuid.MustParse(foreign))
	written := writes()
	cases := []struct {
		name string
		env  *lcHTTP
		id   string
	}{
		{name: "an id no Tender has", env: owner, id: uuid.NewString()},
		{name: "a Tender of another tenant", env: other, id: foreign},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			keys := lifecycleKeyRows(t, c.env.admin.TenantID)
			c.env.api.keyed(c.env.admin, http.MethodPost, lifecycleHoldPath(c.id), map[string]any{"reason": "client asked"}).
				refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			assert.Equal(t, keys, lifecycleKeyRows(t, c.env.admin.TenantID), "the refusal leaves no key row")
		})
	}
	assert.Equal(t, "assessing", lifecycleResumeState(t, foreign))
	assert.Equal(t, written, writes())
}

func TestHoldRoute_Idempotency(t *testing.T) {
	hold := func(e *lcHTTP, id, key string) *apiResponse {
		return e.api.do(e.admin, http.MethodPost, lifecycleHoldPath(id), map[string]any{"reason": "client asked"}, "Idempotency-Key", key)
	}
	cases := []struct {
		name string
		run  func(t *testing.T, e *lcHTTP)
	}{
		{name: "a repeat after success holds once and writes nothing again", run: func(t *testing.T, e *lcHTTP) {
			id := e.accepted(t, "Substation")
			key := uuid.NewString()
			first := hold(e, id, key).ok(t, http.StatusOK).JSON(t)
			writes := tenderWrites(t, uuid.MustParse(id))
			before := writes()

			replay := hold(e, id, key).ok(t, http.StatusOK).JSON(t)
			assert.Equal(t, first, replay)
			assert.Equal(t, before, writes(), "no second entry or event")
			entries, events := lifecycleHoldWrites(t, id)
			assert.Equal(t, 1, entries)
			assert.Equal(t, 1, events)
		}},
		{name: "a repeat after the Tender was resumed answers the current detail", run: func(t *testing.T, e *lcHTTP) {
			id := e.accepted(t, "Substation")
			key := uuid.NewString()
			hold(e, id, key).ok(t, http.StatusOK)
			e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/resume", map[string]any{"reason": "client is back"}).ok(t, http.StatusOK)

			replay := hold(e, id, key).ok(t, http.StatusOK).JSON(t)
			assert.Equal(t, "assessing", replay["tender"].(map[string]any)["state"], "the current state, not the first answer")
			assert.Equal(t, "assessing", lifecycleResumeState(t, id), "the replay holds nothing")
			entries, events := lifecycleHoldWrites(t, id)
			assert.Equal(t, 1, entries)
			assert.Equal(t, 1, events)
		}},
		{name: "a hold refused under the lock keeps no key, so a retry succeeds once the Tender is holdable", run: func(t *testing.T, e *lcHTTP) {
			id := e.accepted(t, "Substation")
			hold(e, id, uuid.NewString()).ok(t, http.StatusOK)
			keys := lifecycleKeyRows(t, e.admin.TenantID)
			key := uuid.NewString()

			hold(e, id, key).refused(t, http.StatusConflict, "TENDER_STATE_CONFLICT")
			assert.Equal(t, keys, lifecycleKeyRows(t, e.admin.TenantID), "the refusal rolled its claim back")
			var kept int
			require.NoError(t, admin(t).QueryRow(context.Background(),
				`SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, e.admin.TenantID, key).Scan(&kept))
			assert.Zero(t, kept)

			e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+id+"/resume", map[string]any{"reason": "client is back"}).ok(t, http.StatusOK)
			retry := hold(e, id, key).ok(t, http.StatusOK).JSON(t)
			assert.Equal(t, "on_hold", retry["tender"].(map[string]any)["state"])
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.run(t, newLCHTTP(t)) })
	}
}

func TestHoldRoute_TwoSimultaneousHolds_OneSucceedsAndTheOtherConflicts(t *testing.T) {
	e := newLCHTTP(t)
	id := e.accepted(t, "Substation")
	start := make(chan struct{})
	answers := make([]*apiResponse, 2)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Go(func() {
			<-start
			answers[i] = e.api.keyed(e.admin, http.MethodPost, lifecycleHoldPath(id), map[string]any{"reason": "client asked"})
		})
	}
	close(start)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the holds did not finish")
	}

	statuses := []int{answers[0].Status, answers[1].Status}
	require.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, statuses, "bodies: %s %s", answers[0].Body, answers[1].Body)
	for _, a := range answers {
		if a.Status == http.StatusConflict {
			assert.Equal(t, "TENDER_STATE_CONFLICT", a.Code())
		}
	}
	assert.Equal(t, "on_hold", lifecycleResumeState(t, id))
	entries, events := lifecycleHoldWrites(t, id)
	assert.Equal(t, 1, entries, "only the winner writes the entry")
	assert.Equal(t, 1, events)
}

func TestHoldRoute_FailureInsideTheWrite_Answers500AndRollsEverythingBack(t *testing.T) {
	cases := []struct{ name, target string }{
		{name: "the evidence append fails", target: "Evidence.Append#1"},
		{name: "the event enqueue fails", target: "Outbox.Enqueue#1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFaults()
			f.target = c.target
			api, svc := lifecycleFaultAPI(t, f)
			id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
			tender := movedTender(t, svc, id, "assessing")
			stage := insertStage(t, id.TenantID, tender, "bid_preparation", true)
			posture := lifecycleReadStage(t, stage)
			keys := lifecycleKeyRows(t, id.TenantID)
			writes := tenderWrites(t, tender)
			written := writes()

			f.armed = true
			r := api.keyed(id, http.MethodPost, lifecycleHoldPath(tender.String()), map[string]any{"reason": "client asked"})

			lifecycleContractFailure(t, r)
			assert.Equal(t, 1, f.counts[strings.TrimSuffix(c.target, "#1")], "the call that failed was reached")
			assert.Equal(t, "assessing", lifecycleTenderState(t, tender))
			assert.Equal(t, posture, lifecycleReadStage(t, stage), "the Stage posture update rolled back")
			assert.Equal(t, written, writes())
			assert.Equal(t, keys, lifecycleKeyRows(t, id.TenantID), "the key row rolled back")
		})
	}
}

// lifecycleHoldSettleSpy counts the inline settles a Tender service asks for.
type lifecycleHoldSettleSpy struct {
	mu    sync.Mutex
	calls int
}

func (s *lifecycleHoldSettleSpy) Settle(context.Context, uuid.UUID, uuid.UUID, time.Duration, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
}

func (s *lifecycleHoldSettleSpy) made() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func TestHoldRoute_WriteTransactionFails_Answers500AndSettlesNothing(t *testing.T) {
	f := newFaults()
	f.target = "Idem.Claim#1"
	api, svc := lifecycleFaultAPI(t, f)
	spy := &lifecycleHoldSettleSpy{}
	svc.WithEngine(spy)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	tender := movedTender(t, svc, id, "assessing")
	writes := tenderWrites(t, tender)
	written := writes()

	f.armed = true
	r := api.keyed(id, http.MethodPost, lifecycleHoldPath(tender.String()), map[string]any{"reason": "client asked"})

	lifecycleContractFailure(t, r)
	assert.Equal(t, 1, f.counts["Idem.Claim"], "the failure is the transaction's own key claim")
	assert.Zero(t, spy.made(), "no engine call is settled for a hold that did not commit")
	assert.Equal(t, "assessing", lifecycleTenderState(t, tender))
	assert.Equal(t, written, writes())
}

// lifecycleHoldEngine answers the pause of an instance with the failure a test sets, and remembers the instances it
// paused so that a read answers what its calls made.
type lifecycleHoldEngine struct {
	*fakeEngine
	mu       sync.Mutex
	pauseErr error
	// block makes a pause wait for its context to end, as a peer that does not answer.
	block  bool
	paused map[uuid.UUID]bool
}

func (e *lifecycleHoldEngine) heal() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pauseErr, e.block = nil, false
}

func (e *lifecycleHoldEngine) Instance(_ context.Context, _ uuid.UUID, id uuid.UUID) (portlc.Instance, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	status := lifecycle.InstanceRunning
	if e.paused[id] {
		status = lifecycle.InstancePaused
	}
	return portlc.Instance{ID: id, Status: status}, nil
}

func (e *lifecycleHoldEngine) Pause(ctx context.Context, _ uuid.UUID, inst portlc.Instance) error {
	e.mu.Lock()
	block, err := e.block, e.pauseErr
	e.mu.Unlock()
	if block {
		<-ctx.Done()
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.paused[inst.ID] = true
	return nil
}

func lifecycleHoldRetry(t *testing.T, engine portlc.WorkflowEngine) *svclc.StageRetry {
	t.Helper()
	pool := tenantPool(t, postgres.RoleLoop)
	logger := mocks.NewMockLogger(gomock.NewController(t))
	logger.EXPECT().Error(gomock.Any(), gomock.Any()).AnyTimes()
	logger.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	cfg := svclc.StageRetryConfig{
		Policy: lifecycle.RetryPolicy{Base: 15 * time.Second, Cap: 15 * time.Minute, Jitter: 0.2, MaxTries: 24},
		Lease:  2 * time.Minute, Batch: 500,
	}
	return svclc.NewStageRetry(cfg, postgres.NewTransactor(pool), pglc.NewStore(pool), engine, pgevidence.NewLog(), postgres.NewOutbox(), logger)
}

// lifecycleHoldedStage holds an assessing Tender with one running Stage through the route, over an engine that
// fails the pause as set, and answers the Tender, the Stage and the hold's answer.
type lifecycleHoldedStage struct {
	identity identity.Identity
	tender   uuid.UUID
	stage    uuid.UUID
	engine   *lifecycleHoldEngine
	retry    *svclc.StageRetry
	answer   map[string]any
}

func lifecycleHoldStageOverEngine(t *testing.T, engine *lifecycleHoldEngine) lifecycleHoldedStage {
	t.Helper()
	svc := tenderService(t)
	retry := lifecycleHoldRetry(t, engine)
	svc.WithEngine(retry)
	api := newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Tenders: svc}))
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	tender := movedTender(t, svc, id, "assessing")
	stage := insertStage(t, id.TenantID, tender, "bid_preparation", true)
	answer := api.keyed(id, http.MethodPost, lifecycleHoldPath(tender.String()), map[string]any{"reason": "client asked"}).ok(t, http.StatusOK).JSON(t)
	return lifecycleHoldedStage{identity: id, tender: tender, stage: stage, engine: engine, retry: retry, answer: answer}
}

func lifecycleHoldEngineFor() *lifecycleHoldEngine {
	return &lifecycleHoldEngine{fakeEngine: &fakeEngine{starts: map[uuid.UUID]error{}, started: map[uuid.UUID]uuid.UUID{}}, paused: map[uuid.UUID]bool{}}
}

func TestHoldRoute_PauseCallFailsOrTimesOut_Answers200AndTheJobFinishesThePauseLater(t *testing.T) {
	cases := []struct {
		name   string
		engine func() *lifecycleHoldEngine
	}{
		{name: "the engine is unreachable", engine: func() *lifecycleHoldEngine {
			e := lifecycleHoldEngineFor()
			e.pauseErr = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"}
			return e
		}},
		{name: "the pause call times out", engine: func() *lifecycleHoldEngine {
			e := lifecycleHoldEngineFor()
			e.block = true
			return e
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := lifecycleHoldStageOverEngine(t, c.engine())

			assert.Equal(t, "on_hold", h.answer["tender"].(map[string]any)["state"])
			assert.EqualValues(t, 1, h.answer["engine_calls_pending"], "the pause is still to be made")
			assert.Equal(t, "running", readStage(t, h.stage).applied, "the engine was not paused")

			h.engine.heal()
			// The job's claim takes a batch across tenants, so the Stages other tests left due are leased away from it.
			_, err := admin(t).Exec(context.Background(), `UPDATE stage SET engine_next_attempt_at = now() + interval '1 hour'
				WHERE engine_next_attempt_at <= now() AND tender_id <> $1`, h.tender)
			require.NoError(t, err)
			_, err = admin(t).Exec(context.Background(), `UPDATE stage SET engine_next_attempt_at = now() WHERE id = $1`, h.stage)
			require.NoError(t, err)
			_, err = h.retry.RunOnce(context.Background())
			require.NoError(t, err)

			assert.Equal(t, "paused", readStage(t, h.stage).applied, "the job paused the instance")
			pending, err := pglc.NewStore(tenantPool(t, postgres.RoleApp)).PendingEngineCalls(asTenant(h.identity.TenantID), h.identity.TenantID, h.tender)
			require.NoError(t, err)
			assert.Zero(t, pending)
		})
	}
}

func TestHoldRoute_EngineRefusesThePause_Answers200AndRecordsTheFailedAttempt(t *testing.T) {
	engine := lifecycleHoldEngineFor()
	engine.pauseErr = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "INSTANCE_REFUSED"}

	h := lifecycleHoldStageOverEngine(t, engine)

	assert.Equal(t, "on_hold", h.answer["tender"].(map[string]any)["state"])
	assert.EqualValues(t, 1, h.answer["engine_calls_pending"])
	row := readStage(t, h.stage)
	assert.Equal(t, "running", row.applied, "the pause was not applied")
	assert.Equal(t, 1, row.attempts, "the refused attempt is counted")
	assert.False(t, row.parked, "a refusal of a pause is retried, not parked")
	var later bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT engine_next_attempt_at > now() FROM stage WHERE id = $1`, h.stage).Scan(&later))
	assert.True(t, later, "the next attempt is scheduled for the job")
}
