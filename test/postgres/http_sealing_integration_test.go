//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sealinghttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// decisionsHTTP is the Decisions service of the decision env behind the real router.
type decisionsHTTP struct {
	*decisionEnv
	api *httpAPI
}

func newDecisionsHTTP(t *testing.T, approvals string) *decisionsHTTP {
	t.Helper()
	e := newDecisionEnv(t, approvals)
	return &decisionsHTTP{decisionEnv: e, api: newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Decisions: e.svc}))}
}

func (e *decisionsHTTP) path(parts ...string) string {
	p := "/api/v1/tenders/" + e.tender.String() + "/decisions"
	for _, s := range parts {
		p += "/" + s
	}
	return p
}

// twoSlotBidOver sets up the bid rules of twoSlotBid (the engineering reviewer and the board) and takes the decision through the route.
func (e *decisionsHTTP) twoSlotBidOver(t *testing.T) map[string]any {
	t.Helper()
	return e.twoSlotBidWith(t, uuid.NewString())
}

func (e *decisionsHTTP) twoSlotBidWith(t *testing.T, key string) map[string]any {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits) VALUES ($1, $2)`+limitsUpsert, e.id.TenantID,
		`[{"decision_kind":"bid","min_risk_score":0,"approver_role":"board"}]`)
	require.NoError(t, err)
	insertRiskProfile(t, e.id.TenantID, e.tender, "40.00")
	return e.api.do(e.id, http.MethodPost, e.path(), map[string]any{"kind": "bid", "outcome": "bid", "rationale": "Strong fit with our pipeline."},
		"Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
}

func (e *decisionsHTTP) bidWith(key string) *apiResponse {
	return e.api.do(e.id, http.MethodPost, e.path(), map[string]any{"kind": "bid", "outcome": "bid", "rationale": "Strong fit with our pipeline."},
		"Idempotency-Key", key)
}

func TestDecisionRoute_SameKeyWhileTheFirstRequestSigns_Answers409InFlight(t *testing.T) {
	e := newDecisionsHTTP(t, "")
	key := uuid.NewString()
	var second *apiResponse
	e.keys.onSign = func() { second = e.bidWith(key) }

	first := e.bidWith(key)

	require.NotNil(t, second, "the second request was sent while the first was in its seal call")
	second.refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")
	created := first.ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "sealed", created["state"])
	assert.Equal(t, 1, e.keys.signs, "the second request signed nothing")
	assert.Equal(t, 1, sealingDecisionRows(t, e.tender))
	assert.Equal(t, created["id"], e.bidWith(key).ok(t, http.StatusCreated).JSON(t)["id"], "a later retry replays the first answer")
}

func TestDecisionRoute_SameKeyWhileTheFirstRequestCommits_WaitsAndReplaysTheFirstAnswer(t *testing.T) {
	e := newDecisionsHTTP(t, "")
	keys := &sealingParkedClaim{IdempotencyStore: pgidem.NewStore(), entered: make(chan struct{}), release: make(chan struct{})}
	e.released.IdempotencyStore = keys
	// Armed during the signature, so the claim that parks is the one of the effect transaction, not the lease claim.
	e.keys.onSign = func() { keys.armed.Store(true) }
	key := uuid.NewString()
	var running sync.WaitGroup
	release := sync.OnceFunc(func() { close(keys.release) })
	t.Cleanup(func() {
		release()
		running.Wait()
	})
	send := func() <-chan *apiResponse {
		out := make(chan *apiResponse, 1)
		running.Add(1)
		go func() {
			defer running.Done()
			out <- e.bidWith(key)
		}()
		return out
	}
	answer := func(from <-chan *apiResponse, who string) *apiResponse {
		select {
		case res := <-from:
			return res
		case <-time.After(30 * time.Second):
			t.Fatalf("the %s request was not answered", who)
			return nil
		}
	}

	firstAnswer := send()
	select {
	case <-keys.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the first request did not reach its effect transaction")
	}
	secondAnswer := send()
	watcher := admin(t)
	require.Eventually(t, func() bool {
		var waiting int
		err := watcher.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))
			AND wait_event_type = 'Lock' AND query LIKE '%idempotency_key%'`, keys.pid).Scan(&waiting)
		return err == nil && waiting == 1
	}, 30*time.Second, 5*time.Millisecond, "the second request waits on the key row the first one holds (§10.3 rule 4)")
	select {
	case res := <-secondAnswer:
		t.Fatalf("the second request was answered while the first held the key: %d %s", res.Status, res.Body)
	default:
	}

	release()
	first, second := answer(firstAnswer, "first"), answer(secondAnswer, "second")

	created := first.ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "sealed", created["state"])
	assert.Equal(t, created, second.ok(t, http.StatusCreated).JSON(t), "the second request replays the first answer, not IDEMPOTENCY_KEY_IN_FLIGHT")
	assert.Equal(t, 1, e.keys.signs, "the second request signed nothing")
	assert.Equal(t, 1, sealingDecisionRows(t, e.tender))
}

func TestDecisionRoutesTakeApproveAndSeal(t *testing.T) {
	e := newDecisionsHTTP(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
	takeKey := uuid.NewString()
	d := e.twoSlotBidWith(t, takeKey)
	assert.Equal(t, "bid", d["kind"])
	assert.Equal(t, "awaiting_approval", d["state"])
	assert.Equal(t, e.id.UserID.String(), d["accountable_user_id"])
	assert.Equal(t, "Strong fit with our pipeline.", d["rationale"])
	assert.Nil(t, d["canonical_hash"], "a decision that waits for approval has no seal")
	slots := d["slots"].([]any)
	require.Len(t, slots, 2, "the profile's approver and the board of the risk limit")
	assert.Equal(t, []any{}, slots[0].(map[string]any)["warnings"], "a slot with no warning lists an empty array")
	id := d["id"].(string)

	// The same key answers the same decision; another kind while this one waits is refused.
	replayed := e.api.do(e.id, http.MethodPost, e.path(), map[string]any{"kind": "bid", "outcome": "bid", "rationale": "Strong fit with our pipeline."},
		"Idempotency-Key", takeKey).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, id, replayed["id"], "the same key answers the same decision")
	e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": "bid", "outcome": "bid", "rationale": "Again."}).
		refused(t, http.StatusConflict, "DECISION_ALREADY_TAKEN")
	e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": "bid", "outcome": "bid", "rationale": "Again.", "extra": 1}).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	got := e.api.do(e.id, http.MethodGet, e.path(id), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, id, got["id"])
	assert.EqualValues(t, d["record_version"], got["record_version"])
	e.api.do(e.id, http.MethodGet, e.path(uuid.NewString()), nil).refused(t, http.StatusNotFound, "DECISION_NOT_FOUND")

	list := e.api.do(e.id, http.MethodGet, e.path()+"?kind=bid&state=awaiting_approval", nil).ok(t, http.StatusOK)
	require.Len(t, list.Items(t), 1)
	assert.Empty(t, e.api.do(e.id, http.MethodGet, e.path()+"?state=sealed", nil).ok(t, http.StatusOK).Items(t))
	assert.Empty(t, list.Next(t))

	// The approvers see the waiting slots and the count.
	eng := e.approver(nil, identity.LevelApprover)
	board := e.approver([]string{"board"}, identity.LevelNone)
	waiting := e.api.do(board, http.MethodGet, "/api/v1/decisions/waiting-on-me", nil).ok(t, http.StatusOK)
	require.NotEmpty(t, waiting.Items(t))
	item := waiting.Items(t)[0]
	assert.Equal(t, "/api/v1/tenders/"+e.tender.String()+"/decisions/"+item["decision_id"].(string)+"/approvals", item["approve_path"])
	assert.Equal(t, "board", item["approver_role"])
	assert.Empty(t, waiting.Next(t))
	count := e.api.do(board, http.MethodGet, "/api/v1/decisions/waiting-on-me/count", nil).ok(t, http.StatusOK).JSON(t)
	assert.EqualValues(t, len(waiting.Items(t)), count["waiting"])

	// The last approval seals the decision.
	rv := d["record_version"]
	e.api.keyed(eng, http.MethodPost, e.path(id, "approvals"), map[string]any{}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	first := e.api.keyed(eng, http.MethodPost, e.path(id, "approvals"), map[string]any{"record_version": rv}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "awaiting_approval", first["state"], "an approval that leaves a slot open seals nothing")
	assert.NotNil(t, first["slots"].([]any)[0].(map[string]any)["approved_by_user_id"])
	sealed := e.api.keyed(board, http.MethodPost, e.path(id, "approvals"), map[string]any{"record_version": rv}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "sealed", sealed["state"])
	assert.NotNil(t, sealed["canonical_hash"])
	assert.EqualValues(t, 3, sealed["seal_key_version"])
	assert.NotNil(t, sealed["sealed_at"])
	e.api.keyed(board, http.MethodPost, e.path(id, "approvals"), map[string]any{"record_version": rv}).refused(t, http.StatusConflict, "DECISION_NOT_AWAITING_APPROVAL")
	assert.Empty(t, e.api.do(board, http.MethodGet, "/api/v1/decisions/waiting-on-me", nil).ok(t, http.StatusOK).Items(t), "a sealed decision waits for no one")
}

func TestDecisionApprovalRoute_RecordVersionOutOfRange_Answers409(t *testing.T) {
	cases := []struct {
		name    string
		version int64
	}{
		{"zero", 0},
		{"a negative number", -1},
		{"the largest int64", math.MaxInt64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionsHTTP(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
			d := e.twoSlotBidOver(t)
			id := d["id"].(string)
			eng := e.approver(nil, identity.LevelApprover)

			e.api.keyed(eng, http.MethodPost, e.path(id, "approvals"), map[string]any{"record_version": tc.version}).
				refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
			got := e.api.do(e.id, http.MethodGet, e.path(id), nil).ok(t, http.StatusOK).JSON(t)
			require.Len(t, got["slots"], 2, "the board's two slots are still open")
			for _, sl := range got["slots"].([]any) {
				assert.Nil(t, sl.(map[string]any)["approved_by_user_id"], "no range check, so the version only fails the comparison and fills nothing")
			}
		})
	}
}

func TestDecisionRoutes_ReasonCategoryNotAToken_Answers422(t *testing.T) {
	e := newDecisionsHTTP(t, "")
	for _, category := range []string{"", "a" + strings.Repeat("b", 64), "Not-A-Token", "bad\u0001token"} {
		e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": "no_bid", "outcome": "no_bid", "rationale": "Out of scope.", "reason_category": category}).
			refused(t, http.StatusUnprocessableEntity, "REASON_CATEGORY_INVALID")
	}
	assert.Zero(t, sealingDecisionRows(t, e.tender), "no refused request stored a decision")
}

func TestDecisionRoutesCancelAndPage(t *testing.T) {
	e := newDecisionsHTTP(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
	first := e.twoSlotBidOver(t)
	id := first["id"].(string)
	rv := first["record_version"]

	other := e.id
	other.UserID = uuid.New()
	e.api.keyed(other, http.MethodPost, e.path(id, "cancel"), map[string]any{"record_version": rv}).refused(t, http.StatusForbidden, "NOT_DECISION_AUTHOR")
	e.api.keyed(e.id, http.MethodPost, e.path(id, "cancel"), map[string]any{}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.keyed(e.id, http.MethodPost, e.path(id, "cancel"), map[string]any{"record_version": 99}).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	key := uuid.NewString()
	cancelled := e.api.do(e.id, http.MethodPost, e.path(id, "cancel"), map[string]any{"record_version": rv}, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "cancelled", cancelled["state"])
	assert.Equal(t, "withdrawn_by_author", cancelled["cancel_reason"])
	assert.Equal(t, e.id.UserID.String(), cancelled["cancelled_by_user_id"])
	assert.NotNil(t, cancelled["cancelled_at"])
	assert.Len(t, cancelled["slots"], 2, "a cancelled decision keeps its slots")
	replay := e.api.do(e.id, http.MethodPost, e.path(id, "cancel"), map[string]any{"record_version": rv}, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, cancelled["cancelled_at"], replay["cancelled_at"], "the same key replays the cancellation")

	again := e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": "bid", "outcome": "bid", "rationale": "Second try."}).ok(t, http.StatusCreated).JSON(t)
	assert.NotEqual(t, id, again["id"], "a cancelled decision is taken again as a new one")

	page := e.api.do(e.id, http.MethodGet, e.path()+"?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	require.NotEmpty(t, page.Next(t), "a full page names the next one")
	rest := e.api.do(e.id, http.MethodGet, e.path()+"?limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, rest.Items(t), 1)
	rest.lastPage(t)
	assert.ElementsMatch(t, []any{id, again["id"]}, []any{page.Items(t)[0]["id"], rest.Items(t)[0]["id"]})

	waiting := e.api.do(e.approver(nil, identity.LevelApprover), http.MethodGet, "/api/v1/decisions/waiting-on-me?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, waiting.Items(t), 1)
	assert.Empty(t, waiting.Next(t), "one open slot of the live decision fits on one page")
}

func TestWaitingOnMeRoutePages(t *testing.T) {
	e := newDecisionsHTTP(t, `{"withdraw":[{"department_id":"`+engDept.String()+`","role_level":"approver"},`+
		`{"department_id":"`+engDept.String()+`","role_level":"approver"}]}`)
	d := e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": "withdraw", "outcome": "withdraw", "rationale": "Pulling out."}).
		ok(t, http.StatusCreated).JSON(t)
	eng := e.approver(nil, identity.LevelApprover)
	first := e.api.do(eng, http.MethodGet, "/api/v1/decisions/waiting-on-me?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, first.Items(t), 1)
	require.NotEmpty(t, first.Next(t))
	second := e.api.do(eng, http.MethodGet, "/api/v1/decisions/waiting-on-me?limit=1&cursor="+url.QueryEscape(first.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, second.Items(t), 1)
	assert.Empty(t, second.Next(t))
	assert.Nil(t, second.JSON(t)["next_cursor"], "the last page answers a null next_cursor (§5.1)")
	assert.Contains(t, second.JSON(t), "next_cursor")
	e.api.do(eng, http.MethodGet, "/api/v1/decisions/waiting-on-me?limit=51", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	slots := d["slots"].([]any)
	assert.ElementsMatch(t, []any{slots[0].(map[string]any)["id"], slots[1].(map[string]any)["id"]},
		[]any{first.Items(t)[0]["slot_id"], second.Items(t)[0]["slot_id"]})
}

// artifactsHTTP is the artifact service of the approval env behind the real router.
type artifactsHTTP struct {
	*approvalEnv
	api *httpAPI
}

func newArtifactsHTTP(t *testing.T) *artifactsHTTP {
	t.Helper()
	e := newApprovalEnv(t)
	return &artifactsHTTP{approvalEnv: e, api: newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Artifacts: e.svc}))}
}

func (e *artifactsHTTP) deliverablePath(parts ...string) string {
	p := "/api/v1/tenders/" + e.tender.String() + "/deliverables/" + e.deliverable.String()
	for _, s := range parts {
		p += "/" + s
	}
	return p
}

func (e *artifactsHTTP) artifactPath(id any, parts ...string) string {
	p := "/api/v1/tenders/" + e.tender.String() + "/artifacts/" + id.(string)
	for _, s := range parts {
		p += "/" + s
	}
	return p
}

func TestArtifactRenderRoute_SectionTextTheFontCannotShow_Answers422AndStoresNothing(t *testing.T) {
	e := newArtifactsHTTP(t)
	var objectKey string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT v.object_key FROM section s JOIN content_version v ON v.id = s.current_content_version_id
		WHERE s.deliverable_id = $1 AND s.skeleton_entry_key = 'scope'`, e.deliverable).Scan(&objectKey))
	latin := e.objects.objects[objectKey]
	e.objects.put(objectKey, []byte("vault:v1:"+base64.StdEncoding.EncodeToString([]byte("Payment عقد within 30 days: 合同"))))
	objects := func() int { e.objects.mu.Lock(); defer e.objects.mu.Unlock(); return len(e.objects.objects) }
	artifacts := func() int {
		var n int
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM artifact WHERE deliverable_id = $1`, e.deliverable).Scan(&n))
		return n
	}
	writes, storedObjects, storedArtifacts := tenderWrites(t, e.tender), objects(), artifacts()
	before := writes()
	key := uuid.NewString()

	got := e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil, "Idempotency-Key", key)

	got.refused(t, http.StatusUnprocessableEntity, "ARTIFACT_CHARACTER_UNSUPPORTED")
	assert.Contains(t, got.JSON(t)["detail"], "U+5408", "the first character the font cannot show, as a code point")
	assert.Contains(t, got.JSON(t)["detail"], "Section", "the Section that holds it")
	assert.Equal(t, before, writes(), "no evidence entry or event")
	assert.Equal(t, storedObjects, objects(), "no rendered object")
	assert.Equal(t, storedArtifacts, artifacts(), "the live artifact stays")

	e.objects.put(objectKey, latin)
	e.api.keyed(e.id, http.MethodPost, e.deliverablePath("artifacts"), nil).ok(t, http.StatusCreated)
}

func TestArtifactRoutesListRenderAndRead(t *testing.T) {
	e := newArtifactsHTTP(t)
	list := e.api.do(e.id, http.MethodGet, e.deliverablePath("artifacts"), nil).ok(t, http.StatusOK)
	require.Len(t, list.Items(t), 1)
	live := list.Items(t)[0]
	assert.Equal(t, e.artifact.String(), live["id"])
	assert.Equal(t, "rendered", live["state"])
	assert.Equal(t, "/api/v1/tenders/"+e.tender.String()+"/artifacts/"+e.artifact.String()+"/content", live["download_url"], "a live artifact names its content route")
	assert.NotEmpty(t, live["source_versions"])
	list.lastPage(t)
	assert.Empty(t, e.api.do(e.id, http.MethodGet, e.deliverablePath("artifacts")+"?state=voided", nil).ok(t, http.StatusOK).Items(t))
	e.api.do(e.id, http.MethodGet, e.deliverablePath("artifacts")+"?state=lost", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/deliverables/"+uuid.NewString()+"/artifacts", nil).
		refused(t, http.StatusNotFound, "DELIVERABLE_NOT_FOUND")

	got := e.api.do(e.id, http.MethodGet, e.artifactPath(live["id"]), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, live["rendered_hash"], got["rendered_hash"])
	content := e.api.do(e.id, http.MethodGet, e.artifactPath(live["id"], "content"), nil).ok(t, http.StatusOK)
	assert.Equal(t, "application/pdf", content.Header.Get("Content-Type"))
	assert.Equal(t, "attachment; filename="+e.artifact.String()+".pdf", content.Header.Get("Content-Disposition"))
	assert.Equal(t, "%PDF", string(content.Body[:4]), "the decrypted rendered PDF")
	e.api.do(e.id, http.MethodGet, e.artifactPath(uuid.NewString()), nil).refused(t, http.StatusNotFound, "ARTIFACT_NOT_FOUND")
	e.api.do(e.id, http.MethodGet, e.artifactPath(uuid.NewString(), "content"), nil).refused(t, http.StatusNotFound, "ARTIFACT_NOT_FOUND")

	// A render voids the live artifact, which then serves no bytes.
	key := uuid.NewString()
	fresh := e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.NotEqual(t, live["id"], fresh["id"])
	assert.Equal(t, "rendered", fresh["state"])
	assert.Equal(t, "builtin:plain", fresh["rendering_template"])
	replay := e.api.do(e.approver, http.MethodPost, e.deliverablePath("artifacts"), nil, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, fresh["id"], replay["id"], "the same key answers the first render")
	old := e.api.do(e.id, http.MethodGet, e.artifactPath(live["id"]), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "voided", old["state"])
	assert.Nil(t, old["download_url"], "a voided artifact names no content route")
	e.api.do(e.id, http.MethodGet, e.artifactPath(live["id"], "content"), nil).refused(t, http.StatusNotFound, "ARTIFACT_NOT_FOUND")
	e.api.keyed(e.preparator, http.MethodPost, e.deliverablePath("artifacts"), nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

	// A second render by another user leaves two artifacts on the Deliverable, which a page of one separates.
	second := e.api.keyed(e.id, http.MethodPost, e.deliverablePath("artifacts"), nil).ok(t, http.StatusCreated).JSON(t)
	page := e.api.do(e.id, http.MethodGet, e.deliverablePath("artifacts")+"?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	require.NotEmpty(t, page.Next(t), "a full page names the next one")
	rest := e.api.do(e.id, http.MethodGet, e.deliverablePath("artifacts")+"?limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, rest.Items(t), 1)
	assert.NotEqual(t, page.Items(t)[0]["id"], rest.Items(t)[0]["id"])
	rendered := e.api.do(e.id, http.MethodGet, e.deliverablePath("artifacts")+"?state=rendered", nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, rendered, 1, "a render voids the one before it")
	assert.Equal(t, second["id"], rendered[0]["id"])
	e.api.do(e.id, http.MethodPost, e.deliverablePath("artifacts"), nil).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
}

// sealingArtID is an artifact id that sorts below every UUIDv7 of this decade, so the env's own artifact is always the
// newest. The nonce keeps one test's ids from another's, and n orders them within the test.
func sealingArtID(nonce uuid.UUID, n uint16) uuid.UUID {
	var id uuid.UUID
	copy(id[9:14], nonce[:5])
	id[14], id[15] = byte(n>>8), byte(n)
	return id
}

// sealingArtInsert writes an artifact of the Deliverable straight in the state, as a sealed or voided one only. The
// state machine admits a new row only as rendered, and the Deliverable already holds its one rendered artifact.
func sealingArtInsert(t *testing.T, tenant, deliverable, id uuid.UUID, state string) {
	t.Helper()
	head := fmt.Sprintf(`INSERT INTO artifact (id, tenant_id, deliverable_id, rendering_template, source_versions, rendered_object_key,
		rendered_hash, state, sealed_object_key, sealed_hash, approver_subject_id, auth_time, sealing_key_version, sealed_at) VALUES ('%s', '%s', '%s',
		'builtin:plain', '[]', 'r', 'rh', `, id, tenant, deliverable)
	switch state {
	case "sealed":
		asReplica(t, head+fmt.Sprintf(`'sealed', 's', 'sealed-hash', '%s', now(), 1, now())`, uuid.New()))
	case "voided":
		asReplica(t, head+`'voided', NULL, NULL, NULL, NULL, NULL, NULL)`)
	default:
		t.Fatalf("state %q is not seeded", state)
	}
}

// sealingArtRows are three artifacts of the env's Deliverable, newest first: a sealed one, a voided one and a sealed one.
type sealingArtRows struct {
	nonce     uuid.UUID
	sealedNew uuid.UUID
	voided    uuid.UUID
	sealedOld uuid.UUID
}

func sealingArtSeed(t *testing.T, e *artifactsHTTP) sealingArtRows {
	t.Helper()
	nonce := uuid.New()
	rows := sealingArtRows{nonce: nonce, sealedNew: sealingArtID(nonce, 0x300), voided: sealingArtID(nonce, 0x200), sealedOld: sealingArtID(nonce, 0x100)}
	sealingArtInsert(t, e.id.TenantID, e.deliverable, rows.sealedNew, "sealed")
	sealingArtInsert(t, e.id.TenantID, e.deliverable, rows.voided, "voided")
	sealingArtInsert(t, e.id.TenantID, e.deliverable, rows.sealedOld, "sealed")
	return rows
}

func sealingArtPageIDs(t *testing.T, r *apiResponse) []string {
	t.Helper()
	var out []string
	for _, it := range r.Items(t) {
		out = append(out, it["id"].(string))
	}
	return out
}

func TestArtifactRoutesList_SealedArtifact_CarriesTheSealFields(t *testing.T) {
	e := newArtifactsHTTP(t)
	hash := e.api.do(e.approver, http.MethodGet, e.deliverablePath("approval-checks"), nil).ok(t, http.StatusOK).JSON(t)["rendered_hash"].(string)
	signer := e.signer()
	sealed := e.api.keyed(signer, http.MethodPost, e.deliverablePath("approval"),
		map[string]any{"artifact_id": e.artifact, "rendered_hash": hash, "outcome": "approved"}).ok(t, http.StatusOK).JSON(t)

	items := e.api.do(e.id, http.MethodGet, e.deliverablePath("artifacts"), nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, items, 1)
	got := items[0]
	assert.Equal(t, "sealed", got["state"])
	assert.Equal(t, sealed["sealed_hash"], got["sealed_hash"])
	assert.NotEmpty(t, got["sealed_hash"])
	assert.Equal(t, signer.UserID.String(), got["approver_user_id"])
	assert.Equal(t, engDept.String(), got["approver_department_id"])
	assert.Equal(t, sealed["sealed_at"], got["sealed_at"])
	assert.NotEmpty(t, got["sealed_at"])
	assert.Equal(t, sealed["auth_time"], got["auth_time"])
	assert.NotEmpty(t, got["auth_time"])
	assert.EqualValues(t, 3, got["sealing_key_version"])
}

func TestArtifactRoutesList_QueryShapes_AnswerThePageAsked(t *testing.T) {
	e := newArtifactsHTTP(t)
	rows := sealingArtSeed(t, e)
	all := []string{e.artifact.String(), rows.sealedNew.String(), rows.voided.String(), rows.sealedOld.String()}
	cases := []struct {
		name  string
		query string
		want  []string
		count int
		more  bool
	}{
		{"as many rows as the limit", "?limit=4", all, 4, false},
		{"an empty state", "?state=", all, 4, false},
		{"a limit with a plus sign above the rows", "?limit=%2B5", all, 4, false},
		{"a limit with a plus sign below the rows", "?limit=%2B2", nil, 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page := e.api.do(e.id, http.MethodGet, e.deliverablePath("artifacts")+tc.query, nil).ok(t, http.StatusOK)
			got := sealingArtPageIDs(t, page)
			assert.Len(t, got, tc.count)
			if tc.want != nil {
				assert.ElementsMatch(t, tc.want, got)
			}
			if tc.more {
				assert.NotEmpty(t, page.Next(t))
				return
			}
			page.lastPage(t)
		})
	}
}

func TestArtifactRoutesList_StateWithCursor_PagesOnlyThatState(t *testing.T) {
	e := newArtifactsHTTP(t)
	rows := sealingArtSeed(t, e)
	path := e.deliverablePath("artifacts") + "?state=sealed&limit=1"

	first := e.api.do(e.id, http.MethodGet, path, nil).ok(t, http.StatusOK)
	assert.Equal(t, []string{rows.sealedNew.String()}, sealingArtPageIDs(t, first))
	require.NotEmpty(t, first.Next(t))
	second := e.api.do(e.id, http.MethodGet, path+"&cursor="+url.QueryEscape(first.Next(t)), nil).ok(t, http.StatusOK)
	assert.Equal(t, []string{rows.sealedOld.String()}, sealingArtPageIDs(t, second), "the voided artifact between the two sealed ones is skipped")
	second.lastPage(t)
}

func TestArtifactRoutesList_ArtifactsOfAnotherTenant_AreNotListed(t *testing.T) {
	e := newArtifactsHTTP(t)
	other := uuid.New()
	foreign := []uuid.UUID{uuid.New(), uuid.New()}
	sealingArtInsert(t, other, e.deliverable, foreign[0], "sealed")
	sealingArtInsert(t, other, e.deliverable, foreign[1], "voided")
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM artifact WHERE deliverable_id = $1 AND tenant_id = $2`,
		e.deliverable, other).Scan(&n))
	require.Equal(t, 2, n, "the other tenant's rows exist under the same Deliverable id")

	page := e.api.do(e.id, http.MethodGet, e.deliverablePath("artifacts"), nil).ok(t, http.StatusOK)
	assert.Equal(t, []string{e.artifact.String()}, sealingArtPageIDs(t, page))
	page.lastPage(t)
}

func TestArtifactRoutesList_TenderNotVisible_Answers404(t *testing.T) {
	e := newArtifactsHTTP(t)
	stranger := e.id
	stranger.TenantID, stranger.UserID = uuid.New(), uuid.New()
	cases := []struct {
		name   string
		caller identity.Identity
		tender string
	}{
		{"an unknown Tender", e.id, uuid.NewString()},
		{"a Tender of another tenant", stranger, e.tender.String()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e.api.do(tc.caller, http.MethodGet, "/api/v1/tenders/"+tc.tender+"/deliverables/"+e.deliverable.String()+"/artifacts", nil).
				refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
		})
	}
}

// sealingArtDepartments names a Tender BD department no caller belongs to, so only a grant opens a restricted Tender.
type sealingArtDepartments struct{}

func (sealingArtDepartments) Resolve(context.Context, uuid.UUID) (access.SystemDepartments, error) {
	return access.SystemDepartments{TenderBD: uuid.New()}, nil
}

func TestArtifactRoutesList_RestrictedTenderWithoutGrant_Answers404(t *testing.T) {
	e := newApprovalEnv(t)
	grants := grantsFor{}
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	e.deps.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(sealingArtDepartments{}, grants, store), store, nil, nil, nil, nil))
	e.svc = svcseal.NewArtifactService(e.deps)
	h := &artifactsHTTP{approvalEnv: e, api: newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Artifacts: e.svc}))}
	asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")

	h.api.do(e.approver, http.MethodGet, h.deliverablePath("artifacts"), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	grants[e.approver.UserID] = true
	got := h.api.do(e.approver, http.MethodGet, h.deliverablePath("artifacts"), nil).ok(t, http.StatusOK)
	assert.Equal(t, []string{e.artifact.String()}, sealingArtPageIDs(t, got), "the grant is what opened the list")
}

// sealingChecksAccess is the Tender access of the artifact service with a department catalogue and a grant check that
// answer as given.
type sealingChecksAccess struct {
	deptsErr error
	grants   port.Grants
}

func (d sealingChecksAccess) Resolve(context.Context, uuid.UUID) (access.SystemDepartments, error) {
	return access.SystemDepartments{TenderBD: uuid.New()}, d.deptsErr
}

// sealingChecksDownGrants fails every grant read.
type sealingChecksDownGrants struct{ err error }

func (g sealingChecksDownGrants) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{}, g.err
}

func (g sealingChecksDownGrants) BatchCheck(context.Context, uuid.UUID, []port.GrantPair) ([]access.Grant, error) {
	return nil, g.err
}

func sealingChecksHTTP(t *testing.T, a sealingChecksAccess) *artifactsHTTP {
	t.Helper()
	e := newApprovalEnv(t)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	e.deps.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(a, a.grants, store), store, nil, nil, nil, nil))
	e.svc = svcseal.NewArtifactService(e.deps)
	return &artifactsHTTP{approvalEnv: e, api: newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Artifacts: e.svc}))}
}

func TestArtifactRoutesApprovalChecks_TenderNotVisible_Answers404(t *testing.T) {
	e := newArtifactsHTTP(t)
	stranger := e.id
	stranger.TenantID, stranger.UserID = uuid.New(), uuid.New()
	cases := []struct {
		name   string
		caller identity.Identity
		tender string
	}{
		{"an unknown Tender", e.id, uuid.NewString()},
		{"a Tender of another tenant", stranger, e.tender.String()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e.api.do(tc.caller, http.MethodGet, "/api/v1/tenders/"+tc.tender+"/deliverables/"+e.deliverable.String()+"/approval-checks", nil).
				refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
		})
	}
}

func TestArtifactRoutesApprovalChecks_RestrictedTender_AnswersByGrant(t *testing.T) {
	cases := []struct {
		name   string
		level  access.Level
		status int
	}{
		{"no grant", access.LevelNone, http.StatusNotFound},
		{"a view grant", access.LevelView, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := &sealingTenantLog{}
			e := sealingChecksHTTP(t, sealingChecksAccess{grants: sealingFixedGrants{level: tc.level, log: log}})
			asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
			res := e.api.do(e.approver, http.MethodGet, e.deliverablePath("approval-checks"), nil)
			defer log.onlyAskedAbout(t, e.approver.TenantID)
			if tc.status == http.StatusOK {
				assert.Equal(t, e.artifact.String(), res.ok(t, http.StatusOK).JSON(t)["artifact_id"])
				return
			}
			res.refused(t, tc.status, "TENDER_NOT_FOUND")
		})
	}
}

func TestArtifactRoutesApprovalChecks_AccessDependencyDown_Answers503(t *testing.T) {
	cases := []struct {
		name       string
		restricted bool
		access     sealingChecksAccess
		code       string
	}{
		{"the grant check is down", true, sealingChecksAccess{grants: sealingChecksDownGrants{errcode.New(errcode.TenderACLUnavailable, "")}}, "TENDER_ACL_UNAVAILABLE"},
		{"the department catalogue is down", false, sealingChecksAccess{deptsErr: errcode.New(errcode.DepartmentsUnavailable, ""), grants: sealingFixedGrants{level: access.LevelApprove}},
			"DEPARTMENTS_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := sealingChecksHTTP(t, tc.access)
			if tc.restricted {
				asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
			}
			e.api.do(e.approver, http.MethodGet, e.deliverablePath("approval-checks"), nil).refused(t, http.StatusServiceUnavailable, tc.code)
		})
	}
}

func TestArtifactRoutesApprovalChecksAndSeal(t *testing.T) {
	e := newArtifactsHTTP(t)
	checks := e.api.do(e.approver, http.MethodGet, e.deliverablePath("approval-checks"), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, false, checks["is_compiled_offer"])
	assert.Equal(t, e.artifact.String(), checks["artifact_id"])
	assert.Equal(t, false, checks["price_decision_required"])
	assert.Equal(t, []any{}, checks["outstanding_returnables"], "no outstanding returnable lists an empty array")
	hash := checks["rendered_hash"].(string)
	e.api.do(e.preparator, http.MethodGet, e.deliverablePath("approval-checks"), nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.do(e.approver, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/deliverables/"+uuid.NewString()+"/approval-checks", nil).
		refused(t, http.StatusNotFound, "DELIVERABLE_NOT_FOUND")

	sealPath := e.deliverablePath("approval")
	signer := e.signer()
	body := map[string]any{"artifact_id": e.artifact, "rendered_hash": hash, "outcome": "approved"}
	e.api.keyed(e.preparator, http.MethodPost, sealPath, body).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.keyed(signer, http.MethodPost, sealPath, map[string]any{"artifact_id": uuid.New(), "rendered_hash": hash}).refused(t, http.StatusConflict, "ARTIFACT_NOT_CURRENT")
	e.api.keyed(signer, http.MethodPost, sealPath, map[string]any{"artifact_id": e.artifact}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(signer, http.MethodPost, sealPath, body).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")

	key := uuid.NewString()
	sealed := e.api.do(signer, http.MethodPost, sealPath, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, e.artifact.String(), sealed["artifact_id"])
	assert.Equal(t, "sealed", sealed["state"])
	assert.NotNil(t, sealed["sealed_hash"])
	assert.NotNil(t, sealed["sealed_at"])
	assert.NotNil(t, sealed["auth_time"])
	assert.Equal(t, e.artifact.String(), sealed["checks"].(map[string]any)["artifact_id"], "the answer carries the checks")
	replay := e.api.do(signer, http.MethodPost, sealPath, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, sealed["sealed_hash"], replay["sealed_hash"], "the same key answers the first approval")

	content := e.api.do(e.id, http.MethodGet, e.artifactPath(e.artifact.String(), "content"), nil).ok(t, http.StatusOK)
	assert.Contains(t, string(content.Body), "%SEALED", "the sealed artifact serves the sealed PDF")
}

// responsesHTTP is the Responses service of the response env behind the real router.
type responsesHTTP struct {
	*respEnv
	api *httpAPI
}

func newResponsesHTTP(t *testing.T, state ...string) *responsesHTTP {
	t.Helper()
	e := newRespEnv(t, state...)
	return &responsesHTTP{respEnv: e, api: newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Responses: e.svc}))}
}

func (e *responsesHTTP) path(parts ...string) string {
	p := "/api/v1/tenders/" + e.tender.String() + "/counterparty-responses"
	for _, s := range parts {
		p += "/" + s
	}
	return p
}

func awardBody() map[string]any {
	return map[string]any{
		"kind": "award", "received_at": "2026-12-03T10:00:00Z", "favourable": true, "award_kind": "letter_of_award", "awarded_on": "2026-12-03",
		"contract_value": "2500000.50", "currency": "AED", "reason_category": "best_value",
		"competitors":         []any{map[string]any{"name": "Rival LLC", "price": "2900000.00", "currency": "AED", "rank": 2}},
		"counterparty_reason": "Best technical score.", "notes": "Call with the client.",
	}
}

func TestResponseRoutesRecordCorrectAndRead(t *testing.T) {
	e := newResponsesHTTP(t, "active", "submitted")
	key := uuid.NewString()
	first := e.api.do(e.id, http.MethodPost, e.path(), awardBody(), "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "award", first["kind"])
	assert.Equal(t, true, first["favourable"])
	assert.Equal(t, "2500000.50", first["contract_value"])
	assert.Equal(t, "AED", first["currency"])
	assert.Equal(t, "Best technical score.", first["counterparty_reason"])
	assert.Equal(t, "Call with the client.", first["notes"])
	assert.Equal(t, e.id.UserID.String(), first["recorded_by_user_id"])
	assert.Equal(t, false, first["superseded"])
	assert.Equal(t, "2026-12-03T10:00:00Z", first["received_at"])
	assert.Equal(t, "won", tenderState(t, e.tender), "a favourable award moves a Submitted Tender to Won")
	id := first["id"].(string)
	replay := e.api.do(e.id, http.MethodPost, e.path(), awardBody(), "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, id, replay["id"], "the same key answers the first response")

	fixed := awardBody()
	fixed["contract_value"] = "2600000.00"
	corrected := e.api.keyed(e.id, http.MethodPost, e.path(id, "correction"), fixed).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, id, corrected["supersedes_response_id"])
	assert.Equal(t, "award", corrected["kind"], "a correction takes the kind of the response it supersedes")
	assert.Equal(t, "2600000.00", corrected["contract_value"])
	e.api.keyed(e.id, http.MethodPost, e.path(id, "correction"), fixed).refused(t, http.StatusConflict, "RESPONSE_ALREADY_SUPERSEDED")
	unfavourable := awardBody()
	unfavourable["favourable"] = false
	e.api.keyed(e.id, http.MethodPost, e.path(corrected["id"].(string), "correction"), unfavourable).refused(t, http.StatusUnprocessableEntity, "SUPERSEDE_MISMATCH")
	e.api.keyed(e.id, http.MethodPost, e.path(uuid.NewString(), "correction"), fixed).refused(t, http.StatusNotFound, "RESPONSE_NOT_FOUND")

	got := e.api.do(e.id, http.MethodGet, e.path(id), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, got["superseded"], "the corrected response shows as superseded")
	e.api.do(e.id, http.MethodGet, e.path(uuid.NewString()), nil).refused(t, http.StatusNotFound, "RESPONSE_NOT_FOUND")

	visible := e.api.do(e.id, http.MethodGet, e.path(), nil).ok(t, http.StatusOK)
	require.Len(t, visible.Items(t), 1, "the superseded response is hidden")
	assert.Equal(t, corrected["id"], visible.Items(t)[0]["id"])
	all := e.api.do(e.id, http.MethodGet, e.path()+"?include_superseded=true", nil).ok(t, http.StatusOK)
	assert.Len(t, all.Items(t), 2)
	assert.Len(t, e.api.do(e.id, http.MethodGet, e.path()+"?include_superseded=false&kind=award", nil).ok(t, http.StatusOK).Items(t), 1)
	assert.Empty(t, e.api.do(e.id, http.MethodGet, e.path()+"?kind=eoi_reply", nil).ok(t, http.StatusOK).Items(t))
	page := e.api.do(e.id, http.MethodGet, e.path()+"?include_superseded=true&limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	require.NotEmpty(t, page.Next(t))
	rest := e.api.do(e.id, http.MethodGet, e.path()+"?include_superseded=true&limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, rest.Items(t), 1)
	rest.lastPage(t)
	assert.NotEqual(t, page.Items(t)[0]["id"], rest.Items(t)[0]["id"])
}

func TestResponseRoutesRefuseWhatTheServiceRefuses(t *testing.T) {
	e := newResponsesHTTP(t)
	e.api.keyed(e.id, http.MethodPost, e.path(), awardBody()).refused(t, http.StatusConflict, "RESPONSE_NOT_ALLOWED_IN_STATE")
	eoi := map[string]any{"kind": "eoi_reply", "received_at": "2026-12-03T10:00:00Z", "favourable": true}
	e.api.keyed(e.id, http.MethodPost, e.path(), eoi).refused(t, http.StatusUnprocessableEntity, "RESPONSE_FIELDS_INVALID")
	delete(eoi, "favourable")
	eoi["submission_id"] = uuid.New()
	e.api.keyed(e.id, http.MethodPost, e.path(), eoi).refused(t, http.StatusUnprocessableEntity, "SUBMISSION_REFERENCE_INVALID")
	delete(eoi, "submission_id")
	member := e.id
	member.Roles = []string{"tender_member"}
	e.api.keyed(member, http.MethodPost, e.path(), eoi).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	done := e.api.keyed(e.id, http.MethodPost, e.path(), eoi).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "none", done["workflow_completion"], "a kind the profile maps to no node completes nothing")
	assert.Len(t, e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/counterparty-responses", nil).ok(t, http.StatusOK).Items(t), 1)
	e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+uuid.NewString()+"/counterparty-responses", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

func TestResponseRoutes_ReasonCategoryNotAToken_Answers422(t *testing.T) {
	e := newResponsesHTTP(t, "active", "submitted")
	valid := e.api.keyed(e.id, http.MethodPost, e.path(), awardBody()).ok(t, http.StatusCreated).JSON(t)["id"].(string)
	for _, category := range []string{"", "a" + strings.Repeat("b", 64), "Best-Value", "bad\u0001token"} {
		bad := awardBody()
		bad["reason_category"] = category
		e.api.keyed(e.id, http.MethodPost, e.path(), bad).refused(t, http.StatusUnprocessableEntity, "REASON_CATEGORY_INVALID")
		e.api.keyed(e.id, http.MethodPost, e.path(valid, "correction"), bad).refused(t, http.StatusUnprocessableEntity, "REASON_CATEGORY_INVALID")
	}
	assert.Len(t, e.api.do(e.id, http.MethodGet, e.path()+"?include_superseded=true", nil).ok(t, http.StatusOK).Items(t), 1, "no refused request stored a response")
}

// riskHTTP is the Risk service of the risk env behind the real router.
type riskHTTP struct {
	*riskEnv
	api *httpAPI
}

func newRiskHTTP(t *testing.T) *riskHTTP {
	t.Helper()
	e := newRiskEnv(t)
	return &riskHTTP{riskEnv: e, api: newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Risk: e.svc}))}
}

func (e *riskHTTP) path(parts ...string) string {
	p := "/api/v1/tenders/" + e.tender.String() + "/risk-profile"
	for _, s := range parts {
		p += "/" + s
	}
	return p
}

func TestRiskRecomputeRoute_Body_IsIgnoredAndKeptInTheKeyFingerprint(t *testing.T) {
	e := newRiskHTTP(t)
	e.key(t, 75.0, "30")
	key := uuid.NewString()
	first := e.api.do(e.id, http.MethodPost, e.path("recompute"), map[string]any{"force": true}, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, first["recomputed"], "a body that holds a field is read and ignored")
	replay := e.api.do(e.id, http.MethodPost, e.path("recompute"), map[string]any{"force": true}, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, first["risk_profile"], replay["risk_profile"], "the same key and body replay the first answer")
	e.api.do(e.id, http.MethodPost, e.path("recompute"), nil, "Idempotency-Key", key, "Content-Type", "").refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
	for _, body := range []string{`[1]`, `"x"`, `{"a":1} {"b":2}`} {
		e.api.do(e.id, http.MethodPost, e.path("recompute"), body, "Idempotency-Key", uuid.NewString()).ok(t, http.StatusOK)
	}
}

func TestRiskProfileRoutes(t *testing.T) {
	e := newRiskHTTP(t)
	e.api.do(e.id, http.MethodGet, e.path(), nil).refused(t, http.StatusNotFound, "RISK_PROFILE_NOT_FOUND")
	e.api.keyed(e.id, http.MethodPost, e.path("recompute"), nil).refused(t, http.StatusConflict, "NO_KEY_INFORMATION")

	e.key(t, 75.0, "30")
	key := uuid.NewString()
	first := e.api.do(e.id, http.MethodPost, e.path("recompute"), nil, "Idempotency-Key", key, "Content-Type", "").ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, first["recomputed"])
	profile := first["risk_profile"].(map[string]any)
	assert.EqualValues(t, 1, profile["version_no"])
	assert.EqualValues(t, 37.5, profile["score"], "the stored decimal score is a number")
	assert.Equal(t, true, profile["recommend_bid"])
	assert.Len(t, profile["factors"], 2)
	again := e.api.keyed(e.id, http.MethodPost, e.path("recompute"), map[string]any{}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, false, again["recomputed"], "equal inputs insert nothing")
	assert.Equal(t, profile["id"], again["risk_profile"].(map[string]any)["id"])
	replay := e.api.do(e.id, http.MethodPost, e.path("recompute"), nil, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, replay["recomputed"], "a replay answers as the first call did")

	e.key(t, 120.0, "6")
	worse := e.api.keyed(e.id, http.MethodPost, e.path("recompute"), nil).ok(t, http.StatusOK).JSON(t)["risk_profile"].(map[string]any)
	assert.EqualValues(t, 2, worse["version_no"])
	assert.EqualValues(t, 100, worse["score"])
	assert.Equal(t, false, worse["recommend_bid"])

	latest := e.api.do(e.id, http.MethodGet, e.path(), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, worse["id"], latest["id"])
	named := e.api.do(e.id, http.MethodGet, e.path()+"?version=1", nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, profile["id"], named["id"])
	e.api.do(e.id, http.MethodGet, e.path()+"?version=9", nil).refused(t, http.StatusNotFound, "RISK_PROFILE_NOT_FOUND")

	versions := e.api.do(e.id, http.MethodGet, e.path("versions")+"?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, versions.Items(t), 1)
	assert.EqualValues(t, 2, versions.Items(t)[0]["version_no"], "newest first")
	assert.EqualValues(t, 100, versions.Items(t)[0]["score"])
	require.NotEmpty(t, versions.Next(t))
	older := e.api.do(e.id, http.MethodGet, e.path("versions")+"?limit=1&cursor="+url.QueryEscape(versions.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, older.Items(t), 1)
	assert.EqualValues(t, 1, older.Items(t)[0]["version_no"])
	older.lastPage(t)
	e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+uuid.NewString()+"/risk-profile/versions", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

func TestRiskVersionsRoute_CursorAndHistory_AnswerThePageAsked(t *testing.T) {
	cases := []struct {
		name       string
		versions   int
		cursor     string
		wantNos    []int
		sameAsHead bool
	}{
		{"a Tender with no versions", 0, "", []int{}, false},
		{"the cursor of zero", 2, "MA", []int{2, 1}, true},
		{"the cursor of the lowest version", 2, "MQ", []int{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newRiskHTTP(t)
			for i := range tc.versions {
				e.key(t, 45.0+float64(i)*30, 30.0)
				_, _, err := e.recompute(fmt.Sprintf("sealing-versions-%d", i))
				require.NoError(t, err)
			}
			path := e.path("versions")
			if tc.cursor != "" {
				path += "?cursor=" + tc.cursor
			}
			res := e.api.do(e.id, http.MethodGet, path, nil).ok(t, http.StatusOK)
			_, isList := res.JSON(t)["items"].([]any)
			assert.True(t, isList, "the items are a list, not null")
			nos := []int{}
			for _, it := range res.Items(t) {
				nos = append(nos, int(it["version_no"].(float64)))
			}
			assert.Equal(t, tc.wantNos, nos)
			res.lastPage(t)
			if tc.sameAsHead {
				head := e.api.do(e.id, http.MethodGet, e.path("versions"), nil).ok(t, http.StatusOK)
				assert.Equal(t, head.Items(t), res.Items(t), "a zero cursor is the first page")
			}
		})
	}
}

// sealingVersionsGrants answers every user the same grant level on every Tender.
type sealingVersionsGrants struct {
	level access.Level
	log   *sealingTenantLog
}

// sealingTenantLog notes the tenant ids a grant fake was asked about; a nil log notes nothing.
type sealingTenantLog struct {
	mu  sync.Mutex
	ids []uuid.UUID
}

func (l *sealingTenantLog) note(id uuid.UUID) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ids = append(l.ids, id)
}

// onlyAskedAbout asserts that every tenant the fake was asked about is the caller's.
func (l *sealingTenantLog) onlyAskedAbout(t *testing.T, tenant uuid.UUID) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, id := range l.ids {
		assert.Equal(t, tenant, id, "the grant check is for the caller's tenant")
	}
}

func (g sealingVersionsGrants) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{Level: g.level}, nil
}

func (g sealingVersionsGrants) BatchCheck(_ context.Context, tenant uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
	g.log.note(tenant)
	out := make([]access.Grant, len(pairs))
	for i := range out {
		out[i] = access.Grant{Level: g.level}
	}
	return out, nil
}

func TestRiskVersionsRoute_RestrictedTender_AnswersByGrant(t *testing.T) {
	cases := []struct {
		name  string
		level access.Level
		items int
	}{
		{"no grant", access.LevelNone, 0},
		{"a view grant", access.LevelView, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newRiskHTTP(t)
			e.key(t, 45.0, 30.0)
			_, _, err := e.recompute("sealing-versions-grant")
			require.NoError(t, err)
			asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			log := &sealingTenantLog{}
			e.lock.TenderAccess = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(nil, sealingVersionsGrants{level: tc.level, log: log}, store), store, nil, nil, nil, nil))
			res := e.api.do(e.id, http.MethodGet, e.path("versions"), nil)
			defer log.onlyAskedAbout(t, e.id.TenantID)
			if tc.items == 0 {
				res.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
				return
			}
			assert.Len(t, res.ok(t, http.StatusOK).Items(t), tc.items)
		})
	}
}

func TestRiskVersionsRoute_TenderOfAnotherTenant_Answers404TenderNotFound(t *testing.T) {
	e := newRiskHTTP(t)
	e.key(t, 45.0, 30.0)
	_, _, err := e.recompute("sealing-versions-tenant")
	require.NoError(t, err)
	stranger := e.id
	stranger.TenantID, stranger.UserID = uuid.New(), uuid.New()

	e.api.do(stranger, http.MethodGet, e.path("versions"), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.Len(t, e.api.do(e.id, http.MethodGet, e.path("versions"), nil).ok(t, http.StatusOK).Items(t), 1, "the owner still lists its version")
}

func TestRiskProfileGet_VersionParameterShapes_AnswerTheVersionRead(t *testing.T) {
	cases := []struct {
		name      string
		query     string
		wantNo    int
		wantFirst bool
	}{
		{name: "empty value is absent and answers the latest", query: "?version=", wantNo: 2},
		{name: "plus sign is read as a sign", query: "?version=%2B1", wantNo: 1, wantFirst: true},
		{name: "leading zero is read as a number", query: "?version=01", wantNo: 1, wantFirst: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newRiskHTTP(t)
			e.key(t, 45.0, 30.0)
			first := e.api.keyed(e.id, http.MethodPost, e.path("recompute"), nil).ok(t, http.StatusOK).JSON(t)["risk_profile"].(map[string]any)
			e.key(t, 120.0, 30.0)
			second := e.api.keyed(e.id, http.MethodPost, e.path("recompute"), nil).ok(t, http.StatusOK).JSON(t)["risk_profile"].(map[string]any)
			want := second
			if tc.wantFirst {
				want = first
			}
			got := e.api.do(e.id, http.MethodGet, e.path()+tc.query, nil).ok(t, http.StatusOK).JSON(t)
			assert.EqualValues(t, tc.wantNo, got["version_no"])
			assert.Equal(t, want["id"], got["id"])
		})
	}
}

func TestRiskProfileGet_TenderOfAnotherTenant_Answers404(t *testing.T) {
	owner := newRiskHTTP(t)
	owner.key(t, 45.0, 30.0)
	owner.api.keyed(owner.id, http.MethodPost, owner.path("recompute"), nil).ok(t, http.StatusOK)
	stranger := newRiskHTTP(t)
	stranger.api.do(stranger.id, http.MethodGet, owner.path(), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	stranger.api.do(stranger.id, http.MethodGet, owner.path()+"?version=1", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	owner.api.do(owner.id, http.MethodGet, owner.path(), nil).ok(t, http.StatusOK)
}

func TestRiskRecomputeRoute_TenderOfAnotherTenant_Answers404AndWritesNothing(t *testing.T) {
	owner := newRiskHTTP(t)
	owner.key(t, 45.0, 30.0)
	stranger := newRiskHTTP(t)

	stranger.api.keyed(stranger.id, http.MethodPost, owner.path("recompute"), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	assert.Zero(t, riskVersions(t, owner.tender), "no version is stored for the Tender of the other tenant")
	assert.Zero(t, riskEntries(t, owner.tender))
	assert.Empty(t, outboxTypes(t, owner.tender.String()))
	first := owner.api.keyed(owner.id, http.MethodPost, owner.path("recompute"), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, first["recomputed"], "the owner's first computation inserts version 1")
	assert.EqualValues(t, 1, first["risk_profile"].(map[string]any)["version_no"])
}

func TestRiskRecomputeRoute_ReplayAfterTheTenderClosed_AnswersTheFirstResponse(t *testing.T) {
	e := newRiskHTTP(t)
	e.key(t, 45.0, 30.0)
	key := uuid.NewString()
	first := e.api.do(e.id, http.MethodPost, e.path("recompute"), nil, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	require.Equal(t, true, first["recomputed"])
	closeTender(t, e.tender)

	replay := e.api.do(e.id, http.MethodPost, e.path("recompute"), nil, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, true, replay["recomputed"], "a replay answers as the first call did")
	assert.Equal(t, first["risk_profile"].(map[string]any)["id"], replay["risk_profile"].(map[string]any)["id"])
	e.api.keyed(e.id, http.MethodPost, e.path("recompute"), nil).refused(t, http.StatusConflict, "TENDER_CLOSED")
	assert.Equal(t, 1, riskVersions(t, e.tender))
}

func TestRiskRecomputeRoute_ReplayAfterTheGrantChanged_AnswersByTheViewGrant(t *testing.T) {
	cases := []struct {
		name   string
		level  access.Level
		status int
	}{
		{"all grants lost", access.LevelNone, http.StatusNotFound},
		{"a view grant kept", access.LevelView, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newRiskHTTP(t)
			e.key(t, 45.0, 30.0)
			key := uuid.NewString()
			e.api.do(e.id, http.MethodPost, e.path("recompute"), nil, "Idempotency-Key", key).ok(t, http.StatusOK)
			asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			log := &sealingTenantLog{}
			e.lock.TenderAccess = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(nil, sealingVersionsGrants{level: tc.level, log: log}, store), store, nil, nil, nil, nil))

			res := e.api.do(e.id, http.MethodPost, e.path("recompute"), nil, "Idempotency-Key", key)
			defer log.onlyAskedAbout(t, e.id.TenantID)

			if tc.status == http.StatusNotFound {
				res.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
				return
			}
			assert.Equal(t, true, res.ok(t, http.StatusOK).JSON(t)["recomputed"])
		})
	}
}

func TestRiskProfileGet_ClosedTender_AnswersTheStoredVersions(t *testing.T) {
	e := newRiskHTTP(t)
	e.key(t, 45.0, 30.0)
	stored := e.api.keyed(e.id, http.MethodPost, e.path("recompute"), nil).ok(t, http.StatusOK).JSON(t)["risk_profile"].(map[string]any)
	closeTender(t, e.tender)
	latest := e.api.do(e.id, http.MethodGet, e.path(), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, stored["id"], latest["id"])
	named := e.api.do(e.id, http.MethodGet, e.path()+"?version=1", nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, stored["id"], named["id"])
}

func TestRiskProfileGet_NoPositionsDeviationsOrOutcomes_AnswersNullInputArrays(t *testing.T) {
	e := newRiskHTTP(t)
	_, err := admin(t).Exec(context.Background(), `DELETE FROM tenant_settings WHERE tenant_id = $1`, e.id.TenantID)
	require.NoError(t, err)
	e.key(t, 45.0, 30.0)
	e.api.keyed(e.id, http.MethodPost, e.path("recompute"), nil).ok(t, http.StatusOK)
	got := e.api.do(e.id, http.MethodGet, e.path(), nil).ok(t, http.StatusOK).JSON(t)
	inputs, ok := got["inputs"].(map[string]any)
	require.True(t, ok, "inputs is an object: %v", got["inputs"])
	for _, k := range []string{"positions", "deviations", "outcome_ids"} {
		require.Contains(t, inputs, k)
		assert.Nil(t, inputs[k], k)
	}
	assert.NotEmpty(t, inputs["signature"])
}

func TestRiskProfileGet_CorruptStoredJSON_Answers500(t *testing.T) {
	cases := []struct {
		name    string
		factors string
		inputs  string
	}{
		{name: "factors that are not a list", factors: `"corrupt"`, inputs: `{}`},
		{name: "inputs that are not an object", factors: `[]`, inputs: `[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newRiskHTTP(t)
			kti := e.key(t, 45.0, 30.0)
			_, err := admin(t).Exec(context.Background(), `INSERT INTO risk_profile (id, tenant_id, tender_id, version_no, kti_version_id, rule_version,
				score, factors, recommend_bid, inputs) VALUES ($1, $2, $3, 1, $4, 'r1', 10, $5::jsonb, true, $6::jsonb)`,
				uuid.New(), e.id.TenantID, e.tender, kti, tc.factors, tc.inputs)
			require.NoError(t, err)
			e.api.do(e.id, http.MethodGet, e.path(), nil).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
			e.api.do(e.id, http.MethodGet, e.path()+"?version=1", nil).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
			var rows int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM risk_profile WHERE tender_id = $1`, e.tender).Scan(&rows))
			assert.Equal(t, 1, rows, "a refused read writes nothing")
		})
	}
}

// submissionsHTTP is the Submissions service of the submission env behind the real router.
type submissionsHTTP struct {
	*subEnv
	api *httpAPI
}

func newSubmissionsHTTP(t *testing.T) *submissionsHTTP {
	t.Helper()
	e := newSubEnv(t)
	return &submissionsHTTP{subEnv: e, api: newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Submissions: e.submissions}))}
}

func (e *submissionsHTTP) path(parts ...string) string {
	p := "/api/v1/tenders/" + e.tender.String() + "/submissions"
	for _, s := range parts {
		p += "/" + s
	}
	return p
}

// sentAt is a send time after the Tender's receipt and before the service's clock, ten minutes back from the database's.
func sentAt(t *testing.T, minutes int) string {
	t.Helper()
	return dbNow(t).UTC().Add(-time.Duration(minutes) * time.Minute).Truncate(time.Second).Format(time.RFC3339)
}

func (e *submissionsHTTP) offerBody(t *testing.T) map[string]any {
	t.Helper()
	return map[string]any{
		"kind": "main_offer", "channel": "portal", "sent_at": sentAt(t, 10), "proof_document_version_id": e.proof,
		"proof_kind": "portal_receipt", "included_artifact_ids": []any{e.artifact}, "external_inputs": []any{map[string]any{"name": "Price book", "hash": strings.Repeat("0", 64)}},
	}
}

func TestSubmissionRoutesRecordCorrectAndRead(t *testing.T) {
	e := newSubmissionsHTTP(t)
	e.api.keyed(e.id, http.MethodPost, e.path(), e.offerBody(t)).refused(t, http.StatusConflict, "SUBMISSION_NOT_ALLOWED_IN_STATE")
	e.activate(t)

	key := uuid.NewString()
	offer := e.offerBody(t) // one body for the record and its replay, so the key's fingerprint matches
	first := e.api.do(e.id, http.MethodPost, e.path(), offer, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "main_offer", first["kind"])
	assert.Equal(t, "portal", first["channel"])
	assert.Equal(t, []any{e.artifact.String()}, first["included_artifact_ids"])
	assert.Equal(t, e.id.UserID.String(), first["issued_by_user_id"])
	assert.Equal(t, false, first["corrected"])
	assert.Nil(t, first["sealed_download_url"])
	assert.Len(t, first["sealed_hash"], 64)
	assert.Equal(t, "submitted", tenderState(t, e.tender), "a main offer moves the Tender to Submitted")
	id := first["id"].(string)
	replay := e.api.do(e.id, http.MethodPost, e.path(), offer, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, id, replay["id"], "the same key answers the first record")
	e.api.keyed(e.id, http.MethodPost, e.path(), e.offerBody(t)).refused(t, http.StatusConflict, "SUBMISSION_NOT_ALLOWED_IN_STATE")

	fix := e.offerBody(t)
	fix["channel"], fix["proof_kind"] = "email", "email_with_receipt"
	fix["external_inputs"] = []any{}
	corrected := e.api.keyed(e.id, http.MethodPost, e.path(id, "correction"), fix).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, id, corrected["corrects_submission_id"])
	assert.Equal(t, "email", corrected["channel"])
	assert.Equal(t, "main_offer", corrected["kind"], "a correction takes the kind of the record it corrects")
	e.api.keyed(e.id, http.MethodPost, e.path(id, "correction"), fix).refused(t, http.StatusConflict, "SUBMISSION_ALREADY_CORRECTED")
	letter := e.offerBody(t)
	letter["kind"] = "client_letter"
	e.api.keyed(e.id, http.MethodPost, e.path(corrected["id"].(string), "correction"), letter).refused(t, http.StatusUnprocessableEntity, "CORRECTION_MISMATCH")
	e.api.keyed(e.id, http.MethodPost, e.path(uuid.NewString(), "correction"), fix).refused(t, http.StatusNotFound, "SUBMISSION_NOT_FOUND")

	got := e.api.do(e.id, http.MethodGet, e.path(id), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, got["corrected"], "the corrected record stays stored and shows as corrected")
	e.api.do(e.id, http.MethodGet, e.path(uuid.NewString()), nil).refused(t, http.StatusNotFound, "SUBMISSION_NOT_FOUND")

	visible := e.api.do(e.id, http.MethodGet, e.path(), nil).ok(t, http.StatusOK)
	require.Len(t, visible.Items(t), 1, "the corrected record is hidden")
	assert.Equal(t, corrected["id"], visible.Items(t)[0]["id"])
	assert.Len(t, e.api.do(e.id, http.MethodGet, e.path()+"?include_corrected=true", nil).ok(t, http.StatusOK).Items(t), 2)
	assert.Len(t, e.api.do(e.id, http.MethodGet, e.path()+"?include_corrected=false&kind=main_offer", nil).ok(t, http.StatusOK).Items(t), 1)
	assert.Empty(t, e.api.do(e.id, http.MethodGet, e.path()+"?kind=client_letter", nil).ok(t, http.StatusOK).Items(t))
	assert.Empty(t, e.api.do(e.id, http.MethodGet, e.path()+"?package_id="+uuid.NewString(), nil).ok(t, http.StatusOK).Items(t))
	page := e.api.do(e.id, http.MethodGet, e.path()+"?include_corrected=true&limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	require.NotEmpty(t, page.Next(t))
	rest := e.api.do(e.id, http.MethodGet, e.path()+"?include_corrected=true&limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, rest.Items(t), 1)
	rest.lastPage(t)
	assert.NotEqual(t, page.Items(t)[0]["id"], rest.Items(t)[0]["id"])
}

func TestSubmissionRoutesRefuseWhatTheServiceRefuses(t *testing.T) {
	e := newSubmissionsHTTP(t)
	e.activate(t)
	noProof := e.offerBody(t)
	delete(noProof, "proof_document_version_id")
	e.api.keyed(e.id, http.MethodPost, e.path(), noProof).refused(t, http.StatusUnprocessableEntity, "PROOF_OF_DELIVERY_REQUIRED")
	future := e.offerBody(t)
	future["sent_at"] = sentAt(t, -120)
	e.api.keyed(e.id, http.MethodPost, e.path(), future).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	enveloped := e.offerBody(t)
	enveloped["envelope"], enveloped["submission_group_id"] = "technical", uuid.New()
	e.api.keyed(e.id, http.MethodPost, e.path(), enveloped).refused(t, http.StatusUnprocessableEntity, "ENVELOPE_INVALID")
	member := e.id
	member.Roles = []string{"tender_member"}
	e.api.keyed(member, http.MethodPost, e.path(), e.offerBody(t)).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

	for i := range 2 {
		e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": "client_letter", "channel": "email", "sent_at": sentAt(t, 20-i)}).
			ok(t, http.StatusCreated)
	}
	assert.Equal(t, "active", tenderState(t, e.tender), "a client letter moves nothing")
	assert.Len(t, e.api.do(e.id, http.MethodGet, e.path(), nil).ok(t, http.StatusOK).Items(t), 2)
	e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+uuid.NewString()+"/submissions", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

func TestSubmissionRoutes_ProofKind_IsAcceptedAndReturned(t *testing.T) {
	e := newSubmissionsHTTP(t)
	e.activate(t)
	offer := e.offerBody(t)
	offer["channel"], offer["proof_kind"] = "physical_delivery", "signed_stamped_receipt"

	first := e.api.keyed(e.id, http.MethodPost, e.path(), offer).ok(t, http.StatusCreated).JSON(t)

	assert.Equal(t, "signed_stamped_receipt", first["proof_kind"])
	got := e.api.do(e.id, http.MethodGet, e.path(first["id"].(string)), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "signed_stamped_receipt", got["proof_kind"], "the single read returns it")
	listed := e.api.do(e.id, http.MethodGet, e.path(), nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, listed, 1)
	assert.Equal(t, "signed_stamped_receipt", listed[0]["proof_kind"], "and so does the list")
	letter := e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": "client_letter", "channel": "email", "sent_at": sentAt(t, 20)}).
		ok(t, http.StatusCreated).JSON(t)
	assert.Nil(t, letter["proof_kind"], "a record that names no proof carries no kind")
}

func TestSubmissionRoutes_ProofKindThatIsRefused_AnswersTheCodeOfItsRule(t *testing.T) {
	e := newSubmissionsHTTP(t)
	e.activate(t)
	with := func(edit func(b map[string]any)) map[string]any {
		b := e.offerBody(t)
		edit(b)
		return b
	}
	e.api.keyed(e.id, http.MethodPost, e.path(), with(func(b map[string]any) { b["proof_kind"] = "courier_receipt" })).
		refused(t, http.StatusUnprocessableEntity, "PROOF_OF_DELIVERY_REQUIRED")
	e.api.keyed(e.id, http.MethodPost, e.path(), with(func(b map[string]any) { delete(b, "proof_kind") })).
		refused(t, http.StatusUnprocessableEntity, "PROOF_OF_DELIVERY_REQUIRED")
	e.api.keyed(e.id, http.MethodPost, e.path(), with(func(b map[string]any) { delete(b, "proof_document_version_id") })).
		refused(t, http.StatusUnprocessableEntity, "PROOF_OF_DELIVERY_REQUIRED")
	e.api.keyed(e.id, http.MethodPost, e.path(), with(func(b map[string]any) { b["proof_kind"] = "fax_receipt" })).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{
		"kind": "client_letter", "channel": "email", "sent_at": sentAt(t, 20), "proof_kind": "email_with_receipt",
	}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Equal(t, "active", tenderState(t, e.tender))
}

// serveCancelled sends a request whose context is already cancelled, so every store read of the handler fails.
func serveCancelled(a *httpAPI, id identity.Identity, method, path string) *apiResponse {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(method, path, nil).WithContext(ctx)
	for k, v := range userHeaders(id) {
		req.Header[k] = v
	}
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, req)
	return &apiResponse{Status: w.Code, Header: w.Header(), Body: w.Body.Bytes()}
}

func TestWaitingOnMeRoute_CallerWithNoRolesAndNoDepartments_AnswersAnEmptyPage(t *testing.T) {
	e := newDecisionsHTTP(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
	e.twoSlotBidOver(t)
	nobody := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New()}

	got := e.api.do(nobody, http.MethodGet, "/api/v1/decisions/waiting-on-me", nil).ok(t, http.StatusOK)
	assert.Equal(t, []any{}, got.JSON(t)["items"], "any member may call; the list is an empty array, not null")
	got.lastPage(t)
}

func TestWaitingOnMeRoute_PersonWhoTookTheDecisionAndMatchesASlot_SeesTheSlot(t *testing.T) {
	cases := []struct {
		name  string
		roles []string
		depts map[uuid.UUID]identity.Level
		role  string
	}{
		{name: "a role slot", roles: []string{identity.RoleTenderAdmin, "board"}, role: "board"},
		{name: "a department slot", roles: []string{identity.RoleTenderAdmin}, depts: map[uuid.UUID]identity.Level{engDept: identity.LevelReviewer}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionsHTTP(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
			d := e.twoSlotBidOver(t)
			decider := e.id
			decider.Roles, decider.Departments = tc.roles, tc.depts

			got := e.api.do(decider, http.MethodGet, "/api/v1/decisions/waiting-on-me", nil).ok(t, http.StatusOK)
			require.Len(t, got.Items(t), 1)
			item := got.Items(t)[0]
			assert.Equal(t, d["id"], item["decision_id"])
			assert.Equal(t, e.id.UserID.String(), item["accountable_user_id"], "the caller is the person who took the decision (§7.4.8 rule 9)")
			if tc.role != "" {
				assert.Equal(t, tc.role, item["approver_role"])
			} else {
				assert.Equal(t, engDept.String(), item["department_id"])
			}
		})
	}
}

func TestWaitingOnMeRoute_LimitAtTheMaximumWithOneSlotMore_AnswersAFullPageAndACursor(t *testing.T) {
	entry := `{"department_id":"` + engDept.String() + `","role_level":"approver"}`
	e := newDecisionsHTTP(t, `{"withdraw":[`+strings.Repeat(entry+",", 50)+entry+`]}`)
	d := e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": "withdraw", "outcome": "withdraw", "rationale": "Pulling out."}).
		ok(t, http.StatusCreated).JSON(t)
	require.Len(t, d["slots"], 51)
	eng := e.approver(nil, identity.LevelApprover)

	first := e.api.do(eng, http.MethodGet, "/api/v1/decisions/waiting-on-me?limit=50", nil).ok(t, http.StatusOK)
	assert.Len(t, first.Items(t), 50)
	require.NotEmpty(t, first.Next(t), "one slot more than the page names the next page")
	rest := e.api.do(eng, http.MethodGet, "/api/v1/decisions/waiting-on-me?limit=50&cursor="+url.QueryEscape(first.Next(t)), nil).ok(t, http.StatusOK)
	assert.Len(t, rest.Items(t), 1)
	rest.lastPage(t)
}

func TestWaitingOnMeRoute_OnlyOrdinaryTenders_CallsNoAclPeer(t *testing.T) {
	f := newFaults()
	f.target = "grants.BatchCheck#1"
	e, _ := twoSlotBidWith(t, f)
	api := newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Decisions: e.svc}))
	f.armed = true

	got := api.do(e.approver([]string{"board"}, identity.LevelNone), http.MethodGet, "/api/v1/decisions/waiting-on-me", nil).ok(t, http.StatusOK)
	assert.Len(t, got.Items(t), 1, "a down ACL cannot fail a page with no restricted Tender (§7.4.8 step 3)")
	ids := make([]string, len(f.calls))
	for i, c := range f.calls {
		ids[i] = c.id
	}
	assert.Equal(t, []string{"seal.WaitingOnMe#1"}, ids, "the store is the only call; no grants call")
}

func TestWaitingOnMeCountRoute_QueryParameters_AreIgnored(t *testing.T) {
	e := newDecisionsHTTP(t, `{"bid":[{"department_id":"`+engDept.String()+`","role_level":"reviewer"}]}`)
	e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": "bid", "outcome": "bid", "rationale": "Strong fit."}).ok(t, http.StatusCreated)
	eng := e.approver(nil, identity.LevelApprover)

	cases := []struct {
		name  string
		query string
	}{
		{name: "none", query: ""},
		{name: "a zero limit and a cursor that cannot decode", query: "?limit=0&cursor=" + url.QueryEscape("!!!")},
		{name: "a limit above the list's maximum", query: "?limit=51"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := e.api.do(eng, http.MethodGet, "/api/v1/decisions/waiting-on-me/count"+tc.query, nil).ok(t, http.StatusOK).JSON(t)
			assert.EqualValues(t, 1, got["waiting"], "the count route takes no parameters (§5.2.4.1.7)")
		})
	}
}

func TestWaitingOnMeRoutesAnswerAFailedStore(t *testing.T) {
	e := newDecisionsHTTP(t, "")
	board := e.approver([]string{"board"}, identity.LevelNone)
	for _, path := range []string{"/api/v1/decisions/waiting-on-me", "/api/v1/decisions/waiting-on-me/count"} {
		got := serveCancelled(e.api, board, http.MethodGet, path)
		assert.Equal(t, http.StatusInternalServerError, got.Status, "a store failure answers 500: %s", got.Body)
	}
}

// sealingDecisionRows counts the decision records of the Tender.
func sealingDecisionRows(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM decision_record WHERE tender_id = $1`, tender).Scan(&n))
	return n
}

// sealingFixedGrants answers every user the same grant level on every Tender.
type sealingFixedGrants struct {
	level access.Level
	log   *sealingTenantLog
}

func (g sealingFixedGrants) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{Level: g.level}, nil
}

func (g sealingFixedGrants) BatchCheck(_ context.Context, tenant uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
	g.log.note(tenant)
	out := make([]access.Grant, len(pairs))
	for i := range out {
		out[i] = access.Grant{Level: g.level}
	}
	return out, nil
}

// sealingGrantLevel makes the decision service read Tenders through a grant check that answers the level. The env's own
// check gives only approve or nothing, so it cannot say a lower level.
func sealingGrantLevel(t *testing.T, e *decisionEnv, level access.Level) {
	t.Helper()
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	e.hook.TenderAccess = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(nil, sealingFixedGrants{level: level}, store), store, nil, nil, nil, nil))
}

func TestDecisionTake_RestrictedTender_RefusesByGrant(t *testing.T) {
	cases := []struct {
		name   string
		level  access.Level
		status int
		code   string
	}{
		{"no grant", access.LevelNone, http.StatusNotFound, "TENDER_NOT_FOUND"},
		{"a view grant", access.LevelView, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT"},
		{"an edit grant", access.LevelEdit, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionsHTTP(t, "")
			asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
			sealingGrantLevel(t, e.decisionEnv, tc.level)
			e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": "bid", "outcome": "bid", "rationale": "Strong fit."}).
				refused(t, tc.status, tc.code)
			for _, action := range []string{"approvals", "cancel"} {
				e.api.keyed(e.id, http.MethodPost, e.path(uuid.NewString(), action), map[string]any{"record_version": 1}).refused(t, tc.status, tc.code)
			}
			assert.Equal(t, "assessing", tenderState(t, e.tender))
			assert.Zero(t, sealingDecisionRows(t, e.tender), "nothing was written")
		})
	}
}

// sealingGate is every sealing route over services that hold only the Tender access check and the key runner, so a
// request the check admits would reach a nil dependency.
func sealingGate(t *testing.T, level access.Level) *httpAPI {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	depts := sealingDepts{sys: access.SystemDepartments{TenderBD: uuid.New()}}
	gate := svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, sealingFixedGrants{level: level}, store), store, nil, nil, nil, nil))
	writes := write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore())
	return newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{
		Artifacts:   svcseal.NewArtifactService(svcseal.ArtifactDeps{Tenders: gate, Writes: writes}),
		Decisions:   svcseal.NewDecisions(svcseal.DecisionDeps{Tenders: gate, Writes: writes}),
		Responses:   svcseal.NewResponses(svcseal.ResponseDeps{Tenders: gate, Writes: writes}),
		Risk:        svcseal.NewRisk(svcseal.RiskDeps{Tenders: gate, Writes: writes}),
		Submissions: svcseal.NewSubmissions(svcseal.SubmissionDeps{Tenders: gate, Writes: writes}),
	}))
}

// sealingGateRoutes are the Tender-scoped sealing routes with a well-formed request and the grant level each needs.
func sealingGateRoutes() []struct {
	method, path string
	body         map[string]any
	needs        access.Level
} {
	id := uuid.NewString()
	deliverable, artifacts := "/deliverables/"+id, "/artifacts/"+id
	decision, response, submission := "/decisions/"+id, "/counterparty-responses/"+id, "/submissions/"+id
	version := map[string]any{"record_version": 1}
	record := map[string]any{"kind": "client_letter", "channel": "email", "sent_at": "2026-12-01T09:30:00Z"}
	return []struct {
		method, path string
		body         map[string]any
		needs        access.Level
	}{
		{http.MethodGet, deliverable + "/artifacts", nil, access.LevelView},
		{http.MethodPost, deliverable + "/artifacts", nil, access.LevelApprove},
		{http.MethodPost, deliverable + "/approval", map[string]any{"artifact_id": id, "rendered_hash": strings.Repeat("a", 64)}, access.LevelApprove},
		{http.MethodGet, deliverable + "/approval-checks", nil, access.LevelView},
		{http.MethodGet, artifacts, nil, access.LevelView},
		{http.MethodGet, artifacts + "/content", nil, access.LevelView},
		{http.MethodGet, "/decisions", nil, access.LevelView},
		{http.MethodPost, "/decisions", map[string]any{"kind": "bid", "outcome": "bid", "rationale": "r"}, access.LevelApprove},
		{http.MethodGet, decision, nil, access.LevelView},
		{http.MethodPost, decision + "/cancel", version, access.LevelApprove},
		{http.MethodPost, decision + "/approvals", version, access.LevelApprove},
		{http.MethodGet, "/counterparty-responses", nil, access.LevelView},
		{http.MethodPost, "/counterparty-responses", map[string]any{"kind": "eoi_reply", "received_at": "2026-12-01T09:30:00Z"}, access.LevelEdit},
		{http.MethodGet, response, nil, access.LevelView},
		{http.MethodPost, response + "/correction", map[string]any{"received_at": "2026-12-01T09:30:00Z"}, access.LevelEdit},
		{http.MethodGet, "/risk-profile", nil, access.LevelView},
		{http.MethodGet, "/risk-profile/versions", nil, access.LevelView},
		{http.MethodPost, "/risk-profile/recompute", nil, access.LevelEdit},
		{http.MethodGet, "/submissions", nil, access.LevelView},
		{http.MethodPost, "/submissions", record, access.LevelEdit},
		{http.MethodGet, submission, nil, access.LevelView},
		{http.MethodGet, submission + "/content", nil, access.LevelView},
		{http.MethodPost, submission + "/correction", record, access.LevelEdit},
	}
}

func TestSealingRoutes_TenderTheCallerMayNotReach_AnswerByTheAccessCheck(t *testing.T) {
	tenant, tender := acceptedTender(t)
	_, restricted := acceptedTender(t)
	asReplica(t, "UPDATE tender SET restricted = true, tenant_id = '"+tenant.String()+"' WHERE id = '"+restricted.String()+"'")
	admin := func(tenantID uuid.UUID) identity.Identity {
		return identity.Identity{TenantID: tenantID, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin},
			AuthTime: time.Now().UTC().Format(time.RFC3339)}
	}
	cases := []struct {
		name   string
		caller identity.Identity
		tender uuid.UUID
		level  access.Level
		status int
		code   string
	}{
		{"a Tender of another tenant", admin(uuid.New()), tender, access.LevelApprove, http.StatusNotFound, "TENDER_NOT_FOUND"},
		{"a restricted Tender with no grant", admin(tenant), restricted, access.LevelNone, http.StatusNotFound, "TENDER_NOT_FOUND"},
		{"a restricted Tender with a grant below the route's level", admin(tenant), restricted, access.LevelView, http.StatusForbidden,
			"GRANT_LEVEL_INSUFFICIENT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := sealingGate(t, tc.level)
			for _, r := range sealingGateRoutes() {
				if tc.code == "GRANT_LEVEL_INSUFFICIENT" && r.needs == access.LevelView {
					continue
				}
				path := "/api/v1/tenders/" + tc.tender.String() + r.path
				var res *apiResponse
				if r.method == http.MethodGet {
					res = api.do(tc.caller, r.method, path, nil)
				} else {
					res = api.keyed(tc.caller, r.method, path, r.body)
				}
				t.Run(r.method+" "+r.path, func(t *testing.T) { res.refused(t, tc.status, tc.code) })
			}
		})
	}
}

func TestSealingRoutes_CallerWithNoStandingOnTheTender_AnswerTenderNotFound(t *testing.T) {
	tenant, tender := acceptedTender(t)
	nobody := identity.Identity{TenantID: tenant, UserID: uuid.New(), AuthTime: time.Now().UTC().Format(time.RFC3339)}
	api := sealingGate(t, access.LevelNone)
	for _, r := range sealingGateRoutes() {
		if r.method != http.MethodGet && !strings.HasSuffix(r.path, "/approval") && !strings.HasSuffix(r.path, "/approvals") {
			continue
		}
		path := "/api/v1/tenders/" + tender.String() + r.path
		t.Run(r.method+" "+r.path, func(t *testing.T) {
			if r.method == http.MethodGet {
				api.do(nobody, r.method, path, nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
				return
			}
			api.keyed(nobody, r.method, path, r.body).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
		})
	}
}

func TestArtifactRoutes_DeliverableOrArtifactOfAnotherTender_Answers404(t *testing.T) {
	e := newArtifactsHTTP(t)
	other := uuid.New()
	require.NoError(t, insertTender(asTenant(e.id.TenantID), tenantPool(t, postgres.RoleApp), other, e.id.TenantID))
	base := "/api/v1/tenders/" + other.String()

	e.api.do(e.id, http.MethodGet, base+"/artifacts/"+e.artifact.String(), nil).refused(t, http.StatusNotFound, "ARTIFACT_NOT_FOUND")
	e.api.do(e.id, http.MethodGet, base+"/artifacts/"+e.artifact.String()+"/content", nil).refused(t, http.StatusNotFound, "ARTIFACT_NOT_FOUND")
	e.api.keyed(e.id, http.MethodPost, base+"/deliverables/"+e.deliverable.String()+"/artifacts", nil).
		refused(t, http.StatusNotFound, "DELIVERABLE_NOT_FOUND")
}

// sealingGetGrants answers every user the same grant level on every Tender.
type sealingGetGrants struct {
	level access.Level
	log   *sealingTenantLog
}

func (g sealingGetGrants) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{Level: g.level}, nil
}

func (g sealingGetGrants) BatchCheck(_ context.Context, tenant uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
	g.log.note(tenant)
	out := make([]access.Grant, len(pairs))
	for i := range out {
		out[i] = access.Grant{Level: g.level}
	}
	return out, nil
}

// sealingGetRules makes a bid wait for the engineering approver, so the decision carries a slot.
func sealingGetRules() string {
	return `{"bid":[{"department_id":"` + engDept.String() + `","role_level":"approver"}]}`
}

// sealingGetTake takes a bid through the route on the Tender and answers the decision id.
func sealingGetTake(t *testing.T, e *decisionsHTTP, tender uuid.UUID) string {
	t.Helper()
	body := map[string]any{"kind": "bid", "outcome": "bid", "rationale": "Strong fit with our pipeline."}
	return e.api.keyed(e.id, http.MethodPost, "/api/v1/tenders/"+tender.String()+"/decisions", body).ok(t, http.StatusCreated).JSON(t)["id"].(string)
}

func TestDecisionGet_DecisionOutsideTheTender_Answers404DecisionNotFound(t *testing.T) {
	cases := []struct {
		name    string
		foreign func(t *testing.T, e *decisionsHTTP) string
	}{
		{"a decision of another Tender of the tenant", func(t *testing.T, e *decisionsHTTP) string {
			other := uuid.New()
			require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), other, e.id.TenantID))
			setTenderState(t, other, "assessing")
			withEstimate(t, other)
			return sealingGetTake(t, e, other)
		}},
		{"a decision of another tenant", func(t *testing.T, e *decisionsHTTP) string {
			rival := newDecisionsHTTP(t, sealingGetRules())
			return sealingGetTake(t, rival, rival.tender)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionsHTTP(t, sealingGetRules())
			foreign := tc.foreign(t, e)
			own := sealingGetTake(t, e, e.tender)
			e.api.do(e.id, http.MethodGet, e.path(foreign), nil).refused(t, http.StatusNotFound, "DECISION_NOT_FOUND")
			assert.Equal(t, own, e.api.do(e.id, http.MethodGet, e.path(own), nil).ok(t, http.StatusOK).JSON(t)["id"], "the Tender's own decision still reads")
		})
	}
}

func TestDecisionGet_TenderOfAnotherTenant_Answers404TenderNotFound(t *testing.T) {
	e := newDecisionsHTTP(t, sealingGetRules())
	id := sealingGetTake(t, e, e.tender)
	stranger := e.id
	stranger.TenantID, stranger.UserID = uuid.New(), uuid.New()
	e.api.do(stranger, http.MethodGet, e.path(id), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

func TestDecisionGet_RestrictedTender_AnswersByGrant(t *testing.T) {
	cases := []struct {
		name   string
		level  access.Level
		status int
	}{
		{"no grant", access.LevelNone, http.StatusNotFound},
		{"a grant at view level", access.LevelView, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionsHTTP(t, sealingGetRules())
			id := sealingGetTake(t, e, e.tender)
			asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			log := &sealingTenantLog{}
			e.hook.TenderAccess = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(nil, sealingGetGrants{level: tc.level, log: log}, store), store, nil, nil, nil, nil))
			res := e.api.do(e.id, http.MethodGet, e.path(id), nil)
			defer log.onlyAskedAbout(t, e.id.TenantID)
			if tc.status == http.StatusNotFound {
				res.refused(t, tc.status, "TENDER_NOT_FOUND")
				return
			}
			got := res.ok(t, tc.status).JSON(t)
			assert.Equal(t, id, got["id"])
			assert.Equal(t, "Strong fit with our pipeline.", got["rationale"], "a view grant reads the full decision with its rationale")
			assert.NotEmpty(t, got["slots"])
		})
	}
}

// onHoldDecisions are the kinds that take a decision in some state, each with an outcome of its own.
var onHoldDecisions = []struct{ kind, outcome string }{
	{"bid", "bid"}, {"no_bid", "no_bid"}, {"reject", "reject"}, {"eoi_response", "decline"}, {"prequalification_pursuit", "decline"},
	{"strategy_approval", "approved"}, {"vendor_selection", "selected"}, {"price", "approved"}, {"validity_extension", "accept"},
	{"contract_acceptance", "accept"},
}

func TestDecisionTake_TenderOnHold_RefusesEveryKindButWithdraw(t *testing.T) {
	e := newDecisionsHTTP(t, "")
	sealingForceState(t, e.tender, "on_hold")
	for _, tc := range onHoldDecisions {
		t.Run(tc.kind, func(t *testing.T) {
			e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": tc.kind, "outcome": tc.outcome, "rationale": "Hold."}).
				refused(t, http.StatusConflict, "TENDER_ON_HOLD")
		})
	}
	assert.Equal(t, "on_hold", tenderState(t, e.tender))
	assert.Zero(t, sealingDecisionRows(t, e.tender), "no refusal wrote a decision")
}

func TestDecisionTake_WithdrawOnTenderOnHold_Seals(t *testing.T) {
	e := newDecisionsHTTP(t, "")
	sealingForceState(t, e.tender, "on_hold")
	d := e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": "withdraw", "outcome": "withdraw", "rationale": "Pulling out."}).
		ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "sealed", d["state"])
	assert.Equal(t, "withdrawn", tenderState(t, e.tender), "the sealed withdrawal moves the held Tender (§7.4.2 step 8)")
}

func TestDecisionTake_UncodedServiceError_Answers500(t *testing.T) {
	cases := []struct{ name, target string }{
		{"a failed read of the live decision", "seal.LiveBidDecision#1"},
		{"a failed insert of the decision", "seal.InsertDecision#1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFaults()
			e := newDecisionEnvWith(t, "", f)
			api := newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Decisions: e.svc}))
			f.mu.Lock()
			f.target, f.armed = tc.target, true
			f.mu.Unlock()
			path := "/api/v1/tenders/" + e.tender.String() + "/decisions"
			got := api.keyed(e.id, http.MethodPost, path, map[string]any{"kind": "bid", "outcome": "bid", "rationale": "Strong fit."})
			got.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
			assert.Equal(t, path, got.JSON(t)["instance"])
			assert.Zero(t, sealingDecisionRows(t, e.tender), "a failed take writes no decision")
		})
	}
}

func TestDecisionTake_RefusedReference_CarriesTheReasonInTheDetail(t *testing.T) {
	missing := uuid.NewString()
	cases := []struct {
		name   string
		state  string
		body   map[string]any
		detail string
	}{
		{"a Stage that is not a Stage of the Tender", "assessing", map[string]any{"kind": "bid", "outcome": "bid", "stage_id": missing},
			"the Stage is not a live Stage of the Tender"},
		{"a Risk Profile that is not a version of the Tender", "assessing", map[string]any{"kind": "bid", "outcome": "bid", "risk_profile_id": missing},
			"the Risk Profile is not a version of the Tender"},
		{"a price with no Deliverable", "active", map[string]any{"kind": "price", "outcome": "approved"}, "the decision names no Deliverable"},
		{"a vendor selection with no Package under evaluation", "active", map[string]any{"kind": "vendor_selection", "outcome": "selected"},
			"no Package of the Tender is under evaluation"},
	}
	seen := map[string]bool{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDecisionsHTTP(t, "")
			setTenderState(t, e.tender, tc.state)
			tc.body["rationale"] = "Strong fit."
			got := e.api.keyed(e.id, http.MethodPost, e.path(), tc.body)
			got.refused(t, http.StatusUnprocessableEntity, "DECISION_REFERENCE_INVALID")
			assert.Equal(t, tc.detail, got.JSON(t)["detail"])
		})
		assert.False(t, seen[tc.detail], "each failed check has a message of its own")
		seen[tc.detail] = true
	}
}

func TestDecisionRoutesAnswerAnUnknownTender(t *testing.T) {
	e := newDecisionsHTTP(t, "")
	ghost := "/api/v1/tenders/" + uuid.NewString() + "/decisions"
	e.api.do(e.id, http.MethodGet, ghost, nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	e.api.keyed(e.id, http.MethodPost, ghost, map[string]any{"kind": "bid", "outcome": "bid", "rationale": "r"}).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	e.api.keyed(e.id, http.MethodPost, ghost+"/"+uuid.NewString()+"/cancel", map[string]any{"record_version": 1}).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	e.api.keyed(e.id, http.MethodPost, ghost+"/"+uuid.NewString()+"/approvals", map[string]any{"record_version": 1}).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	member := e.id
	member.Roles = nil
	e.api.do(e.id, http.MethodGet, e.path()+"/"+uuid.NewString(), nil).refused(t, http.StatusNotFound, "DECISION_NOT_FOUND")
	e.api.do(member, http.MethodGet, e.path(), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

func TestSubmissionRoutesNameAndServeTheSealedRecord(t *testing.T) {
	e := newSubEnv(t)
	api := newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Submissions: e.submissions}))
	base := "/api/v1/tenders/" + e.tender.String() + "/submissions"
	made := api.keyed(e.id, http.MethodPost, base, map[string]any{"kind": "client_letter", "channel": "email", "sent_at": time.Now().UTC().Format(time.RFC3339)}).
		ok(t, http.StatusCreated).JSON(t)
	id := made["id"].(string)
	assert.Nil(t, made["sealed_download_url"], "a recording answer names no download")

	got := api.do(e.id, http.MethodGet, base+"/"+id, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, base+"/"+id+"/content", got["sealed_download_url"], "the single read names the content route")
	list := api.do(e.id, http.MethodGet, base, nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, list, 1)
	assert.Nil(t, list[0]["sealed_download_url"], "a list item names no download")

	content := api.do(e.id, http.MethodGet, got["sealed_download_url"].(string), nil).ok(t, http.StatusOK)
	assert.Equal(t, "application/json", content.Header.Get("Content-Type"))
	assert.Equal(t, "attachment; filename="+id+".json", content.Header.Get("Content-Disposition"))
	assert.Contains(t, string(content.Body), `"record_sha256"`, "the decrypted sealed record")
	api.do(e.id, http.MethodGet, base+"/"+uuid.NewString()+"/content", nil).refused(t, http.StatusNotFound, "SUBMISSION_NOT_FOUND")
}

// sealingBelowViewCase is a grant that gives no view, so a restricted Tender answers a caller holding it as it answers
// one with no grant.
type sealingBelowViewCase struct {
	name  string
	grant access.Grant
}

func sealingBelowViewCases() []sealingBelowViewCase {
	past := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	return []sealingBelowViewCase{
		{"a grant at none level", access.Grant{Level: access.LevelNone}},
		{"a view grant that has expired", access.Grant{Level: access.LevelView, ExpiresAt: &past}},
	}
}

func TestArtifactRoutesApprovalChecks_RestrictedTenderGrantBelowView_Answers404(t *testing.T) {
	for _, tc := range sealingBelowViewCases() {
		t.Run(tc.name, func(t *testing.T) {
			e := sealingChecksHTTP(t, sealingChecksAccess{grants: &sealingRejectGrants{grant: tc.grant}})
			asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
			writes := tenderWrites(t, e.tender)
			before := writes()

			res := e.api.do(e.approver, http.MethodGet, e.deliverablePath("approval-checks"), nil)

			res.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			assert.NotContains(t, res.JSON(t), "artifact_id", "a refused read carries no checks")
			assert.Equal(t, before, writes(), "the refusal wrote no evidence entry or event")
		})
	}
}

// sealingBelowViewDecision takes a decision on the Tender, restricts the Tender and makes the grant check answer the
// grant.
func sealingBelowViewDecision(t *testing.T, grant access.Grant) (*decisionsHTTP, string) {
	t.Helper()
	e := newDecisionsHTTP(t, sealingGetRules())
	id := sealingGetTake(t, e, e.tender)
	asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	e.hook.TenderAccess = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(nil, &sealingRejectGrants{grant: grant}, store), store, nil, nil, nil, nil))
	return e, id
}

func TestDecisionList_RestrictedTenderGrantBelowView_Answers404(t *testing.T) {
	for _, tc := range sealingBelowViewCases() {
		t.Run(tc.name, func(t *testing.T) {
			e, id := sealingBelowViewDecision(t, tc.grant)
			writes := tenderWrites(t, e.tender)
			before := writes()

			res := e.api.do(e.id, http.MethodGet, e.path(), nil)

			res.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			assert.NotContains(t, string(res.Body), id, "a refused list names no decision")
			assert.Equal(t, 1, sealingDecisionRows(t, e.tender), "the decision is untouched")
			assert.Equal(t, before, writes(), "the refusal wrote no evidence entry or event")
		})
	}
}

func TestDecisionGet_RestrictedTenderGrantBelowView_Answers404(t *testing.T) {
	for _, tc := range sealingBelowViewCases() {
		t.Run(tc.name, func(t *testing.T) {
			e, id := sealingBelowViewDecision(t, tc.grant)
			writes := tenderWrites(t, e.tender)
			before := writes()

			res := e.api.do(e.id, http.MethodGet, e.path(id), nil)

			res.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			assert.NotContains(t, string(res.Body), "Strong fit with our pipeline.", "a refused read carries no rationale")
			assert.Equal(t, 1, sealingDecisionRows(t, e.tender), "the decision is untouched")
			assert.Equal(t, before, writes(), "the refusal wrote no evidence entry or event")
		})
	}
}

func TestSubmissionRoutesList_CursorReusedUnderAnotherFilter_ContinuesFromItsPositionUnderTheNewFilter(t *testing.T) {
	e := newSubmissionsHTTP(t)
	e.activate(t)
	e.api.keyed(e.id, http.MethodPost, e.path(), e.offerBody(t)).ok(t, http.StatusCreated)
	e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": "client_letter", "channel": "email", "sent_at": sentAt(t, 20)}).ok(t, http.StatusCreated)

	page := e.api.do(e.id, http.MethodGet, e.path()+"?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	head := page.Items(t)[0]
	cursor := "&cursor=" + url.QueryEscape(page.Next(t))
	rest := e.api.do(e.id, http.MethodGet, e.path()+"?limit=1"+cursor, nil).ok(t, http.StatusOK)
	require.Len(t, rest.Items(t), 1)
	tail := rest.Items(t)[0]
	require.NotEqual(t, head["kind"], tail["kind"])

	same := e.api.do(e.id, http.MethodGet, e.path()+"?kind="+tail["kind"].(string)+cursor, nil).ok(t, http.StatusOK)
	require.Len(t, same.Items(t), 1, "a cursor reused under the kind of the next record continues there")
	assert.Equal(t, tail["id"], same.Items(t)[0]["id"])
	before := e.api.do(e.id, http.MethodGet, e.path()+"?kind="+head["kind"].(string)+cursor, nil).ok(t, http.StatusOK)
	assert.Empty(t, before.Items(t), "the record the cursor passed is not listed again under its own kind")
	other := e.api.do(e.id, http.MethodGet, e.path()+"?package_id="+uuid.NewString()+cursor, nil).ok(t, http.StatusOK)
	assert.Empty(t, other.Items(t), "a cursor reused under another package_id answers 200, with that package's records after it")
}

func TestArtifactRoutesList_HandMadeCursorOfAnyIdAndTime_AnswersFromThatIdWithoutLeaking(t *testing.T) {
	e := newArtifactsHTTP(t)
	rows := sealingArtSeed(t, e)
	foreign := uuid.New()
	sealingArtInsert(t, uuid.New(), e.deliverable, foreign, "sealed")
	cursor := func(id uuid.UUID, at string) string {
		raw := fmt.Sprintf(`{"r":%q,"i":%q}`, at, id)
		return "&cursor=" + url.QueryEscape(base64.RawURLEncoding.EncodeToString([]byte(raw)))
	}
	path := e.deliverablePath("artifacts") + "?state=sealed"

	got := e.api.do(e.id, http.MethodGet, path+cursor(rows.sealedNew, "2001-02-03T04:05:06Z"), nil).ok(t, http.StatusOK)
	assert.Equal(t, []string{rows.sealedOld.String()}, sealingArtPageIDs(t, got), "the page starts after the cursor id whatever its time")
	same := e.api.do(e.id, http.MethodGet, path+cursor(rows.sealedNew, "2099-12-31T23:59:59Z"), nil).ok(t, http.StatusOK)
	assert.Equal(t, sealingArtPageIDs(t, got), sealingArtPageIDs(t, same), "the cursor time is not used")
	unknown := e.api.do(e.id, http.MethodGet, path+cursor(uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff"), "2001-02-03T04:05:06Z"), nil).ok(t, http.StatusOK)
	assert.ElementsMatch(t, []string{rows.sealedNew.String(), rows.sealedOld.String()}, sealingArtPageIDs(t, unknown), "an arbitrary id lists only the Deliverable's own artifacts")
}

// sealingViewer is a caller with no role and no department, on a Restricted Tender through the gate it returns.
func sealingViewer(t *testing.T, tenant, tender uuid.UUID) (identity.Identity, svclc.Gate) {
	t.Helper()
	asReplica(t, "UPDATE tender SET restricted = true, shared_department_ids = '{}' WHERE id = '"+tender.String()+"'")
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	gate := svclc.NewGate(svclc.NewTenders(svclc.NewAccess(sealingDepts{}, sealingFixedGrants{level: access.LevelView}, store), store, nil, nil, nil, nil))
	return identity.Identity{TenantID: tenant, UserID: uuid.New()}, gate
}

func TestSealingReads_AViewGrantWithNoRoleReadsThem(t *testing.T) {
	t.Run("an artifact, not the approval checks", func(t *testing.T) {
		e := newApprovalEnv(t)
		viewer, gate := sealingViewer(t, e.id.TenantID, e.tender)
		e.deps.Tenders = gate
		h := &artifactsHTTP{approvalEnv: e, api: newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Artifacts: svcseal.NewArtifactService(e.deps)}))}

		got := h.api.do(viewer, http.MethodGet, h.artifactPath(e.artifact.String()), nil).ok(t, http.StatusOK).JSON(t)

		assert.Equal(t, e.artifact.String(), got["id"])
		assert.NotEmpty(t, got["rendered_hash"])
		h.api.do(viewer, http.MethodGet, h.deliverablePath("approval-checks"), nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	})
	t.Run("a decision with its rationale and slots", func(t *testing.T) {
		e := newDecisionsHTTP(t, sealingGetRules())
		id := sealingGetTake(t, e, e.tender)
		viewer, gate := sealingViewer(t, e.id.TenantID, e.tender)
		e.hook.TenderAccess = gate

		got := e.api.do(viewer, http.MethodGet, e.path(id), nil).ok(t, http.StatusOK).JSON(t)

		assert.Equal(t, "Strong fit with our pipeline.", got["rationale"])
		assert.Len(t, got["slots"], 1)
	})
	t.Run("the risk profile", func(t *testing.T) {
		e := newRiskHTTP(t)
		e.key(t, 45.0, 30.0)
		_, _, err := e.recompute("sealing-viewer")
		require.NoError(t, err)
		viewer, gate := sealingViewer(t, e.id.TenantID, e.tender)
		e.lock.TenderAccess = gate

		got := e.api.do(viewer, http.MethodGet, e.path(), nil).ok(t, http.StatusOK).JSON(t)

		assert.EqualValues(t, 1, got["version_no"])
	})
	t.Run("the content of a Submission record", func(t *testing.T) {
		e := newSubmissionsHTTP(t)
		id := e.api.keyed(e.id, http.MethodPost, e.path(), map[string]any{"kind": "client_letter", "channel": "email", "sent_at": sentAt(t, 10)}).
			ok(t, http.StatusCreated).JSON(t)["id"].(string)
		viewer, gate := sealingViewer(t, e.id.TenantID, e.tender)
		e.lock.TenderAccess = gate

		got := e.api.do(viewer, http.MethodGet, e.path(id, "content"), nil).ok(t, http.StatusOK)

		assert.Contains(t, string(got.Body), `"record_sha256"`)
	})
}

func TestArtifactRoutes_WhoRendersAndReadsTheChecks(t *testing.T) {
	e := newArtifactsHTTP(t)
	var department uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT owning_department_id FROM deliverable WHERE id = $1`, e.deliverable).Scan(&department))
	// Every caller has standing on the Tender through a department that contributes to the Deliverable.
	contributing := uuid.New()
	asReplica(t, "UPDATE deliverable SET contributing_department_ids = ARRAY['"+contributing.String()+"'::uuid] WHERE id = '"+e.deliverable.String()+"'")
	caller := func(roles []string, departments map[uuid.UUID]identity.Level) identity.Identity {
		all := map[uuid.UUID]identity.Level{contributing: identity.LevelApprover}
		maps.Copy(all, departments)
		return identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Roles: roles, Departments: all}
	}
	cases := []struct {
		name    string
		caller  identity.Identity
		allowed bool
	}{
		{"a preparator of the owning department", caller(nil, map[uuid.UUID]identity.Level{department: identity.LevelPreparator}), false},
		{"no level in the owning department", caller(nil, nil), false},
		{"an approver of another department", caller(nil, map[uuid.UUID]identity.Level{uuid.New(): identity.LevelApprover}), false},
		{"a tenant admin without the Tender Admin role", caller([]string{"tenant_admin"}, nil), false},
		{"a reviewer of the owning department", caller(nil, map[uuid.UUID]identity.Level{department: identity.LevelReviewer}), true},
		{"a Tender Admin with no department", caller([]string{identity.RoleTenderAdmin}, nil), true},
	}
	// The refusals run first: an allowed render replaces the live artifact.
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checks := e.api.do(tc.caller, http.MethodGet, e.deliverablePath("approval-checks"), nil)
			render := e.api.keyed(tc.caller, http.MethodPost, e.deliverablePath("artifacts"), nil)
			if !tc.allowed {
				checks.refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
				render.refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
				return
			}
			checks.ok(t, http.StatusOK)
			render.ok(t, http.StatusCreated)
		})
	}
}

func TestSubmissionRoutes_ARecordOfAnotherTenderIsNotFound(t *testing.T) {
	e := newSubmissionsHTTP(t)
	letter := map[string]any{"kind": "client_letter", "channel": "email", "sent_at": sentAt(t, 10)}
	id := e.api.keyed(e.id, http.MethodPost, e.path(), letter).ok(t, http.StatusCreated).JSON(t)["id"].(string)
	other := uuid.New()
	require.NoError(t, insertTender(asTenant(e.id.TenantID), tenantPool(t, postgres.RoleApp), other, e.id.TenantID))
	base := "/api/v1/tenders/" + other.String() + "/submissions/" + id

	e.api.do(e.id, http.MethodGet, base, nil).refused(t, http.StatusNotFound, "SUBMISSION_NOT_FOUND")
	e.api.do(e.id, http.MethodGet, base+"/content", nil).refused(t, http.StatusNotFound, "SUBMISSION_NOT_FOUND")
	e.api.keyed(e.id, http.MethodPost, base+"/correction", letter).refused(t, http.StatusNotFound, "SUBMISSION_NOT_FOUND")
	assert.Zero(t, sealingCorrections(t, e.tender, uuid.MustParse(id)))
}

func TestSubmissionCorrectionRoute_AdmitsTenderBDAndTenderAdminOnly(t *testing.T) {
	e := newSubmissionsHTTP(t)
	bdDepartment := uuid.New()
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	e.lock.TenderAccess = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(sealingDepts{sys: access.SystemDepartments{TenderBD: bdDepartment}},
		sealingFixedGrants{level: access.LevelEdit}, store), store, nil, nil, nil, nil))
	letter := map[string]any{"kind": "client_letter", "channel": "email", "sent_at": sentAt(t, 10)}
	id := e.api.keyed(e.id, http.MethodPost, e.path(), letter).ok(t, http.StatusCreated).JSON(t)["id"].(string)
	member := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Roles: []string{"tender_member"},
		Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelApprover}}
	bd := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{bdDepartment: identity.LevelPreparator}}

	e.api.keyed(member, http.MethodPost, e.path(id, "correction"), letter).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	assert.Zero(t, sealingCorrections(t, e.tender, uuid.MustParse(id)))
	e.api.keyed(bd, http.MethodPost, e.path(id, "correction"), letter).ok(t, http.StatusCreated)
}
