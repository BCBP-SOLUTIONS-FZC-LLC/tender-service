//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	authoringhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/ratelimit"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
)

// authHTTP is the Authoring module's real services behind the real router: the automation env's Authoring, extended with
// the key-field and term sources the register routes need and a catalog for the force routes.
type authHTTP struct {
	*automationEnv
	api *httpAPI
}

func newAuthHTTP(t *testing.T) *authHTTP {
	t.Helper()
	e := newAutomationEnv(t, nil)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7"}`))
	require.NoError(t, err)
	keys := svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		pgdoc.NewStore(pool), fixedProfile{prof}, openCrypto{}, pgevidence.NewLog())
	plan := []portlc.Node{{Key: "Eng/Prep"}, {Key: "Eng/Review"}, {Key: "Ops/Next"}}
	e.svc = svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: e.store, Reads: e.store, Tenders: svclc.NewGate(e.tenders), Engine: e.engine,
		Steps: e.engine, Catalog: planCatalog{nodes: plan}, Failures: svclc.NewRecorder(pglc.NewStore(pool), pgevidence.NewLog(), "authoring"),
		Grants: e.grants, Profiles: e.profiles, Objects: e.objects, Crypto: openCrypto{}, Cache: e.cache, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), Writes: e.writes, Lease: 10 * time.Second, FileMaxBytes: 1 << 30,
		Artifacts:  svcseal.NewArtifacts(pgseal.NewStore(pool), e.objects, openCrypto{}, pgevidence.NewLog()),
		Generation: e.gen, Principals: fixedPrincipal{id: e.principal}, Entitlements: &fixedEntitlements{state: "active"},
		Limiter: ratelimit.New(nil), GenerationLimit: ratelimit.Limit{PerUser: 10, PerTenant: 120},
		Keys: keys, Terms: &fixedTerms{},
	})
	api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: e.svc}))
	return &authHTTP{automationEnv: e, api: api}
}

func (e *authHTTP) path(parts ...string) string {
	return "/api/v1/tenders/" + e.tender.String() + "/" + strings.Join(parts, "/")
}

// sectionRV is the record version of a Section as the read route answers it.
func (e *authHTTP) sectionRV(t *testing.T, section uuid.UUID) int64 {
	t.Helper()
	got := e.api.do(e.id, http.MethodGet, e.path("sections", section.String()), nil).ok(t, http.StatusOK).JSON(t)
	return int64(got["record_version"].(float64))
}

func (e *authHTTP) deliverableRV(t *testing.T) int64 {
	t.Helper()
	got := e.api.do(e.id, http.MethodGet, e.path("deliverables", e.deliverable.String()), nil).ok(t, http.StatusOK).JSON(t)
	return int64(got["record_version"].(float64))
}

// submitOver saves a draft and submits it through the routes as the preparator, and returns the response body.
func (e *authHTTP) submitOver(t *testing.T, section uuid.UUID, text string) map[string]any {
	t.Helper()
	draft := e.api.do(e.preparator, http.MethodPut, e.path("sections", section.String(), "draft"), map[string]any{"text": text, "record_version": 0}).
		ok(t, http.StatusOK).JSON(t)
	return e.api.keyed(e.preparator, http.MethodPost, e.path("sections", section.String(), "versions"), map[string]any{
		"source": "draft", "section_record_version": e.sectionRV(t, section), "draft_record_version": draft["record_version"],
	}).ok(t, http.StatusCreated).JSON(t)
}

func TestAuthoringReadRoutes(t *testing.T) {
	e := newAuthHTTP(t)
	scope, method := e.section(t, "scope"), e.section(t, "method")
	holder := uuid.New()
	e.engine.steps = []portlc.Step{{ID: uuid.New(), InstanceID: e.instance, NodeKey: "Eng/Prep", Status: "READY", Holders: []uuid.UUID{e.preparator.UserID, holder}}}
	submitted := e.submitOver(t, scope, "Our method statement.")
	version := submitted["content_version"].(map[string]any)
	fileVersion := e.version(t, method, new("programme.xlsx"))
	_, err := admin(t).Exec(context.Background(), `INSERT INTO section_draft (tenant_id, section_id, saved_by_subject_id, protected)
		VALUES ($1, $2, $3, 'p')`, e.id.TenantID, method, e.id.UserID)
	require.NoError(t, err)
	second, _ := e.fileDeliverable(t)

	// The Deliverable list counts Sections by state and pages by id.
	list := e.api.do(e.id, http.MethodGet, e.path("deliverables"), nil).ok(t, http.StatusOK)
	require.Len(t, list.Items(t), 2)
	paged := e.api.do(e.id, http.MethodGet, e.path("deliverables")+"?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, paged.Items(t), 1)
	require.NotEmpty(t, paged.Next(t), "one Deliverable per page leaves the second for the next")
	rest := e.api.do(e.id, http.MethodGet, e.path("deliverables")+"?limit=1&cursor="+url.QueryEscape(paged.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, rest.Items(t), 1)
	assert.NotEqual(t, paged.Items(t)[0]["id"], rest.Items(t)[0]["id"])
	assert.Empty(t, rest.Next(t))
	byState := e.api.do(e.id, http.MethodGet, e.path("deliverables")+"?state=approved&stage_id="+e.stage.String()+"&department_id="+engDept.String(), nil).ok(t, http.StatusOK)
	assert.Empty(t, byState.Items(t), "the state filter applies")
	offer := e.api.do(e.id, http.MethodGet, e.path("deliverables")+"?state=in_preparation", nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, offer, 1)
	assert.Equal(t, e.deliverable.String(), offer[0]["id"])
	assert.Equal(t, "offer", offer[0]["deliverable_key"])
	counts := offer[0]["section_counts"].(map[string]any)
	assert.EqualValues(t, 1, counts["drafting"], "the file version moved the method Section to drafting")
	assert.EqualValues(t, 1, counts["in_review"], "the submitted scope waits for review")

	one := e.api.do(e.id, http.MethodGet, e.path("deliverables", e.deliverable.String()), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, one["step_known"])
	step := one["current_step"].(map[string]any)
	assert.EqualValues(t, authoring.TierPrepare, step["tier"])
	assert.Equal(t, "Eng/Prep", step["node_key"])
	assert.Equal(t, []any{e.preparator.UserID.String(), holder.String()}, step["assignee_user_ids"])
	assert.Equal(t, "NOT_COMPUTED", one["evidence_grade"])
	assert.Equal(t, engDept.String(), one["owning_department_id"])
	e.api.do(e.id, http.MethodGet, e.path("deliverables", uuid.NewString()), nil).refused(t, http.StatusNotFound, "DELIVERABLE_NOT_FOUND")
	assert.NotContains(t, e.api.do(e.id, http.MethodGet, e.path("deliverables", second.String()), nil).ok(t, http.StatusOK).JSON(t), "current_step",
		"a Deliverable no step names has no current step")

	sections := e.api.do(e.id, http.MethodGet, e.path("deliverables", e.deliverable.String(), "sections")+"?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, sections.Items(t), 1)
	assert.Equal(t, scope.String(), sections.Items(t)[0]["id"])
	assert.Equal(t, "Scope", sections.Items(t)[0]["title"])
	require.NotEmpty(t, sections.Next(t))
	tail := e.api.do(e.id, http.MethodGet, e.path("deliverables", e.deliverable.String(), "sections")+"?limit=1&cursor="+url.QueryEscape(sections.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, tail.Items(t), 1)
	assert.Equal(t, method.String(), tail.Items(t)[0]["id"])
	assert.Equal(t, true, tail.Items(t)[0]["has_draft"])
	assert.Empty(t, tail.Next(t))

	sec := e.api.do(e.id, http.MethodGet, e.path("sections", scope.String()), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "in_review", sec["state"])
	assert.Equal(t, version["id"], sec["current_version"].(map[string]any)["id"])
	assert.Equal(t, true, sec["two_person_rule"])
	assert.Equal(t, []any{}, sec["outcomes"])
	e.api.do(e.id, http.MethodGet, e.path("sections", uuid.NewString()), nil).refused(t, http.StatusNotFound, "SECTION_NOT_FOUND")

	versions := e.api.do(e.id, http.MethodGet, e.path("sections", scope.String(), "versions"), nil).ok(t, http.StatusOK)
	require.Len(t, versions.Items(t), 1)
	assert.Equal(t, version["id"], versions.Items(t)[0]["id"])
	assert.EqualValues(t, 1, versions.Items(t)[0]["version_no"])
	e.api.do(e.id, http.MethodGet, e.path("sections", scope.String(), "versions")+"?cursor="+url.QueryEscape("MQ")+"&limit=1", nil).ok(t, http.StatusOK)

	text := e.api.do(e.id, http.MethodGet, e.path("sections", scope.String(), "versions", version["id"].(string)), nil).ok(t, http.StatusOK)
	assert.Equal(t, "no-store", text.Header.Get("Cache-Control"))
	assert.Equal(t, "Our method statement.", text.JSON(t)["content"], "a text version is returned inline")
	assert.Nil(t, text.JSON(t)["download_url"])
	file := e.api.do(e.id, http.MethodGet, e.path("sections", method.String(), "versions", fileVersion.String()), nil).ok(t, http.StatusOK).JSON(t)
	assert.Contains(t, file["download_url"], "https://objects.test/", "a file version is a presigned link")
	assert.NotNil(t, file["expires_at"])
	assert.Nil(t, file["content"])
	e.api.do(e.id, http.MethodGet, e.path("sections", scope.String(), "versions", uuid.NewString()), nil).refused(t, http.StatusNotFound, "CONTENT_VERSION_NOT_FOUND")

	// The work list names the Deliverables whose step the caller holds.
	_, err = admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'in_preparation' WHERE id = $1`, e.deliverable)
	require.NoError(t, err)
	mine := identity.Identity{TenantID: e.id.TenantID, UserID: holder, Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator}}
	work := e.api.do(mine, http.MethodGet, "/api/v1/deliverable-work-items?step=prepare", nil).ok(t, http.StatusOK)
	require.Len(t, work.Items(t), 1)
	assert.Equal(t, "engine", work.JSON(t)["source"])
	assert.Equal(t, e.deliverable.String(), work.Items(t)[0]["deliverable_id"])
	assert.Equal(t, "prepare", work.Items(t)[0]["step"])
	assert.Equal(t, true, work.Items(t)[0]["holder_verified"])
	assert.Empty(t, e.api.do(mine, http.MethodGet, "/api/v1/deliverable-work-items?step=review&limit=5", nil).ok(t, http.StatusOK).Items(t))
	e.api.do(mine, http.MethodGet, "/api/v1/deliverable-work-items?step=audit", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
}

func TestDraftAndSubmissionRoutes(t *testing.T) {
	e := newAuthHTTP(t)
	scope := e.section(t, "scope")
	draft := e.path("sections", scope.String(), "draft")
	e.api.do(e.preparator, http.MethodGet, draft, nil).refused(t, http.StatusNotFound, "DRAFT_NOT_FOUND")

	saved := e.api.do(e.preparator, http.MethodPut, draft, map[string]any{"text": "First thoughts.", "record_version": 0}).ok(t, http.StatusOK)
	assert.Equal(t, "no-store", saved.Header.Get("Cache-Control"))
	body := saved.JSON(t)
	assert.Equal(t, "First thoughts.", body["text"])
	assert.EqualValues(t, 1, body["record_version"])
	assert.Equal(t, e.preparator.UserID.String(), body["saved_by_subject_id"])
	assert.Equal(t, "not_started", body["section_state"], "a save moves no state")
	e.api.do(e.preparator, http.MethodPut, draft, map[string]any{"text": "Again from zero.", "record_version": 0}).
		refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	e.api.do(e.preparator, http.MethodPut, draft, map[string]any{"text": strings.Repeat("a", 900001), "record_version": 1}).
		refused(t, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE")
	got := e.api.do(e.preparator, http.MethodGet, draft, nil).ok(t, http.StatusOK)
	assert.Equal(t, "no-store", got.Header.Get("Cache-Control"))
	assert.Equal(t, "First thoughts.", got.JSON(t)["text"])

	e.api.do(e.preparator, http.MethodDelete, draft, nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.preparator, http.MethodDelete, draft+"?record_version=0", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.preparator, http.MethodDelete, draft+"?record_version=7", nil).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	deleted := e.api.do(e.preparator, http.MethodDelete, draft+"?record_version=1", nil).ok(t, http.StatusNoContent)
	assert.Empty(t, deleted.Body)
	e.api.do(e.preparator, http.MethodGet, draft, nil).refused(t, http.StatusNotFound, "DRAFT_NOT_FOUND")

	// A submission records a version and replays under the same key.
	saved = e.api.do(e.preparator, http.MethodPut, draft, map[string]any{"text": "Scope of works.", "record_version": 0}).ok(t, http.StatusOK)
	submit := e.path("sections", scope.String(), "versions")
	request := map[string]any{"source": "draft", "section_record_version": e.sectionRV(t, scope), "draft_record_version": saved.JSON(t)["record_version"]}
	e.api.do(e.preparator, http.MethodPost, submit, request).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	e.api.keyed(e.reviewer, http.MethodPost, submit, request).refused(t, http.StatusForbidden, "NOT_STEP_HOLDER")
	key := uuid.NewString()
	created := e.api.do(e.preparator, http.MethodPost, submit, request, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	cv := created["content_version"].(map[string]any)
	assert.EqualValues(t, 1, cv["version_no"])
	assert.Equal(t, e.preparator.UserID.String(), cv["author_subject_id"])
	assert.Equal(t, "in_review", created["section_state"], "a Section declaring tier 2 goes to review")
	assert.EqualValues(t, authoring.TierPrepare, created["tier_reached"])
	assert.Equal(t, "in_preparation", created["deliverable_state"])
	replay := e.api.do(e.preparator, http.MethodPost, submit, request, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, cv["id"], replay["content_version"].(map[string]any)["id"], "the same key replays the version")
	e.api.do(e.preparator, http.MethodGet, draft, nil).refused(t, http.StatusNotFound, "DRAFT_NOT_FOUND")

	// A submission from a generation names the generation the relay kept.
	method := e.section(t, "method")
	gid := "assist-" + uuid.NewString()
	require.NoError(t, e.store.UpsertCitation(e.ctx, authoring.Citation{TenantID: e.id.TenantID, GenerationID: gid, SectionID: method, ArtefactID: "art-9", VersionNo: 2}))
	e.gen.version = portauth.SectionVersion{Text: "Method from the assistant."}
	fromGeneration := map[string]any{"source": "generation", "section_record_version": e.sectionRV(t, method), "generation_id": gid}
	generated := e.api.keyed(e.preparator, http.MethodPost, e.path("sections", method.String(), "versions"), fromGeneration).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, gid, generated["content_version"].(map[string]any)["generation_id"])
	fromGeneration["generation_id"] = "assist-unknown"
	e.api.keyed(e.preparator, http.MethodPost, e.path("sections", method.String(), "versions"), fromGeneration).
		refused(t, http.StatusNotFound, "GENERATION_VERSION_NOT_FOUND")
}

func TestFileRoutes(t *testing.T) {
	e := newAuthHTTP(t)
	deliverable, section := e.fileDeliverable(t)
	member := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator}}
	content := []byte("%PDF bid bond")
	upload := e.path("deliverables", deliverable.String(), "file-upload-urls")
	request := map[string]any{"file_name": "bond.pdf", "media_type": "application/pdf", "size_bytes": len(content), "sha256": hexSum(content)}

	e.api.do(member, http.MethodPost, upload, request).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	key := uuid.NewString()
	created := e.api.do(member, http.MethodPost, upload, request, "Idempotency-Key", key).ok(t, http.StatusCreated)
	assert.Equal(t, "no-store", created.Header.Get("Cache-Control"))
	slot := created.JSON(t)
	assert.Equal(t, "PUT", slot["method"])
	assert.Contains(t, slot["url"], section.String(), "the object lives under the Section")
	assert.NotEmpty(t, slot["headers"])
	assert.NotZero(t, slot["max_bytes"])
	assert.NotEmpty(t, slot["expires_at"])
	again := e.api.do(member, http.MethodPost, upload, request, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, slot["upload_id"], again["upload_id"], "the same key replays the slot")

	uploadID := uuid.MustParse(slot["upload_id"].(string))
	confirm := e.path("deliverables", deliverable.String(), "file")
	confirmation := map[string]any{"upload_id": uploadID, "sha256": hexSum(content), "section_record_version": 1}
	e.api.keyed(member, http.MethodPut, confirm, confirmation).refused(t, http.StatusNotFound, "UPLOAD_NOT_FOUND")
	e.objects.put(authoring.FileObjectKey(e.id.TenantID, section, uploadID), []byte("%PDF tampered"))
	e.api.keyed(member, http.MethodPut, confirm, confirmation).refused(t, http.StatusUnprocessableEntity, "UPLOAD_HASH_MISMATCH")
	e.objects.put(authoring.FileObjectKey(e.id.TenantID, section, uploadID), content)
	e.api.do(member, http.MethodPut, confirm, confirmation).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	got := e.api.keyed(member, http.MethodPut, confirm, confirmation).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "bond.pdf", got["file_name"])
	assert.Equal(t, hexSum(content), got["content_hash"])
	assert.Equal(t, "approved", got["section_state"], "a Section declaring no tier is approved by its filed version")
	assert.Equal(t, "approved", got["deliverable_state"])
	assert.EqualValues(t, 1, got["version_no"])
}

// submitForReview submits both Sections and the Deliverable for review through the routes and leaves the review step
// with the reviewer.
func (e *authHTTP) submitForReview(t *testing.T) (scope uuid.UUID, scopeVersion string) {
	t.Helper()
	scope = e.section(t, "scope")
	first := e.submitOver(t, scope, "Scope, with liquidated damages.")
	e.submitOver(t, e.section(t, "method"), "Method.")
	e.engine.afterComplete = []portlc.Step{e.step("Eng/Review", e.reviewer.UserID)}
	moved := e.api.keyed(e.preparator, http.MethodPost, e.path("deliverables", e.deliverable.String(), "review-submission"),
		map[string]any{"record_version": e.deliverableRV(t)}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "in_review", moved["state"], "a review node makes the target In review")
	assert.Contains(t, moved, "artifact_id")
	assert.NotContains(t, moved, "section_counts")
	e.engine.afterComplete = nil
	return scope, first["content_version"].(map[string]any)["id"].(string)
}

func TestReviewApprovalRoutes(t *testing.T) {
	e := newAuthHTTP(t)
	scope, version := e.submitForReview(t)
	reviews := e.path("sections", scope.String(), "reviews")
	approve := func() map[string]any {
		return map[string]any{"tier": 2, "outcome": "approve", "content_version_id": version, "section_record_version": e.sectionRV(t, scope)}
	}

	e.api.keyed(e.preparator, http.MethodPost, reviews, approve()).refused(t, http.StatusForbidden, "NOT_STEP_HOLDER")
	e.engine.steps = append(e.engine.steps, e.step("Eng/Review", e.preparator.UserID))
	e.api.keyed(e.preparator, http.MethodPost, reviews, approve()).refused(t, http.StatusConflict, "TWO_PERSON_RULE_VIOLATION")

	key := uuid.NewString()
	body := approve()
	done := e.api.do(e.reviewer, http.MethodPost, reviews, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "completed", done["step_action"], "the last tier 2 approve completes the review step")
	assert.Equal(t, "approved", done["deliverable_state"])
	outcomes := done["outcomes"].([]any)
	require.Len(t, outcomes, 1)
	outcome := outcomes[0].(map[string]any)
	assert.Equal(t, true, outcome["approved"])
	assert.EqualValues(t, authoring.TierReview, outcome["tier"])
	assert.Equal(t, e.reviewer.UserID.String(), outcome["actor_subject_id"])
	assert.Equal(t, version, outcome["content_version_id"])
	section := done["sections"].([]any)[0].(map[string]any)
	assert.Equal(t, "approved", section["state"])
	replay := e.api.do(e.reviewer, http.MethodPost, reviews, body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, done["deliverable_state"], replay["deliverable_state"], "the same key replays the outcome")
	assert.Equal(t, done["sections"], replay["sections"])

	read := e.api.do(e.id, http.MethodGet, e.path("sections", scope.String()), nil).ok(t, http.StatusOK).JSON(t)
	require.Len(t, read["outcomes"], 1, "the Section read lists the outcome")
	assert.Equal(t, outcome["id"], read["outcomes"].([]any)[0].(map[string]any)["id"])
}

func TestReturnAndCommentRoutes(t *testing.T) {
	e := newAuthHTTP(t)
	scope, version := e.submitForReview(t)
	method := e.section(t, "method")
	comments := e.path("sections", scope.String(), "comments")
	outsider := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelApprover}}

	// A thread: a reviewer's comment on a passage, the preparator's reply, then a resolution.
	first := e.api.keyed(e.reviewer, http.MethodPost, comments, map[string]any{
		"body": "Name the bridge.", "quoted_passage": "Scope", "passage_position": map[string]any{"start": 0, "end": 5}, "content_version_id": version,
	}).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "Name the bridge.", first["body"])
	assert.Equal(t, "Scope", first["quoted_passage"])
	assert.Equal(t, map[string]any{"start": float64(0), "end": float64(5)}, first["passage_position"])
	assert.Equal(t, e.reviewer.UserID.String(), first["author_subject_id"])
	assert.Equal(t, false, first["system_authored"])
	assert.Nil(t, first["resolved_at"])
	reply := e.api.keyed(e.preparator, http.MethodPost, comments, map[string]any{"body": "Done.", "parent_comment_id": first["id"]}).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, first["id"], reply["parent_comment_id"])
	assert.Nil(t, reply["passage_position"])
	e.api.keyed(e.reviewer, http.MethodPost, comments, map[string]any{"body": "x", "parent_comment_id": uuid.NewString()}).
		refused(t, http.StatusNotFound, "COMMENT_NOT_FOUND")
	e.api.do(e.reviewer, http.MethodPost, comments, map[string]any{"body": "x"}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")

	all := e.api.do(e.id, http.MethodGet, comments, nil).ok(t, http.StatusOK)
	require.Len(t, all.Items(t), 2)
	var threadBodies []any
	for _, c := range all.Items(t) {
		threadBodies = append(threadBodies, c["body"])
	}
	assert.ElementsMatch(t, []any{"Name the bridge.", "Done."}, threadBodies, "the bodies are decrypted for the list")
	page := e.api.do(e.id, http.MethodGet, comments+"?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	require.NotEmpty(t, page.Next(t))
	next := e.api.do(e.id, http.MethodGet, comments+"?limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, next.Items(t), 1)
	assert.NotEqual(t, page.Items(t)[0]["id"], next.Items(t)[0]["id"])
	onVersion := e.api.do(e.id, http.MethodGet, comments+"?content_version_id="+version+"&resolved=false", nil).ok(t, http.StatusOK)
	assert.Len(t, onVersion.Items(t), 2, "both comments were made on the current version")
	elsewhere := e.api.do(e.id, http.MethodGet, comments+"?content_version_id="+uuid.NewString(), nil).ok(t, http.StatusOK)
	assert.Empty(t, elsewhere.Items(t), "no comment names another version")
	e.api.do(e.id, http.MethodGet, comments+"?resolved=maybe", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	one := comments + "/" + first["id"].(string)
	rv := first["record_version"]
	e.api.do(e.approver, http.MethodPatch, one, map[string]any{"resolved": true, "record_version": rv}).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.do(outsider, http.MethodPatch, one, map[string]any{"resolved": true, "record_version": rv}).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	resolved := e.api.do(e.reviewer, http.MethodPatch, one, map[string]any{"resolved": true, "record_version": rv}).ok(t, http.StatusOK).JSON(t)
	assert.NotNil(t, resolved["resolved_at"])
	assert.Equal(t, e.reviewer.UserID.String(), resolved["resolved_by_subject_id"])
	e.api.do(e.reviewer, http.MethodPatch, one, map[string]any{"resolved": true, "record_version": resolved["record_version"]}).
		refused(t, http.StatusConflict, "COMMENT_STATE_CONFLICT")
	e.api.do(e.reviewer, http.MethodPatch, one, map[string]any{"resolved": false, "record_version": rv}).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	open := e.api.do(e.id, http.MethodGet, comments+"?resolved=true", nil).ok(t, http.StatusOK)
	assert.Len(t, open.Items(t), 1)
	e.api.do(e.reviewer, http.MethodPatch, comments+"/"+uuid.NewString(), map[string]any{"resolved": true, "record_version": 1}).
		refused(t, http.StatusNotFound, "COMMENT_NOT_FOUND")

	// A return sends the work back with its comments; a second Section named in the return must be in review too.
	reviews := e.path("sections", scope.String(), "reviews")
	ret := map[string]any{
		"tier": 2, "outcome": "return", "content_version_id": version, "section_record_version": e.sectionRV(t, scope),
		"comments": []any{map[string]any{"body": "Add the programme.", "quoted_passage": "Scope"}},
		"additional_returns": []any{map[string]any{"section_id": method, "content_version_id": uuid.NewString(),
			"comments": []any{map[string]any{"body": "Method too."}}}},
	}
	e.api.keyed(e.reviewer, http.MethodPost, reviews, ret).refused(t, http.StatusConflict, "SECTION_STATE_CONFLICT")
	delete(ret, "additional_returns")
	e.engine.afterDefer = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
	back := e.api.keyed(e.reviewer, http.MethodPost, reviews, ret).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "deferred", back["step_action"])
	assert.Equal(t, "in_preparation", back["deliverable_state"], "a return at tier 2 goes back to preparation")
	sent := back["sections"].([]any)[0].(map[string]any)
	assert.Equal(t, "drafting", sent["state"])
	assert.EqualValues(t, 0, sent["tier_reached"])
	returned := back["outcomes"].([]any)[0].(map[string]any)
	assert.Equal(t, false, returned["approved"])
	assert.Equal(t, "Eng/Prep", returned["return_target_node_key"])
	listed := e.api.do(e.id, http.MethodGet, comments, nil).ok(t, http.StatusOK).Items(t)
	var bodies []any
	for _, c := range listed {
		bodies = append(bodies, c["body"])
	}
	assert.Contains(t, bodies, "Add the programme.", "the return's comments join the thread")
}

func TestForceRoutes(t *testing.T) {
	e := newAuthHTTP(t)
	scope, _ := e.submitForReview(t)
	d := e.path("deliverables", e.deliverable.String())
	e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}

	e.api.keyed(e.preparator, http.MethodPost, d+"/force-back", map[string]any{"reason": "wrong", "record_version": e.deliverableRV(t)}).
		refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.keyed(e.id, http.MethodPost, d+"/reopen", map[string]any{"reason": "reopen", "record_version": e.deliverableRV(t)}).
		refused(t, http.StatusConflict, "DELIVERABLE_STATE_CONFLICT")
	back := e.api.keyed(e.id, http.MethodPost, d+"/force-back", map[string]any{"reason": "Scope was wrong.", "record_version": e.deliverableRV(t)}).
		ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "in_preparation", back["state"], "the prepare node live: In review to In preparation")
	moves := back["section_moves"].([]any)
	require.Len(t, moves, 2, "every Section above tier 0 returns to Drafting")
	for _, m := range moves {
		assert.Equal(t, "drafting", m.(map[string]any)["to_state"])
		assert.NotEmpty(t, m.(map[string]any)["entry_key"])
	}
	var movedIDs []any
	for _, m := range moves {
		movedIDs = append(movedIDs, m.(map[string]any)["section_id"])
	}
	assert.Contains(t, movedIDs, scope.String())
	e.api.keyed(e.id, http.MethodPost, d+"/force-back", map[string]any{"reason": "again", "record_version": e.deliverableRV(t)}).
		refused(t, http.StatusConflict, "DELIVERABLE_STATE_CONFLICT")

	// The profile move answers the Deliverable and what happened to each Section.
	v8 := strings.Replace(assignmentProfile, `"version":"v7"`, `"version":"v8"`, 1)
	v8 = strings.Replace(v8, `{"entry_key":"method","title":"Method","position":2,"section_type":"procedural","tiers":["prepare"],"mandatory":false,"dependencies":["scope"]}`,
		`{"entry_key":"risk","title":"Risk","position":2,"section_type":"compliance","tiers":["prepare"],"mandatory":true}`, 1)
	prof, err := profile.Parse([]byte(v8))
	require.NoError(t, err)
	e.profiles.EXPECT().Pinned(gomock.Any(), e.id.TenantID, "v8").Return(prof, nil).AnyTimes()
	moved := e.api.keyed(e.id, http.MethodPut, d+"/profile-version",
		map[string]any{"profile_version": "v8", "reason": "New skeleton.", "record_version": e.deliverableRV(t)}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "v8", moved["deliverable"].(map[string]any)["profile_version"])
	actions := map[string]any{}
	for _, m := range moved["section_moves"].([]any) {
		actions[m.(map[string]any)["entry_key"].(string)] = m.(map[string]any)["action"]
	}
	assert.Equal(t, "added", actions["risk"])
	assert.Equal(t, "kept", actions["scope"])
	e.api.keyed(e.id, http.MethodPut, d+"/profile-version", map[string]any{"profile_version": "v7", "reason": "back", "record_version": e.deliverableRV(t)}).
		refused(t, http.StatusConflict, "PROFILE_VERSION_NOT_NEWER")
}

func TestAbandonRoute(t *testing.T) {
	e := newAuthHTTP(t)
	e.submitForReview(t)
	d := e.path("deliverables", e.deliverable.String())
	e.engine.afterForce = []portlc.Step{e.step("Ops/Next", uuid.New())}

	e.api.keyed(e.preparator, http.MethodPost, d+"/abandon", map[string]any{"reason": "Not needed.", "record_version": e.deliverableRV(t)}).
		refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	gone := e.api.keyed(e.id, http.MethodPost, d+"/abandon", map[string]any{"reason": "Not needed.", "record_version": e.deliverableRV(t)}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "abandoned", gone["state"])
	assert.Contains(t, gone, "artifact_voided")
	for _, m := range gone["section_moves"].([]any) {
		assert.Equal(t, "abandoned", m.(map[string]any)["to_state"], "every Section moves to Abandoned")
	}
	e.api.keyed(e.id, http.MethodPost, d+"/abandon", map[string]any{"reason": "again", "record_version": gone["record_version"]}).
		refused(t, http.StatusConflict, "DELIVERABLE_ABANDONED")
}

func TestAssistanceStreamAndProgressRoutes(t *testing.T) {
	e := newAuthHTTP(t)
	scope := e.section(t, "scope")
	gid := "g-" + uuid.NewString()
	frames := "event: draft\ndata: {\"delta\":\"The scope \"}\n\nevent: verdict\ndata: {\"generation_id\":\"" + gid + "\",\"artefact_id\":\"a-7\",\"version_no\":3}\n\n"
	e.gen.frames = frames
	path := e.path("sections", scope.String(), "generations")

	e.api.do(e.preparator, http.MethodPost, path, map[string]any{"user_prompt": "Write the scope."}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	streamed := e.api.keyed(e.preparator, http.MethodPost, path, map[string]any{"user_prompt": "Write the scope."}).ok(t, http.StatusOK)
	assert.Equal(t, "text/event-stream", streamed.Header.Get("Content-Type"))
	assert.Equal(t, "no-cache", streamed.Header.Get("Cache-Control"))
	assert.Equal(t, frames, string(streamed.Body), "the frames pass unchanged")
	cite, err := e.store.Citation(e.ctx, e.id.TenantID, gid)
	require.NoError(t, err)
	assert.Equal(t, scope, cite.SectionID, "the relay kept the verdict for the later submission")
	e.api.keyed(e.preparator, http.MethodPost, path, map[string]any{
		"user_prompt": "Again.", "regenerate": map[string]any{"base_generation_id": gid, "base_section_version": "v1"},
	}).ok(t, http.StatusOK)
	outsider := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelPreparator}}
	e.api.keyed(outsider, http.MethodPost, path, map[string]any{"user_prompt": "x"}).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	// The progress of a generation names the run it belongs to.
	run, _, err := e.start(e.preparator, "progress")
	require.NoError(t, err)
	one, stage := 1, "outlining"
	e.gen.state = portauth.RunState{
		GenerationID: *run.GenerationID, Status: "running", OutlineState: "ready", OutlineVersion: &one, Stage: &stage,
		SectionsComplete: 1, SectionsTotal: 3, OutlineSections: []portauth.OutlineEntry{{Ref: "scope", Type: "descriptive"}},
	}
	progress := e.api.do(e.preparator, http.MethodGet, e.path("generations", *run.GenerationID), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, run.ID.String(), progress["automation_run_id"])
	assert.Equal(t, "running", progress["run_status"])
	assert.Equal(t, "outlining", progress["stage"])
	assert.EqualValues(t, 3, progress["sections_total"])
	outline := progress["outline"].(map[string]any)
	assert.EqualValues(t, 1, outline["version"])
	assert.Equal(t, []any{map[string]any{"ref": "scope", "type": "descriptive"}}, outline["sections"])
	e.gen.state = portauth.RunState{GenerationID: *run.GenerationID, Status: "running", OutlineVersion: &one}
	bare := e.api.do(e.preparator, http.MethodGet, e.path("generations", *run.GenerationID), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, []any{}, bare["outline"].(map[string]any)["sections"], "an outline with no entries answers an empty list")
	e.api.do(e.preparator, http.MethodGet, e.path("generations", "no-such-generation"), nil).refused(t, http.StatusNotFound, "GENERATION_NOT_FOUND")
}

func TestAutomationRunRoutes(t *testing.T) {
	e := newAuthHTTP(t)
	runs := e.path("deliverables", e.deliverable.String(), "automation-runs")
	recipients := []any{map[string]any{"kind": "user", "id": e.reviewer.UserID}, map[string]any{"kind": "department", "id": engDept}}

	e.api.keyed(e.reviewer, http.MethodPost, runs, map[string]any{"auto_release_outline": true}).refused(t, http.StatusForbidden, "NOT_STEP_HOLDER")
	e.api.do(e.preparator, http.MethodPost, runs, map[string]any{"auto_release_outline": true}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	key := uuid.NewString()
	request := map[string]any{"auto_release_outline": true, "recipients": recipients}
	started := e.api.do(e.preparator, http.MethodPost, runs, request, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "started", started["state"])
	assert.Equal(t, e.deliverable.String(), started["deliverable_id"])
	assert.Equal(t, e.principal.String(), started["principal_id"])
	assert.Equal(t, e.preparator.UserID.String(), started["started_by_subject_id"])
	assert.Equal(t, true, started["auto_release_outline"])
	assert.NotEmpty(t, started["generation_id"])
	assert.NotContains(t, started, "progress")
	replay := e.api.do(e.preparator, http.MethodPost, runs, request, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, started["id"], replay["id"], "the same key replays the run")
	assert.Equal(t, 1, e.gen.starts)
	e.api.keyed(e.preparator, http.MethodPost, runs, request).refused(t, http.StatusConflict, "AUTOMATION_RUN_LIVE")

	one := e.api.do(e.preparator, http.MethodGet, e.path("automation-runs", started["id"].(string)), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, started["id"], one["id"])
	e.api.do(e.preparator, http.MethodGet, e.path("automation-runs", uuid.NewString()), nil).refused(t, http.StatusNotFound, "AUTOMATION_RUN_NOT_FOUND")

	// A cancellation ends the run; the next start is another run.
	cancel := e.path("automation-runs", started["id"].(string), "cancel")
	e.api.keyed(e.preparator, http.MethodPost, cancel, map[string]any{"record_version": 99}).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	e.api.do(e.preparator, http.MethodPost, cancel, map[string]any{"record_version": started["record_version"]}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	ended := e.api.keyed(e.preparator, http.MethodPost, cancel, map[string]any{"record_version": started["record_version"]}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "ended", ended["state"])
	assert.Equal(t, "cancelled", ended["end_reason"])
	assert.NotNil(t, ended["ended_at"])
	assert.Equal(t, 1, e.gen.cancels)

	e.gen.startErr = errcode.Wrap(errcode.LlmUnavailable, "", errors.New("timeout"))
	pending := e.api.keyed(e.preparator, http.MethodPost, runs, map[string]any{"auto_release_outline": false}).ok(t, http.StatusAccepted).JSON(t)
	assert.Equal(t, "starting", pending["state"], "no answer from generation leaves the run Starting with 202")
	e.gen.startErr = nil

	all := e.api.do(e.preparator, http.MethodGet, runs, nil).ok(t, http.StatusOK)
	require.Len(t, all.Items(t), 2)
	page := e.api.do(e.preparator, http.MethodGet, runs+"?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	require.NotEmpty(t, page.Next(t))
	rest := e.api.do(e.preparator, http.MethodGet, runs+"?limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, rest.Items(t), 1)
	assert.NotEqual(t, page.Items(t)[0]["id"], rest.Items(t)[0]["id"])
}

func TestOutlineReleaseRoute(t *testing.T) {
	e := newAuthHTTP(t)
	run, _, err := e.start(e.preparator, "s1")
	require.NoError(t, err)
	release := e.path("deliverables", e.deliverable.String(), "outline-release")

	e.api.keyed(e.preparator, http.MethodPost, release, map[string]any{"outline_version": 1}).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.do(e.reviewer, http.MethodPost, release, map[string]any{"outline_version": 1}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	e.gen.approveErr = errcode.New(errcode.OutlineVersionStale, "")
	e.api.keyed(e.reviewer, http.MethodPost, release, map[string]any{"outline_version": 1}).refused(t, http.StatusConflict, "OUTLINE_VERSION_STALE")
	two := 2
	e.gen.state = portauth.RunState{OutlineState: "approved", OutlineVersion: &two}
	released := e.api.keyed(e.reviewer, http.MethodPost, release, map[string]any{"outline_version": 2}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, run.ID.String(), released["id"])
	assert.Equal(t, "outline_released", released["state"])
	assert.Equal(t, false, released["outline_released_automatically"])
	assert.Equal(t, e.reviewer.UserID.String(), released["outline_released_by_subject_id"])
	assert.NotNil(t, released["outline_released_at"])
}

// openGap inserts a gap of the Tender with a protected description, as the checks that raise gaps do.
func (e *authHTTP) openGap(t *testing.T, source authoring.GapSource, subject string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	b, err := json.Marshal(authoring.GapText{Description: "Missing " + subject + "."})
	require.NoError(t, err)
	sealed, _ := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, "gap", id, b)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, protected)
		VALUES ($1, $2, $3, $4, $5, $6)`, id, e.id.TenantID, e.tender, string(source), subject, sealed)
	require.NoError(t, err)
	return id
}

func TestGapRoutes(t *testing.T) {
	e := newAuthHTTP(t)
	scope := e.section(t, "scope")
	e.submitOver(t, scope, "Scope.")
	gaps := e.path("gaps")

	all := e.api.do(e.id, http.MethodGet, gaps+"?open_only=true&state=open&source=required_fact&section_id="+scope.String(), nil).ok(t, http.StatusOK)
	require.Len(t, all.Items(t), 1)
	fact := all.Items(t)[0]
	assert.Equal(t, "required_fact", fact["source"])
	assert.Equal(t, "liquidated_damages", fact["subject_key"])
	assert.Equal(t, "open", fact["state"])
	assert.Equal(t, "The Section does not state the fact liquidated_damages.", fact["description"])
	assert.Equal(t, scope.String(), fact["section_id"])
	assert.Empty(t, e.api.do(e.id, http.MethodGet, gaps+"?source=required_document", nil).ok(t, http.StatusOK).Items(t))
	drawings := e.openGap(t, authoring.GapRequiredDocument, "drawings")
	page := e.api.do(e.id, http.MethodGet, gaps+"?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	require.NotEmpty(t, page.Next(t))
	rest := e.api.do(e.id, http.MethodGet, gaps+"?limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, rest.Items(t), 1)
	assert.NotEqual(t, page.Items(t)[0]["id"], rest.Items(t)[0]["id"])
	e.api.do(e.id, http.MethodGet, gaps+"?state=ajar", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.id, http.MethodGet, gaps+"?open_only=maybe", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	resolve := func(id any) string { return gaps + "/" + id.(string) + "/resolution" }
	rv := fact["record_version"]
	assumption := "The damages clause follows the client's standard form."
	e.api.keyed(e.preparator, http.MethodPost, resolve(fact["id"]), map[string]any{"action": "accepted", "assumption": assumption, "record_version": rv}).
		refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.keyed(e.reviewer, http.MethodPost, resolve(fact["id"]), map[string]any{"action": "accepted", "record_version": rv}).
		refused(t, http.StatusUnprocessableEntity, "GAP_ASSUMPTION_REQUIRED")
	e.api.keyed(e.preparator, http.MethodPost, resolve(fact["id"]), map[string]any{"action": "reopen", "record_version": rv}).
		refused(t, http.StatusConflict, "GAP_STATE_CONFLICT")
	e.api.do(e.reviewer, http.MethodPost, resolve(fact["id"]), map[string]any{"action": "not_in_scope", "record_version": rv}).
		refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	e.api.keyed(e.reviewer, http.MethodPost, gaps+"/"+uuid.NewString()+"/resolution", map[string]any{"action": "not_in_scope", "record_version": 1}).
		refused(t, http.StatusNotFound, "GAP_NOT_FOUND")

	key := uuid.NewString()
	body := map[string]any{"action": "accepted", "assumption": assumption, "record_version": rv}
	closed := e.api.do(e.reviewer, http.MethodPost, resolve(fact["id"]), body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "closed", closed["state"])
	assert.Equal(t, "accepted", closed["resolution"])
	assert.Equal(t, e.reviewer.UserID.String(), closed["closed_by_subject_id"])
	assert.Equal(t, assumption, closed["assumption"])
	assert.NotNil(t, closed["closed_at"])
	replay := e.api.do(e.reviewer, http.MethodPost, resolve(fact["id"]), body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, closed["record_version"], replay["record_version"], "the same key replays the resolution")

	// A gap waits on a Register item, and a supplied key field is recorded with the close.
	item := e.api.keyed(e.preparator, http.MethodPost, e.path("clarifications"),
		map[string]any{"kind": "company_question", "question": "Which rate?", "raised_by_department_id": engDept}).ok(t, http.StatusCreated).JSON(t)
	waiting := e.api.keyed(e.preparator, http.MethodPost, resolve(drawings.String()),
		map[string]any{"action": "awaiting_external_input", "clarification_item_id": item["id"], "record_version": 1}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "awaiting_external_input", waiting["state"])
	assert.Equal(t, item["id"], waiting["clarification_item_id"])
	insertKey(t, e.id.TenantID, e.tender, 1, keyInfo("15 January"))
	insurance := e.openGap(t, authoring.GapKeyInformationField, "insurance")
	e.api.keyed(e.preparator, http.MethodPost, resolve(insurance.String()), map[string]any{"action": "supplied", "record_version": 1}).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	supplied := e.api.keyed(e.preparator, http.MethodPost, resolve(insurance.String()),
		map[string]any{"action": "supplied", "value": "Contractor's all risk, 5 million", "note": "From the broker.", "record_version": 1}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "supplied", supplied["resolution"])
}

func TestClarificationRoutes(t *testing.T) {
	e := newAuthHTTP(t)
	shared := uuid.New()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = ARRAY[$2::uuid] WHERE id = $1`, e.tender, shared)
	require.NoError(t, err)
	outsider := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{shared: identity.LevelApprover}}
	list := e.path("clarifications")
	item := func(id any) string { return list + "/" + id.(string) }

	// A company question needs its department; a counterparty item has none.
	e.api.keyed(e.preparator, http.MethodPost, list, map[string]any{"kind": "company_question", "question": "Q?"}).
		refused(t, http.StatusUnprocessableEntity, "CLARIFICATION_DIRECTION_INVALID")
	e.api.keyed(e.id, http.MethodPost, list, map[string]any{"kind": "counterparty_item", "question": "Bulletin", "raised_by_department_id": engDept}).
		refused(t, http.StatusUnprocessableEntity, "CLARIFICATION_DIRECTION_INVALID")
	e.api.do(e.preparator, http.MethodPost, list, map[string]any{"kind": "company_question", "question": "Q?", "raised_by_department_id": engDept}).
		refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	q1 := e.api.keyed(e.preparator, http.MethodPost, list, map[string]any{
		"kind": "company_question", "question": "Which damages rate applies?", "raised_by_department_id": engDept, "reference": "ITT 4.2",
	}).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "drafted", q1["state"])
	assert.EqualValues(t, 1, q1["round"])
	assert.Equal(t, "Which damages rate applies?", q1["question"])
	assert.Equal(t, "ITT 4.2", q1["reference"])
	assert.Equal(t, false, q1["from_counterparty"])
	assert.Equal(t, engDept.String(), q1["raised_by_department_id"])
	q2 := e.api.keyed(e.preparator, http.MethodPost, list, map[string]any{
		"kind": "company_question", "question": "Is the site visit mandatory?", "raised_by_department_id": engDept, "confidential": true, "round": 1,
	}).ok(t, http.StatusCreated).JSON(t)
	assert.EqualValues(t, 1, q2["round"], "a round named in the request is kept")
	assert.Equal(t, true, q2["confidential"])
	bulletin := e.api.keyed(e.id, http.MethodPost, list, map[string]any{"kind": "counterparty_item", "question": "Bulletin 1."}).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "issued", bulletin["state"], "a counterparty item is recorded Issued")
	assert.Equal(t, true, bulletin["from_counterparty"])

	// Lists and filters; a confidential item is for the working departments.
	assert.Len(t, e.api.do(e.id, http.MethodGet, list, nil).ok(t, http.StatusOK).Items(t), 3)
	assert.Len(t, e.api.do(outsider, http.MethodGet, list, nil).ok(t, http.StatusOK).Items(t), 2, "the outsider does not see the confidential item")
	e.api.do(outsider, http.MethodGet, item(q2["id"]), nil).refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")
	filtered := e.api.do(e.id, http.MethodGet, list+"?state=drafted&round=1&open_only=true&from_counterparty=false&package_id="+uuid.NewString()+"&vendor_id="+uuid.NewString(), nil)
	assert.Empty(t, filtered.ok(t, http.StatusOK).Items(t))
	assert.Len(t, e.api.do(e.id, http.MethodGet, list+"?from_counterparty=true", nil).ok(t, http.StatusOK).Items(t), 1)
	page := e.api.do(e.id, http.MethodGet, list+"?limit=2", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 2)
	require.NotEmpty(t, page.Next(t))
	rest := e.api.do(e.id, http.MethodGet, list+"?limit=2&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	assert.Len(t, rest.Items(t), 1)
	for _, q := range []string{"state=lost", "round=0", "from_counterparty=maybe", "open_only=maybe"} {
		e.api.do(e.id, http.MethodGet, list+"?"+q, nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	}
	one := e.api.do(e.preparator, http.MethodGet, item(q1["id"]), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, q1["id"], one["id"])
	assert.Equal(t, []any{map[string]any{"id": q1["id"], "state": "drafted", "round": float64(1)}}, one["chain"])
	e.api.do(e.preparator, http.MethodGet, item(uuid.NewString()), nil).refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")

	// An edit, then an issue in a Submission record, a response, and a follow-up round.
	edited := e.api.do(e.preparator, http.MethodPatch, item(q1["id"]), map[string]any{
		"record_version": q1["record_version"], "question": "Which liquidated damages rate applies?", "confidential": false, "reference": "ITT 4.3",
	}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "Which liquidated damages rate applies?", edited["question"])
	assert.Equal(t, "ITT 4.3", edited["reference"])
	e.api.do(e.preparator, http.MethodPatch, item(q1["id"]), map[string]any{"record_version": edited["record_version"], "impact": "price"}).
		refused(t, http.StatusConflict, "CLARIFICATION_STATE_CONFLICT")
	issue := item(q1["id"]) + "/issue"
	e.api.keyed(e.id, http.MethodPost, issue, map[string]any{"submission_id": uuid.NewString(), "record_version": edited["record_version"]}).
		refused(t, http.StatusNotFound, "SUBMISSION_NOT_FOUND")
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
	issued := e.api.keyed(e.id, http.MethodPost, issue, map[string]any{"submission_id": record, "record_version": edited["record_version"]}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "issued", issued["state"])
	assert.Equal(t, record.String(), issued["issued_in_submission_id"])
	assert.NotNil(t, issued["issued_at"])
	e.api.do(e.id, http.MethodDelete, item(q1["id"])+"?record_version=1", nil).refused(t, http.StatusConflict, "CLARIFICATION_NOT_DISCARDABLE")

	respond := item(q1["id"]) + "/response"
	e.api.keyed(e.id, http.MethodPost, respond, map[string]any{"response": "Clause 8.7.", "impact": "none", "record_version": issued["record_version"],
		"responded_at": "2026-05-01T10:00:00Z"}).ok(t, http.StatusOK)
	answered := e.api.do(e.id, http.MethodGet, item(q1["id"]), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "responded", answered["state"])
	assert.Equal(t, "Clause 8.7.", answered["response"])
	assert.Equal(t, "none", answered["impact"])
	assert.Equal(t, "2026-05-01T10:00:00Z", answered["responded_at"])
	followed := e.api.keyed(e.id, http.MethodPost, item(q1["id"])+"/follow-up", map[string]any{
		"question": "Is the cap 10%?", "raised_by_department_id": engDept, "record_version": answered["record_version"],
	}).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, "followed_up", followed["previous"].(map[string]any)["state"])
	next := followed["follow_up"].(map[string]any)
	assert.Equal(t, "drafted", next["state"])
	assert.Equal(t, q1["id"], next["parent_item_id"])
	assert.EqualValues(t, 3, next["round"])
	assert.Len(t, next["chain"], 2)

	// A counterparty item is accepted with a note; a drafted item is discarded under its record version.
	acceptance := item(bulletin["id"]) + "/acceptance"
	e.api.do(e.id, http.MethodPost, acceptance, map[string]any{"record_version": bulletin["record_version"]}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	accepted := e.api.keyed(e.id, http.MethodPost, acceptance, map[string]any{"note": "Programme updated.", "record_version": bulletin["record_version"]}).
		ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "accepted", accepted["state"])
	assert.Equal(t, "Programme updated.", accepted["acceptance_note"])
	assert.NotNil(t, accepted["accepted_at"])
	e.api.do(e.preparator, http.MethodDelete, item(q2["id"])+"?record_version=99", nil).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	e.api.do(e.preparator, http.MethodDelete, item(q2["id"]), nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	gone := e.api.do(e.preparator, http.MethodDelete, item(q2["id"])+"?record_version="+strconv.Itoa(int(q2["record_version"].(float64))), nil).ok(t, http.StatusNoContent)
	assert.Empty(t, gone.Body)
	e.api.do(e.id, http.MethodGet, item(q2["id"]), nil).refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")
}

func TestParticipationQuestionRoutes(t *testing.T) {
	e := newAuthHTTP(t)
	questions := e.path("participation-questions")
	holder := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{finDept: identity.LevelPreparator}}
	task := uuid.New()
	past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	e.engine.steps = append(e.engine.steps, portlc.Step{ID: task, InstanceID: e.instance, NodeKey: "Fin/Ask", Status: "READY", RecordVersion: 1,
		DueAt: &past, Holders: []uuid.UUID{holder.UserID}})

	open := e.api.do(e.id, http.MethodGet, questions+"?state=open&stage_id="+e.stage.String(), nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, open, 1)
	question := open[0]
	assert.Equal(t, "HSE plan", question["title"])
	assert.Equal(t, "hse", question["deliverable_key"])
	assert.Equal(t, finDept.String(), question["department_id"])
	assert.Equal(t, task.String(), question["task_id"], "the open task is joined from the engine")
	assert.Equal(t, true, question["overdue"], "an open question past its task's due time is overdue")
	assert.Equal(t, "open", question["state"])
	assert.Empty(t, e.api.do(e.id, http.MethodGet, questions+"?state=yes", nil).ok(t, http.StatusOK).Items(t))
	e.api.do(e.id, http.MethodGet, questions+"?state=maybe", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	answer := questions + "/" + question["id"].(string) + "/answer"
	request := map[string]any{"input_required": true, "record_version": question["record_version"]}
	e.api.keyed(e.preparator, http.MethodPost, answer, request).refused(t, http.StatusForbidden, "NOT_STEP_HOLDER")
	e.api.do(holder, http.MethodPost, answer, request).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	e.api.keyed(holder, http.MethodPost, answer, map[string]any{"input_required": true, "record_version": 99}).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	e.api.keyed(holder, http.MethodPost, questions+"/"+uuid.NewString()+"/answer", request).refused(t, http.StatusNotFound, "PARTICIPATION_QUESTION_NOT_FOUND")
	key := uuid.NewString()
	done := e.api.do(holder, http.MethodPost, answer, request, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "yes", done["state"])
	assert.NotNil(t, done["deliverable_id"], "a yes creates the Deliverable from the question's plan")
	assert.Equal(t, holder.UserID.String(), done["answered_by_user_id"])
	assert.Equal(t, "completed", done["step_completion"], "the task completion is read back")
	assert.NotContains(t, done, "overdue", "an answered question is not overdue")
	replay := e.api.do(holder, http.MethodPost, answer, request, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, done["id"], replay["id"], "the same key replays the answer")
	e.api.keyed(holder, http.MethodPost, answer, map[string]any{"input_required": false, "record_version": done["record_version"]}).
		refused(t, http.StatusConflict, "PARTICIPATION_ALREADY_ANSWERED")
	assert.Len(t, e.api.do(e.id, http.MethodGet, questions+"?state=yes", nil).ok(t, http.StatusOK).Items(t), 1, "the answered question is listed as yes")
}

func TestDraftingPreferenceRoutes(t *testing.T) {
	e := newAuthHTTP(t)
	pref := "/api/v1/drafting-preferences/offer_db"

	set := e.api.do(e.preparator, http.MethodPut, pref, map[string]any{"automation": true}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "offer_db", set["capability"])
	assert.Equal(t, true, set["automation"])
	assert.NotEmpty(t, set["updated_at"])
	changed := e.api.do(e.preparator, http.MethodPut, pref, map[string]any{"automation": false}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, false, changed["automation"], "an upsert on tenant, user and capability")
	e.api.do(e.reviewer, http.MethodPut, pref, map[string]any{"automation": true}).ok(t, http.StatusOK)
	e.api.do(e.preparator, http.MethodPut, "/api/v1/drafting-preferences/risk", map[string]any{"automation": true}).ok(t, http.StatusOK)

	mine := e.api.do(e.preparator, http.MethodGet, "/api/v1/drafting-preferences", nil).ok(t, http.StatusOK)
	require.Len(t, mine.Items(t), 2, "the list returns the caller's rows only")
	one := e.api.do(e.preparator, http.MethodGet, "/api/v1/drafting-preferences?capability=risk", nil).ok(t, http.StatusOK)
	require.Len(t, one.Items(t), 1)
	assert.Equal(t, "risk", one.Items(t)[0]["capability"])
	page := e.api.do(e.preparator, http.MethodGet, "/api/v1/drafting-preferences?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	require.NotEmpty(t, page.Next(t))
	rest := e.api.do(e.preparator, http.MethodGet, "/api/v1/drafting-preferences?limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, rest.Items(t), 1)
	assert.NotEqual(t, page.Items(t)[0]["capability"], rest.Items(t)[0]["capability"])
	e.api.do(e.preparator, http.MethodGet, "/api/v1/drafting-preferences?limit=0", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	removed := e.api.do(e.preparator, http.MethodDelete, pref, nil).ok(t, http.StatusNoContent)
	assert.Empty(t, removed.Body)
	e.api.do(e.preparator, http.MethodDelete, pref, nil).refused(t, http.StatusNotFound, "PREFERENCE_NOT_FOUND")
	assert.Len(t, e.api.do(e.reviewer, http.MethodGet, "/api/v1/drafting-preferences", nil).ok(t, http.StatusOK).Items(t), 1, "another person's row stays")
}

func TestAddendumReviewQueueRoute(t *testing.T) {
	e := newAuthHTTP(t)
	version, document := uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key, content_hash,
		size_bytes, media_type, received_at, document_role, role_source, role_confidence, name, addendum_reasons)
		VALUES ($1, $2, $3, $4, 1, 'k', 'h', 4, 'application/pdf', '2026-05-01T09:00:00Z', 'unknown', 'claim', 0, 'addendum.pdf', ARRAY['deadline_moved'])`,
		version, e.id.TenantID, e.tender, document)
	require.NoError(t, err)
	queue := "/api/v1/addendum-reviews"

	e.api.do(e.preparator, http.MethodGet, queue, nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	got := e.api.do(e.id, http.MethodGet, queue+"?tender_id="+e.tender.String(), nil).ok(t, http.StatusOK)
	require.Len(t, got.Items(t), 1)
	row := got.Items(t)[0]
	assert.Equal(t, version.String(), row["version_id"])
	assert.Equal(t, document.String(), row["document_id"])
	assert.Equal(t, e.tender.String(), row["tender_id"])
	assert.Equal(t, "addendum.pdf", row["name"])
	assert.Equal(t, []any{"deadline_moved"}, row["reasons"])
	assert.Equal(t, "2026-05-01T09:00:00Z", row["received_at"])
	assert.NotEmpty(t, row["tender_title"])
	assert.Empty(t, got.Next(t))
	assert.Empty(t, e.api.do(e.id, http.MethodGet, queue+"?tender_id="+uuid.NewString(), nil).ok(t, http.StatusOK).Items(t))

	// A second version pages the queue by received time and id.
	other := uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key, content_hash,
		size_bytes, media_type, received_at, document_role, role_source, role_confidence, name, addendum_reasons)
		VALUES ($1, $2, $3, $4, 1, 'k2', 'h2', 4, 'application/pdf', '2026-05-02T09:00:00Z', 'unknown', 'claim', 0, 'addendum2.pdf', ARRAY['key_field_changed'])`,
		other, e.id.TenantID, e.tender, uuid.New())
	require.NoError(t, err)
	page := e.api.do(e.id, http.MethodGet, queue+"?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	require.NotEmpty(t, page.Next(t))
	rest := e.api.do(e.id, http.MethodGet, queue+"?limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, rest.Items(t), 1)
	assert.NotEqual(t, page.Items(t)[0]["version_id"], rest.Items(t)[0]["version_id"])
	e.api.do(e.id, http.MethodGet, queue+"?cursor=@@", nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")
	e.api.do(e.id, http.MethodGet, queue+"?tender_id=x", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
}

func TestAuthoringRoutesAnswerUnknownIDs(t *testing.T) {
	e := newAuthHTTP(t)
	ghost := "/api/v1/tenders/" + uuid.NewString()
	d := ghost + "/deliverables/" + uuid.NewString()
	section := ghost + "/sections/" + uuid.NewString()
	item := ghost + "/clarifications/" + uuid.NewString()
	sum := hexSum([]byte("x"))
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, ghost + "/deliverables", nil},
		{http.MethodGet, d + "/sections", nil},
		{http.MethodGet, section + "/versions", nil},
		{http.MethodGet, section + "/comments", nil},
		{http.MethodGet, d + "/automation-runs", nil},
		{http.MethodGet, ghost + "/participation-questions", nil},
		{http.MethodGet, ghost + "/gaps", nil},
		{http.MethodGet, ghost + "/clarifications", nil},
		{http.MethodPost, d + "/review-submission", map[string]any{"record_version": 1}},
		{http.MethodPost, d + "/file-upload-urls", map[string]any{"file_name": "a.pdf", "media_type": "application/pdf", "size_bytes": 1, "sha256": sum}},
		{http.MethodPost, item + "/acceptance", map[string]any{"record_version": 1}},
		{http.MethodPost, item + "/follow-up", map[string]any{"question": "Q?", "raised_by_department_id": engDept, "record_version": 1}},
		{http.MethodPost, item + "/response", map[string]any{"response": "R", "record_version": 1}},
		{http.MethodPost, item + "/issue", map[string]any{"submission_id": uuid.New(), "record_version": 1}},
	} {
		got := e.api.keyed(e.id, c.method, c.path, c.body)
		require.Equal(t, http.StatusNotFound, got.Status, "%s %s: %s", c.method, c.path, got.Body)
		assert.True(t, strings.HasSuffix(got.Code(), "_NOT_FOUND"), "%s %s answers a not-found code, not %q", c.method, c.path, got.Code())
	}
}

func TestAuthoringRoutesAnswerAStoreFailure(t *testing.T) {
	e := newAuthHTTP(t)
	pool := tenantPool(t, postgres.RoleApp)
	pool.Close()
	down := pgauth.NewStore(pool)
	reads := svcauth.NewReads(svcauth.ReadsDeps{Store: down, Tenders: svclc.NewGate(e.tenders), Engine: e.engine, Grants: e.grants, Profiles: e.profiles,
		Objects: e.objects, Crypto: openCrypto{}})
	svc := svcauth.New(svcauth.Deps{Store: down, Reads: down, Tenders: svclc.NewGate(e.tenders)})
	api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: reads, Authoring: svc}))

	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/v1/deliverable-work-items", nil},
		{http.MethodGet, "/api/v1/drafting-preferences", nil},
		{http.MethodPut, "/api/v1/drafting-preferences/offer_db", map[string]any{"automation": true}},
	} {
		got := api.do(e.preparator, c.method, c.path, c.body)
		require.Equal(t, http.StatusInternalServerError, got.Status, "%s %s: %s", c.method, c.path, got.Body)
		assert.NotContains(t, string(got.Body), "closed pool", "a database failure leaks no detail")
	}
}

// failingWriter is a client whose connection is gone: every write fails.
type failingWriter struct {
	header http.Header
	status int
	writes int
}

func (w *failingWriter) Header() http.Header  { return w.header }
func (w *failingWriter) WriteHeader(code int) { w.status = code }
func (w *failingWriter) Write([]byte) (int, error) {
	w.writes++
	return 0, errors.New("broken pipe")
}

func TestAssistanceStreamStopsWhenTheClientIsGone(t *testing.T) {
	e := newAuthHTTP(t)
	scope := e.section(t, "scope")
	e.gen.frames = strings.Repeat("data: {}\n\n", 1000)
	req := httptest.NewRequest(http.MethodPost, e.path("sections", scope.String(), "generations"), strings.NewReader(`{"user_prompt":"Write."}`))
	for k, v := range userHeaders(e.preparator) {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", uuid.NewString())
	w := &failingWriter{header: http.Header{}}
	e.api.router.ServeHTTP(w, req)
	assert.Equal(t, 1, w.writes, "the relay stops at the first write that fails")
}
