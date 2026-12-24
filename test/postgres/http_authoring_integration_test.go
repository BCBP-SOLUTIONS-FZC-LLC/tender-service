//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	authoringhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/authoring"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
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
	plan := []portlc.Node{{Key: "Eng/Prep", Successors: []string{"Eng/Review"}}, {Key: "Eng/Review", Successors: []string{"Ops/Next"}}, {Key: "Ops/Next"}}
	e.deps = svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: e.store, Reads: e.store, Tenders: svclc.NewGate(e.tenders), Engine: e.engine,
		Steps: e.engine, Catalog: planCatalog{nodes: plan}, Failures: svclc.NewRecorder(pglc.NewStore(pool), pgevidence.NewLog(), "authoring"),
		Grants: e.grants, Profiles: e.profiles, Objects: e.objects, Crypto: openCrypto{}, Cache: e.cache, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), Writes: e.writes, Lease: 10 * time.Second, FileMaxBytes: 1 << 30,
		Artifacts:  svcseal.NewArtifacts(pgseal.NewStore(pool), e.objects, openCrypto{}, pgevidence.NewLog()),
		Generation: e.gen, Principals: fixedPrincipal{id: e.principal}, Entitlements: &fixedEntitlements{state: "active"},
		Limiter: ratelimit.New(nil), GenerationLimit: ratelimit.Limit{PerUser: 10, PerTenant: 120},
		Keys: keys, Terms: &fixedTerms{}, Citations: pgdoc.NewStore(pool),
	}
	e.svc = svcauth.New(e.deps)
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
	bare := e.api.do(e.id, http.MethodGet, e.path("deliverables", second.String()), nil).ok(t, http.StatusOK).JSON(t)
	require.Contains(t, bare, "current_step", "a Deliverable no step names answers the key")
	assert.Nil(t, bare["current_step"], "a Deliverable no step names has no current step")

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
	filePath := e.path("sections", method.String(), "versions", fileVersion.String())
	e.api.do(e.id, http.MethodGet, filePath, nil).refused(t, http.StatusConflict, "DOCUMENT_SCAN_PENDING")
	e.api.do(e.id, http.MethodGet, filePath+"/content", nil).refused(t, http.StatusConflict, "DOCUMENT_SCAN_PENDING")
	e.cleanFile(t, fileVersion)
	file := e.api.do(e.id, http.MethodGet, filePath, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, filePath+"/content", file["download_url"], "a file version is read through its content route")
	assert.Nil(t, file["expires_at"])
	assert.Equal(t, "clean", file["scan_state"])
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
	assert.Contains(t, work.Items(t)[0], "artifact", "the key is present on every item")
	assert.Nil(t, work.Items(t)[0]["artifact"], "a prepare item has no artifact")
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

func (e *authHTTP) authoringRunsPath(deliverable uuid.UUID) string {
	return e.path("deliverables", deliverable.String(), "automation-runs")
}

// authoringRunShape is the stored shape of a run: a generation id (Started), a released outline, an end.
type authoringRunShape struct {
	generated, released, ended bool
}

// authoringInsertRun stores a run of the Deliverable in the shape and answers its id. The table admits a new run as Starting
// only, so the run is moved on to its shape as the start, release and end routes would. A shape without an end is live, and
// a Deliverable has one live run at most.
func authoringInsertRun(t *testing.T, e *authHTTP, deliverable uuid.UUID, s authoringRunShape) uuid.UUID {
	t.Helper()
	conn := admin(t)
	id := uuid.New()
	_, err := conn.Exec(context.Background(), `INSERT INTO automation_run (id, tenant_id, deliverable_id, started_by_subject_id, starter_tenant_roles,
		starter_departments, plan, residency_mode, principal_id, recipients, auto_release_outline)
		VALUES ($1, $2, $3, $4, '{}', '[]', 'standard', 'eu', $5, '[]', false)`, id, e.id.TenantID, deliverable, e.preparator.UserID, e.principal)
	require.NoError(t, err)
	var steps []string
	if s.generated {
		steps = append(steps, "generation_id = 'gen-"+id.String()+"', artefact_id = 'art-1'")
	}
	if s.released {
		steps = append(steps, "outline_version = 1, outline_released_by_subject_id = started_by_subject_id, outline_released_at = now(), outline_released_automatically = false")
	}
	if s.ended {
		steps = append(steps, "ended_at = now(), end_reason = 'cancelled'")
	}
	for _, set := range steps {
		_, err := conn.Exec(context.Background(), `UPDATE automation_run SET `+set+` WHERE id = $1`, id)
		require.NoError(t, err)
	}
	return id
}

// authoringRunIDs is the ids of the items of a page, in the order answered.
func authoringRunIDs(t *testing.T, resp *apiResponse) []string {
	t.Helper()
	var ids []string
	for _, it := range resp.Items(t) {
		ids = append(ids, it["id"].(string))
	}
	return ids
}

func TestAutomationRunListRoute_DeliverableWithRuns_AnswersEachRunWithANullCursor(t *testing.T) {
	e := newAuthHTTP(t)
	started := e.api.keyed(e.preparator, http.MethodPost, e.authoringRunsPath(e.deliverable), map[string]any{"auto_release_outline": true}).
		ok(t, http.StatusCreated).JSON(t)

	resp := e.api.do(e.id, http.MethodGet, e.authoringRunsPath(e.deliverable), nil).ok(t, http.StatusOK)

	resp.lastPage(t)
	items := resp.Items(t)
	require.Len(t, items, 1)
	assert.Equal(t, started["id"], items[0]["id"])
	assert.Equal(t, e.deliverable.String(), items[0]["deliverable_id"])
	assert.Equal(t, "started", items[0]["state"])
	assert.Equal(t, e.preparator.UserID.String(), items[0]["started_by_subject_id"])
}

func TestAutomationRunListRoute_DeliverableWithNoRuns_AnswersAnEmptyLastPage(t *testing.T) {
	e := newAuthHTTP(t)

	resp := e.api.do(e.id, http.MethodGet, e.authoringRunsPath(e.deliverable), nil).ok(t, http.StatusOK)

	resp.lastPage(t)
	assert.Equal(t, []any{}, resp.JSON(t)["items"], "the page lists no run as an empty array, not null")
}

func TestAutomationRunListRoute_Paging_CursorIsTheIDOfTheLastRunReturned(t *testing.T) {
	cases := []struct {
		name    string
		runs    int
		limit   int
		wantLen int
		more    bool
	}{
		{"more runs than the limit", 3, 2, 2, true},
		{"exactly the limit", 2, 2, 2, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			for range tc.runs {
				authoringInsertRun(t, e, e.deliverable, authoringRunShape{generated: true, ended: true})
			}
			all := authoringRunIDs(t, e.api.do(e.id, http.MethodGet, e.authoringRunsPath(e.deliverable), nil).ok(t, http.StatusOK))
			require.Len(t, all, tc.runs)

			resp := e.api.do(e.id, http.MethodGet, e.authoringRunsPath(e.deliverable)+"?limit="+strconv.Itoa(tc.limit), nil).ok(t, http.StatusOK)

			assert.Equal(t, all[:tc.wantLen], authoringRunIDs(t, resp))
			if !tc.more {
				resp.lastPage(t)
				return
			}
			assert.Equal(t, web.EncodeID(uuid.MustParse(all[tc.wantLen-1])), resp.Next(t))
			rest := e.api.do(e.id, http.MethodGet, e.authoringRunsPath(e.deliverable)+"?limit=2&cursor="+url.QueryEscape(resp.Next(t)), nil).ok(t, http.StatusOK)
			assert.Equal(t, all[tc.wantLen:], authoringRunIDs(t, rest))
			rest.lastPage(t)
		})
	}
}

func TestAutomationRunListRoute_BadCursorAndBadLimit_ReportsTheCursor(t *testing.T) {
	e := newAuthHTTP(t)

	e.api.do(e.id, http.MethodGet, e.authoringRunsPath(e.deliverable)+"?limit=0&cursor=@@", nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")
}

func TestAutomationRunListRoute_UnknownTender_Returns404(t *testing.T) {
	base := "/api/v1/tenders/"
	cases := []struct {
		name string
		call func(t *testing.T, e *authHTTP) *apiResponse
	}{
		{"a Tender that does not exist", func(t *testing.T, e *authHTTP) *apiResponse {
			return e.api.do(e.id, http.MethodGet, base+uuid.NewString()+"/deliverables/"+e.deliverable.String()+"/automation-runs", nil)
		}},
		{"a Tender of another tenant", func(t *testing.T, e *authHTTP) *apiResponse {
			tenant, tender := uuid.New(), uuid.New()
			require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
			return e.api.do(e.id, http.MethodGet, base+tender.String()+"/deliverables/"+e.deliverable.String()+"/automation-runs", nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)

			tc.call(t, e).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
		})
	}
}

func TestAutomationRunListRoute_UnknownDeliverable_Returns404(t *testing.T) {
	cases := []struct {
		name string
		call func(t *testing.T, e *authHTTP) *apiResponse
	}{
		{"a Deliverable that does not exist", func(t *testing.T, e *authHTTP) *apiResponse {
			return e.api.do(e.id, http.MethodGet, e.authoringRunsPath(uuid.New()), nil)
		}},
		{"a Deliverable of another Tender of the tenant", func(t *testing.T, e *authHTTP) *apiResponse {
			var tender uuid.UUID
			require.NoError(t, admin(t).QueryRow(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at)
				VALUES (gen_random_uuid(), $1, 'Second works', now()) RETURNING id`, e.id.TenantID).Scan(&tender))
			stage := insertStage(t, e.id.TenantID, tender, "generic", false)
			foreign := uuid.New()
			_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, package_id, deliverable_key, title,
				skeleton_key, profile_version, eligibility, native_file, owning_department_id, contributing_department_ids, prepare_node_key,
				review_node_key, approve_node_key, state)
				SELECT $2, tenant_id, $3, $4, package_id, deliverable_key, title, skeleton_key, profile_version, eligibility, native_file,
				       owning_department_id, contributing_department_ids, prepare_node_key, review_node_key, approve_node_key, state
				FROM deliverable WHERE id = $1`, e.deliverable, foreign, tender, stage)
			require.NoError(t, err)
			authoringInsertRun(t, e, foreign, authoringRunShape{generated: true, ended: true})
			return e.api.do(e.id, http.MethodGet, e.authoringRunsPath(foreign), nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)

			resp := tc.call(t, e)

			resp.refused(t, http.StatusNotFound, "DELIVERABLE_NOT_FOUND")
		})
	}
}

func TestAutomationRunListRoute_RestrictedTenderWithNoGrant_Returns404(t *testing.T) {
	e := newAuthHTTP(t)
	authoringInsertRun(t, e, e.deliverable, authoringRunShape{generated: true, ended: true})
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, gomock.Any()).Return(access.Grant{}, nil).Times(1)
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{})
	deps := e.deps
	deps.Tenders = svclc.NewGate(tenders)
	api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(deps)}))

	resp := api.do(e.id, http.MethodGet, e.authoringRunsPath(e.deliverable), nil)

	resp.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

func TestAutomationRunListRoute_AnotherTenantNamingTheIDs_Returns404AndShowsNoRun(t *testing.T) {
	e := newAuthHTTP(t)
	run := authoringInsertRun(t, e, e.deliverable, authoringRunShape{generated: true, ended: true})
	mine := e.api.do(e.id, http.MethodGet, e.authoringRunsPath(e.deliverable), nil).ok(t, http.StatusOK)
	require.Equal(t, []string{run.String()}, authoringRunIDs(t, mine))
	other := newReadsEnv(t)

	resp := e.api.do(other.id, http.MethodGet, e.authoringRunsPath(e.deliverable), nil)

	resp.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.NotContains(t, string(resp.Body), run.String())
}

func TestAutomationRunListRoute_RunStates_AnswersTheStateOfEachShape(t *testing.T) {
	cases := []struct {
		name  string
		shape authoringRunShape
		state string
	}{
		{"an ended run", authoringRunShape{generated: true, released: true, ended: true}, "ended"},
		{"a run with its outline released", authoringRunShape{generated: true, released: true}, "outline_released"},
		{"a run with a generation", authoringRunShape{generated: true}, "started"},
		{"a run with no generation yet", authoringRunShape{}, "starting"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			authoringInsertRun(t, e, e.deliverable, tc.shape)

			items := e.api.do(e.id, http.MethodGet, e.authoringRunsPath(e.deliverable), nil).ok(t, http.StatusOK).Items(t)

			require.Len(t, items, 1)
			assert.Equal(t, tc.state, items[0]["state"])
			if tc.shape.ended {
				assert.Equal(t, "cancelled", items[0]["end_reason"])
				assert.NotNil(t, items[0]["ended_at"])
			} else {
				assert.Nil(t, items[0]["end_reason"])
				assert.Nil(t, items[0]["ended_at"])
			}
		})
	}
}

func TestAutomationRunListRoute_StartedRun_ItemCarriesNoProgress(t *testing.T) {
	e := newAuthHTTP(t)
	started := e.api.keyed(e.preparator, http.MethodPost, e.authoringRunsPath(e.deliverable), map[string]any{"auto_release_outline": true}).
		ok(t, http.StatusCreated).JSON(t)
	one := e.api.do(e.id, http.MethodGet, e.path("automation-runs", started["id"].(string)), nil).ok(t, http.StatusOK).JSON(t)
	require.Contains(t, one, "progress", "the single-run read carries the progress of a live run")

	items := e.api.do(e.id, http.MethodGet, e.authoringRunsPath(e.deliverable), nil).ok(t, http.StatusOK).Items(t)

	require.Len(t, items, 1)
	assert.Equal(t, "started", items[0]["state"])
	assert.NotContains(t, items[0], "progress")
}

func TestAutomationRunListRoute_DependencyFailure_Answers500(t *testing.T) {
	cases := []struct{ name, call string }{
		{"the Deliverable lookup fails", "Reads.Deliverable"},
		{"the run query fails", "Store.Runs"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			authoringInsertRun(t, e, e.deliverable, authoringRunShape{generated: true, ended: true})
			f := newArmedFaults(t)
			api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: e.failing(f)}))

			var resp *apiResponse
			var hit string
			for call := 1; call <= 20; call++ {
				f.arm(call)
				resp = api.do(e.id, http.MethodGet, e.authoringRunsPath(e.deliverable), nil)
				name, fired := f.result()
				f.arm(0)
				require.True(t, fired, "%s is called", tc.call)
				if hit = name; hit == tc.call {
					break
				}
			}

			require.Equal(t, tc.call, hit)
			resp.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
		})
	}
}

func (e *authHTTP) authoringVersionsPath(section uuid.UUID) string {
	return e.path("sections", section.String(), "versions")
}

// authoringInsertVersion records version number no of a Section, written against the given key-terms version.
func authoringInsertVersion(t *testing.T, e *authHTTP, section uuid.UUID, no int, kti *uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash,
		author_subject_id, kti_version_id, cited_document_version_ids) VALUES ($1, $2, $3, $4, $5, 'h', $6, $7, '{}')`,
		id, e.id.TenantID, section, no, "content/"+id.String(), e.id.UserID, kti)
	require.NoError(t, err)
	return id
}

func TestVersionListRoute_SectionWithNoVersions_AnswersAnEmptyLastPage(t *testing.T) {
	e := newAuthHTTP(t)
	scope := e.section(t, "scope")

	resp := e.api.do(e.id, http.MethodGet, e.authoringVersionsPath(scope), nil).ok(t, http.StatusOK)

	resp.lastPage(t)
	assert.Equal(t, []any{}, resp.JSON(t)["items"], "the page lists no version as an empty array, not null")
}

func TestVersionListRoute_VersionAgainstLatestKeyTerms_FlagsSupersededTerms(t *testing.T) {
	cases := []struct {
		name string
		// terms is how many key-terms versions the Tender holds; against is the one the version records (1-based, 0 for none).
		terms, against int
		want           bool
	}{
		{"the Tender has no key-terms version", 0, 0, false},
		{"the version records none", 2, 0, false},
		{"the version was written against the latest", 2, 2, false},
		{"the version was written against an older one", 2, 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			scope := e.section(t, "scope")
			var ktis []uuid.UUID
			for i := range tc.terms {
				id := uuid.New()
				ktis = append(ktis, id)
				_, err := admin(t).Exec(context.Background(), `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, profile_version, protected)
					VALUES ($1, $2, $3, $4, '7', 'p')`, id, e.id.TenantID, e.tender, i+1)
				require.NoError(t, err)
			}
			var against *uuid.UUID
			if tc.against > 0 {
				against = &ktis[tc.against-1]
			}
			version := authoringInsertVersion(t, e, scope, 1, against)

			items := e.api.do(e.id, http.MethodGet, e.authoringVersionsPath(scope), nil).ok(t, http.StatusOK).Items(t)

			require.Len(t, items, 1)
			assert.Equal(t, version.String(), items[0]["id"])
			assert.Equal(t, tc.want, items[0]["superseded_terms"])
		})
	}
}

func TestVersionListRoute_LimitAgainstVersionCount_AnswersANullCursorOnlyWhenNoneRemain(t *testing.T) {
	cases := []struct {
		name     string
		limit    string
		want     []int
		lastPage bool
	}{
		{"exactly the versions held", "2", []int{2, 1}, true},
		{"more than the versions held", "100", []int{2, 1}, true},
		{"fewer than the versions held", "1", []int{2}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			scope := e.section(t, "scope")
			authoringInsertVersion(t, e, scope, 1, nil)
			authoringInsertVersion(t, e, scope, 2, nil)

			resp := e.api.do(e.id, http.MethodGet, e.authoringVersionsPath(scope)+"?limit="+tc.limit, nil).ok(t, http.StatusOK)

			var got []int
			for _, it := range resp.Items(t) {
				got = append(got, int(it["version_no"].(float64)))
			}
			assert.Equal(t, tc.want, got, "newest first")
			if tc.lastPage {
				resp.lastPage(t)
			} else {
				assert.Equal(t, web.EncodeOffset(tc.want[len(tc.want)-1]), resp.Next(t))
			}
		})
	}
}

func TestVersionListRoute_Refusals_AnswerTheStatusAndCode(t *testing.T) {
	cases := []struct {
		name   string
		status int
		code   string
		call   func(t *testing.T, e *authHTTP, scope uuid.UUID) *apiResponse
	}{
		{"a Tender of another tenant", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *authHTTP, scope uuid.UUID) *apiResponse {
			tenant, tender := uuid.New(), uuid.New()
			require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
			return e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+tender.String()+"/sections/"+scope.String()+"/versions", nil)
		}},
		{"a Section of another tenant", http.StatusNotFound, "SECTION_NOT_FOUND", func(t *testing.T, e *authHTTP, _ uuid.UUID) *apiResponse {
			other := newReadsEnv(t)
			return e.api.do(e.id, http.MethodGet, e.authoringVersionsPath(other.section(t, "scope")), nil)
		}},
		{"a restricted Tender the caller holds no grant on", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *authHTTP, scope uuid.UUID) *apiResponse {
			api := e.authoringRestrictedAPI(t, func() (access.Grant, error) { return access.Grant{}, nil })
			return api.do(e.id, http.MethodGet, e.authoringVersionsPath(scope), nil)
		}},
		{"a restricted Tender while the ACL peer is unavailable", http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE", func(t *testing.T, e *authHTTP, scope uuid.UUID) *apiResponse {
			api := e.authoringRestrictedAPI(t, func() (access.Grant, error) {
				return access.Grant{}, errcode.New(errcode.TenderACLUnavailable, "")
			})
			return api.do(e.id, http.MethodGet, e.authoringVersionsPath(scope), nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)

			tc.call(t, e, e.section(t, "scope")).refused(t, tc.status, tc.code)
		})
	}
}

func TestVersionListRoute_RestrictedTenderWithViewGrant_ListsTheVersions(t *testing.T) {
	e := newAuthHTTP(t)
	scope := e.section(t, "scope")
	version := authoringInsertVersion(t, e, scope, 1, nil)
	api := e.authoringRestrictedAPI(t, func() (access.Grant, error) { return access.Grant{Level: access.LevelView}, nil })

	items := api.do(e.id, http.MethodGet, e.authoringVersionsPath(scope), nil).ok(t, http.StatusOK).Items(t)

	require.Len(t, items, 1)
	assert.Equal(t, version.String(), items[0]["id"])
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
	// The key is optional (LLD §5.2.3.5.2): a resolution without one is applied.
	waiting := e.api.do(e.preparator, http.MethodPost, resolve(drawings.String()),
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
	// The key is optional (LLD §5.2.3.6.7): a response record without one is applied.
	e.api.do(e.id, http.MethodPost, respond, map[string]any{"response": "Clause 8.7.", "impact": "none", "record_version": issued["record_version"],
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
	assert.NotContains(t, next, "chain", "a follow-up answers the item fields; the chain is on the single-item read")
	assert.Len(t, e.api.do(e.preparator, http.MethodGet, item(next["id"]), nil).ok(t, http.StatusOK).JSON(t)["chain"], 2)

	// A counterparty item is accepted with a note; a drafted item is discarded under its record version.
	acceptance := item(bulletin["id"]) + "/acceptance"
	// The key is optional (LLD §5.2.3.6.8): an acceptance without one is applied.
	accepted := e.api.do(e.id, http.MethodPost, acceptance, map[string]any{"note": "Programme updated.", "record_version": bulletin["record_version"]}).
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

func (e *authHTTP) authoringCommentsPath(section uuid.UUID) string {
	return e.path("sections", section.String(), "comments")
}

// authoringCommentedSection submits a version of the scope Section and has the preparator comment on it twice.
func (e *authHTTP) authoringCommentedSection(t *testing.T) uuid.UUID {
	t.Helper()
	scope := e.section(t, "scope")
	e.submitOver(t, scope, "Scope.")
	for _, body := range []string{"First.", "Second."} {
		e.api.keyed(e.preparator, http.MethodPost, e.authoringCommentsPath(scope), map[string]any{"body": body}).ok(t, http.StatusCreated)
	}
	return scope
}

func TestCommentListRoute_LimitAgainstCommentCount_AnswersANullCursorOnlyWhenNoneRemain(t *testing.T) {
	cases := []struct {
		name     string
		limit    string
		items    int
		lastPage bool
	}{
		{"exactly the comments held", "2", 2, true},
		{"the lower bound", "1", 1, false},
		{"the upper bound", "100", 2, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			scope := e.authoringCommentedSection(t)

			resp := e.api.do(e.id, http.MethodGet, e.authoringCommentsPath(scope)+"?limit="+tc.limit, nil).ok(t, http.StatusOK)

			assert.Len(t, resp.Items(t), tc.items)
			if tc.lastPage {
				resp.lastPage(t)
			} else {
				assert.NotEmpty(t, resp.Next(t))
			}
		})
	}
}

func TestCommentListRoute_ZeroCursor_AnswersTheFirstPageAgain(t *testing.T) {
	e := newAuthHTTP(t)
	scope := e.authoringCommentedSection(t)
	path := e.authoringCommentsPath(scope) + "?limit=1"
	first := e.api.do(e.id, http.MethodGet, path, nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, first, 1)

	again := e.api.do(e.id, http.MethodGet, path+"&cursor=AAAAAAAAAAAAAAAAAAAAAA", nil).ok(t, http.StatusOK)

	require.Len(t, again.Items(t), 1)
	assert.Equal(t, first[0]["id"], again.Items(t)[0]["id"])
}

func TestCommentListRoute_Refusals_AnswerTheStatusAndCode(t *testing.T) {
	cases := []struct {
		name   string
		status int
		code   string
		call   func(t *testing.T, e *authHTTP, scope uuid.UUID) *apiResponse
	}{
		{"a Tender that does not exist", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *authHTTP, scope uuid.UUID) *apiResponse {
			return e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+uuid.NewString()+"/sections/"+scope.String()+"/comments", nil)
		}},
		{"a restricted Tender the caller holds no grant on", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *authHTTP, scope uuid.UUID) *apiResponse {
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			ctrl := gomock.NewController(t)
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			sysDepts := mocks.NewMockSystemDepartments(ctrl)
			sysDepts.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, gomock.Any()).Return(access.Grant{}, nil).Times(1)
			tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{})
			deps := e.deps
			deps.Tenders = svclc.NewGate(tenders)
			api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(deps)}))
			return api.do(e.id, http.MethodGet, e.authoringCommentsPath(scope), nil)
		}},
		{"the Tender and Section of another tenant", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *authHTTP, scope uuid.UUID) *apiResponse {
			other := newReadsEnv(t)
			return e.api.do(other.id, http.MethodGet, e.authoringCommentsPath(scope), nil)
		}},
		{"a Section that does not exist", http.StatusNotFound, "SECTION_NOT_FOUND", func(t *testing.T, e *authHTTP, _ uuid.UUID) *apiResponse {
			return e.api.do(e.id, http.MethodGet, e.authoringCommentsPath(uuid.New()), nil)
		}},
		{"a Section of another Tender of the tenant", http.StatusNotFound, "SECTION_NOT_FOUND", func(t *testing.T, e *authHTTP, scope uuid.UUID) *apiResponse {
			var tender uuid.UUID
			require.NoError(t, admin(t).QueryRow(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at)
				VALUES (gen_random_uuid(), $1, 'Second works', now()) RETURNING id`, e.id.TenantID).Scan(&tender))
			return e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+tender.String()+"/sections/"+scope.String()+"/comments", nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			scope := e.authoringCommentedSection(t)

			resp := tc.call(t, e, scope)

			resp.refused(t, tc.status, tc.code)
			assert.NotContains(t, string(resp.Body), "First.")
		})
	}
}

func TestCommentListRoute_DependencyFailure_Answers500(t *testing.T) {
	cases := []struct{ name, call string }{
		{"the Section lookup fails", "Reads.Section"},
		{"the Deliverable lookup fails", "Reads.Deliverable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			scope := e.authoringCommentedSection(t)
			f := newArmedFaults(t)
			api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: e.failing(f)}))

			var resp *apiResponse
			var hit string
			for call := 1; call <= 20; call++ {
				f.arm(call)
				resp = api.do(e.id, http.MethodGet, e.authoringCommentsPath(scope), nil)
				name, fired := f.result()
				f.arm(0)
				require.True(t, fired, "%s is called", tc.call)
				if hit = name; hit == tc.call {
					break
				}
			}

			require.Equal(t, tc.call, hit)
			resp.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
		})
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
		require.Equal(t, http.StatusServiceUnavailable, got.Status, "%s %s: %s", c.method, c.path, got.Body)
		assert.NotContains(t, string(got.Body), "closed pool", "a database failure leaks no detail")
	}
}

// authoringAcceptRaise raises a clarification through the routes: a company question by the preparator, or a counterparty
// item, which is recorded Issued, by the Tender Admin.
func authoringAcceptRaise(t *testing.T, e *authHTTP, counterparty bool, extra map[string]any) map[string]any {
	t.Helper()
	body, who := map[string]any{"kind": "company_question", "question": "Which damages rate applies?", "raised_by_department_id": engDept}, e.preparator
	if counterparty {
		body, who = map[string]any{"kind": "counterparty_item", "question": "Bulletin 1."}, e.id
	}
	for k, v := range extra {
		body[k] = v
	}
	return e.api.keyed(who, http.MethodPost, e.path("clarifications"), body).ok(t, http.StatusCreated).JSON(t)
}

// authoringAcceptMove takes a Drafted company item to the state through the routes. A followed_up item is the one the
// follow-up leaves behind; the impact is set by the response when given.
func authoringAcceptMove(t *testing.T, e *authHTTP, item map[string]any, impact, to string) map[string]any {
	t.Helper()
	at := func(suffix string) string { return e.path("clarifications", item["id"].(string), suffix) }
	if to == "drafted" {
		return item
	}
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
	item = e.api.keyed(e.id, http.MethodPost, at("issue"), map[string]any{"submission_id": record, "record_version": item["record_version"]}).
		ok(t, http.StatusOK).JSON(t)
	if to == "issued" {
		return item
	}
	answer := map[string]any{"response": "Clause 8.7.", "record_version": item["record_version"]}
	if impact != "" {
		answer["impact"] = impact
	}
	item = e.api.keyed(e.id, http.MethodPost, at("response"), answer).ok(t, http.StatusOK).JSON(t)
	switch to {
	case "followed_up":
		return e.api.keyed(e.id, http.MethodPost, at("follow-up"), map[string]any{
			"question": "Is the cap 10%?", "raised_by_department_id": engDept, "record_version": item["record_version"],
		}).ok(t, http.StatusCreated).JSON(t)["previous"].(map[string]any)
	case "accepted":
		return e.api.keyed(e.id, http.MethodPost, at("acceptance"), map[string]any{"record_version": item["record_version"]}).
			ok(t, http.StatusOK).JSON(t)
	}
	return item
}

// authoringAcceptRow is the state and record version the item holds in the table.
func authoringAcceptRow(t *testing.T, id string) (state string, version int64) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, record_version FROM clarification_item WHERE id = $1`,
		uuid.MustParse(id)).Scan(&state, &version))
	return state, version
}

// authoringAcceptFacts are the facts of the ClarificationMoved entries that moved the item to accepted.
func authoringAcceptFacts(t *testing.T, tender uuid.UUID, item string) []map[string]any {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'ClarificationMoved'
		AND payload ->> 'clarification_id' = $2 AND payload ->> 'to_state' = 'accepted' ORDER BY seq`, tender, item)
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		require.NoError(t, rows.Scan(&raw))
		var facts map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &facts))
		out = append(out, facts)
	}
	require.NoError(t, rows.Err())
	return out
}

// authoringAcceptAPI is the Authoring routes over the real services of the env, with the dependencies replace swaps.
func authoringAcceptAPI(t *testing.T, e *authHTTP, replace func(d *svcauth.Deps)) *httpAPI {
	t.Helper()
	d := e.deps
	replace(&d)
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))
}

// authoringAcceptFailAt sends the request with the named dependency call failing with err and returns its answer. The
// calls ahead of it are failed in turn on the way, and each of those refuses the request before any write.
func authoringAcceptFailAt(t *testing.T, e *authHTTP, target string, err error, send func(api *httpAPI) *apiResponse) *apiResponse {
	t.Helper()
	f := newArmedFaults(t)
	f.err = err
	api := authoringAcceptAPI(t, e, func(d *svcauth.Deps) { *d = faultyAuthoringDeps(f, *d) })
	for call := 1; call <= 20; call++ {
		f.arm(call)
		resp := send(api)
		name, fired := f.result()
		f.arm(0)
		require.True(t, fired, "%s is called before the request ends", target)
		if name == target {
			return resp
		}
	}
	require.FailNow(t, "the request never reached "+target)
	return nil
}

func TestAcceptClarificationRoute_AcceptableItem_Returns200(t *testing.T) {
	cases := []struct {
		name         string
		counterparty bool
		packaged     bool
		followUp     bool
		impact       string
		note         string
	}{
		{name: "a Responded company item with a note", note: "Grade confirmed."},
		{name: "an Issued counterparty item with no note", counterparty: true},
		{name: "a note of exactly 4000 characters", note: strings.Repeat("n", 4000)},
		{name: "a Package item with a Vendor and an impact", packaged: true, impact: "price", note: "Price agreed."},
		{name: "a follow-up whose chain runs through the item it continues", followUp: true, note: "Settled."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			extra := map[string]any{}
			var pkg, vendor any
			if tc.packaged {
				p, v := uuid.New(), uuid.New()
				_, err := admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
					VALUES ($1, $2, $3, 1, 'Steelwork', $4)`, p, e.id.TenantID, e.tender, engDept)
				require.NoError(t, err)
				_, err = admin(t).Exec(context.Background(), `INSERT INTO vendor_copy (id, tenant_id, name, source_version, restore_epoch)
					VALUES ($1, $2, 'Acme Steel', 1, 1)`, v, e.id.TenantID)
				require.NoError(t, err)
				extra["package_id"], extra["vendor_id"] = p, v
				pkg, vendor = p.String(), v.String()
			}
			item := authoringAcceptRaise(t, e, tc.counterparty, extra)
			from := "issued"
			var wantChain []any
			switch {
			case tc.followUp:
				from = "responded"
				root := authoringAcceptMove(t, e, item, "", "responded")
				wantChain = append(wantChain, root["id"])
				item = e.api.keyed(e.id, http.MethodPost, e.path("clarifications", root["id"].(string), "follow-up"), map[string]any{
					"question": "Is the cap 10%?", "raised_by_department_id": engDept, "record_version": root["record_version"],
				}).ok(t, http.StatusCreated).JSON(t)["follow_up"].(map[string]any)
				item = authoringAcceptMove(t, e, item, tc.impact, "responded")
			case !tc.counterparty:
				from = "responded"
				item = authoringAcceptMove(t, e, item, tc.impact, "responded")
			}
			id := item["id"].(string)
			wantChain = append(wantChain, id)
			rv := item["record_version"].(float64)
			events := outboxTypes(t, e.tender.String())

			body := map[string]any{"record_version": rv}
			if tc.note != "" {
				body["note"] = tc.note
			}
			got := e.api.do(e.id, http.MethodPost, e.path("clarifications", id, "acceptance"), body).ok(t, http.StatusOK).JSON(t)

			assert.Equal(t, "accepted", got["state"])
			assert.NotNil(t, got["accepted_at"])
			assert.Equal(t, rv+1, got["record_version"])
			var note, impact any
			if tc.note != "" {
				note = tc.note
			}
			if tc.impact != "" {
				impact = tc.impact
			}
			assert.Equal(t, note, got["acceptance_note"], "a note is stored in full, and none is stored when none is sent")
			assert.Equal(t, impact, got["impact"], "an acceptance leaves the impact as it was")
			assert.NotContains(t, got, "chain", "an acceptance answers the item fields; the chain is on the single-item read")
			fresh := e.api.do(e.id, http.MethodGet, e.path("clarifications", id), nil).ok(t, http.StatusOK).JSON(t)
			chain := fresh["chain"].([]any)
			require.Len(t, chain, len(wantChain), "the chain lists every link, this item last")
			for i, link := range chain {
				assert.Equal(t, wantChain[i], link.(map[string]any)["id"])
			}
			assert.Equal(t, "accepted", chain[len(chain)-1].(map[string]any)["state"], "the chain is read after the commit")
			assert.Equal(t, note, fresh["acceptance_note"])

			facts := authoringAcceptFacts(t, e.tender, id)
			require.Len(t, facts, 1, "one entry moves the item")
			assert.Equal(t, from, facts[0]["from_state"])
			assert.Equal(t, "accepted", facts[0]["to_state"])
			assert.Equal(t, got["round"], facts[0]["round"])
			assert.Equal(t, pkg, facts[0]["package_id"])
			assert.Equal(t, vendor, facts[0]["vendor_id"])
			assert.Equal(t, false, facts[0]["late"])
			assert.Equal(t, impact, facts[0]["impact"])
			assert.Equal(t, e.id.UserID.String(), facts[0]["actor_id"])
			raw, err := json.Marshal(facts[0])
			require.NoError(t, err)
			if tc.note != "" {
				assert.NotContains(t, string(raw), tc.note, "the entry holds identifiers and enumerated values, no free text")
			}
			assert.Equal(t, events, outboxTypes(t, e.tender.String()), "an acceptance enqueues no event")
		})
	}
}

func TestAcceptClarificationRoute_Refused_WritesNothing(t *testing.T) {
	version := func(v int64) *int64 { return &v }
	cases := []struct {
		name         string
		counterparty bool
		state        string
		preparator   bool
		version      *int64
		tender       string
		status       int
		code         string
	}{
		{name: "a Drafted company item", state: "drafted", status: http.StatusConflict, code: "CLARIFICATION_STATE_CONFLICT"},
		{name: "an Issued company item", state: "issued", status: http.StatusConflict, code: "CLARIFICATION_STATE_CONFLICT"},
		{name: "an accepted company item", state: "accepted", status: http.StatusConflict, code: "CLARIFICATION_STATE_CONFLICT"},
		{name: "a followed-up company item", state: "followed_up", status: http.StatusConflict, code: "CLARIFICATION_STATE_CONFLICT"},
		{name: "an accepted counterparty item", counterparty: true, state: "accepted", status: http.StatusConflict, code: "CLARIFICATION_STATE_CONFLICT"},
		{name: "a record version of 0", state: "responded", version: version(0), status: http.StatusConflict, code: "OPTIMISTIC_LOCK_CONFLICT"},
		{name: "a negative record version", state: "responded", version: version(-1), status: http.StatusConflict, code: "OPTIMISTIC_LOCK_CONFLICT"},
		{name: "a caller who is neither Tender/BD nor Tender Admin", state: "responded", preparator: true, status: http.StatusForbidden, code: "ROLE_INSUFFICIENT"},
		{name: "a Tender that does not exist", state: "responded", tender: "missing", status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "a Tender of another tenant", state: "responded", tender: "foreign", status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringAcceptRaise(t, e, tc.counterparty, nil)
			switch {
			case tc.counterparty && tc.state == "accepted":
				item = e.api.keyed(e.id, http.MethodPost, e.path("clarifications", item["id"].(string), "acceptance"),
					map[string]any{"record_version": item["record_version"]}).ok(t, http.StatusOK).JSON(t)
			case !tc.counterparty:
				item = authoringAcceptMove(t, e, item, "", tc.state)
			}
			id := item["id"].(string)
			state, current := authoringAcceptRow(t, id)
			writes := tenderWrites(t, e.tender)
			before := writes()

			who, sent := e.id, current
			if tc.preparator {
				who = e.preparator
			}
			if tc.version != nil {
				sent = *tc.version
			}
			path := e.path("clarifications", id, "acceptance")
			switch tc.tender {
			case "missing":
				path = "/api/v1/tenders/" + uuid.NewString() + "/clarifications/" + id + "/acceptance"
			case "foreign":
				_, foreign := acceptedTender(t)
				path = "/api/v1/tenders/" + foreign.String() + "/clarifications/" + id + "/acceptance"
			}
			e.api.do(who, http.MethodPost, path, map[string]any{"record_version": sent}).refused(t, tc.status, tc.code)

			gotState, gotVersion := authoringAcceptRow(t, id)
			assert.Equal(t, state, gotState)
			assert.Equal(t, current, gotVersion)
			assert.Equal(t, before, writes(), "a refused acceptance writes no entry and no event")
		})
	}
}

func TestAcceptClarificationRoute_RestrictedTender_RefusesBeforeAnyWrite(t *testing.T) {
	cases := []struct {
		name     string
		nonAdmin bool
		grant    access.Grant
		grantErr error
		deptsErr error
		status   int
		code     string
	}{
		{name: "a grant below edit", grant: access.Grant{Level: access.LevelView}, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "no grant", status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "the grant check is unavailable", grantErr: errcode.Wrap(errcode.TenderACLUnavailable, "", errors.New("peer down")),
			status: http.StatusServiceUnavailable, code: "TENDER_ACL_UNAVAILABLE"},
		{name: "an edit grant while the department catalogue fails at the role check", nonAdmin: true, grant: access.Grant{Level: access.LevelEdit},
			deptsErr: errcode.New(errcode.DepartmentsUnavailable, ""), status: http.StatusServiceUnavailable, code: "DEPARTMENTS_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringAcceptMove(t, e, authoringAcceptRaise(t, e, false, nil), "", "responded")
			id := item["id"].(string)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			caller := e.id
			if tc.nonAdmin {
				caller = identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New()}
			}
			ctrl := gomock.NewController(t)
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), caller.TenantID, e.tender, caller.UserID, gomock.Any()).Return(tc.grant, tc.grantErr)
			depts := mocks.NewMockSystemDepartments(ctrl)
			if tc.nonAdmin {
				// The standing check reads the catalogue first and gets an answer; the role check reads it again and fails.
				gomock.InOrder(
					depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{}, nil),
					depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{}, tc.deptsErr),
				)
			}
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			api := authoringAcceptAPI(t, e, func(d *svcauth.Deps) {
				d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
			})
			state, current := authoringAcceptRow(t, id)
			writes := tenderWrites(t, e.tender)
			before := writes()

			api.do(caller, http.MethodPost, e.path("clarifications", id, "acceptance"), map[string]any{"record_version": current}).
				refused(t, tc.status, tc.code)

			gotState, gotVersion := authoringAcceptRow(t, id)
			assert.Equal(t, state, gotState)
			assert.Equal(t, current, gotVersion)
			assert.Equal(t, before, writes(), "a refused acceptance writes no entry and no event")
		})
	}
}

func TestAcceptClarificationRoute_DependencyFails_AnswersItsCodeAndWritesNothing(t *testing.T) {
	down := errors.New("dependency down")
	unavailable := errcode.Wrap(errcode.EncryptionUnavailable, "", down)
	cases := []struct {
		name         string
		call         string
		err          error
		confidential bool
		status       int
		code         string
	}{
		{"the transit engine cannot decrypt the stored text", "Crypto.Decrypt", unavailable, false, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE"},
		{"the transit engine cannot encrypt the note", "Crypto.Encrypt", unavailable, false, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE"},
		{"the item update fails with a database error", "Store.AcceptClarification", down, false, http.StatusInternalServerError, "INTERNAL_ERROR"},
		{"the read of the item fails with a database error", "Store.Clarification", down, false, http.StatusInternalServerError, "INTERNAL_ERROR"},
		{"the working-departments read of a confidential item fails", "Tenders.WorkingDepartments", down, true, http.StatusInternalServerError, "INTERNAL_ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringAcceptMove(t, e, authoringAcceptRaise(t, e, false, map[string]any{"confidential": tc.confidential}), "", "responded")
			id := item["id"].(string)
			state, current := authoringAcceptRow(t, id)
			writes := tenderWrites(t, e.tender)
			before := writes()

			authoringAcceptFailAt(t, e, tc.call, tc.err, func(api *httpAPI) *apiResponse {
				return api.do(e.id, http.MethodPost, e.path("clarifications", id, "acceptance"), map[string]any{"note": "Confirmed.", "record_version": current})
			}).refused(t, tc.status, tc.code)

			gotState, gotVersion := authoringAcceptRow(t, id)
			assert.Equal(t, state, gotState)
			assert.Equal(t, current, gotVersion)
			assert.Equal(t, before, writes(), "the failed acceptance leaves no entry and no event")
		})
	}
}

func TestAcceptClarificationRoute_UnreadableStoredText_Returns500(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringAcceptMove(t, e, authoringAcceptRaise(t, e, false, nil), "", "responded")
	id := item["id"].(string)
	sealed, err := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, "clarification_item", uuid.MustParse(id), []byte("not json"))
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE clarification_item SET protected = $2 WHERE id = $1`, uuid.MustParse(id), sealed)
	require.NoError(t, err)
	state, current := authoringAcceptRow(t, id)
	writes := tenderWrites(t, e.tender)
	before := writes()

	e.api.do(e.id, http.MethodPost, e.path("clarifications", id, "acceptance"), map[string]any{"record_version": current}).
		refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")

	gotState, gotVersion := authoringAcceptRow(t, id)
	assert.Equal(t, state, gotState)
	assert.Equal(t, current, gotVersion)
	assert.Equal(t, before, writes())
}

func TestAcceptClarificationRoute_ReplayedKey(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringAcceptMove(t, e, authoringAcceptRaise(t, e, false, nil), "", "responded")
	id := item["id"].(string)
	body := map[string]any{"note": "Grade confirmed.", "record_version": item["record_version"]}
	key := uuid.NewString()
	send := func(path string) *apiResponse {
		return e.api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key)
	}
	path := e.path("clarifications", id, "acceptance")

	first := send(path).ok(t, http.StatusOK).JSON(t)
	again := send(path).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, first, again, "a replay answers with the item as it is")
	assert.Len(t, authoringAcceptFacts(t, e.tender, id), 1, "a replay writes no second entry")
	_, version := authoringAcceptRow(t, id)
	assert.Equal(t, first["record_version"], float64(version))

	send("/api/v1/tenders/"+uuid.NewString()+"/clarifications/"+id+"/acceptance").refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
	send(e.path("clarifications", uuid.NewString(), "acceptance")).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
	assert.Len(t, authoringAcceptFacts(t, e.tender, id), 1)
}

// authoringAcceptBarrierStore holds each read of a clarification until two reads have been made, so that two accepts
// both read the item as acceptable before either writes.
type authoringAcceptBarrierStore struct {
	portauth.Store
	mu    sync.Mutex
	reads int
	both  chan struct{}
}

func (s *authoringAcceptBarrierStore) Clarification(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (authoring.Clarification, error) {
	c, err := s.Store.Clarification(ctx, tenantID, tenderID, itemID)
	s.mu.Lock()
	s.reads++
	if s.reads == 2 {
		close(s.both)
	}
	s.mu.Unlock()
	select {
	case <-s.both:
		return c, err
	case <-time.After(30 * time.Second):
		return c, errors.New("the other accept never read the item")
	}
}

func TestAcceptClarificationRoute_RacingAccepts_OneWinsAndOneConflicts(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringAcceptMove(t, e, authoringAcceptRaise(t, e, false, nil), "", "responded")
	id := item["id"].(string)
	barrier := &authoringAcceptBarrierStore{both: make(chan struct{})}
	api := authoringAcceptAPI(t, e, func(d *svcauth.Deps) { barrier.Store, d.Store = d.Store, barrier })
	body := map[string]any{"note": "Confirmed.", "record_version": item["record_version"]}

	answers := make([]*apiResponse, 2)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Go(func() {
			answers[i] = api.do(e.id, http.MethodPost, e.path("clarifications", id, "acceptance"), body)
		})
	}
	wg.Wait()

	barrier.mu.Lock()
	reads := barrier.reads
	barrier.mu.Unlock()
	require.GreaterOrEqual(t, reads, 2, "both accepts read the item before either wrote")
	var won, lost *apiResponse
	for _, a := range answers {
		if a.Status == http.StatusOK {
			won = a
		} else {
			lost = a
		}
	}
	require.NotNil(t, won, "one accept wins")
	require.NotNil(t, lost, "the other does not")
	assert.Equal(t, "accepted", won.JSON(t)["state"])
	lost.refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	assert.Len(t, authoringAcceptFacts(t, e.tender, id), 1, "only the winner moved the item")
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

func (e *authHTTP) authoringSectionsPath(deliverable uuid.UUID) string {
	return e.path("deliverables", deliverable.String(), "sections")
}

func (e *authHTTP) authoringItemsByID(t *testing.T, resp *apiResponse) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, it := range resp.Items(t) {
		out[it["id"].(string)] = it
	}
	return out
}

func TestSectionListRoute_DeliverableWithSections_AnswersEachSectionWithItsDefaults(t *testing.T) {
	e := newAuthHTTP(t)
	scope, method := e.section(t, "scope"), e.section(t, "method")

	resp := e.api.do(e.id, http.MethodGet, e.authoringSectionsPath(e.deliverable), nil).ok(t, http.StatusOK)

	resp.lastPage(t)
	items := resp.Items(t)
	require.Len(t, items, 2)
	assert.Equal(t, []string{scope.String(), method.String()}, []string{items[0]["id"].(string), items[1]["id"].(string)})
	assert.Equal(t, []any{}, items[0]["depends_on_section_ids"], "a Section with no dependency answers an empty list, not null")
	assert.Equal(t, []any{scope.String()}, items[1]["depends_on_section_ids"])
	for _, it := range items {
		require.Contains(t, it, "current_version")
		assert.Nil(t, it["current_version"], "a Section with no current version carries current_version null")
		assert.EqualValues(t, 0, it["open_comment_count"])
		assert.EqualValues(t, 0, it["open_gap_count"])
		assert.Equal(t, false, it["has_draft"])
		assert.NotEmpty(t, it["title"])
		assert.NotNil(t, it["position"])
	}
}

func TestSectionListRoute_DeliverableWithNoSections_AnswersAnEmptyLastPage(t *testing.T) {
	e := newAuthHTTP(t)
	empty := e.cloneDeliverable(t, "second")

	resp := e.api.do(e.id, http.MethodGet, e.authoringSectionsPath(empty), nil).ok(t, http.StatusOK)

	resp.lastPage(t)
	assert.Equal(t, []any{}, resp.JSON(t)["items"], "the page lists no Section as an empty array, not null")
}

func TestSectionListRoute_SectionsWithCommentsGapsAndDraft_CountThemPerSection(t *testing.T) {
	e := newAuthHTTP(t)
	scope, method := e.section(t, "scope"), e.section(t, "method")
	version := e.version(t, scope, nil)
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := admin(t).Exec(context.Background(), query, args...)
		require.NoError(t, err)
	}
	tenant := e.id.TenantID
	for range 2 {
		exec(`INSERT INTO comment (id, tenant_id, section_id, content_version_id, author_subject_id, protected) VALUES ($1, $2, $3, $4, $5, 'p')`,
			uuid.New(), tenant, scope, version, e.id.UserID)
	}
	resolved := uuid.New()
	exec(`INSERT INTO comment (id, tenant_id, section_id, content_version_id, author_subject_id, protected) VALUES ($1, $2, $3, $4, $5, 'p')`,
		resolved, tenant, scope, version, e.id.UserID)
	exec(`UPDATE comment SET resolved_by_subject_id = $2, resolved_at = now() WHERE id = $1`, resolved, e.id.UserID)
	exec(`INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, section_id, protected) VALUES ($1, $2, $3, 'required_fact', 'k1', $4, 'p')`,
		uuid.New(), tenant, e.tender, scope)
	closed := uuid.New()
	exec(`INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, section_id, protected) VALUES ($1, $2, $3, 'required_fact', 'k2', $4, 'p')`,
		closed, tenant, e.tender, scope)
	exec(`UPDATE gap SET state = 'closed', resolution = 're_extracted', closed_at = now() WHERE id = $1`, closed)
	exec(`INSERT INTO section_draft (tenant_id, section_id, saved_by_subject_id, protected) VALUES ($1, $2, $3, 'p')`, tenant, scope, e.id.UserID)

	got := e.authoringItemsByID(t, e.api.do(e.id, http.MethodGet, e.authoringSectionsPath(e.deliverable), nil).ok(t, http.StatusOK))

	assert.EqualValues(t, 2, got[scope.String()]["open_comment_count"], "a resolved comment is not counted")
	assert.EqualValues(t, 1, got[scope.String()]["open_gap_count"], "a closed gap is not counted")
	assert.Equal(t, true, got[scope.String()]["has_draft"])
	assert.EqualValues(t, 0, got[method.String()]["open_comment_count"])
	assert.EqualValues(t, 0, got[method.String()]["open_gap_count"])
	assert.Equal(t, false, got[method.String()]["has_draft"])
}

func TestSectionListRoute_CurrentVersionAgainstLatestKeyTerms_FlagsSupersededTerms(t *testing.T) {
	cases := []struct {
		name string
		// terms is how many key-terms versions the Tender holds; against is the one the content records (1-based, 0 for none).
		terms, against int
		want           bool
	}{
		{"the Tender has no key-terms version", 0, 0, false},
		{"the content records none", 2, 0, false},
		{"the content was written against the latest", 2, 2, false},
		{"the content was written against an older one", 2, 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			scope, method := e.section(t, "scope"), e.section(t, "method")
			var ktis []uuid.UUID
			for i := range tc.terms {
				id := uuid.New()
				ktis = append(ktis, id)
				_, err := admin(t).Exec(context.Background(), `INSERT INTO kti_version (id, tenant_id, tender_id, version_no, profile_version, protected)
					VALUES ($1, $2, $3, $4, '7', 'p')`, id, e.id.TenantID, e.tender, i+1)
				require.NoError(t, err)
			}
			var against *uuid.UUID
			if tc.against > 0 {
				against = &ktis[tc.against-1]
			}
			version := uuid.New()
			_, err := admin(t).Exec(context.Background(), `INSERT INTO content_version (id, tenant_id, section_id, version_no, object_key, content_hash,
				author_subject_id, kti_version_id, cited_document_version_ids) VALUES ($1, $2, $3, 1, $4, 'h', $5, $6, '{}')`,
				version, e.id.TenantID, scope, "content/"+version.String(), e.id.UserID, against)
			require.NoError(t, err)
			_, err = admin(t).Exec(context.Background(), `UPDATE section SET state = 'drafting', tier_reached = 1, current_content_version_id = $2 WHERE id = $1`,
				scope, version)
			require.NoError(t, err)

			got := e.authoringItemsByID(t, e.api.do(e.id, http.MethodGet, e.authoringSectionsPath(e.deliverable), nil).ok(t, http.StatusOK))

			current, ok := got[scope.String()]["current_version"].(map[string]any)
			require.True(t, ok, "the Section with a current version carries it")
			assert.Equal(t, version.String(), current["id"])
			assert.EqualValues(t, 1, current["version_no"])
			assert.Equal(t, e.id.UserID.String(), current["author_subject_id"])
			assert.Equal(t, tc.want, current["superseded_terms"])
			require.Contains(t, got[method.String()], "current_version")
			assert.Nil(t, got[method.String()]["current_version"], "a Section with no current version carries current_version null")
		})
	}
}

func TestSectionListRoute_Paging_PagesByPositionAndEndsWithANullCursor(t *testing.T) {
	e := newAuthHTTP(t)
	full := e.api.do(e.id, http.MethodGet, e.authoringSectionsPath(e.deliverable), nil).ok(t, http.StatusOK).Items(t)
	require.Len(t, full, 2)
	pos := []int{int(full[0]["position"].(float64)), int(full[1]["position"].(float64))}
	cursor := func(n int) string { return "&cursor=" + url.QueryEscape(web.EncodeOffset(n)) }
	cases := []struct {
		name  string
		query string
		want  []int
		next  string
	}{
		{"fewer than the Sections", "?limit=1", []int{0}, web.EncodeOffset(pos[0])},
		{"exactly the Sections", "?limit=2", []int{0, 1}, ""},
		{"the largest limit", "?limit=100", []int{0, 1}, ""},
		{"a cursor at the first Section", "?limit=1" + cursor(pos[0]), []int{1}, ""},
		{"a cursor at the last Section", "?limit=1" + cursor(pos[1]), nil, ""},
		{"a cursor beyond the last Section", "?limit=1" + cursor(pos[1]+10), nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := e.api.do(e.id, http.MethodGet, e.authoringSectionsPath(e.deliverable)+tc.query, nil).ok(t, http.StatusOK)

			var ids []any
			for _, i := range tc.want {
				ids = append(ids, full[i]["id"])
			}
			var got []any
			for _, it := range resp.Items(t) {
				got = append(got, it["id"])
			}
			assert.Equal(t, ids, got)
			if tc.next == "" {
				resp.lastPage(t)
			} else {
				assert.Equal(t, tc.next, resp.Next(t), "the cursor is the position of the last Section returned")
			}
		})
	}
}

// authoringRestrictedAPI is the router over Reads whose Tender gate asks the given grants port, with the Tender restricted.
func (e *authHTTP) authoringRestrictedAPI(t *testing.T, check func() (access.Grant, error)) *httpAPI {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), e.id.TenantID).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, gomock.Any()).
		DoAndReturn(func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) { return check() }).Times(1)
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{})
	deps := e.readsEnv.deps
	deps.Tenders = svclc.NewGate(tenders)
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: svcauth.NewReads(deps), Authoring: e.svc}))
}

func TestSectionListRoute_Refusals_AnswerTheStatusAndCode(t *testing.T) {
	base := "/api/v1/tenders/"
	cases := []struct {
		name   string
		status int
		code   string
		call   func(t *testing.T, e *authHTTP) *apiResponse
	}{
		{"an unknown Tender", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *authHTTP) *apiResponse {
			return e.api.do(e.id, http.MethodGet, base+uuid.NewString()+"/deliverables/"+e.deliverable.String()+"/sections", nil)
		}},
		{"a Tender of another tenant", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *authHTTP) *apiResponse {
			tenant, tender := uuid.New(), uuid.New()
			require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
			return e.api.do(e.id, http.MethodGet, base+tender.String()+"/deliverables/"+e.deliverable.String()+"/sections", nil)
		}},
		{"a Deliverable that is not on the Tender", http.StatusNotFound, "DELIVERABLE_NOT_FOUND", func(t *testing.T, e *authHTTP) *apiResponse {
			return e.api.do(e.id, http.MethodGet, e.authoringSectionsPath(uuid.New()), nil)
		}},
		{"a Deliverable of another Tender of the tenant", http.StatusNotFound, "DELIVERABLE_NOT_FOUND", func(t *testing.T, e *authHTTP) *apiResponse {
			var tender uuid.UUID
			require.NoError(t, admin(t).QueryRow(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at)
				VALUES (gen_random_uuid(), $1, 'Second works', now()) RETURNING id`, e.id.TenantID).Scan(&tender))
			stage := insertStage(t, e.id.TenantID, tender, "generic", false)
			foreign := uuid.New()
			_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, package_id, deliverable_key, title,
				skeleton_key, profile_version, eligibility, native_file, owning_department_id, contributing_department_ids, prepare_node_key,
				review_node_key, approve_node_key, state)
				SELECT $2, tenant_id, $3, $4, package_id, deliverable_key, title, skeleton_key, profile_version, eligibility, native_file,
				       owning_department_id, contributing_department_ids, prepare_node_key, review_node_key, approve_node_key, state
				FROM deliverable WHERE id = $1`, e.deliverable, foreign, tender, stage)
			require.NoError(t, err)
			return e.api.do(e.id, http.MethodGet, e.authoringSectionsPath(foreign), nil)
		}},
		{"a Deliverable of another tenant", http.StatusNotFound, "DELIVERABLE_NOT_FOUND", func(t *testing.T, e *authHTTP) *apiResponse {
			other := newReadsEnv(t)
			return e.api.do(e.id, http.MethodGet, e.authoringSectionsPath(other.deliverable), nil)
		}},
		{"a restricted Tender the caller holds no grant on", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *authHTTP) *apiResponse {
			api := e.authoringRestrictedAPI(t, func() (access.Grant, error) { return access.Grant{}, nil })
			return api.do(e.id, http.MethodGet, e.authoringSectionsPath(e.deliverable), nil)
		}},
		{"a restricted Tender while the ACL peer is unavailable", http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE", func(t *testing.T, e *authHTTP) *apiResponse {
			api := e.authoringRestrictedAPI(t, func() (access.Grant, error) {
				return access.Grant{}, errcode.New(errcode.TenderACLUnavailable, "")
			})
			return api.do(e.id, http.MethodGet, e.authoringSectionsPath(e.deliverable), nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)

			tc.call(t, e).refused(t, tc.status, tc.code)
		})
	}
}

func TestDeliverableListRoute_TenderWithNoDeliverables_AnswersAnEmptyLastPage(t *testing.T) {
	e := newAuthHTTP(t)
	var empty uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at)
		VALUES (gen_random_uuid(), $1, 'No Deliverables yet', now()) RETURNING id`, e.id.TenantID).Scan(&empty))

	resp := e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+empty.String()+"/deliverables", nil).ok(t, http.StatusOK)

	resp.lastPage(t)
	assert.Equal(t, []any{}, resp.JSON(t)["items"], "the page lists no Deliverable as an empty array, not null")
}

func TestDeliverableListRoute_Refusals_AnswerTheStatusAndCode(t *testing.T) {
	cases := []struct {
		name   string
		status int
		code   string
		call   func(t *testing.T, e *authHTTP) *apiResponse
	}{
		{"a Tender of another tenant", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *authHTTP) *apiResponse {
			tenant, tender := uuid.New(), uuid.New()
			require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), tender, tenant))
			return e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+tender.String()+"/deliverables", nil)
		}},
		{"a restricted Tender the caller holds no grant on", http.StatusNotFound, "TENDER_NOT_FOUND", func(t *testing.T, e *authHTTP) *apiResponse {
			api := e.authoringRestrictedAPI(t, func() (access.Grant, error) { return access.Grant{}, nil })
			return api.do(e.id, http.MethodGet, e.path("deliverables"), nil)
		}},
		{"a restricted Tender while the ACL peer is unavailable", http.StatusServiceUnavailable, "TENDER_ACL_UNAVAILABLE", func(t *testing.T, e *authHTTP) *apiResponse {
			api := e.authoringRestrictedAPI(t, func() (access.Grant, error) {
				return access.Grant{}, errcode.New(errcode.TenderACLUnavailable, "")
			})
			return api.do(e.id, http.MethodGet, e.path("deliverables"), nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)

			tc.call(t, e).refused(t, tc.status, tc.code)
		})
	}
}

func TestDeliverableListRoute_DependencyFailure_Answers500(t *testing.T) {
	cases := []struct{ name, call string }{
		{"the Tender load fails", "Tenders.Load"},
		{"the Deliverable list query fails", "Store.Deliverables"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			f := newArmedFaults(t)
			reads := svcauth.NewReads(faultyReadsDeps(f, e.readsEnv.deps))
			api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: reads, Authoring: e.svc}))

			var resp *apiResponse
			var hit string
			for call := 1; call <= 20; call++ {
				f.arm(call)
				resp = api.do(e.id, http.MethodGet, e.path("deliverables"), nil)
				name, fired := f.result()
				f.arm(0)
				require.True(t, fired, "%s is called", tc.call)
				if hit = name; hit == tc.call {
					break
				}
			}

			require.Equal(t, tc.call, hit)
			resp.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
		})
	}
}

func TestSectionListRoute_DependencyFailure_Answers500(t *testing.T) {
	cases := []struct{ name, call string }{
		{"the Tender load fails", "Tenders.Load"},
		{"the Deliverable lookup fails", "Store.Deliverable"},
		{"the Section list query fails", "Store.Sections"},
		{"the content-version query fails", "Store.ContentVersionsByID"},
		{"the open-comment-count query fails", "Store.OpenCommentCounts"},
		{"the open-gap-count query fails", "Store.OpenGapCounts"},
		{"the has-draft query fails", "Store.SectionsWithDraft"},
		{"the latest-key-terms query fails", "Store.LatestKTI"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			f := newArmedFaults(t)
			reads := svcauth.NewReads(faultyReadsDeps(f, e.readsEnv.deps))
			api := newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: reads, Authoring: e.svc}))

			var resp *apiResponse
			var hit string
			for call := 1; call <= 20; call++ {
				f.arm(call)
				resp = api.do(e.id, http.MethodGet, e.authoringSectionsPath(e.deliverable), nil)
				name, fired := f.result()
				f.arm(0)
				require.True(t, fired, "%s is called", tc.call)
				if hit = name; hit == tc.call {
					break
				}
			}

			require.Equal(t, tc.call, hit)
			resp.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
		})
	}
}

func TestDeliverableRoute_NoArtifactAndTheLatestProfileVersionInUse_AnswersNullForEachOptionalKey(t *testing.T) {
	e := newAuthHTTP(t)
	deliverable, _ := authoringFileDeliverable(t, e, false, authoringFileTierless)
	path := e.path("deliverables", deliverable.String())

	body := e.api.do(e.id, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)

	for _, key := range []string{"current_step", "artifact", "newer_profile_version", "live_run_id"} {
		require.Contains(t, body, key)
		assert.Nil(t, body[key], key)
	}
}

func TestDeliverableRoute_RenderedArtifactAfterAVoidedOne_AnswersTheRenderedSummary(t *testing.T) {
	e := newAuthHTTP(t)
	deliverable, _ := authoringFileDeliverable(t, e, false, authoringFileTierless)
	for _, state := range []string{"voided", "rendered"} {
		authoringFileExec(t, `INSERT INTO artifact (id, tenant_id, deliverable_id, rendering_template, state, source_versions, rendered_object_key,
			rendered_hash) VALUES ($1, $2, $3, 'builtin:plain', 'rendered', '[]', $4, $5)`,
			uuid.New(), e.id.TenantID, deliverable, "k-"+state, "hash-"+state)
		if state == "voided" {
			authoringFileExec(t, `UPDATE artifact SET state = 'voided' WHERE deliverable_id = $1`, deliverable)
		}
	}
	var live uuid.UUID
	var renderedAt time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id, created_at FROM artifact WHERE deliverable_id = $1 AND state = 'rendered'`,
		deliverable).Scan(&live, &renderedAt))

	body := e.api.do(e.id, http.MethodGet, e.path("deliverables", deliverable.String()), nil).ok(t, http.StatusOK).JSON(t)

	artifact, ok := body["artifact"].(map[string]any)
	require.True(t, ok, "the Deliverable carries its live artifact: %v", body["artifact"])
	assert.Equal(t, live.String(), artifact["id"])
	assert.Equal(t, "rendered", artifact["state"])
	assert.Equal(t, "hash-rendered", artifact["rendered_hash"])
	assert.Equal(t, renderedAt.UTC().Format(time.RFC3339Nano), artifact["rendered_at"])
}

func TestDeliverableRoute_OnlyAVoidedArtifact_AnswersNullArtifact(t *testing.T) {
	e := newAuthHTTP(t)
	deliverable, _ := authoringFileDeliverable(t, e, false, authoringFileTierless)
	authoringFileExec(t, `INSERT INTO artifact (id, tenant_id, deliverable_id, rendering_template, state, source_versions, rendered_object_key,
		rendered_hash) VALUES ($1, $2, $3, 'builtin:plain', 'rendered', '[]', 'k', 'h')`, uuid.New(), e.id.TenantID, deliverable)
	authoringFileExec(t, `UPDATE artifact SET state = 'voided' WHERE deliverable_id = $1`, deliverable)

	body := e.api.do(e.id, http.MethodGet, e.path("deliverables", deliverable.String()), nil).ok(t, http.StatusOK).JSON(t)

	require.Contains(t, body, "artifact")
	assert.Nil(t, body["artifact"])
}

// authoringAccessAPI is the whole router with the Tender restricted and every grant check answered with grant.
func (e *authHTTP) authoringAccessAPI(t *testing.T, grant access.Grant) *httpAPI {
	t.Helper()
	authoringAbandonExec(t, `UPDATE tender SET restricted = true, shared_department_ids = '{}' WHERE id = $1`, e.tender)
	ctrl := gomock.NewController(t)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(grant, nil).AnyTimes()
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	gate := svclc.NewGate(svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
	reads, deps := e.readsEnv.deps, e.deps
	reads.Tenders, deps.Tenders = gate, gate
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: svcauth.NewReads(reads), Authoring: svcauth.New(deps)}))
}

type authoringRoute struct {
	name, method, path string
	body               any
	// writes marks a route that loads the Tender above view level.
	writes bool
}

// authoringTenderRoutes is every Authoring route under one Tender, addressed to the given children.
func authoringTenderRoutes(tender, deliverable, section uuid.UUID) []authoringRoute {
	base := "/api/v1/tenders/" + tender.String()
	d := base + "/deliverables/" + deliverable.String()
	s := base + "/sections/" + section.String()
	item := base + "/clarifications/" + uuid.NewString()
	rv := map[string]any{"record_version": 1}
	reason := map[string]any{"reason": "Changed.", "record_version": 1}
	return []authoringRoute{
		{"list deliverables", http.MethodGet, base + "/deliverables", nil, false},
		{"read a deliverable", http.MethodGet, d, nil, false},
		{"read a generation", http.MethodGet, base + "/generations/g-" + uuid.NewString(), nil, false},
		{"list participation questions", http.MethodGet, base + "/participation-questions", nil, false},
		{"list gaps", http.MethodGet, base + "/gaps", nil, false},
		{"generate", http.MethodPost, s + "/generations", map[string]any{"user_prompt": "Write."}, true},
		{"start an automation run", http.MethodPost, d + "/automation-runs", map[string]any{"auto_release_outline": true}, true},
		{"release an outline", http.MethodPost, d + "/outline-release", map[string]any{"outline_version": 1}, true},
		{"read the draft", http.MethodGet, s + "/draft", nil, true},
		{"save the draft", http.MethodPut, s + "/draft", map[string]any{"text": "x", "record_version": 0}, true},
		{"discard the draft", http.MethodDelete, s + "/draft?record_version=1", nil, true},
		{"comment", http.MethodPost, s + "/comments", map[string]any{"body": "A comment."}, true},
		{"resolve a comment", http.MethodPatch, s + "/comments/" + uuid.NewString(), map[string]any{"resolved": true, "record_version": 1}, true},
		{"ask for a file upload", http.MethodPost, d + "/file-upload-urls",
			map[string]any{"file_name": "a.pdf", "media_type": "application/pdf", "size_bytes": 1, "sha256": hexSum([]byte("x"))}, true},
		{"reopen", http.MethodPost, d + "/reopen", reason, true},
		{"force back", http.MethodPost, d + "/force-back", reason, true},
		{"submit for review", http.MethodPost, d + "/review-submission", rv, true},
		{"respond to a clarification", http.MethodPost, item + "/response", map[string]any{"response": "R", "record_version": 1}, true},
		{"accept a clarification", http.MethodPost, item + "/acceptance", rv, true},
		{"raise a clarification", http.MethodPost, base + "/clarifications",
			map[string]any{"kind": "company_question", "question": "Q?", "raised_by_department_id": engDept}, true},
		{"promote to the library", http.MethodPost, s + "/versions/" + uuid.NewString() + "/library-promotion",
			map[string]any{"title": "Safety", "owning_department_id": engDept, "valid_until": "2027-01-31"}, false},
	}
}

func TestAuthoringRoutesRefuseACallerWithoutTheTender(t *testing.T) {
	e := newAuthHTTP(t)
	section := e.section(t, "scope")
	routes := authoringTenderRoutes(e.tender, e.deliverable, section)
	writes := tenderWrites(t, e.tender)
	before := writes()
	refused := func(t *testing.T, api *httpAPI, id identity.Identity, list []authoringRoute, status int, code string) {
		t.Helper()
		for _, r := range list {
			t.Run(r.name, func(t *testing.T) { api.keyed(id, r.method, r.path, r.body).refused(t, status, code) })
		}
	}
	var writing []authoringRoute
	for _, r := range routes {
		if r.writes {
			writing = append(writing, r)
		}
	}

	t.Run("a caller of another tenant", func(t *testing.T) {
		other := e.id
		other.TenantID = uuid.New()
		refused(t, e.api, other, routes, http.StatusNotFound, "TENDER_NOT_FOUND")
	})
	t.Run("a Tender that does not exist", func(t *testing.T) {
		refused(t, e.api, e.id, authoringTenderRoutes(uuid.New(), e.deliverable, section), http.StatusNotFound, "TENDER_NOT_FOUND")
	})
	t.Run("a caller whose only link is a shared department", func(t *testing.T) {
		dept := uuid.New()
		authoringAbandonExec(t, `UPDATE tender SET shared_department_ids = ARRAY[$2::uuid] WHERE id = $1`, e.tender, dept)
		shared := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{dept: identity.LevelApprover}}
		// Reopening and forcing back refuse a caller who is no Tender Admin before the Tender is read.
		standing := slices.DeleteFunc(slices.Clone(writing), func(r authoringRoute) bool { return r.name == "reopen" || r.name == "force back" })
		refused(t, e.api, shared, standing, http.StatusNotFound, "TENDER_NOT_FOUND")
	})
	t.Run("a restricted Tender with no grant", func(t *testing.T) {
		refused(t, e.authoringAccessAPI(t, access.Grant{}), e.id, routes, http.StatusNotFound, "TENDER_NOT_FOUND")
	})
	t.Run("a restricted Tender with a view grant only", func(t *testing.T) {
		refused(t, e.authoringAccessAPI(t, access.Grant{Level: access.LevelView}), e.id, writing, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT")
	})

	assert.Equal(t, before, writes(), "no refused request leaves an entry or an event")
	assert.Zero(t, e.gen.starts+e.gen.approvals)
}

// A child id that belongs to another Tender or tenant answers as a child that does not exist.
func TestAuthoringRoutesAnswerAChildOfAnotherTenderAsNotFound(t *testing.T) {
	e := newAuthHTTP(t)
	scope := e.section(t, "scope")
	e.submitOver(t, scope, "Scope.")
	version := e.api.do(e.id, http.MethodGet, e.path("sections", scope.String(), "versions"), nil).ok(t, http.StatusOK).Items(t)[0]["id"].(string)
	gid := "g-" + uuid.NewString()
	e.gen.frames = "event: verdict\ndata: {\"generation_id\":\"" + gid + "\",\"artefact_id\":\"a-1\",\"version_no\":1}\n\n"
	e.api.keyed(e.preparator, http.MethodPost, e.path("sections", scope.String(), "generations"), map[string]any{"user_prompt": "Write."}).ok(t, http.StatusOK)
	run, _, err := e.start(e.preparator, "child")
	require.NoError(t, err)
	item := e.api.keyed(e.preparator, http.MethodPost, e.path("clarifications"), map[string]any{
		"kind": "company_question", "question": "Q?", "raised_by_department_id": engDept,
	}).ok(t, http.StatusCreated).JSON(t)["id"].(string)
	var second uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at)
		VALUES (gen_random_uuid(), $1, 'Second works', now()) RETURNING id`, e.id.TenantID).Scan(&second))
	foreign := newReadsEnv(t)
	foreignScope := foreign.section(t, "scope")
	under := "/api/v1/tenders/" + second.String()

	cases := []struct {
		name, method, path string
		body               any
		code               string
	}{
		{"a generation of a run of another Tender", http.MethodGet, under + "/generations/" + *run.GenerationID, nil, "GENERATION_NOT_FOUND"},
		{"a cited generation of another Tender", http.MethodGet, under + "/generations/" + gid, nil, "GENERATION_NOT_FOUND"},
		{"a Deliverable of another tenant", http.MethodGet, e.path("deliverables", foreign.deliverable.String()), nil, "DELIVERABLE_NOT_FOUND"},
		{"a run on a Deliverable of another Tender", http.MethodPost, under + "/deliverables/" + e.deliverable.String() + "/automation-runs",
			map[string]any{"auto_release_outline": true}, "DELIVERABLE_NOT_FOUND"},
		{"a run on an unknown Deliverable", http.MethodPost, e.path("deliverables", uuid.NewString(), "automation-runs"),
			map[string]any{"auto_release_outline": true}, "DELIVERABLE_NOT_FOUND"},
		{"a file upload for an unknown Deliverable", http.MethodPost, e.path("deliverables", uuid.NewString(), "file-upload-urls"),
			map[string]any{"file_name": "a.pdf", "media_type": "application/pdf", "size_bytes": 1, "sha256": hexSum([]byte("x"))}, "DELIVERABLE_NOT_FOUND"},
		{"a force-back of a Deliverable of another Tender", http.MethodPost, under + "/deliverables/" + e.deliverable.String() + "/force-back",
			map[string]any{"reason": "Changed.", "record_version": 1}, "DELIVERABLE_NOT_FOUND"},
		{"a force-back of an unknown Deliverable", http.MethodPost, e.path("deliverables", uuid.NewString(), "force-back"),
			map[string]any{"reason": "Changed.", "record_version": 1}, "DELIVERABLE_NOT_FOUND"},
		{"a comment on a Section of another tenant", http.MethodPost, e.path("sections", foreignScope.String(), "comments"),
			map[string]any{"body": "A comment."}, "SECTION_NOT_FOUND"},
		{"a draft read of a Section of another tenant", http.MethodGet, e.path("sections", foreignScope.String(), "draft"), nil, "SECTION_NOT_FOUND"},
		{"a draft save of a Section of another tenant", http.MethodPut, e.path("sections", foreignScope.String(), "draft"),
			map[string]any{"text": "x", "record_version": 0}, "SECTION_NOT_FOUND"},
		{"a version of another Section", http.MethodGet, e.path("sections", e.section(t, "method").String(), "versions", version), nil,
			"CONTENT_VERSION_NOT_FOUND"},
		{"an acceptance of an item of another Tender", http.MethodPost, under + "/clarifications/" + item + "/acceptance",
			map[string]any{"record_version": 1}, "CLARIFICATION_NOT_FOUND"},
		{"an acceptance of an absent item", http.MethodPost, e.path("clarifications", uuid.NewString(), "acceptance"),
			map[string]any{"record_version": 1}, "CLARIFICATION_NOT_FOUND"},
	}
	writes := tenderWrites(t, e.tender)
	before := writes()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e.api.keyed(e.id, tc.method, tc.path, tc.body).refused(t, http.StatusNotFound, tc.code)
		})
	}
	assert.Equal(t, before, writes())
}

func TestDraftingPreferenceRoutes_ACallerWithNoRole_SeesAndSetsOnlyTheCallersOwn(t *testing.T) {
	e := newAuthHTTP(t)
	other := newAuthHTTP(t)
	other.api.do(other.id, http.MethodPut, "/api/v1/drafting-preferences/offer_db", map[string]any{"automation": true}).ok(t, http.StatusOK)
	nobody := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New()}
	mine := func(t *testing.T, id identity.Identity) []map[string]any {
		t.Helper()
		return e.api.do(id, http.MethodGet, "/api/v1/drafting-preferences", nil).ok(t, http.StatusOK).Items(t)
	}

	assert.Empty(t, mine(t, nobody))
	e.api.do(nobody, http.MethodPut, "/api/v1/drafting-preferences/no-such-skeleton", map[string]any{"automation": true}).ok(t, http.StatusOK)

	require.Len(t, mine(t, nobody), 1)
	assert.Equal(t, "no-such-skeleton", mine(t, nobody)[0]["capability"])
	assert.Empty(t, mine(t, identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New()}), "a preference of another user is not listed")
	sameUser := other.id
	sameUser.TenantID = e.id.TenantID
	assert.Empty(t, mine(t, sameUser), "a preference of another tenant is not listed")
	e.api.do(sameUser, http.MethodDelete, "/api/v1/drafting-preferences/offer_db", nil).refused(t, http.StatusNotFound, "PREFERENCE_NOT_FOUND")
}

// A completed key answers only a caller who still has the Tender (§10.3 rule 8).
func TestAuthoringRoutesReplayOnlyForACallerWhoStillHasTheTender(t *testing.T) {
	type call struct {
		id     identity.Identity
		path   string
		body   map[string]any
		status int
	}
	upload := func(t *testing.T, e *authHTTP) call {
		scope := e.section(t, "scope")
		draft := e.api.do(e.preparator, http.MethodPut, e.path("sections", scope.String(), "draft"), map[string]any{"text": "Scope.", "record_version": 0}).
			ok(t, http.StatusOK).JSON(t)
		return call{e.preparator, e.path("sections", scope.String(), "versions"), map[string]any{
			"source": "draft", "section_record_version": e.sectionRV(t, scope), "draft_record_version": draft["record_version"],
		}, http.StatusCreated}
	}
	// prepared leaves the Deliverable in review with the review step held by the reviewer.
	prepared := func(t *testing.T, e *authHTTP) (uuid.UUID, string) {
		scope, version := e.prepared(t)
		return scope, version.String()
	}
	cases := []struct {
		name  string
		first func(t *testing.T, e *authHTTP) call
	}{
		{"submit a version", upload},
		{"submit for review", func(t *testing.T, e *authHTTP) call {
			for i, entry := range []string{"scope", "method"} {
				_, _, err := e.submitDraft(t, e.section(t, entry), "Text.", "s"+strconv.Itoa(i))
				require.NoError(t, err)
			}
			e.engine.afterComplete = []portlc.Step{e.step("Eng/Review", e.reviewer.UserID)}
			return call{e.preparator, e.path("deliverables", e.deliverable.String(), "review-submission"),
				map[string]any{"record_version": e.deliverableRV(t)}, http.StatusOK}
		}},
		{"record a review outcome", func(t *testing.T, e *authHTTP) call {
			scope, version := prepared(t, e)
			return call{e.reviewer, e.path("sections", scope.String(), "reviews"), map[string]any{
				"tier": 2, "outcome": "approve", "content_version_id": version, "section_record_version": e.sectionRV(t, scope),
			}, http.StatusOK}
		}},
		{"force back", func(t *testing.T, e *authHTTP) call {
			prepared(t, e)
			e.engine.afterForce = []portlc.Step{e.step("Eng/Prep", e.preparator.UserID)}
			return call{e.id, e.path("deliverables", e.deliverable.String(), "force-back"),
				map[string]any{"reason": "The scope changed.", "record_version": e.deliverableRV(t)}, http.StatusOK}
		}},
		{"cancel a run", func(t *testing.T, e *authHTTP) call {
			run, _, err := e.start(e.preparator, "cancel")
			require.NoError(t, err)
			return call{e.preparator, e.path("automation-runs", run.ID.String(), "cancel"),
				map[string]any{"record_version": run.RecordVersion}, http.StatusOK}
		}},
		{"issue a clarification", func(t *testing.T, e *authHTTP) call {
			item := authoringAcceptRaise(t, e, false, nil)
			sub := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
			return call{e.id, e.path("clarifications", item["id"].(string), "issue"),
				map[string]any{"submission_id": sub, "record_version": item["record_version"]}, http.StatusOK}
		}},
		{"accept a clarification", func(t *testing.T, e *authHTTP) call {
			item := authoringAcceptMove(t, e, authoringAcceptRaise(t, e, false, nil), "", "responded")
			return call{e.id, e.path("clarifications", item["id"].(string), "acceptance"),
				map[string]any{"record_version": item["record_version"]}, http.StatusOK}
		}},
		{"follow a clarification up", func(t *testing.T, e *authHTTP) call {
			item := authoringAcceptMove(t, e, authoringAcceptRaise(t, e, false, nil), "", "responded")
			return call{e.id, e.path("clarifications", item["id"].(string), "follow-up"), map[string]any{
				"question": "And the dates?", "raised_by_department_id": engDept, "record_version": item["record_version"],
			}, http.StatusCreated}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			c := tc.first(t, e)
			key := uuid.NewString()
			e.api.do(c.id, http.MethodPost, c.path, c.body, "Idempotency-Key", key).ok(t, c.status)
			e.api.do(c.id, http.MethodPost, c.path, c.body, "Idempotency-Key", key).ok(t, c.status)
			writes, cancels := tenderWrites(t, e.tender), e.gen.cancels
			before := writes()

			e.authoringAccessAPI(t, access.Grant{}).do(c.id, http.MethodPost, c.path, c.body, "Idempotency-Key", key).
				refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

			assert.Equal(t, before, writes())
			assert.Equal(t, cancels, e.gen.cancels)
		})
	}
}
