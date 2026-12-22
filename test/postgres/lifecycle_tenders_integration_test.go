//go:build integration

package postgres_test

import (
	"context"
	"net/http"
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

func tenderAdmin() identity.Identity {
	return identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
}

func insertClient(t *testing.T, tenant uuid.UUID, archived bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch, archived_at)
		VALUES ($1, $2, 'Ministry of Works', 'owner', 1, 0, CASE WHEN $3 THEN now() END)`, id, tenant, archived)
	require.NoError(t, err)
	return id
}

func TestTenderListRoute_CallerOfOneTenant_NeverSeesTheTendersOfAnother(t *testing.T) {
	a, b := newLCHTTP(t), newLCHTTP(t)
	ownA := []string{a.create(t, "Bridge A1"), a.create(t, "Bridge A2")}
	ownB := []string{b.create(t, "Bridge B1"), b.create(t, "Bridge B2"), b.create(t, "Tunnel B3")}
	ids := func(r *apiResponse) []string {
		var out []string
		for _, it := range r.Items(t) {
			out = append(out, it["id"].(string))
		}
		return out
	}

	cases := []struct {
		name  string
		env   *lcHTTP
		query string
		want  []string
	}{
		{name: "tenant A lists unfiltered", env: a, query: "", want: ownA},
		{name: "tenant B lists unfiltered", env: b, query: "", want: ownB},
		{name: "tenant A searches a title only tenant B has", env: a, query: "?q=Tunnel", want: nil},
		{name: "tenant A searches a title both tenants have", env: a, query: "?q=Bridge", want: ownA},
		{name: "tenant A filters by state", env: a, query: "?state=received", want: ownA},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.env.api.do(tc.env.admin, http.MethodGet, "/api/v1/tenders"+tc.query, nil).ok(t, http.StatusOK)
			assert.ElementsMatch(t, tc.want, ids(r))
			r.lastPage(t)
		})
	}
}

func TestTenderRecordingNamesAnActiveClientAndAnEarlierTender(t *testing.T) {
	svc, id := tenderService(t), tenderAdmin()
	ctx := asTenant(id.TenantID)
	first, _, err := svc.Create(ctx, id, &write.Key{Value: "first", Fingerprint: "1"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	client, archived := insertClient(t, id.TenantID, false), insertClient(t, id.TenantID, true)

	_, _, err = svc.Create(ctx, id, &write.Key{Value: "missing-client", Fingerprint: "2"}, lifecycle.NewTender{Title: "x", ClientID: new(uuid.New())})
	assert.Equal(t, "CLIENT_REFERENCE_INVALID", codeName(t, err), "a client the tenant does not hold")
	_, _, err = svc.Create(ctx, id, &write.Key{Value: "archived", Fingerprint: "3"}, lifecycle.NewTender{Title: "x", ClientID: &archived})
	assert.Equal(t, "CLIENT_ARCHIVED", codeName(t, err))
	_, _, err = svc.Create(ctx, id, &write.Key{Value: "reissue", Fingerprint: "4"}, lifecycle.NewTender{Title: "x", ReissuesTenderID: new(uuid.New())})
	assert.Equal(t, "REISSUED_TENDER_NOT_FOUND", codeName(t, err), "an earlier Tender the caller cannot read")

	got, _, err := svc.Create(ctx, id, &write.Key{Value: "second", Fingerprint: "5"}, lifecycle.NewTender{Title: "Bridge works, reissued",
		ClientID: &client, ReissuesTenderID: &first.ID})
	require.NoError(t, err)
	assert.Equal(t, "Ministry of Works", *got.ClientName, "the detail carries the client's name")
	assert.Equal(t, first.ID, *got.ReissuesTenderID)
}

func TestTenderTakesItsClientsSectorAndRegionOnce(t *testing.T) {
	svc, id := tenderService(t), tenderAdmin()
	ctx := asTenant(id.TenantID)
	client := insertClient(t, id.TenantID, false)
	setDetails := func(sector, region string) {
		_, err := admin(t).Exec(context.Background(), `UPDATE client_copy SET sector = $2, region = $3 WHERE id = $1`, client, sector, region)
		require.NoError(t, err)
	}
	setDetails("marine", "AE-DU")

	created, _, err := svc.Create(ctx, id, &write.Key{Value: "named", Fingerprint: "1"}, lifecycle.NewTender{Title: "Quay wall", ClientID: &client})
	require.NoError(t, err)
	assert.Equal(t, new("marine"), created.Sector)
	assert.Equal(t, new("AE-DU"), created.Region)

	later, _, err := svc.Create(ctx, id, &write.Key{Value: "later", Fingerprint: "2"}, lifecycle.NewTender{Title: "Jetty", Region: new("AE-AZ")})
	require.NoError(t, err)
	later, err = svc.Edit(ctx, id, later.ID, lifecycle.Patch{RecordVersion: later.RecordVersion, ClientID: lifecycle.Field[uuid.UUID]{Set: true, Value: &client}})
	require.NoError(t, err)
	assert.Equal(t, new("marine"), later.Sector, "a client named later gives what the Tender lacks")
	assert.Equal(t, new("AE-AZ"), later.Region, "the Tender's own region stays")

	setDetails("energy", "SA-01")
	kept, err := svc.Get(ctx, id, created.ID)
	require.NoError(t, err)
	assert.Equal(t, new("marine"), kept.Sector, "a later change of the client changes no Tender")
}

func TestTenderEditChangesTheNamedFieldsOfAnOpenTender(t *testing.T) {
	svc, id := tenderService(t), tenderAdmin()
	ctx := asTenant(id.TenantID)
	d, _, err := svc.Create(ctx, id, &write.Key{Value: "create", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	client, archived := insertClient(t, id.TenantID, false), insertClient(t, id.TenantID, true)

	_, err = svc.Edit(ctx, id, d.ID, lifecycle.Patch{ClientID: lifecycle.Field[uuid.UUID]{Set: true, Value: &archived}})
	assert.Equal(t, "CLIENT_ARCHIVED", codeName(t, err), "a patch that names an archived client")
	_, err = svc.Edit(ctx, id, d.ID, lifecycle.Patch{Title: new("Bridge works, phase 2"), RecordVersion: d.RecordVersion + 7})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "a stale record version answers the current one")

	got, err := svc.Edit(ctx, id, d.ID, lifecycle.Patch{Title: new("Bridge works, phase 2"), RecordVersion: d.RecordVersion,
		ClientID: lifecycle.Field[uuid.UUID]{Set: true, Value: &client}})
	require.NoError(t, err)
	assert.Equal(t, "Bridge works, phase 2", got.Title)
	assert.Equal(t, "Ministry of Works", *got.ClientName)

	closeTender(t, d.ID)
	_, err = svc.Edit(ctx, id, d.ID, lifecycle.Patch{Title: new("late"), RecordVersion: got.RecordVersion})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed Tender takes no edit")
}

func TestTenderReadsReturnEveryStoreFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		svc, id := tenderServiceWith(t, f), tenderAdmin()
		ctx := asTenant(id.TenantID)
		client := insertClient(t, id.TenantID, false)
		d, _, err := svc.Create(ctx, id, &write.Key{Value: "first", Fingerprint: "1"}, lifecycle.NewTender{Title: "Bridge works", ClientID: &client})
		require.NoError(t, err)
		_, _, err = svc.Create(ctx, id, &write.Key{Value: "second", Fingerprint: "2"}, lifecycle.NewTender{Title: "Plant"})
		require.NoError(t, err)
		id.Departments = map[uuid.UUID]identity.Level{uuid.New(): identity.LevelPreparator}
		insertStage(t, id.TenantID, d.ID, "bid_preparation", true)
		return failureScenario{writes: tenderWrites(t, d.ID), run: func() error {
			if _, err := svc.Get(ctx, id, d.ID); err != nil {
				return err
			}
			page, err := svc.List(ctx, id, portlc.ListFilter{Limit: 1})
			if err != nil {
				return err
			}
			_, err = svc.List(ctx, id, portlc.ListFilter{Limit: 1, AfterReceivedAt: &page.Next.At, AfterID: &page.Next.ID})
			if err != nil {
				return err
			}
			_, err = svc.Stages(ctx, id, d.ID, true, nil, 5)
			return err
		}}
	}, nil, nil)
}

func TestTenderWritesReturnEveryStoreAndPeerFailure(t *testing.T) {
	cases := []struct {
		name string
		run  func(svc *svclc.Tenders, id identity.Identity, d svclc.Detail, client uuid.UUID) error
	}{
		{"edit", func(svc *svclc.Tenders, id identity.Identity, d svclc.Detail, client uuid.UUID) error {
			_, err := svc.Edit(asTenant(id.TenantID), id, d.ID, lifecycle.Patch{Title: new("Bridge works, phase 2"), RecordVersion: d.RecordVersion,
				ClientID: lifecycle.Field[uuid.UUID]{Set: true, Value: &client}, EstimatedValue: lifecycle.Field[string]{Set: true, Value: new("1500000.00")},
				EstimatedValueCurrency: lifecycle.Field[string]{Set: true, Value: new("AED")}})
			return err
		}},
		{"bid cost", func(svc *svclc.Tenders, id identity.Identity, d svclc.Detail, _ uuid.UUID) error {
			_, err := svc.SetBidCost(asTenant(id.TenantID), id, d.ID, lifecycle.BidCost{RecordVersion: d.RecordVersion, Hours: new("120.50")})
			return err
		}},
		{"acceptance", func(svc *svclc.Tenders, id identity.Identity, d svclc.Detail, _ uuid.UUID) error {
			_, _, err := svc.Accept(asTenant(id.TenantID), id, &write.Key{Value: "accept", Fingerprint: "a"}, d.ID, new("Within our sector."))
			return err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
				svc, id := tenderServiceWith(t, f), tenderAdmin()
				client := insertClient(t, id.TenantID, false)
				d, _, err := svc.Create(asTenant(id.TenantID), id, &write.Key{Value: "create", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
				require.NoError(t, err)
				return failureScenario{writes: tenderWrites(t, d.ID), run: func() error { return c.run(svc, id, d, client) }}
			}, nil, nil)
		})
	}
}

// lifecycleCreateEnv is the create route over the real stores, with the Tender access peer a fake the test sets and
// every port wrapped by faults (armed only when a test arms it).
type lifecycleCreateEnv struct {
	api    *httpAPI
	faults *faults
	admin  identity.Identity
	member identity.Identity
	// grantLevel and grantErr are what the Tender access peer answers for a restricted Tender.
	grantLevel access.Level
	grantErr   error
}

func newLifecycleCreateEnv(t *testing.T) *lifecycleCreateEnv {
	t.Helper()
	tenant, bd := uuid.New(), uuid.New()
	e := &lifecycleCreateEnv{faults: newFaults(),
		admin:  identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}},
		member: identity.Identity{TenantID: tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{bd: identity.LevelPreparator}}}
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: bd}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
			return access.Grant{Level: e.grantLevel}, e.grantErr
		}).AnyTimes()
	store := wrapped[portlc.Store](t, e.faults, "Store", lifecyclemocks.NewMockStore, portlc.Store(pglc.NewStore(pool)))
	writes := write.NewRunner(postgres.NewTransactor(pool), wrapped[port.IdempotencyStore](t, e.faults, "Idem", mocks.NewMockIdempotencyStore, pgidem.NewStore()))
	svc := svclc.NewTenders(svclc.NewAccess(depts, grants, store), store,
		wrapped[port.EvidenceLog](t, e.faults, "Evidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()),
		wrapped[port.Outbox](t, e.faults, "Outbox", mocks.NewMockOutbox, postgres.NewOutbox()), writes, openCrypto{})
	e.api = newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Tenders: svc}))
	return e
}

// lifecycleCreateRows counts what the tenant holds of everything one filing writes.
type lifecycleCreateRows struct{ tenders, chains, entries, events, keys int }

func lifecycleCreateCount(t *testing.T, tenant uuid.UUID) lifecycleCreateRows {
	t.Helper()
	var r lifecycleCreateRows
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT
		(SELECT count(*) FROM tender WHERE tenant_id = $1),
		(SELECT count(*) FROM chain_head WHERE tenant_id = $1),
		(SELECT count(*) FROM evidence_log WHERE tenant_id = $1),
		(SELECT count(*) FROM outbox_events WHERE tenant_id::text = $1::text),
		(SELECT count(*) FROM idempotency_key WHERE tenant_id = $1)`, tenant).Scan(&r.tenders, &r.chains, &r.entries, &r.events, &r.keys))
	return r
}

func lifecycleCreateInternal(t *testing.T, r *apiResponse) {
	t.Helper()
	require.Equal(t, http.StatusInternalServerError, r.Status, "body: %s", r.Body)
	assert.Equal(t, "INTERNAL_ERROR", r.Code())
	assert.NotContains(t, string(r.Body), errInjected.Error(), "the problem carries no detail of the failure")
}

func TestTenderCreateRoute_TitleOf300MultibyteRunes_Returns201AndStoresItWhole(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	title := strings.Repeat("本", 300)

	got := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders", map[string]any{"title": title}).ok(t, http.StatusCreated).JSON(t)

	assert.Equal(t, title, got["title"])
	var stored string
	var runes, octets int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT title, char_length(title), octet_length(title) FROM tender WHERE id = $1`,
		got["id"]).Scan(&stored, &runes, &octets))
	assert.Equal(t, title, stored)
	assert.Equal(t, 300, runes)
	assert.Equal(t, 900, octets, "the limit counts runes, not bytes")
}

func TestTenderCreateRoute_ViewableReissuedTender_Returns201WithTheLink(t *testing.T) {
	cases := []struct {
		name       string
		restricted bool
		level      access.Level
	}{
		{name: "an ordinary Tender the caller reads by standing"},
		{name: "a restricted Tender the caller holds a view grant on", restricted: true, level: access.LevelView},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleCreateEnv(t)
			first := e.api.keyed(e.member, http.MethodPost, "/api/v1/tenders", map[string]any{"title": "Bridge works"}).ok(t, http.StatusCreated).JSON(t)["id"].(string)
			if tc.restricted {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, first)
				require.NoError(t, err)
				e.grantLevel = tc.level
			}

			created := e.api.keyed(e.member, http.MethodPost, "/api/v1/tenders", map[string]any{"title": "Bridge works, reissued", "reissues_tender_id": first})
			got := created.ok(t, http.StatusCreated).JSON(t)

			assert.Equal(t, first, got["reissues_tender_id"])
			var stored, recorded *string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT t.reissues_tender_id::text, e.payload->>'reissues_tender_id'
				FROM tender t JOIN evidence_log e ON e.chain_key = t.id AND e.entry_type = 'TenderRecorded' WHERE t.id = $1`, got["id"]).Scan(&stored, &recorded))
			require.NotNil(t, stored)
			require.NotNil(t, recorded)
			assert.Equal(t, first, *stored)
			assert.Equal(t, first, *recorded, "the evidence entry names the Tender it reissues")
		})
	}
}

func TestTenderCreateRoute_TenderAccessServiceDown_Returns503AndWritesNothing(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	first := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders", map[string]any{"title": "Bridge works"}).ok(t, http.StatusCreated).JSON(t)["id"].(string)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, first)
	require.NoError(t, err)
	e.grantErr = errcode.New(errcode.TenderACLUnavailable, "")
	before := lifecycleCreateCount(t, e.admin.TenantID)

	r := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders", map[string]any{"title": "Reissue", "reissues_tender_id": first})

	r.refused(t, http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE")
	assert.Equal(t, before, lifecycleCreateCount(t, e.admin.TenantID), "the failed filing wrote nothing")
}

func TestTenderCreateRoute_AStepOfTheWriteFails_Answers500AndKeepsNothing(t *testing.T) {
	cases := []struct{ name, target string }{
		{name: "the client lookup", target: "Store.Client#1"},
		{name: "the Tender insert", target: "Store.Insert#1"},
		{name: "the evidence chain head", target: "Evidence.CreateTenderChain#1"},
		{name: "the TenderRecorded append", target: "Evidence.Append#1"},
		{name: "the TenderReceived enqueue", target: "Outbox.Enqueue#1"},
		{name: "the key claim", target: "Idem.Claim#1"},
		{name: "the key completion", target: "Idem.Complete#1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleCreateEnv(t)
			client := insertClient(t, e.admin.TenantID, false)
			body := map[string]any{"title": "Bridge works", "client_id": client}
			key := uuid.NewString()
			e.faults.target, e.faults.armed = tc.target, true

			r := e.api.do(e.admin, http.MethodPost, "/api/v1/tenders", body, "Idempotency-Key", key)

			lifecycleCreateInternal(t, r)
			assert.Equal(t, lifecycleCreateRows{}, lifecycleCreateCount(t, e.admin.TenantID), "no Tender, chain, entry, event or key row remains")

			e.faults.armed = false
			again := e.api.do(e.admin, http.MethodPost, "/api/v1/tenders", body, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
			assert.Equal(t, "Ministry of Works", again["client_name"], "the same key files the Tender once the step works")
			assert.Equal(t, lifecycleCreateRows{tenders: 1, chains: 1, entries: 1, events: 1, keys: 1}, lifecycleCreateCount(t, e.admin.TenantID))
		})
	}
}

func TestTenderCreateRoute_ReadBackFailsAfterCommit_Answers500AndRetryReplaysTheTender(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	body := map[string]any{"title": "Bridge works"}
	key := uuid.NewString()
	e.faults.target, e.faults.armed = "Store.Get#1", true

	lifecycleCreateInternal(t, e.api.do(e.admin, http.MethodPost, "/api/v1/tenders", body, "Idempotency-Key", key))

	assert.Equal(t, lifecycleCreateRows{tenders: 1, chains: 1, entries: 1, events: 1, keys: 1}, lifecycleCreateCount(t, e.admin.TenantID),
		"the write committed before the read-back")
	var stored string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id::text FROM tender WHERE tenant_id = $1`, e.admin.TenantID).Scan(&stored))
	replay := e.api.do(e.admin, http.MethodPost, "/api/v1/tenders", body, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, stored, replay["id"])
	assert.Equal(t, 1, lifecycleCreateCount(t, e.admin.TenantID).tenders)
}

func TestTenderCreateRoute_ReplayAfterTheTenderIsRestricted_AnswersAsARead(t *testing.T) {
	cases := []struct {
		name    string
		grant   error
		status  int
		errCode string
	}{
		{name: "the caller holds no grant", status: http.StatusNotFound, errCode: "TENDER_NOT_FOUND"},
		{name: "the Tender access service is down", grant: errcode.New(errcode.TenderACLUnavailable, ""), status: http.StatusServiceUnavailable, errCode: "TENDER_ACL_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleCreateEnv(t)
			body := map[string]any{"title": "Bridge works"}
			key := uuid.NewString()
			first := e.api.do(e.member, http.MethodPost, "/api/v1/tenders", body, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, first["id"])
			require.NoError(t, err)
			e.grantErr = tc.grant
			before := lifecycleCreateCount(t, e.member.TenantID)

			r := e.api.do(e.member, http.MethodPost, "/api/v1/tenders", body, "Idempotency-Key", key)

			r.refused(t, tc.status, tc.errCode)
			assert.NotContains(t, string(r.Body), first["id"].(string), "the refusal does not reveal the Tender")
			assert.Equal(t, before, lifecycleCreateCount(t, e.member.TenantID), "the replay writes nothing")
		})
	}
}

func TestTenderCreateRoute_SameBodyUnderTwoKeys_FilesTwoTenders(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	client := insertClient(t, e.admin.TenantID, false)
	body := map[string]any{"title": "Bridge works", "client_id": client}

	first := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders", body).ok(t, http.StatusCreated).JSON(t)
	second := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders", body).ok(t, http.StatusCreated).JSON(t)

	assert.NotEqual(t, first["id"], second["id"])
	assert.Equal(t, lifecycleCreateRows{tenders: 2, chains: 2, entries: 2, events: 2, keys: 2}, lifecycleCreateCount(t, e.admin.TenantID),
		"each filing has its own chain, entry and TenderReceived event")
}

// lifecycleEditRows is what an edit of one Tender can change: the row itself, its TenderUpdated entries and the
// tenant's outbox events.
type lifecycleEditRows struct {
	version, entries, events int
	sector, updatedAt        string
}

func lifecycleEditCount(t *testing.T, tenant uuid.UUID, tender string) lifecycleEditRows {
	t.Helper()
	var r lifecycleEditRows
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT
		(SELECT record_version FROM tender WHERE id = $1), (SELECT coalesce(sector, '') FROM tender WHERE id = $1),
		(SELECT updated_at::text FROM tender WHERE id = $1),
		(SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'TenderUpdated'),
		(SELECT count(*) FROM outbox_events WHERE tenant_id::text = $2::text)`, tender, tenant.String()).
		Scan(&r.version, &r.sector, &r.updatedAt, &r.entries, &r.events))
	return r
}

func lifecycleEditPath(tender string) string { return "/api/v1/tenders/" + tender }

func lifecycleFileTender(t *testing.T, e *lifecycleCreateEnv) (id string, version any) {
	t.Helper()
	got := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders", map[string]any{"title": "Bridge works"}).ok(t, http.StatusCreated).JSON(t)
	return got["id"].(string), got["record_version"]
}

func TestTenderEditRoute_ActiveClient_Returns200WithClientIDAndName(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	id, version := lifecycleFileTender(t, e)
	client := insertClient(t, e.admin.TenantID, false)
	before := lifecycleEditCount(t, e.admin.TenantID, id)

	got := e.api.do(e.admin, http.MethodPatch, lifecycleEditPath(id), map[string]any{"record_version": version, "client_id": client}).
		ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, client.String(), got["client_id"])
	assert.Equal(t, "Ministry of Works", got["client_name"])
	after := lifecycleEditCount(t, e.admin.TenantID, id)
	assert.Equal(t, before.entries+1, after.entries, "the edit leaves one TenderUpdated entry")
	assert.Equal(t, before.events+1, after.events, "client_id is a reporting field: one TenderDetailsChanged event")
}

func TestTenderEditRoute_AStepOfTheWriteFails_Answers500AndKeepsNothing(t *testing.T) {
	cases := []struct{ name, target string }{
		{name: "the client lookup", target: "Store.Client#1"},
		{name: "the evidence append", target: "Evidence.Append#1"},
		{name: "the TenderDetailsChanged enqueue", target: "Outbox.Enqueue#1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleCreateEnv(t)
			id, version := lifecycleFileTender(t, e)
			client := insertClient(t, e.admin.TenantID, false)
			body := map[string]any{"record_version": version, "client_id": client, "sector": "roads"}
			before := lifecycleEditCount(t, e.admin.TenantID, id)
			e.faults.target, e.faults.armed = tc.target, true

			lifecycleCreateInternal(t, e.api.do(e.admin, http.MethodPatch, lifecycleEditPath(id), body))

			assert.Equal(t, before, lifecycleEditCount(t, e.admin.TenantID, id), "no update, entry or event remains")
			e.faults.armed = false
			again := e.api.do(e.admin, http.MethodPatch, lifecycleEditPath(id), body).ok(t, http.StatusOK).JSON(t)
			assert.Equal(t, "roads", again["sector"], "the same edit lands once the step works")
		})
	}
}

func TestTenderEditRoute_RecordVersionZeroOrNegative_Returns409WithTheCurrentVersion(t *testing.T) {
	cases := []struct {
		name    string
		version int
	}{
		{name: "zero", version: 0},
		{name: "negative", version: -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleCreateEnv(t)
			id, version := lifecycleFileTender(t, e)
			for _, sector := range []string{"roads", "rail"} {
				got := e.api.do(e.admin, http.MethodPatch, lifecycleEditPath(id), map[string]any{"record_version": version, "sector": sector}).
					ok(t, http.StatusOK).JSON(t)
				version = got["record_version"]
			}
			require.EqualValues(t, 3, version, "two edits take the Tender to version 3")
			before := lifecycleEditCount(t, e.admin.TenantID, id)

			r := e.api.do(e.admin, http.MethodPatch, lifecycleEditPath(id), map[string]any{"record_version": tc.version, "sector": "ports"})

			r.refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
			assert.EqualValues(t, 3, r.JSON(t)["current_record_version"])
			assert.Equal(t, before, lifecycleEditCount(t, e.admin.TenantID, id), "nothing is written")
		})
	}
}

func TestTenderEditRoute_TwoEditsWithTheSameRecordVersion_OneSucceedsAndTheOtherConflicts(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	id, version := lifecycleFileTender(t, e)
	ctx := context.Background()
	before := lifecycleEditCount(t, e.admin.TenantID, id)

	holder, watcher := admin(t), admin(t)
	var holderPID int
	require.NoError(t, holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID))
	hold, err := holder.Begin(ctx)
	require.NoError(t, err)
	_, err = hold.Exec(ctx, `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE`, id)
	require.NoError(t, err)

	results := make(chan *apiResponse, 2)
	var wg sync.WaitGroup
	defer func() {
		_ = hold.Rollback(ctx)
		wg.Wait()
	}()
	for _, sector := range []string{"roads", "rail"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- e.api.do(e.admin, http.MethodPatch, lifecycleEditPath(id), map[string]any{"record_version": version, "sector": sector})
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
	}, 30*time.Second, 5*time.Millisecond, "both edits wait on the Tender row")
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
			t.Fatal("an edit did not finish")
		}
	}
	assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, statuses)
	require.NotNil(t, conflict)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", conflict.Code())
	assert.EqualValues(t, 2, conflict.JSON(t)["current_record_version"], "the loser sees the version the winner wrote")
	after := lifecycleEditCount(t, e.admin.TenantID, id)
	assert.Equal(t, before.entries+1, after.entries, "only the winner writes the entry")
	assert.Equal(t, before.events+1, after.events)
}

func lifecycleBidCostPath(tender string) string { return "/api/v1/tenders/" + tender + "/bid-cost" }

func TestBidCostRoute_HoursWithNoCategory_StoresThemWithNoAmount(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	id, version := lifecycleFileTender(t, e)

	got := e.api.do(e.admin, http.MethodPut, lifecycleBidCostPath(id),
		map[string]any{"record_version": version, "hours": "5", "currency": "AED"}).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "5.00", got["bid_cost_hours"])
	assert.Nil(t, got["bid_cost_amount"], "no category is set, so there is no amount")
	read := e.api.do(e.admin, http.MethodGet, lifecycleEditPath(id), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "AED", read["bid_cost_currency"], "a currency may be held before any category")
}

func TestBidCostRoute_NegativeHours_Returns400AndStoresNothing(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	id, version := lifecycleFileTender(t, e)

	e.api.do(e.admin, http.MethodPut, lifecycleBidCostPath(id),
		map[string]any{"record_version": version, "hours": "-5"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	read := e.api.do(e.admin, http.MethodGet, lifecycleEditPath(id), nil).ok(t, http.StatusOK).JSON(t)
	assert.Nil(t, read["bid_cost_hours"])
	assert.EqualValues(t, version, read["record_version"])
}

func TestBidCostRoute_TenderOfAnotherTenant_Returns404AndLeavesTheCostUnset(t *testing.T) {
	a, b := newLCHTTP(t), newLCHTTP(t)
	id := a.create(t, "Bridge A")
	path := "/api/v1/tenders/" + id
	before := a.api.do(a.admin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)

	b.api.do(b.admin, http.MethodPut, lifecycleBidCostPath(id), map[string]any{"record_version": before["record_version"], "hours": "5"}).
		refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	after := a.api.do(a.admin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.Nil(t, after["bid_cost_hours"])
	assert.Equal(t, before["record_version"], after["record_version"])
}

func TestBidCostRoute_TwoCallersWithTheSameRecordVersion_OneSucceedsAndTheOtherConflicts(t *testing.T) {
	e := newLifecycleCreateEnv(t)
	id, version := lifecycleFileTender(t, e)
	ctx := context.Background()
	before := lifecycleEditCount(t, e.admin.TenantID, id)

	holder, watcher := admin(t), admin(t)
	var holderPID int
	require.NoError(t, holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID))
	hold, err := holder.Begin(ctx)
	require.NoError(t, err)
	_, err = hold.Exec(ctx, `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE`, id)
	require.NoError(t, err)

	results := make(chan *apiResponse, 2)
	var wg sync.WaitGroup
	defer func() {
		_ = hold.Rollback(ctx)
		wg.Wait()
	}()
	for _, hours := range []string{"10", "20"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- e.api.do(e.admin, http.MethodPut, lifecycleBidCostPath(id), map[string]any{"record_version": version, "hours": hours})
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
	}, 30*time.Second, 5*time.Millisecond, "both bid-cost updates wait on the Tender row")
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
			t.Fatal("a bid-cost update did not finish")
		}
	}
	assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, statuses)
	require.NotNil(t, conflict)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", conflict.Code())
	after := lifecycleEditCount(t, e.admin.TenantID, id)
	assert.Equal(t, before.entries+1, after.entries, "only the winner writes the entry")
}

// lifecycleJoin waits for the callers a test started, failing the test when they do not finish.
func lifecycleJoin(t *testing.T, wg *sync.WaitGroup) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		require.FailNow(t, "the concurrent callers did not finish")
	}
}

func lifecycleMovedEntries(t *testing.T, tender string) int {
	t.Helper()
	n := 0
	for _, entry := range entryTypes(t, uuid.MustParse(tender)) {
		if entry == lifecycle.EntryTenderMoved {
			n++
		}
	}
	return n
}

func TestAcceptRoute_TenderOfAnotherTenant_Returns404AndLeavesTheTenderReceived(t *testing.T) {
	a, b := newLCHTTP(t), newLCHTTP(t)
	id := a.create(t, "Bridge A")
	path := "/api/v1/tenders/" + id

	b.api.keyed(b.admin, http.MethodPost, path+"/acceptance", map[string]any{"note": "not ours"}).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	assert.Equal(t, "received", a.api.do(a.admin, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)["state"])
	assert.Zero(t, lifecycleMovedEntries(t, id))
}

func TestAcceptRoute_TwoCallersWithDifferentKeys_OneMovesTheTenderAndTheOtherIsRefused(t *testing.T) {
	e := newLCHTTP(t)
	id := e.create(t, "Substation")
	path := "/api/v1/tenders/" + id + "/acceptance"

	start := make(chan struct{})
	var wg sync.WaitGroup
	got := make([]*apiResponse, 2)
	for i := range got {
		wg.Go(func() {
			<-start
			got[i] = e.api.keyed(e.admin, http.MethodPost, path, map[string]any{})
		})
	}
	close(start)
	lifecycleJoin(t, &wg)

	assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, []int{got[0].Status, got[1].Status}, "%s / %s", got[0].Body, got[1].Body)
	for _, r := range got {
		if r.Status == http.StatusConflict {
			assert.Equal(t, "ACCEPTANCE_NOT_RECEIVED", r.Code())
		}
	}
	assert.Equal(t, "assessing", e.api.do(e.admin, http.MethodGet, "/api/v1/tenders/"+id, nil).ok(t, http.StatusOK).JSON(t)["state"])
	assert.Equal(t, 1, lifecycleMovedEntries(t, id), "one move, one evidence entry")
}

func TestAcceptRoute_TwoCallersWithTheSameKeyAndBody_BothGet200AndTheTenderMovesOnce(t *testing.T) {
	e := newLCHTTP(t)
	id := e.create(t, "Substation")
	path := "/api/v1/tenders/" + id + "/acceptance"
	key := uuid.NewString()

	start := make(chan struct{})
	var wg sync.WaitGroup
	got := make([]*apiResponse, 2)
	for i := range got {
		wg.Go(func() {
			<-start
			got[i] = e.api.do(e.admin, http.MethodPost, path, map[string]any{"note": "within our scope"}, "Idempotency-Key", key)
		})
	}
	close(start)
	lifecycleJoin(t, &wg)

	for _, r := range got {
		assert.Equal(t, "assessing", r.ok(t, http.StatusOK).JSON(t)["state"])
	}
	assert.Equal(t, 1, lifecycleMovedEntries(t, id), "the second call is answered as a replay of the first")
}

func TestAcceptRoute_ReplayOfACompletedKeyAfterTheTenderMovedOn_Returns200WithTheCurrentTender(t *testing.T) {
	e := newLCHTTP(t)
	id := e.create(t, "Substation")
	path := "/api/v1/tenders/" + id + "/acceptance"
	key := uuid.NewString()
	body := map[string]any{"note": "within our scope"}
	e.api.do(e.admin, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusOK)
	closeTender(t, uuid.MustParse(id))

	replay := e.api.do(e.admin, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "declined", replay["state"], "a replay answers the Tender as it is now")
	assert.Equal(t, 1, lifecycleMovedEntries(t, id), "no second move")
}

func TestAcceptRoute_RefusedForStateThenRetriedWithTheSameKeyOnceReceivedAgain_Returns200(t *testing.T) {
	e := newLCHTTP(t)
	id := e.accepted(t, "Substation")
	path := "/api/v1/tenders/" + id + "/acceptance"
	key := uuid.NewString()

	e.api.do(e.admin, http.MethodPost, path, map[string]any{}, "Idempotency-Key", key).refused(t, http.StatusConflict, "ACCEPTANCE_NOT_RECEIVED")
	// The move guard allows no way back to received, so the reset bypasses it for this one transaction.
	ctx := context.Background()
	tx, err := admin(t).Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE tender SET state = 'received'::tender_state WHERE id = $1`, id)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	retry := e.api.do(e.admin, http.MethodPost, path, map[string]any{}, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "assessing", retry["state"])
	assert.Equal(t, 2, lifecycleMovedEntries(t, id), "the refusal stored no result, so the retry ran and moved the Tender again")
}
