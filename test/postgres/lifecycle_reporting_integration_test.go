//go:build integration

package postgres_test

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	lifecyclehttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

const rxReporting = "cluster.local/ns/tender-app/sa/tender-reporting"

// rxTenant is one tenant's seeded rows. The Tenders are ordered by id.
type rxTenant struct {
	id           uuid.UUID
	tenders      []uuid.UUID
	deliverables []uuid.UUID
	sections     []uuid.UUID
	submission   uuid.UUID
	response     uuid.UUID
	decision     uuid.UUID
	approval     uuid.UUID
	// outcome belongs to tenders[0]; purged belongs to a Tender that no longer exists.
	outcome, purged uuid.UUID
	// head is the chain head sequence of the Tender at the same index; outcomeSeq is the sequence stored on the outcome.
	head       []int64
	outcomeSeq int64
	dept       uuid.UUID
}

const rxTenderCount = 3

func rxAdmin(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), query, args...)
	require.NoError(t, err, query)
}

// rxSeed gives a tenant three Tenders with a Deliverable and a Section each, the four kinds of record and two outcome
// records on the first Tender and on a Tender that was purged.
func rxSeed(t *testing.T) rxTenant {
	t.Helper()
	x := rxTenant{id: uuid.New(), dept: uuid.New(), submission: uuid.New(), response: uuid.New(), decision: uuid.New(),
		approval: uuid.New(), outcome: uuid.New(), purged: uuid.New(), outcomeSeq: 99}
	pool := tenantPool(t, postgres.RoleApp)
	for range rxTenderCount {
		x.tenders = append(x.tenders, uuid.New())
	}
	slices.SortFunc(x.tenders, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	for i, tender := range x.tenders {
		require.NoError(t, insertTender(asTenant(x.id), pool, tender, x.id))
		x.head = append(x.head, int64(10+i))
		rxAdmin(t, `INSERT INTO chain_head (tenant_id, chain_key, last_seq, last_hash) VALUES ($1, $2, $3, repeat('1', 64))`, x.id, tender, x.head[i])
		stage := insertStage(t, x.id, tender, "bid_preparation", false)
		deliverable, section := uuid.New(), uuid.New()
		rxAdmin(t, `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version, eligibility,
			owning_department_id, contributing_department_ids) VALUES ($1, $2, $3, $4, 'offer', 'Offer', 'v1', 'generatable', $5, $6::text[]::uuid[])`,
			deliverable, x.id, tender, stage, x.dept, []string{uuid.NewString()})
		rxAdmin(t, `INSERT INTO section (id, tenant_id, deliverable_id, tender_id, position, title, tiers) VALUES ($1, $2, $3, $4, 1, 'Scope', '{1}')`,
			section, x.id, deliverable, tender)
		x.deliverables = append(x.deliverables, deliverable)
		x.sections = append(x.sections, section)
	}
	rxAdmin(t, `UPDATE tender SET sector = 'infrastructure', region = 'gcc', estimated_value = 100000.50, estimated_value_currency = 'AED',
		bd_owner_user_id = $2, shared_department_ids = $3::text[]::uuid[], state = 'assessing' WHERE id = $1`,
		x.tenders[0], uuid.New(), []string{x.dept.String()})
	rxAdmin(t, `UPDATE tender SET restricted = true WHERE id = $1`, x.tenders[1])

	first := x.tenders[0]
	x.submission = insertSubmission(t, x.id, first, "client_letter", time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	rxAdmin(t, `INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at, recorded_by_subject_id, requested_valid_until)
		VALUES ($1, $2, $3, 'validity_extension_request', now(), $4, '2027-05-20')`, x.response, x.id, first, uuid.New())
	rxAdmin(t, `INSERT INTO decision_record (id, tenant_id, tender_id, kind, outcome, state, deliverable_id, offer_round,
		accountable_subject_id, taken_at, auth_time, inputs, rationale_hash, canonical_hash, seal, seal_key_version, sealed_at, protected)
		VALUES ($1, $2, $3, 'price', 'approved', 'sealed', $4, 1, $5, now(), now(), '{}', 'h', 'c', '\x01', 1, now(), 'p')`,
		x.decision, x.id, first, x.deliverables[0], uuid.New())
	rxAdmin(t, `INSERT INTO artifact (id, tenant_id, deliverable_id, rendering_template, source_versions, rendered_object_key, rendered_hash)
		VALUES ($1, $2, $3, 'builtin:plain', '[]', 'r', 'rh')`, x.approval, x.id, x.deliverables[0])
	rxAdmin(t, `UPDATE artifact SET state = 'sealed', sealed_object_key = 's', sealed_hash = 'h', approver_subject_id = $2, auth_time = now(),
		sealing_key_version = 1, sealed_at = now() WHERE id = $1`, x.approval, uuid.New())
	rxAdmin(t, `INSERT INTO tender_outcome (id, tenant_id, tender_id, chain_seq, final_state, closed_on, estimated_value, awarded_value, currency,
		bid_cost_amount, bid_cost_currency, competitors, bid_cost_by_category) VALUES ($1, $2, $3, $4, 'won', '2026-12-01', 100000.50, 90000, 'AED',
		5000.25, 'USD', '[{"name":"Rival","rank":2}]', '{"staff_time":"5000.25"}')`, x.outcome, x.id, first, x.outcomeSeq)
	rxAdmin(t, `INSERT INTO tender_outcome (id, tenant_id, tender_id, chain_seq, final_state, closed_on) VALUES ($1, $2, $3, 3, 'lapsed', '2026-11-01')`,
		x.purged, x.id, uuid.New())
	return x
}

// rxAPI is the real router at release phase 2, where the export is registered, over the real stores.
func rxAPI(t *testing.T) *httpAPI {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	routes := lifecyclehttp.Routes(lifecyclehttp.Services{
		Reporting: svclc.NewReporting(postgres.NewTransactor(pool), pglc.NewStore(pool), pgauth.NewStore(pool), pgcomm.NewStore(pool)),
		Callers:   lifecyclehttp.Callers{Operator: httpOperator, TenderReporting: rxReporting},
	})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 2, RequestDeadline: time.Minute, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: routes,
	})
	require.NoError(t, err)
	return &httpAPI{t: t, router: router}
}

func rxHeaders(tenant uuid.UUID, principal string) http.Header {
	h := userHeaders(identity.Identity{TenantID: tenant, UserID: uuid.New()})
	h.Set("x-user-id", identity.SystemUser)
	h.Set("x-tenant-roles", identity.SystemUser)
	h.Set("x-forwarded-client-cert", "By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://"+principal)
	return h
}

func rxGet(a *httpAPI, tenant uuid.UUID, query string) *apiResponse {
	return a.send(rxHeaders(tenant, rxReporting), http.MethodGet, "/api/v1/internal/tenants/"+tenant.String()+"/reporting-export?"+query, nil)
}

// rxAll reads every page of the kind, limit items at a time, and returns the items in the order served with the number of
// pages read.
func rxAll(t *testing.T, a *httpAPI, tenant uuid.UUID, kind string, limit int) ([]map[string]any, int) {
	t.Helper()
	var items []map[string]any
	cursor := ""
	for pages := 1; pages <= 20; pages++ {
		q := url.Values{"kind": {kind}, "limit": {strconv.Itoa(limit)}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		r := rxGet(a, tenant, q.Encode()).ok(t, http.StatusOK)
		assert.Equal(t, kind, r.JSON(t)["kind"])
		items = append(items, r.Items(t)...)
		if cursor = r.Next(t); cursor == "" {
			r.lastPage(t)
			return items, pages
		}
	}
	require.Fail(t, "the export did not end within 20 pages")
	return nil, 0
}

func rxStrings(items []map[string]any, field string) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i], _ = it[field].(string)
	}
	return out
}

func rxIDs(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

func TestRxExportTendersPageByIdWithTheChainSequence(t *testing.T) {
	a := rxAPI(t)
	x, other := rxSeed(t), rxSeed(t)
	dbNow := func() time.Time {
		var at time.Time
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&at))
		return at
	}
	before := dbNow()

	first := rxGet(a, x.id, "kind=tender&limit=2").ok(t, http.StatusOK)
	after := dbNow()
	asOf, err := time.Parse(time.RFC3339Nano, first.JSON(t)["as_of"].(string))
	require.NoError(t, err)
	assert.False(t, asOf.Before(before) || asOf.After(after), "as_of is the database's time of the page's snapshot")
	assert.NotEmpty(t, first.Next(t), "a page that is full and followed by another answers a cursor")

	items, pages := rxAll(t, a, x.id, "tender", 2)
	assert.Equal(t, 2, pages)
	assert.Equal(t, rxIDs(x.tenders), rxStrings(items, "tender_id"), "every Tender of the tenant once, ordered by id, and no Tender of another tenant")
	for i, it := range items {
		assert.EqualValues(t, x.head[i], it["chain_seq"], "the last sequence of the Tender's chain")
	}
	got := items[0]
	assert.Equal(t, "assessing", got["state"])
	assert.Equal(t, "infrastructure", got["sector"])
	assert.Equal(t, "gcc", got["region"])
	assert.Equal(t, "100000.50", got["estimated_value"])
	assert.Equal(t, "AED", got["estimated_value_currency"])
	assert.Equal(t, false, got["restricted"])
	assert.Equal(t, []any{x.dept.String()}, got["shared_department_ids"])
	assert.NotEmpty(t, got["bd_owner_user_id"])
	assert.Nil(t, got["held_from_state"])
	assert.Nil(t, got["terminal_at"])
	assert.Equal(t, []any{}, items[1]["shared_department_ids"], "an empty department list is an array, not null")
	assert.Equal(t, true, items[1]["restricted"])
	assert.Equal(t, false, items[2]["restricted"])

	otherItems, _ := rxAll(t, a, other.id, "tender", 500)
	assert.Equal(t, rxIDs(other.tenders), rxStrings(otherItems, "tender_id"))
}

func TestRxExportDeliverablesAndSectionsCarryTheChainSequenceOfTheirTender(t *testing.T) {
	a := rxAPI(t)
	x := rxSeed(t)
	seq := map[string]int64{}
	for i, tender := range x.tenders {
		seq[tender.String()] = x.head[i]
	}
	owner := uuid.New()
	_, err := admin(t).Exec(context.Background(), `UPDATE deliverable SET owner_user_id = $2, due_at = '2026-06-01T08:00:00Z' WHERE tenant_id = $1`,
		x.id, owner)
	require.NoError(t, err)

	deliverables, _ := rxAll(t, a, x.id, "deliverable", 2)
	assert.True(t, slices.IsSorted(rxStrings(deliverables, "deliverable_id")), "ordered by id")
	assert.ElementsMatch(t, rxIDs(x.deliverables), rxStrings(deliverables, "deliverable_id"))
	for _, it := range deliverables {
		assert.EqualValues(t, seq[it["tender_id"].(string)], it["chain_seq"])
		assert.Equal(t, "offer", it["deliverable_key"])
		assert.Equal(t, x.dept.String(), it["owning_department_id"])
		assert.Len(t, it["contributing_department_ids"], 1)
		assert.Equal(t, "not_started", it["state"])
		assert.Nil(t, it["package_id"])
		assert.Equal(t, owner.String(), it["owner_user_id"])
		assert.Equal(t, "2026-06-01T08:00:00Z", it["due_at"])
	}

	sections, _ := rxAll(t, a, x.id, "section", 2)
	assert.True(t, slices.IsSorted(rxStrings(sections, "section_id")), "ordered by id")
	assert.ElementsMatch(t, rxIDs(x.sections), rxStrings(sections, "section_id"))
	for _, it := range sections {
		assert.EqualValues(t, seq[it["tender_id"].(string)], it["chain_seq"])
		assert.NotEmpty(t, it["section_state"])
		assert.NotEmpty(t, it["deliverable_id"])
	}
}

func TestRxExportRecordsCoverTheFourRecordTypesAcrossPages(t *testing.T) {
	a := rxAPI(t)
	x, other := rxSeed(t), rxSeed(t)

	items, pages := rxAll(t, a, x.id, "record", 3)
	assert.Equal(t, 2, pages)
	require.Len(t, items, 4, "the tenant's own records only")
	assert.True(t, slices.IsSorted(rxStrings(items, "record_id")), "ordered by id across the four record types")
	byType := map[string]map[string]any{}
	for _, it := range items {
		byType[it["record_type"].(string)] = it
		assert.Equal(t, x.tenders[0].String(), it["tender_id"])
		assert.EqualValues(t, x.head[0], it["chain_seq"])
	}
	require.Len(t, byType, 4)
	assert.Equal(t, x.submission.String(), byType["submission"]["record_id"])
	assert.Equal(t, "client_letter", byType["submission"]["kind"])
	assert.Nil(t, byType["submission"]["state"])
	assert.Equal(t, x.response.String(), byType["response"]["record_id"])
	assert.Equal(t, "validity_extension_request", byType["response"]["kind"])
	assert.Equal(t, x.decision.String(), byType["decision"]["record_id"])
	assert.Equal(t, "price", byType["decision"]["kind"])
	assert.Equal(t, "sealed", byType["decision"]["state"])
	assert.Equal(t, x.deliverables[0].String(), byType["decision"]["deliverable_id"])
	assert.Equal(t, x.approval.String(), byType["approval"]["record_id"])
	assert.Nil(t, byType["approval"]["kind"], "an approval has no kind")
	assert.Equal(t, "sealed", byType["approval"]["state"])
	assert.Equal(t, x.deliverables[0].String(), byType["approval"]["deliverable_id"])

	otherItems, _ := rxAll(t, a, other.id, "record", 500)
	assert.Len(t, otherItems, 4)
	assert.NotContains(t, rxStrings(otherItems, "record_id"), x.submission.String())
}

func TestRxExportOutcomesKeepTheStoredChainSequenceAndTheOutcomeOfAPurgedTender(t *testing.T) {
	a := rxAPI(t)
	x := rxSeed(t)

	items, pages := rxAll(t, a, x.id, "outcome", 1)
	assert.Equal(t, 2, pages)
	require.Len(t, items, 2, "the outcome of a Tender that no longer exists stays in the export")
	byID := map[string]map[string]any{}
	for _, it := range items {
		byID[it["outcome_id"].(string)] = it
	}
	won := byID[x.outcome.String()]
	require.NotNil(t, won)
	assert.EqualValues(t, x.outcomeSeq, won["chain_seq"], "the sequence stored on the record, not the chain head's")
	assert.Equal(t, x.tenders[0].String(), won["tender_id"])
	assert.Equal(t, "won", won["final_state"])
	assert.Equal(t, "2026-12-01", won["closed_on"])
	assert.Equal(t, "90000.00", won["awarded_value"])
	assert.Equal(t, "AED", won["currency"])
	assert.Equal(t, "5000.25", won["bid_cost_amount"])
	assert.Equal(t, "USD", won["bid_cost_currency"], "the bid cost keeps its own currency")
	assert.Equal(t, map[string]any{"staff_time": "5000.25"}, won["bid_cost_by_category"])
	assert.Nil(t, won["withdrawn_by"])
	assert.Equal(t, []any{map[string]any{"name": "Rival", "rank": float64(2)}}, won["competitors"])
	assert.Nil(t, won["reason_category"])
	assert.Equal(t, false, won["restricted"])

	purged := byID[x.purged.String()]
	require.NotNil(t, purged)
	assert.Equal(t, "lapsed", purged["final_state"])
	assert.EqualValues(t, 3, purged["chain_seq"])
	assert.Equal(t, []any{}, purged["competitors"])
	assert.Nil(t, purged["bid_cost_currency"])
	assert.Nil(t, purged["bid_cost_by_category"], "a record with no category amount exports null")
}

func TestRxExportOfATenantWithNoRowsIsAnEmptyLastPage(t *testing.T) {
	a := rxAPI(t)
	tenant := uuid.New()
	for _, kind := range []string{"tender", "deliverable", "section", "record", "outcome"} {
		r := rxGet(a, tenant, "kind="+kind).ok(t, http.StatusOK)
		assert.Empty(t, r.Items(t), kind)
		r.lastPage(t)
	}
}

func TestRxExportExchangeRatesIsTheOneItemOfTheSettingsRow(t *testing.T) {
	a := rxAPI(t)
	tenant := uuid.New()

	none := rxGet(a, tenant, "kind=exchange_rates").ok(t, http.StatusOK)
	require.Len(t, none.Items(t), 1, "a tenant with no settings row still answers its one item (§7.6.13 item 2)")
	assert.Equal(t, map[string]any{"base_currency": nil, "rates": []any{}, "settings_version": float64(0), "changed_at": nil}, none.Items(t)[0])
	none.lastPage(t)

	rxAdmin(t, `INSERT INTO tenant_settings (tenant_id, base_currency, exchange_rates, record_version) VALUES ($1, 'AED',
		'[{"currency":"USD","rate":"3.6725","as_of":"2026-12-19","source":"Finance"}]', 5)`, tenant)
	var changed time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT updated_at FROM tenant_settings WHERE tenant_id = $1`, tenant).Scan(&changed))

	set := rxGet(a, tenant, "kind=exchange_rates&limit=1&cursor="+web.EncodeID(uuid.New())).ok(t, http.StatusOK)
	items := set.Items(t)
	require.Len(t, items, 1, "the cursor and the limit change nothing")
	assert.Equal(t, "AED", items[0]["base_currency"])
	assert.Equal(t, []any{map[string]any{"currency": "USD", "rate": "3.6725", "as_of": "2026-12-19"}}, items[0]["rates"], "no source text")
	assert.Equal(t, float64(5), items[0]["settings_version"])
	got, err := time.Parse(time.RFC3339Nano, items[0]["changed_at"].(string))
	require.NoError(t, err)
	assert.True(t, changed.Equal(got), "changed_at is the row's own update time: %s against %s", got, changed)
	set.lastPage(t)
}

func TestRxExportRefusals(t *testing.T) {
	a := rxAPI(t)
	tenant := uuid.New()
	get := func(h http.Header, query string) *apiResponse {
		return a.send(h, http.MethodGet, "/api/v1/internal/tenants/"+tenant.String()+"/reporting-export?"+query, nil)
	}
	get(rxHeaders(tenant, httpOperator), "kind=tender").refused(t, http.StatusForbidden, "CALLER_NOT_ADMITTED")
	person := rxHeaders(tenant, rxReporting)
	person.Set("x-user-id", uuid.NewString())
	person.Set("x-tenant-roles", identity.RoleTenderAdmin)
	get(person, "kind=tender").refused(t, http.StatusUnauthorized, "IDENTITY_MISSING")
	noRole := rxHeaders(tenant, rxReporting)
	noRole.Set("x-tenant-roles", identity.RoleTenderAdmin)
	get(noRole, "kind=tender").refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	get(rxHeaders(uuid.New(), rxReporting), "kind=tender").refused(t, http.StatusForbidden, "TENANT_PATH_MISMATCH")

	ok := rxHeaders(tenant, rxReporting)
	get(ok, "").refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	get(ok, "kind=vendor").refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	get(ok, "kind=tender&limit=0").refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	get(ok, "kind=tender&limit=501").refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	get(ok, "kind=tender&cursor=not-a-cursor").refused(t, http.StatusBadRequest, "INVALID_CURSOR")
}

// The page of a kind is read in one repeatable-read, read-only transaction (LLD §7.6.13 step 3): a row committed by
// another connection after the first read stays out of the second, and a write is refused.
func TestRxSnapshotIgnoresACommitAfterItsFirstRead(t *testing.T) {
	x := rxSeed(t)
	pool := tenantPool(t, postgres.RoleApp)
	tx, store := postgres.NewTransactor(pool), pglc.NewStore(pool)
	late := uuid.New()

	writer := tenantPool(t, postgres.RoleApp)
	var first, second int
	err := tx.RunSnapshot(asTenant(x.id), func(ctx context.Context) error {
		rows, err := store.ExportTenders(ctx, x.id, nil, 100)
		require.NoError(t, err)
		first = len(rows)
		require.NoError(t, insertTender(asTenant(x.id), writer, late, x.id), "another connection commits a Tender")
		rxAdmin(t, `INSERT INTO chain_head (tenant_id, chain_key, last_seq, last_hash) VALUES ($1, $2, 1, repeat('1', 64))`, x.id, late)
		rows, err = store.ExportTenders(ctx, x.id, nil, 100)
		require.NoError(t, err)
		second = len(rows)
		_, err = store.Insert(ctx, uuid.New(), x.id, lifecycle.NewTender{Title: "Written in a snapshot"}, time.Now())
		return err
	})
	assert.ErrorContains(t, err, "read-only", "the snapshot transaction is read-only")
	assert.Equal(t, rxTenderCount, first)
	assert.Equal(t, first, second, "the second read sees the snapshot of the first")

	after, err := store.ExportTenders(asTenant(x.id), x.id, nil, 100)
	require.NoError(t, err)
	assert.Len(t, after, rxTenderCount+1, "outside the snapshot the new Tender is read")
}

func TestRxExportStartsAfterACursorThatNamesNoRow(t *testing.T) {
	a := rxAPI(t)
	x := rxSeed(t)
	// The next id above the first Tender's, which names no row.
	between := x.tenders[0]
	for i := len(between) - 1; i >= 0; i-- {
		between[i]++
		if between[i] != 0 {
			break
		}
	}
	require.NotContains(t, x.tenders, between)

	page := rxGet(a, x.id, "kind=tender&cursor="+web.EncodeID(between)).ok(t, http.StatusOK)

	assert.Equal(t, rxIDs(x.tenders[1:]), rxStrings(page.Items(t), "tender_id"), "§7.6.13 the ids that sort after the cursor")
}
