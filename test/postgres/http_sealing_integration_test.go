//go:build integration

package postgres_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sealinghttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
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
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, approval_limits) VALUES ($1, $2)`, e.id.TenantID,
		`[{"decision_kind":"bid","min_risk_score":0,"approver_role":"board"}]`)
	require.NoError(t, err)
	insertRiskProfile(t, e.id.TenantID, e.tender, "40.00")
	return e.api.do(e.id, http.MethodPost, e.path(), map[string]any{"kind": "bid", "outcome": "bid", "rationale": "Strong fit with our pipeline."},
		"Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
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
	assert.Empty(t, rest.Next(t))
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

func TestArtifactRoutesListRenderAndRead(t *testing.T) {
	e := newArtifactsHTTP(t)
	list := e.api.do(e.id, http.MethodGet, e.deliverablePath("artifacts"), nil).ok(t, http.StatusOK)
	require.Len(t, list.Items(t), 1)
	live := list.Items(t)[0]
	assert.Equal(t, e.artifact.String(), live["id"])
	assert.Equal(t, "rendered", live["state"])
	assert.Equal(t, "/api/v1/tenders/"+e.tender.String()+"/artifacts/"+e.artifact.String()+"/content", live["download_url"], "a live artifact names its content route")
	assert.NotEmpty(t, live["source_versions"])
	assert.Empty(t, list.Next(t))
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
	e.api.keyed(e.id, http.MethodPost, e.path("recompute"), map[string]any{"force": true}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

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
	assert.Empty(t, older.Next(t))
	e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+uuid.NewString()+"/risk-profile/versions", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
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
		"included_artifact_ids": []any{e.artifact}, "external_inputs": []any{map[string]any{"name": "Price book", "hash": strings.Repeat("0", 64)}},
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
	fix["channel"] = "email"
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

func TestWaitingOnMeRoutesAnswerAFailedStore(t *testing.T) {
	e := newDecisionsHTTP(t, "")
	board := e.approver([]string{"board"}, identity.LevelNone)
	for _, path := range []string{"/api/v1/decisions/waiting-on-me", "/api/v1/decisions/waiting-on-me/count"} {
		got := serveCancelled(e.api, board, http.MethodGet, path)
		assert.Equal(t, http.StatusInternalServerError, got.Status, "a store failure answers 500: %s", got.Body)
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
