//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	documentshttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const documentsHTTPProfile = `{"version":"7","taxonomy":{"document_roles":["drawings","specification","bill_of_quantities"]},
	"fact_keys":{"submission_deadline":"closing_date"},"extraction_schemas":{"tender_kti":{"fields":[]}},
	"classification_rules":{"regimes":[{"key":"public","expected_roles":["drawings","specification"]},{"key":"private","expected_roles":[]}],
	"structures":[{"key":"design_build"}]}}`

// docsHTTP is the Documents module's real services behind the real router.
type docsHTTP struct {
	*addendaEnv
	api *httpAPI
	ing *fakeIngestion
}

func newDocsHTTP(t *testing.T) *docsHTTP {
	t.Helper()
	e := newAddendaEnv(t)
	prof, err := profile.Parse([]byte(documentsHTTPProfile))
	require.NoError(t, err)
	pool := tenantPool(t, postgres.RoleApp)
	tx, lc, store := postgres.NewTransactor(pool), pglc.NewStore(pool), pgdoc.NewStore(pool)
	ing := &fakeIngestion{}
	writes := write.NewRunner(tx, pgidem.NewStore())
	roles := svcdoc.NewRoles(tx, svclc.NewGate(e.tenders), store, fixedProfile{prof}, ing, pgevidence.NewLog(), postgres.NewOutbox(), writes, 30*time.Second)
	keys := svcdoc.NewKeys(tx, svclc.NewGate(e.tenders), svclc.NewDates(lc, postgres.NewOutbox()), store, fixedProfile{prof}, openCrypto{}, pgevidence.NewLog())
	extractions := svcdoc.NewExtractions(svcdoc.ExtractionConfig{
		Batch: 10, Lease: time.Minute, Window: 5 * time.Minute,
		Policy: lifecycle.RetryPolicy{Base: 30 * time.Second, Cap: 15 * time.Minute, MaxTries: 2},
	}, svcdoc.ExtractionDeps{
		Tx: tx, Tenders: svclc.NewGate(e.tenders), Requests: lc, Entitlements: &fixedEntitlements{state: "active"}, Profiles: fixedProfile{prof}, Keys: store,
		Extractor: &fakeExtractor{}, Failures: svclc.NewRecorder(lc, pgevidence.NewLog(), "kti_extraction"), Writes: writes, Log: nopLog{},
	})
	api := newHTTPAPI(t, documentshttp.Routes(documentshttp.Services{
		Documents: e.docs, Versions: e.vers, Roles: roles, Keys: keys, Extractions: extractions, Addenda: e.addenda,
	}))
	return &docsHTTP{addendaEnv: e, api: api, ing: ing}
}

func (e *docsHTTP) path(parts ...string) string {
	p := "/api/v1/tenders/" + e.tender.String()
	for _, s := range parts {
		p += "/" + s
	}
	return p
}

func (e *docsHTTP) fileBody(name string, content []byte) map[string]any {
	u := upload(name, content)
	return map[string]any{"client_file_id": u.ClientFileID, "name": u.Name, "size_bytes": u.SizeBytes, "media_type": u.MediaType, "sha256": u.SHA256}
}

// recordOver uploads and records one file through the routes and returns the recorded version.
func (e *docsHTTP) recordOver(t *testing.T, name string, content []byte, extra map[string]any) map[string]any {
	t.Helper()
	slot := e.api.do(e.id, http.MethodPost, e.path("documents", "upload-urls"), map[string]any{"files": []any{e.fileBody(name, content)}}).
		ok(t, http.StatusOK).JSON(t)["slots"].([]any)[0].(map[string]any)
	uploadID := uuid.MustParse(slot["upload_id"].(string))
	e.objects.put(documents.StagingKey(e.id.TenantID, uploadID), content)
	doc := e.fileBody(name, content)
	delete(doc, "client_file_id")
	doc["upload_id"] = uploadID
	for k, v := range extra {
		doc[k] = v
	}
	got := e.api.keyed(e.id, http.MethodPost, e.path("documents"), map[string]any{"documents": []any{doc}}).ok(t, http.StatusCreated)
	versions := got.JSON(t)["versions"].([]any)
	require.Len(t, versions, 1)
	v := versions[0].(map[string]any)
	e.objects.put(documents.StagingKey(e.id.TenantID, uuid.MustParse(v["version_id"].(string))), content)
	scanClean(t, e.id.TenantID)
	return v
}

// encryptRecorded encrypts a version recordOver returned, so that the download route serves it.
func (e *docsHTTP) encryptRecorded(t *testing.T, v map[string]any, content []byte) {
	t.Helper()
	e.encrypt(t, e.tender, documents.Version{ID: uuid.MustParse(v["version_id"].(string))}, content)
}

func TestDocumentRoutesUploadRecordAndList(t *testing.T) {
	e := newDocsHTTP(t)
	boq, drawing := []byte("bill of quantities"), []byte("drawing sheet")

	slots := e.api.do(e.id, http.MethodPost, e.path("documents", "upload-urls"),
		map[string]any{"files": []any{e.fileBody("boq.pdf", boq), e.fileBody("site.pdf", drawing)}}).ok(t, http.StatusOK).JSON(t)["slots"].([]any)
	require.Len(t, slots, 2)
	first := slots[0].(map[string]any)
	assert.Equal(t, "boq.pdf", first["client_file_id"])
	assert.Contains(t, first["put_url"], "https://objects.test/")
	assert.NotEmpty(t, first["required_headers"])
	assert.Nil(t, first["duplicate_of_version_id"])
	expires, err := time.Parse(time.RFC3339, first["expires_at"].(string))
	require.NoError(t, err)
	assert.True(t, expires.After(time.Time{}))

	archive := e.api.do(e.id, http.MethodPost, e.path("documents", "archive-upload-urls"), e.fileBody("bundle.zip", []byte("zip bytes"))).ok(t, http.StatusOK)
	assert.Len(t, archive.JSON(t)["slots"], 1, "an archive upload names its own slot")
	tooBig := e.fileBody("huge.zip", []byte("x"))
	tooBig["size_bytes"] = int64(1 << 40)
	e.api.do(e.id, http.MethodPost, e.path("documents", "archive-upload-urls"), tooBig).refused(t, http.StatusRequestEntityTooLarge, "ARCHIVE_TOO_LARGE")
	e.api.do(e.id, http.MethodPost, e.path("documents", "upload-urls"), map[string]any{"files": []any{tooBig}}).
		refused(t, http.StatusRequestEntityTooLarge, "UPLOAD_TOO_LARGE")

	// The recording is a command: it needs a key, and the same key answers the same versions.
	for _, s := range slots {
		uploadID := uuid.MustParse(s.(map[string]any)["upload_id"].(string))
		content := boq
		if s.(map[string]any)["client_file_id"] == "site.pdf" {
			content = drawing
		}
		e.objects.put(documents.StagingKey(e.id.TenantID, uploadID), content)
	}
	boqDoc, siteDoc := e.fileBody("boq.pdf", boq), e.fileBody("site.pdf", drawing)
	delete(boqDoc, "client_file_id")
	delete(siteDoc, "client_file_id")
	boqDoc["upload_id"] = slots[0].(map[string]any)["upload_id"]
	siteDoc["upload_id"] = slots[1].(map[string]any)["upload_id"]
	siteDoc["document_role"] = "drawings"
	body := map[string]any{"documents": []any{boqDoc, siteDoc}}
	e.api.do(e.id, http.MethodPost, e.path("documents"), body).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	key := uuid.NewString()
	created := e.api.do(e.id, http.MethodPost, e.path("documents"), body, "Idempotency-Key", key).ok(t, http.StatusCreated)
	versions := created.JSON(t)["versions"].([]any)
	require.Len(t, versions, 2)
	site := versions[1].(map[string]any)
	assert.Equal(t, "drawings", site["document_role"])
	assert.Equal(t, "person", site["role_source"])
	assert.Equal(t, "site.pdf", site["name"])
	assert.EqualValues(t, 1, site["version_no"])
	assert.Equal(t, "received", site["ingest_state"])
	assert.NotContains(t, created.JSON(t), "archive_expansion")
	replay := e.api.do(e.id, http.MethodPost, e.path("documents"), body, "Idempotency-Key", key).ok(t, http.StatusCreated)
	assert.Equal(t, site["version_id"], replay.JSON(t)["versions"].([]any)[1].(map[string]any)["version_id"], "a replay answers the stored versions")

	// An archive recording tells the caller its expansion is pending.
	zip := []byte("zip bytes")
	slot := e.api.do(e.id, http.MethodPost, e.path("documents", "archive-upload-urls"), e.fileBody("bundle.zip", zip)).ok(t, http.StatusOK).
		JSON(t)["slots"].([]any)[0].(map[string]any)
	zipID := uuid.MustParse(slot["upload_id"].(string))
	e.objects.put(documents.StagingKey(e.id.TenantID, zipID), zip)
	zipDoc := e.fileBody("bundle.zip", zip)
	delete(zipDoc, "client_file_id")
	zipDoc["upload_id"], zipDoc["kind"] = zipID, "archive"
	archived := e.api.keyed(e.id, http.MethodPost, e.path("documents"), map[string]any{"documents": []any{zipDoc}}).ok(t, http.StatusCreated)
	assert.Equal(t, "pending", archived.JSON(t)["archive_expansion"])

	// The list is the current view, newest first by received time, paged by a cursor that carries the keyset.
	all := e.api.do(e.id, http.MethodGet, e.path("documents"), nil).ok(t, http.StatusOK)
	assert.Len(t, all.Items(t), 3)
	assert.Empty(t, all.Next(t))
	page := e.api.do(e.id, http.MethodGet, e.path("documents")+"?limit=2", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 2)
	require.NotEmpty(t, page.Next(t), "a full page names the next one")
	rest := e.api.do(e.id, http.MethodGet, e.path("documents")+"?limit=2&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, rest.Items(t), 1)
	assert.Empty(t, rest.Next(t))
	seen := map[any]bool{}
	for _, it := range append(page.Items(t), rest.Items(t)...) {
		seen[it["version_id"]] = true
	}
	assert.Len(t, seen, 3, "the pages hold each version once")

	named := e.api.do(e.id, http.MethodGet, e.path("documents")+"?name=SITE", nil).ok(t, http.StatusOK)
	require.Len(t, named.Items(t), 1, "the name filter ignores case")
	assert.Equal(t, "site.pdf", named.Items(t)[0]["name"])
	byRole := e.api.do(e.id, http.MethodGet, e.path("documents")+"?document_role=drawings", nil).ok(t, http.StatusOK)
	require.Len(t, byRole.Items(t), 1)
	byState := e.api.do(e.id, http.MethodGet, e.path("documents")+"?ingest_state=indexed", nil).ok(t, http.StatusOK)
	assert.Empty(t, byState.Items(t))
	assert.Empty(t, e.api.do(e.id, http.MethodGet, e.path("documents")+"?addendum_pending=true", nil).ok(t, http.StatusOK).Items(t))
	assert.Empty(t, e.api.do(e.id, http.MethodGet, e.path("documents")+"?view=quarantined", nil).ok(t, http.StatusOK).Items(t))

	for query, field := range map[string]string{"view=archive": "view", "ingest_state=lost": "ingest_state", "name=a": "name", "limit=0": "limit",
		"addendum_pending=null": "addendum_pending"} {
		refused := e.api.do(e.id, http.MethodGet, e.path("documents")+"?"+query, nil)
		refused.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
		assert.Contains(t, string(refused.Body), field)
	}
	e.api.do(e.id, http.MethodGet, e.path("documents")+"?cursor=@@", nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")
	e.api.do(e.id, http.MethodGet, "/api/v1/tenders/not-a-uuid/documents", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

func TestDocumentRoutesNamePagesFollowTheDatabaseLowerCase(t *testing.T) {
	e := newDocsHTTP(t)
	// U+10570 has a lower-case form for Go that the database's lower() does not give it.
	first, second := "\U00010570a.pdf", "\U00010570b.pdf"
	var dbLower string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT lower($1::text)`, first).Scan(&dbLower))
	require.NotEqual(t, strings.ToLower(first), dbLower, "the names must sort differently under the two lower-case functions")
	a := e.recordOver(t, first, []byte("first"), nil)
	b := e.recordOver(t, second, []byte("second"), nil)

	page := e.api.do(e.id, http.MethodGet, e.path("documents")+"?name=.pdf&limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	assert.Equal(t, a["version_id"], page.Items(t)[0]["version_id"])
	next := e.api.do(e.id, http.MethodGet, e.path("documents")+"?name=.pdf&limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, next.Items(t), 1, "the page after the cursor holds the next name, whatever the characters")
	assert.Equal(t, b["version_id"], next.Items(t)[0]["version_id"])
}

func TestDocumentRoutesListDeletedAndNamePages(t *testing.T) {
	e := newDocsHTTP(t)
	a := e.recordOver(t, "Alpha.pdf", []byte("alpha"), nil)
	b := e.recordOver(t, "Alpine.pdf", []byte("alpine"), nil)

	// A name page keys its cursor by the stored name, which the query lower-cases, then the id.
	page := e.api.do(e.id, http.MethodGet, e.path("documents")+"?name=alp&limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	require.NotEmpty(t, page.Next(t))
	raw, err := base64.RawURLEncoding.DecodeString(page.Next(t))
	require.NoError(t, err)
	var cursor map[string]any
	require.NoError(t, json.Unmarshal(raw, &cursor))
	assert.Equal(t, page.Items(t)[0]["name"], cursor["n"])
	assert.Equal(t, page.Items(t)[0]["version_id"], cursor["i"])
	next := e.api.do(e.id, http.MethodGet, e.path("documents")+"?name=alp&limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, next.Items(t), 1)
	assert.NotEqual(t, page.Items(t)[0]["version_id"], next.Items(t)[0]["version_id"])
	assert.ElementsMatch(t, []any{a["version_id"], b["version_id"]}, []any{page.Items(t)[0]["version_id"], next.Items(t)[0]["version_id"]})

	deleted := e.api.keyed(e.id, http.MethodDelete, e.path("documents", a["document_id"].(string), "versions", a["version_id"].(string)),
		map[string]any{"reason": "filed in error"}).ok(t, http.StatusOK).JSON(t)
	assert.NotNil(t, deleted["deleted_at"])
	assert.Equal(t, "person", deleted["deleted_reason"])
	assert.NotNil(t, deleted["purge_due_at"])

	view := e.api.do(e.id, http.MethodGet, e.path("documents")+"?view=deleted", nil).ok(t, http.StatusOK)
	require.Len(t, view.Items(t), 1, "the deleted view lists the removed version")
	assert.Equal(t, a["version_id"], view.Items(t)[0]["version_id"])
	assert.Len(t, e.api.do(e.id, http.MethodGet, e.path("documents"), nil).ok(t, http.StatusOK).Items(t), 1, "the current view no longer holds it")
}

// documentsListIDs are the version ids of a list answer, in the order answered.
func documentsListIDs(t *testing.T, r *apiResponse) []any {
	t.Helper()
	var ids []any
	for _, it := range r.Items(t) {
		ids = append(ids, it["version_id"])
	}
	return ids
}

func TestDocumentRoutesList_IngestStateFilter_AnswersLatestLiveVersionsInThatState(t *testing.T) {
	e := newDocsHTTP(t)
	first := e.recordOver(t, "first-issue.pdf", []byte("first issue"), nil)
	latest := e.recordOver(t, "second-issue.pdf", []byte("second issue"), map[string]any{"replaces_document_id": first["document_id"]})
	indexed := e.recordOver(t, "indexed.pdf", []byte("indexed"), nil)
	removed := e.recordOver(t, "removed.pdf", []byte("removed"), nil)
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'indexed' WHERE id = ANY($1::uuid[])`,
		[]string{first["version_id"].(string), indexed["version_id"].(string), removed["version_id"].(string)})
	require.NoError(t, err)
	e.api.keyed(e.id, http.MethodDelete, e.path("documents", removed["document_id"].(string), "versions", removed["version_id"].(string)),
		map[string]any{"reason": "filed in error"}).ok(t, http.StatusOK)

	got := e.api.do(e.id, http.MethodGet, e.path("documents")+"?ingest_state=indexed", nil).ok(t, http.StatusOK)
	assert.Equal(t, []any{indexed["version_id"]}, documentsListIDs(t, got),
		"an older indexed version, a deleted one and a latest version in another state are all left out")
	received := e.api.do(e.id, http.MethodGet, e.path("documents")+"?ingest_state=received", nil).ok(t, http.StatusOK)
	assert.Equal(t, []any{latest["version_id"]}, documentsListIDs(t, received))
}

func TestDocumentRoutesList_SeveralFilters_CombineWithAnd(t *testing.T) {
	e := newDocsHTTP(t)
	match := e.recordOver(t, "match.pdf", []byte("match"), map[string]any{"document_role": "drawings"})
	decided := e.recordOver(t, "decided.pdf", []byte("decided"), map[string]any{"document_role": "drawings"})
	otherRole := e.recordOver(t, "other-role.pdf", []byte("other role"), map[string]any{"document_role": "bill_of_quantities"})
	notIndexed := e.recordOver(t, "not-indexed.pdf", []byte("not indexed"), map[string]any{"document_role": "drawings"})
	ids := func(vs ...map[string]any) []string {
		var out []string
		for _, v := range vs {
			out = append(out, v["version_id"].(string))
		}
		return out
	}
	conn := admin(t)
	_, err := conn.Exec(context.Background(), `UPDATE document_version SET ingest_state = 'indexed' WHERE id = ANY($1::uuid[])`, ids(match, decided, otherRole))
	require.NoError(t, err)
	_, err = conn.Exec(context.Background(), `UPDATE document_version SET addendum_reasons = ARRAY['deadline_moved'] WHERE id = ANY($1::uuid[])`,
		ids(match, otherRole, notIndexed))
	require.NoError(t, err)

	all := e.api.do(e.id, http.MethodGet, e.path("documents")+"?ingest_state=indexed&document_role=drawings&addendum_pending=true", nil).ok(t, http.StatusOK)
	assert.Equal(t, []any{match["version_id"]}, documentsListIDs(t, all), "only the version that meets all three filters is listed")
	for query, want := range map[string]int{
		"ingest_state=indexed":                         3,
		"ingest_state=indexed&document_role=drawings":  2,
		"document_role=drawings&addendum_pending=true": 2,
		"ingest_state=indexed&addendum_pending=true":   2,
	} {
		assert.Len(t, e.api.do(e.id, http.MethodGet, e.path("documents")+"?"+query, nil).ok(t, http.StatusOK).Items(t), want, query)
	}
}

func TestDocumentRoutesList_NameWithLikeCharacters_MatchesThemLiterally(t *testing.T) {
	e := newDocsHTTP(t)
	percent := e.recordOver(t, "q%1.pdf", []byte("percent"), nil)
	underscore := e.recordOver(t, "q_1.pdf", []byte("underscore"), nil)
	backslash := e.recordOver(t, `q\1.pdf`, []byte("backslash"), nil)
	e.recordOver(t, "qx1.pdf", []byte("plain"), nil)
	cases := []struct {
		name, query string
		want        map[string]any
	}{
		{name: "percent", query: "q%25", want: percent},
		{name: "underscore", query: "q_", want: underscore},
		{name: "backslash", query: "q%5C", want: backslash},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := e.api.do(e.id, http.MethodGet, e.path("documents")+"?name="+tc.query, nil).ok(t, http.StatusOK)
			assert.Equal(t, []any{tc.want["version_id"]}, documentsListIDs(t, got))
		})
	}
}

func TestDocumentRoutesList_NameOfTwoAndOfOneHundredCharacters_Answers200(t *testing.T) {
	e := newDocsHTTP(t)
	long := strings.Repeat("é", 100)
	recorded := e.recordOver(t, long, []byte("multibyte name"), nil)
	cases := []struct {
		name, query string
	}{
		{name: "two multibyte characters", query: "éé"},
		{name: "one hundred multibyte characters", query: long},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := e.api.do(e.id, http.MethodGet, e.path("documents")+"?name="+url.QueryEscape(tc.query), nil).ok(t, http.StatusOK)
			assert.Equal(t, []any{recorded["version_id"]}, documentsListIDs(t, got))
		})
	}
}

func TestDocumentRoutesList_NameMatchesOverLimit_CursorKeysOnNameAndContinuesInLowerCaseOrder(t *testing.T) {
	e := newDocsHTTP(t)
	var recorded []map[string]any
	for _, name := range []string{"b-plan.pdf", "C-plan.pdf", "a-plan.pdf"} {
		recorded = append(recorded, e.recordOver(t, name, []byte(name), nil))
	}
	byName := map[string]map[string]any{"b-plan.pdf": recorded[0], "C-plan.pdf": recorded[1], "a-plan.pdf": recorded[2]}

	var order []any
	cursor := ""
	for page := 0; page < 3; page++ {
		path := e.path("documents") + "?name=plan&limit=1"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		got := e.api.do(e.id, http.MethodGet, path, nil).ok(t, http.StatusOK)
		require.Len(t, got.Items(t), 1)
		order = append(order, got.Items(t)[0]["name"])
		cursor = got.Next(t)
		if page == 2 {
			assert.Empty(t, cursor, "the last match closes the pages")
			break
		}
		require.NotEmpty(t, cursor)
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		require.NoError(t, err)
		var keyed map[string]any
		require.NoError(t, json.Unmarshal(raw, &keyed))
		assert.Equal(t, map[string]any{"n": got.Items(t)[0]["name"], "i": got.Items(t)[0]["version_id"]}, keyed)
		assert.Equal(t, byName[got.Items(t)[0]["name"].(string)]["version_id"], keyed["i"])
	}
	assert.Equal(t, []any{"a-plan.pdf", "b-plan.pdf", "C-plan.pdf"}, order, "pages follow lower(name), not byte order")
}

// documentsListFailingStore fails the list read.
type documentsListFailingStore struct {
	portdoc.Store
	err error
}

func (s documentsListFailingStore) List(context.Context, uuid.UUID, uuid.UUID, portdoc.ListFilter) ([]documents.Version, error) {
	return nil, s.err
}

func TestDocumentRoutesList_DatabaseReadFails_Answers500(t *testing.T) {
	e := newDocsHTTP(t)
	store := documentsListFailingStore{Store: pgdoc.NewStore(tenantPool(t, postgres.RoleApp)), err: errors.New("connection reset by peer")}
	api := documentsContentAPI(t, svclc.NewGate(e.tenders), store, e.objects, e.dataKey)

	got := api.do(e.id, http.MethodGet, e.path("documents"), nil)
	got.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	assert.NotContains(t, string(got.Body), "connection reset", "an unclassified failure does not leak its cause")
}

func TestDocumentRoutesVersionsAndContent(t *testing.T) {
	e := newDocsHTTP(t)
	first := e.recordOver(t, "plan.pdf", []byte("plan, first issue"), map[string]any{"document_role": "drawings"})
	doc := first["document_id"].(string)
	second := e.recordOver(t, "plan-b.pdf", []byte("plan, second issue"), map[string]any{"replaces_document_id": doc})
	assert.EqualValues(t, 2, second["version_no"])
	assert.Equal(t, doc, second["document_id"])

	page := e.api.do(e.id, http.MethodGet, e.path("documents", doc, "versions")+"?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	require.NotEmpty(t, page.Next(t))
	more := e.api.do(e.id, http.MethodGet, e.path("documents", doc, "versions")+"?limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, more.Items(t), 1)
	assert.NotEqual(t, page.Items(t)[0]["version_id"], more.Items(t)[0]["version_id"])
	e.api.do(e.id, http.MethodGet, e.path("documents", doc, "versions")+"?cursor=@@", nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")
	e.api.do(e.id, http.MethodGet, e.path("documents", "nope", "versions"), nil).refused(t, http.StatusNotFound, "DOCUMENT_NOT_FOUND")

	e.encryptRecorded(t, first, []byte("plan, first issue"))
	content := e.api.do(e.id, http.MethodGet, e.path("documents", doc, "versions", first["version_id"].(string), "content"), nil).ok(t, http.StatusOK)
	assert.Equal(t, "plan, first issue", string(content.Body))
	assert.Equal(t, `attachment; filename=plan.pdf`, content.Header.Get("Content-Disposition"))
	assert.Equal(t, "17", content.Header.Get("Content-Length"))
	assert.Equal(t, "application/pdf", content.Header.Get("Content-Type"))
	e.api.do(e.id, http.MethodGet, e.path("documents", doc, "versions", uuid.NewString(), "content"), nil).
		refused(t, http.StatusNotFound, "DOCUMENT_VERSION_NOT_FOUND")
	e.api.do(e.id, http.MethodGet, e.path("documents", doc, "versions", "x", "content"), nil).refused(t, http.StatusNotFound, "DOCUMENT_VERSION_NOT_FOUND")
}

func TestDocumentRoutesVersions_BadLimitWithABadCursor_AnswersInvalidCursorWithoutTheLimitError(t *testing.T) {
	e := newDocsHTTP(t)
	doc := e.recordOver(t, "plan.pdf", []byte("plan"), nil)["document_id"].(string)
	versions := e.path("documents", doc, "versions")

	alone := e.api.do(e.id, http.MethodGet, versions+"?limit=0", nil)
	both := e.api.do(e.id, http.MethodGet, versions+"?limit=0&cursor=@@", nil)

	alone.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Contains(t, string(alone.Body), `"field":"limit"`)
	both.refused(t, http.StatusBadRequest, "INVALID_CURSOR")
	assert.NotContains(t, string(both.Body), "validationErrors", "the cursor error is a different problem type from the field errors")
}

func TestDocumentRoutesVersions_DeletedAndPurgedVersions_AreListedWithTheirState(t *testing.T) {
	e := newDocsHTTP(t)
	first := e.recordOver(t, "plan.pdf", []byte("plan, first issue"), nil)
	doc := first["document_id"].(string)
	second := e.recordOver(t, "plan-b.pdf", []byte("plan, second issue"), map[string]any{"replaces_document_id": doc})
	third := e.recordOver(t, "plan-c.pdf", []byte("plan, third issue"), map[string]any{"replaces_document_id": doc})
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, deleted_document_retention_days) VALUES ($1, 7)`, e.id.TenantID)
	require.NoError(t, err)
	for _, v := range []map[string]any{first, second} {
		e.api.keyed(e.id, http.MethodDelete, e.path("documents", doc, "versions", v["version_id"].(string)), nil).ok(t, http.StatusOK)
	}
	_, err = admin(t).Exec(context.Background(), `UPDATE document_version SET purged_at = now(), name = NULL, folder_path = NULL WHERE id = $1`, first["version_id"])
	require.NoError(t, err)

	items := e.api.do(e.id, http.MethodGet, e.path("documents", doc, "versions"), nil).ok(t, http.StatusOK).Items(t)

	require.Len(t, items, 3, "deleted and purged versions stay in the history")
	live, deleted, purged := items[0], items[1], items[2]
	assert.Equal(t, third["version_id"], live["version_id"], "newest version first")
	assert.Nil(t, live["deleted_at"])
	assert.Nil(t, live["purge_due_at"])
	assert.Equal(t, false, live["purged"])
	assert.Equal(t, second["version_id"], deleted["version_id"])
	assert.NotNil(t, deleted["deleted_at"])
	assert.Equal(t, "person", deleted["deleted_reason"])
	assert.NotNil(t, deleted["purge_due_at"])
	assert.Equal(t, false, deleted["purged"], "a deleted version is not purged before its bytes go")
	assert.Equal(t, first["version_id"], purged["version_id"])
	assert.NotNil(t, purged["deleted_at"])
	assert.NotNil(t, purged["purge_due_at"])
	assert.Equal(t, true, purged["purged"])
	assert.Nil(t, purged["name"])
}

func TestDocumentRoutesVersions_ExactlyLimitVersionsAndPastTheEnd_AnswerNullCursorAndEmptyItems(t *testing.T) {
	e := newDocsHTTP(t)
	first := e.recordOver(t, "plan.pdf", []byte("plan, first issue"), nil)
	doc := first["document_id"].(string)
	e.recordOver(t, "plan-b.pdf", []byte("plan, second issue"), map[string]any{"replaces_document_id": doc})
	versions := e.path("documents", doc, "versions")

	cases := []struct {
		name      string
		query     string
		wantItems int
	}{
		{name: "limit equal to the version count", query: "?limit=2", wantItems: 2},
		{name: "a cursor past the oldest version", query: "?cursor=" + base64.RawURLEncoding.EncodeToString([]byte("1")), wantItems: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := e.api.do(e.id, http.MethodGet, versions+tc.query, nil).ok(t, http.StatusOK)
			assert.Len(t, got.JSON(t)["items"], tc.wantItems)
			assert.NotNil(t, got.JSON(t)["items"], "an empty page answers [] and not null")
			got.lastPage(t)
		})
	}
}

func TestDocumentRoutesVersions_CursorOfZero_AnswersTheFirstPageAgain(t *testing.T) {
	e := newDocsHTTP(t)
	first := e.recordOver(t, "plan.pdf", []byte("plan, first issue"), nil)
	doc := first["document_id"].(string)
	e.recordOver(t, "plan-b.pdf", []byte("plan, second issue"), map[string]any{"replaces_document_id": doc})
	versions := e.path("documents", doc, "versions") + "?limit=1"

	want := e.api.do(e.id, http.MethodGet, versions, nil).ok(t, http.StatusOK)
	got := e.api.do(e.id, http.MethodGet, versions+"&cursor="+base64.RawURLEncoding.EncodeToString([]byte("0")), nil).ok(t, http.StatusOK)

	require.Len(t, got.Items(t), 1)
	assert.Equal(t, want.Items(t)[0]["version_id"], got.Items(t)[0]["version_id"])
	assert.NotEmpty(t, got.Next(t))
	assert.Equal(t, want.Next(t), got.Next(t))
}

// recordArchiveOver uploads and records one archive through the routes and returns the answer.
func (e *docsHTTP) recordArchiveOver(t *testing.T, name string, content []byte) *apiResponse {
	t.Helper()
	slot := e.api.do(e.id, http.MethodPost, e.path("documents", "archive-upload-urls"), e.fileBody(name, content)).ok(t, http.StatusOK).
		JSON(t)["slots"].([]any)[0].(map[string]any)
	uploadID := uuid.MustParse(slot["upload_id"].(string))
	e.objects.put(documents.StagingKey(e.id.TenantID, uploadID), content)
	doc := e.fileBody(name, content)
	delete(doc, "client_file_id")
	doc["upload_id"], doc["kind"] = uploadID, "archive"
	return e.api.keyed(e.id, http.MethodPost, e.path("documents"), map[string]any{"documents": []any{doc}}).ok(t, http.StatusCreated)
}

func TestDocumentRoutesRecord_ArchiveThatDuplicatesAnArchiveOriginal_AnswersExpansionDone(t *testing.T) {
	e := newDocsHTTP(t)
	zip := []byte("zip bytes of a bundle")

	first := e.recordArchiveOver(t, "bundle.zip", zip)
	again := e.recordArchiveOver(t, "bundle-copy.zip", zip)

	assert.Equal(t, "pending", first.JSON(t)["archive_expansion"], "a new archive is expanded later")
	assert.Equal(t, "done", again.JSON(t)["archive_expansion"], "a duplicate of an archive original records its files already")
}

func TestDocumentRoutesRecord_MoreThanTheBatch_AnswersUploadBatchTooLarge(t *testing.T) {
	e := newDocsHTTP(t)
	items := make([]any, 21)
	for i := range items {
		doc := e.fileBody(fmt.Sprintf("f%d.pdf", i), []byte{byte(i)})
		delete(doc, "client_file_id")
		doc["upload_id"] = uuid.New()
		items[i] = doc
	}

	e.api.keyed(e.id, http.MethodPost, e.path("documents"), map[string]any{"documents": items}).refused(t, http.StatusRequestEntityTooLarge, "UPLOAD_BATCH_TOO_LARGE")
	e.api.keyed(e.id, http.MethodPost, e.path("documents"), map[string]any{"documents": []any{}}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
}

func TestDocumentRoutesVersions_CursorAboveInt32_AnswersInvalidCursor(t *testing.T) {
	e := newDocsHTTP(t)
	first := e.recordOver(t, "plan.pdf", []byte("plan, first issue"), nil)
	doc := first["document_id"].(string)
	e.recordOver(t, "plan-b.pdf", []byte("plan, second issue"), map[string]any{"replaces_document_id": doc})
	for name, digits := range map[string]string{"the first number past int32": "2147483648", "a number that wraps to 1": "4294967297"} {
		t.Run(name, func(t *testing.T) {
			cursor := base64.RawURLEncoding.EncodeToString([]byte(digits))
			e.api.do(e.id, http.MethodGet, e.path("documents", doc, "versions")+"?cursor="+cursor, nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")
			e.api.do(e.id, http.MethodGet, e.path("key-information", "versions")+"?cursor="+cursor, nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")
		})
	}
}

// documentsVersionsReadFailingStore fails the read of a Document's versions.
type documentsVersionsReadFailingStore struct {
	portdoc.Store
	err error
}

func (s documentsVersionsReadFailingStore) Versions(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, *int, int) ([]documents.Version, error) {
	return nil, s.err
}

func TestDocumentRoutesVersions_DatabaseReadFails_Answers500(t *testing.T) {
	e := newDocsHTTP(t)
	store := documentsVersionsReadFailingStore{Store: pgdoc.NewStore(tenantPool(t, postgres.RoleApp)), err: errors.New("connection reset by peer")}
	api := documentsContentAPI(t, svclc.NewGate(e.tenders), store, e.objects, e.dataKey)

	got := api.do(e.id, http.MethodGet, e.path("documents", uuid.NewString(), "versions"), nil)

	got.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	assert.NotContains(t, string(got.Body), "connection reset", "an unclassified failure does not leak its cause")
}

func TestDocumentRoutesViews_LiveVersionsDeletedOrderPagesAndTenancy(t *testing.T) {
	e := newDocsHTTP(t)
	first := e.recordOver(t, "tender-terms.pdf", []byte("terms, first issue"), nil)
	doc := first["document_id"].(string)
	second := e.recordOver(t, "annex.pdf", []byte("terms, second issue"), map[string]any{"replaces_document_id": doc})
	bills := e.recordOver(t, "bills.pdf", []byte("bills"), nil)
	list := func(query string) *apiResponse {
		return e.api.do(e.id, http.MethodGet, e.path("documents")+query, nil).ok(t, http.StatusOK)
	}
	ids := func(query string) []any { return documentsListIDs(t, list(query)) }
	walk := func(path string) []any {
		var seen []any
		for cursor := ""; ; {
			r := e.api.do(e.id, http.MethodGet, path+cursor, nil).ok(t, http.StatusOK)
			seen = append(seen, documentsListIDs(t, r)...)
			require.LessOrEqual(t, len(seen), 3, "no row comes twice")
			if r.Next(t) == "" {
				return seen
			}
			cursor = "&cursor=" + url.QueryEscape(r.Next(t))
		}
	}
	exec := func(sql string, args ...any) {
		_, err := admin(t).Exec(context.Background(), sql, args...)
		require.NoError(t, err)
	}
	version := func(v map[string]any, rest ...string) string {
		return e.path(append([]string{"documents", v["document_id"].(string), "versions", v["version_id"].(string)}, rest...)...)
	}

	assert.ElementsMatch(t, []any{second["version_id"], bills["version_id"]}, ids(""), "only the newest live version of a document")
	assert.Equal(t, []any{first["version_id"]}, ids("?name=TERM"), "a name search covers every live version")

	_, err := unguarded(t).Exec(context.Background(), `UPDATE document_version SET received_at = '2026-01-01T00:00:00Z' WHERE tender_id = $1`, e.tender)
	require.NoError(t, err)
	current := []any{second["version_id"], bills["version_id"]}
	slices.SortFunc(current, func(a, b any) int { return strings.Compare(b.(string), a.(string)) })
	assert.Equal(t, current, walk(e.path("documents")+"?limit=1"), "equal received times page by id, newest id first")

	e.api.keyed(e.id, http.MethodDelete, version(second), nil).ok(t, http.StatusOK)
	assert.ElementsMatch(t, []any{first["version_id"], bills["version_id"]}, ids(""), "the earlier live version is listed again")
	e.api.keyed(e.id, http.MethodDelete, version(bills), nil).ok(t, http.StatusOK)
	e.api.keyed(e.id, http.MethodDelete, version(first), nil).ok(t, http.StatusOK)
	for i, v := range []map[string]any{bills, first, second} {
		exec(`UPDATE document_version SET purge_due_at = deleted_at + make_interval(days => $2) WHERE id = $1`, v["version_id"], i+1)
	}
	assert.Equal(t, []any{bills["version_id"], first["version_id"], second["version_id"]}, walk(e.path("documents")+"?view=deleted&limit=1"),
		"every deleted version, the soonest purge first")

	versions := e.path("documents", doc, "versions")
	all := e.api.do(e.id, http.MethodGet, versions, nil).ok(t, http.StatusOK)
	assert.Empty(t, all.Next(t))
	items := all.Items(t)
	require.Len(t, items, 2, "deleted versions are listed")
	assert.Equal(t, second["version_id"], items[0]["version_id"], "newest version first")
	assert.NotNil(t, items[0]["deleted_at"])
	assert.NotNil(t, items[0]["purge_due_at"])
	assert.NotContains(t, items[0], "object_key")
	assert.NotContains(t, items[0], "wrapped_data_key")
	assert.Equal(t, []any{second["version_id"], first["version_id"]}, walk(versions+"?limit=1"))
	other := e.versionsEnv.tender(t)
	for _, path := range []string{
		e.path("documents", uuid.NewString(), "versions"),
		"/api/v1/tenders/" + other.String() + "/documents/" + doc + "/versions",
	} {
		e.api.do(e.id, http.MethodGet, path, nil).refused(t, http.StatusNotFound, "DOCUMENT_NOT_FOUND")
	}
	foreign := e.id
	foreign.TenantID = uuid.New()
	for _, path := range []string{e.path("documents"), versions} {
		e.api.do(foreign, http.MethodGet, path, nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	}

	// A duplicate that is not yet encrypted is closed, though its original's bytes are still staged.
	original := e.recordOver(t, "site.pdf", []byte("site drawing"), nil)
	copied := e.recordOver(t, "copy.pdf", []byte("site drawing"), nil)
	require.Equal(t, original["version_id"], copied["duplicate_of_version_id"])
	e.api.do(e.id, http.MethodGet, version(copied, "content"), nil).refused(t, http.StatusConflict, "DOCUMENT_SCAN_PENDING")
	e.encryptRecorded(t, original, []byte("site drawing"))

	// A stored name cannot break out of its header.
	name := "a \"quoted\"\r\nx-injected: 1 é.pdf"
	exec(`UPDATE document_version SET name = $2 WHERE id = $1`, original["version_id"], name)
	got := e.api.do(e.id, http.MethodGet, version(original, "content"), nil).ok(t, http.StatusOK)
	disposition := got.Header.Get("Content-Disposition")
	assert.NotContains(t, disposition, "\n")
	assert.Empty(t, got.Header.Get("x-injected"))
	_, params, err := mime.ParseMediaType(disposition)
	require.NoError(t, err)
	assert.Equal(t, name, params["filename"])
	exec(`UPDATE document_version SET name = NULL WHERE id = $1`, original["version_id"])
	got = e.api.do(e.id, http.MethodGet, version(original, "content"), nil).ok(t, http.StatusOK)
	assert.Equal(t, "attachment; filename=document", got.Header.Get("Content-Disposition"))
}

func TestDocumentRoutesVersions_DocumentOfAnotherTenant_AnswersNotFound(t *testing.T) {
	e := newDocsHTTP(t)
	other := e.id
	other.TenantID, other.UserID = uuid.New(), uuid.New()
	otherCtx := asTenant(other.TenantID)
	foreignTender, _, err := e.tenders.Create(otherCtx, other, e.key(), lifecycle.NewTender{Title: "Foreign works"})
	require.NoError(t, err)
	content := []byte("foreign plan")
	slots, err := e.docs.UploadURLs(otherCtx, other, foreignTender.ID, []documents.Upload{upload("foreign.pdf", content)}, false)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(other.TenantID, slots[0].UploadID), content)
	role := "drawings"
	foreign, _, err := e.docs.Record(otherCtx, other, e.key(), foreignTender.ID, []documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("foreign.pdf", content), Role: &role}})
	require.NoError(t, err)
	foreignVersions := func(tender, doc string) string {
		return "/api/v1/tenders/" + tender + "/documents/" + doc + "/versions"
	}
	e.api.do(other, http.MethodGet, foreignVersions(foreignTender.ID.String(), foreign[0].DocumentID.String()), nil).ok(t, http.StatusOK)

	cases := []struct {
		name, path, code string
	}{
		{name: "the other tenant's Tender", path: foreignVersions(foreignTender.ID.String(), foreign[0].DocumentID.String()), code: "TENDER_NOT_FOUND"},
		{name: "the other tenant's Document under an own Tender", path: foreignVersions(e.tender.String(), foreign[0].DocumentID.String()), code: "DOCUMENT_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := e.api.do(e.id, http.MethodGet, tc.path, nil)
			got.refused(t, http.StatusNotFound, tc.code)
			assert.NotContains(t, string(got.Body), foreign[0].ID.String())
		})
	}
}

func TestDocumentRoutesDeleteRestoreMoveAndPurge(t *testing.T) {
	e := newDocsHTTP(t)
	v := e.recordOver(t, "site.pdf", []byte("site drawing"), nil)
	version := e.path("documents", v["document_id"].(string), "versions", v["version_id"].(string))
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tenant_settings (tenant_id, deleted_document_retention_days) VALUES ($1, 7)`, e.id.TenantID)
	require.NoError(t, err)

	key := uuid.NewString()
	gone := e.api.do(e.id, http.MethodDelete, version, nil, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.NotNil(t, gone["deleted_at"])
	assert.Equal(t, "person", gone["deleted_reason"], "a deletion with no body is the person's")
	again := e.api.do(e.id, http.MethodDelete, version, nil, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, gone["deleted_at"], again["deleted_at"], "the same key replays the deletion")
	e.api.do(e.id, http.MethodDelete, version, map[string]any{"reason": ""}, "Idempotency-Key", uuid.NewString()).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.id, http.MethodDelete, version, nil).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")

	restored := e.api.keyed(e.id, http.MethodPost, version+"/restore", nil).ok(t, http.StatusOK).JSON(t)
	assert.Nil(t, restored["deleted_at"], "a restore brings the version back")
	e.api.do(e.id, http.MethodPost, version+"/restore", nil).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")

	other, _, err := e.tenders.Create(e.ctx, e.id, e.key(), lifecycle.NewTender{Title: "Second works"})
	require.NoError(t, err)
	e.api.keyed(e.id, http.MethodPost, version+"/move", map[string]any{"reason": "no target"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.keyed(e.id, http.MethodPost, version+"/move", map[string]any{"target_tender_id": e.tender}).refused(t, http.StatusUnprocessableEntity, "MOVE_TARGET_INVALID")
	moveBody := map[string]any{"target_tender_id": other.ID, "reason": "filed on the wrong Tender"}
	key = uuid.NewString()
	moved := e.api.do(e.id, http.MethodPost, version+"/move", moveBody, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	source, target := moved["source"].(map[string]any), moved["target"].(map[string]any)
	assert.Equal(t, "moved", source["deleted_reason"], "the source version is deleted as moved")
	assert.NotEqual(t, v["document_id"], target["document_id"], "the target version is a new Document")
	assert.Equal(t, "site.pdf", target["name"])
	replay := e.api.do(e.id, http.MethodPost, version+"/move", moveBody, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, target["version_id"], replay["target"].(map[string]any)["version_id"])

	// An immediate purge is the Tenant Admin's, and only for a version no Tender holds.
	tenantAdmin := e.id
	tenantAdmin.Roles = []string{"tenant_admin"}
	purgePath := func(doc, ver any) string {
		return "/api/v1/documents/" + doc.(string) + "/versions/" + ver.(string) + "/purge"
	}
	e.api.keyed(e.id, http.MethodPost, purgePath(target["document_id"], target["version_id"]), nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.keyed(tenantAdmin, http.MethodPost, purgePath(target["document_id"], target["version_id"]), nil).
		refused(t, http.StatusConflict, "PURGE_NOT_ALLOWED")
	e.api.do(tenantAdmin, http.MethodPost, purgePath(target["document_id"], target["version_id"]), nil).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	e.api.keyed(tenantAdmin, http.MethodPost, purgePath(target["document_id"], target["version_id"]), map[string]any{"reason": ""}).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.keyed(tenantAdmin, http.MethodPost, "/api/v1/documents/x/versions/y/purge", nil).refused(t, http.StatusNotFound, "DOCUMENT_VERSION_NOT_FOUND")
	e.api.keyed(tenantAdmin, http.MethodPost, "/api/v1/documents/"+uuid.NewString()+"/versions/y/purge", nil).refused(t, http.StatusNotFound, "DOCUMENT_VERSION_NOT_FOUND")

	handover := uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO handover (id, tenant_id, message_ref, received_at, hold_expires_at, protected,
		sender_check, mail_kind, mail_kind_source, unreadable)
		VALUES ($1, $2, 'm1', now(), now() + interval '14 days', 'vault:v1:x', 'passed', 'unsure', 'none', false)`, handover, e.id.TenantID)
	require.NoError(t, err)
	foreign, foreignDoc := uuid.New(), uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO document_version (id, tenant_id, handover_id, document_id, version_no, object_key, content_hash,
		size_bytes, media_type, received_at, document_role, role_source, role_confidence, name, scan_state, scan_completed_at, source)
		VALUES ($1, $2, $3, $4, 1, $5, 'h', 4, 'application/pdf', now(), 'unknown', 'claim', 0, 'foreign.pdf', 'clean', now(), 'mail_attachment')`,
		foreign, e.id.TenantID, handover, foreignDoc, "foreign-"+foreign.String())
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.id.TenantID, foreign), []byte("foreign"))
	purged := e.api.keyed(tenantAdmin, http.MethodPost, purgePath(foreignDoc.String(), foreign.String()), map[string]any{"reason": "not ours"}).
		ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, purged["purged"])
	assert.Nil(t, purged["name"], "a purged version keeps no name")
}

func TestDocumentRoutesDeleteAndRestore_PathsEventsKeysAndRetention(t *testing.T) {
	e, foreign := newDocsHTTP(t), newDocsHTTP(t)
	v := e.recordOver(t, "site.pdf", []byte("site drawing"), nil)
	theirs := foreign.recordOver(t, "their.pdf", []byte("their drawing"), nil)
	second := e.versionsEnv.tender(t)
	tenantLevel := insertDocumentVersion(t, e.id.TenantID, e.tender)
	var tenantDoc uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `UPDATE document_version SET tender_id = NULL, tenant_level = true,
		tenant_purpose = 'library_item' WHERE id = $1 RETURNING document_id`, tenantLevel).Scan(&tenantDoc))
	path := func(tender uuid.UUID, document, version any) string {
		return fmt.Sprintf("/api/v1/tenders/%v/documents/%v/versions/%v", tender, document, version)
	}
	call := func(method, p string) *apiResponse {
		if method == http.MethodPost {
			p += "/restore"
		}
		return e.api.keyed(e.id, method, p, nil)
	}

	before := tenantRows(t, e.id.TenantID)
	member := e.id
	member.Roles = nil
	for _, method := range []string{http.MethodDelete, http.MethodPost} {
		for name, p := range map[string]string{
			"an unknown version":           path(e.tender, v["document_id"], uuid.New()),
			"another document":             path(e.tender, uuid.New(), v["version_id"]),
			"another Tender's version":     path(second, v["document_id"], v["version_id"]),
			"another tenant's version":     path(e.tender, theirs["document_id"], theirs["version_id"]),
			"a version that has no Tender": path(e.tender, tenantDoc, tenantLevel),
		} {
			r := call(method, p)
			r.refused(t, http.StatusNotFound, "DOCUMENT_VERSION_NOT_FOUND")
			assert.NotContains(t, string(r.Body), "their.pdf", name)
		}
		call(method, path(foreign.tender, theirs["document_id"], theirs["version_id"])).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	}
	e.api.keyed(member, http.MethodPost, path(uuid.New(), v["document_id"], v["version_id"])+"/restore", nil).
		refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	assert.Equal(t, before, tenantRows(t, e.id.TenantID), "no refusal writes anything")

	version := path(e.tender, v["document_id"], v["version_id"])
	key := uuid.NewString()
	gone := e.api.do(e.id, http.MethodDelete, version, map[string]any{"reason": "filed twice"}, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, v["version_id"], gone["version_id"])
	var days float64
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT round(extract(epoch FROM purge_due_at - deleted_at) / 86400) FROM document_version WHERE id = $1`, v["version_id"]).Scan(&days))
	assert.EqualValues(t, 30, days, "a tenant with no setting keeps a deleted version the default days")
	events := lifecycleEvents(t, e.tender.String(), "TenderDocumentDeleted")
	require.Len(t, events, 1)
	assert.Equal(t, e.tender.String(), events[0]["tender_id"])
	assert.Equal(t, v["document_id"], events[0]["document_id"])
	assert.Equal(t, v["version_id"], events[0]["document_version_id"])
	assert.Equal(t, "person", events[0]["deleted_reason"])
	entries := lifecycleEntries(t, e.tender.String(), documents.EntryDeleted)
	require.Len(t, entries, 1)
	assert.EqualValues(t, 1, entries[0]["version_no"])
	assert.NotEmpty(t, entries[0]["text_sha256"])
	assert.NotEmpty(t, entries[0]["purge_due_at"])
	for _, c := range []struct {
		path string
		body map[string]any
	}{
		{version, map[string]any{"reason": "another reason"}},
		{version, nil},
		{path(second, v["document_id"], v["version_id"]), map[string]any{"reason": "filed twice"}},
	} {
		var body any
		if c.body != nil {
			body = c.body
		}
		e.api.do(e.id, http.MethodDelete, c.path, body, "Idempotency-Key", key).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
	}

	closeTender(t, e.tender)
	e.api.keyed(e.id, http.MethodPost, version+"/restore", nil).refused(t, http.StatusConflict, "TENDER_CLOSED")
}

func TestDocumentRoutesMoveKeyReusedWithAnotherRequestIsRefused(t *testing.T) {
	e := newDocsHTTP(t)
	first := e.recordOver(t, "site.pdf", []byte("site drawing"), nil)
	second := e.recordOver(t, "plan.pdf", []byte("plan drawing"), nil)
	targetA, _, err := e.tenders.Create(e.ctx, e.id, e.key(), lifecycle.NewTender{Title: "Second works"})
	require.NoError(t, err)
	targetB, _, err := e.tenders.Create(e.ctx, e.id, e.key(), lifecycle.NewTender{Title: "Third works"})
	require.NoError(t, err)
	moveOf := func(v map[string]any) string {
		return e.path("documents", v["document_id"].(string), "versions", v["version_id"].(string), "move")
	}
	key := uuid.NewString()
	body := map[string]any{"target_tender_id": targetA.ID, "reason": "filed on the wrong Tender"}
	e.api.do(e.id, http.MethodPost, moveOf(first), body, "Idempotency-Key", key).ok(t, http.StatusOK)

	cases := []struct {
		name string
		path string
		body map[string]any
	}{
		{name: "another target Tender", path: moveOf(first), body: map[string]any{"target_tender_id": targetB.ID, "reason": "filed on the wrong Tender"}},
		{name: "another reason", path: moveOf(first), body: map[string]any{"target_tender_id": targetA.ID, "reason": "another reason"}},
		{name: "another version in the path", path: moveOf(second), body: body},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e.api.do(e.id, http.MethodPost, tc.path, tc.body, "Idempotency-Key", key).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
		})
	}
	e.api.do(e.id, http.MethodPost, moveOf(first), body, "Idempotency-Key", key).ok(t, http.StatusOK)
}

func TestDocumentRoutesMoveReasonLengthIsCountedInCharacters(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		status int
	}{
		{name: "2000 characters", reason: strings.Repeat("a", 2000), status: http.StatusOK},
		{name: "2000 multi-byte characters", reason: strings.Repeat("é", 2000), status: http.StatusOK},
		{name: "2001 characters", reason: strings.Repeat("a", 2001), status: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			v := e.recordOver(t, "site.pdf", []byte("site drawing "+tc.name), nil)
			target, _, err := e.tenders.Create(e.ctx, e.id, e.key(), lifecycle.NewTender{Title: "Second works"})
			require.NoError(t, err)
			path := e.path("documents", v["document_id"].(string), "versions", v["version_id"].(string), "move")

			got := e.api.keyed(e.id, http.MethodPost, path, map[string]any{"target_tender_id": target.ID, "reason": tc.reason})

			if tc.status == http.StatusOK {
				got.ok(t, http.StatusOK)
				return
			}
			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			problems, _ := got.JSON(t)["validationErrors"].([]any)
			require.Len(t, problems, 1, "body: %s", got.Body)
			assert.Equal(t, "reason", problems[0].(map[string]any)["field"])
		})
	}
}

func TestDocumentRoutesDeleteReasonLengthIsCountedInCharacters(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		status int
	}{
		{name: "2000 characters", reason: strings.Repeat("a", 2000), status: http.StatusOK},
		{name: "2000 multi-byte characters", reason: strings.Repeat("é", 2000), status: http.StatusOK},
		{name: "2001 characters", reason: strings.Repeat("a", 2001), status: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newDocsHTTP(t)
			v := e.recordOver(t, "site.pdf", []byte("site drawing "+tc.name), nil)
			path := e.path("documents", v["document_id"].(string), "versions", v["version_id"].(string))

			got := e.api.keyed(e.id, http.MethodDelete, path, map[string]any{"reason": tc.reason})

			if tc.status == http.StatusOK {
				got.ok(t, http.StatusOK)
				assert.NotNil(t, got.JSON(t)["deleted_at"])
				return
			}
			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			problems, _ := got.JSON(t)["validationErrors"].([]any)
			require.Len(t, problems, 1, "body: %s", got.Body)
			assert.Equal(t, "reason", problems[0].(map[string]any)["field"])
			assert.Zero(t, documentsCount(t, `SELECT count(*) FROM document_version WHERE id = $1 AND deleted_at IS NOT NULL`, v["version_id"]), "nothing is written")
		})
	}
}

func TestDocumentRoutesAnswerAnUnknownTenderAndVersion(t *testing.T) {
	e := newDocsHTTP(t)
	ghost := "/api/v1/tenders/" + uuid.NewString()
	version := ghost + "/documents/" + uuid.NewString() + "/versions/" + uuid.NewString()
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, ghost + "/documents"},
		{http.MethodGet, ghost + "/documents/" + uuid.NewString() + "/versions"},
		{http.MethodGet, ghost + "/key-information/versions"},
		{http.MethodGet, ghost + "/returnables"},
		{http.MethodDelete, version},
		{http.MethodPost, version + "/restore"},
	} {
		e.api.keyed(e.id, c.method, c.path, nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	}
	put := e.api.keyed(e.id, http.MethodPut, ghost+"/returnables/bid_bond/mark", map[string]any{"kti_version_no": 1, "field_revision": 0, "status": "supplied"})
	put.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	// A recording whose bytes never arrived is refused after the request passed validation.
	content := []byte("never uploaded")
	doc := e.fileBody("lost.pdf", content)
	delete(doc, "client_file_id")
	doc["upload_id"] = uuid.New()
	e.api.keyed(e.id, http.MethodPost, e.path("documents"), map[string]any{"documents": []any{doc}}).refused(t, http.StatusUnprocessableEntity, "UPLOAD_OBJECT_MISSING")
}

func TestDocumentRoutesRoleCorrectionAndQuarantineRetry(t *testing.T) {
	e := newDocsHTTP(t)
	v := e.recordOver(t, "sheet.pdf", []byte("sheet"), nil)
	version := e.path("documents", v["document_id"].(string), "versions", v["version_id"].(string))
	roleVersion := v["role_version"]
	assert.Equal(t, false, v["role_reindex_pending"], "a version no role change has touched awaits no re-index")

	corrected := e.api.do(e.id, http.MethodPut, version+"/role", map[string]any{"document_role": "drawings", "expected_role_version": roleVersion}).
		ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "drawings", corrected["document_role"])
	assert.Equal(t, "person", corrected["role_source"])
	assert.EqualValues(t, roleVersion.(float64)+1, corrected["role_version"], "every change of role raises the role number")
	assert.Equal(t, true, corrected["role_reindex_pending"], "the role number is ahead of the one ingestion indexed")
	e.api.do(e.id, http.MethodPut, version+"/role", map[string]any{"document_role": "specification", "expected_role_version": roleVersion}).
		refused(t, http.StatusConflict, "ROLE_VERSION_CONFLICT")
	e.api.do(e.id, http.MethodPut, version+"/role", map[string]any{"document_role": "nonsense", "expected_role_version": corrected["role_version"]}).
		refused(t, http.StatusUnprocessableEntity, "ROLE_NOT_IN_TAXONOMY")
	e.api.do(e.id, http.MethodPut, version+"/role", map[string]any{"document_role": "drawings"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	e.api.keyed(e.id, http.MethodPost, version+"/retry", nil).refused(t, http.StatusConflict, "VERSION_NOT_QUARANTINED")
	e.api.do(e.id, http.MethodPost, version+"/retry", nil).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'quarantined', quarantine_reason = 'parse_failed',
		ingest_failure_count = 2 WHERE id = $1`, v["version_id"])
	require.NoError(t, err)
	retried := e.api.do(e.id, http.MethodPost, version+"/retry", nil, "Idempotency-Key", uuid.NewString(), "Content-Type", "").ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "received", retried["ingest_state"])
	assert.Nil(t, retried["quarantine_reason"], "the retry clears the reason")
	assert.EqualValues(t, 2, retried["ingest_failure_count"], "and keeps the failure count")
	assert.Equal(t, 1, e.ing.calls, "ingestion is asked to index the bytes again")
}

func TestKeyInformationRoutes(t *testing.T) {
	e := newDocsHTTP(t)
	key := e.path("key-information")
	e.api.do(e.id, http.MethodGet, key, nil).refused(t, http.StatusNotFound, "KEY_INFORMATION_NOT_FOUND")
	insertKey(t, e.id.TenantID, e.tender, 1, keyInfo("15 January"))
	insertKey(t, e.id.TenantID, e.tender, 2, keyInfo("15 Jan 2027, noon"))

	latest := e.api.do(e.id, http.MethodGet, key+"?compare=true&group=returnables", nil).ok(t, http.StatusOK).JSON(t)
	assert.EqualValues(t, 2, latest["version_no"])
	assert.Equal(t, true, latest["is_latest"])
	assert.Equal(t, "B", latest["evidence_grade"])
	assert.Len(t, latest["fields"], 3, "the group filter keeps the returnables")
	assert.Equal(t, []any{"closing_date"}, latest["changed_field_keys"], "the comparison names the field whose extract changed")
	plain := e.api.do(e.id, http.MethodGet, key+"?version_no=1&field_key=bid_bond&compare=false", nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, false, plain["is_latest"])
	assert.Len(t, plain["fields"], 1)
	assert.NotContains(t, plain, "changed_field_keys")
	for _, query := range []string{"version_no=0", "version_no=x", "compare=maybe"} {
		e.api.do(e.id, http.MethodGet, key+"?"+query, nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	}

	page := e.api.do(e.id, http.MethodGet, key+"/versions?limit=1", nil).ok(t, http.StatusOK)
	require.Len(t, page.Items(t), 1)
	assert.EqualValues(t, 2, page.Items(t)[0]["version_no"], "newest first")
	require.NotEmpty(t, page.Next(t))
	older := e.api.do(e.id, http.MethodGet, key+"/versions?limit=1&cursor="+url.QueryEscape(page.Next(t)), nil).ok(t, http.StatusOK)
	require.Len(t, older.Items(t), 1)
	assert.EqualValues(t, 1, older.Items(t)[0]["version_no"])
	assert.Empty(t, older.Next(t))
	e.api.do(e.id, http.MethodGet, key+"/versions?cursor=@@", nil).refused(t, http.StatusBadRequest, "INVALID_CURSOR")
	e.api.do(e.id, http.MethodGet, key+"/versions?limit=0", nil).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	confirmed := e.api.do(e.id, http.MethodPatch, key+"/fields/closing_date",
		map[string]any{"kti_version_no": 2, "field_revision": 0, "change": "confirm", "note": "checked against the invitation letter"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "closing_date", confirmed["field_key"])
	assert.Equal(t, "verified", confirmed["verification"])
	assert.EqualValues(t, 1, confirmed["field_revision"])
	assert.Equal(t, e.id.UserID.String(), confirmed["verified_by"])
	e.api.do(e.id, http.MethodPatch, key+"/fields/closing_date", map[string]any{"kti_version_no": 2, "field_revision": 0, "change": "confirm"}).
		refused(t, http.StatusConflict, "KEY_FIELD_REVISION_CONFLICT")
	chosen := e.api.do(e.id, http.MethodPatch, key+"/fields/bid_bond",
		map[string]any{"kti_version_no": 2, "field_revision": 0, "change": "choose_extract", "extract_id": "b1"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "b1", chosen["chosen_extract_id"], "the person's choice of extract is recorded")
	e.api.do(e.id, http.MethodPatch, key+"/fields/missing", map[string]any{"kti_version_no": 2, "field_revision": 0, "change": "confirm"}).
		refused(t, http.StatusNotFound, "KEY_FIELD_NOT_FOUND")
	e.api.do(e.id, http.MethodPatch, key+"/fields/closing_date", map[string]any{"kti_version_no": 1, "field_revision": 1, "change": "confirm"}).
		refused(t, http.StatusConflict, "KEY_VERSION_SUPERSEDED")
	e.api.do(e.id, http.MethodPatch, key+"/fields/closing_date", map[string]any{"change": "erase"}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")

	returnables := e.api.do(e.id, http.MethodGet, e.path("returnables"), nil).ok(t, http.StatusOK).JSON(t)
	assert.EqualValues(t, 2, returnables["kti_version_no"])
	require.Len(t, returnables["items"], 2, "a field with no support is no returnable")
	assert.EqualValues(t, 1, returnables["outstanding_count"], "the bid bond waits to be supplied")
	marked := e.api.do(e.id, http.MethodPut, e.path("returnables", "bid_bond", "mark"),
		map[string]any{"kti_version_no": 2, "field_revision": 1, "status": "supplied"}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "bid_bond", marked["field_key"])
	assert.Equal(t, "supplied", marked["status"])
	assert.EqualValues(t, 2, marked["field_revision"])
	assert.Equal(t, e.id.UserID.String(), marked["marked_by"])
	assert.EqualValues(t, 0, e.api.do(e.id, http.MethodGet, e.path("returnables"), nil).ok(t, http.StatusOK).JSON(t)["outstanding_count"])
	e.api.do(e.id, http.MethodPut, e.path("returnables", "bid_bond", "mark"), map[string]any{"kti_version_no": 2, "field_revision": 0, "status": "lost"}).
		refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
}

func TestExtractionRequestRoute(t *testing.T) {
	e := newDocsHTTP(t)
	v := e.recordOver(t, "itt.pdf", []byte("invitation to tender"), nil)
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET ingest_state = 'indexed' WHERE id = $1`, v["version_id"])
	require.NoError(t, err)
	path := e.path("extractions")

	e.api.do(e.id, http.MethodPost, path, nil).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")
	before := dbNow(t)
	accepted := e.api.keyed(e.id, http.MethodPost, path, nil).ok(t, http.StatusAccepted).JSON(t)
	after := dbNow(t)
	assert.Equal(t, e.tender.String(), accepted["tender_id"])
	due, err := time.Parse(time.RFC3339Nano, accepted["due_at"].(string))
	require.NoError(t, err)
	assertDBTimeBetween(t, before, after, 0, due, "the first request is due at once")
	joined := e.api.keyed(e.id, http.MethodPost, path, nil).ok(t, http.StatusAccepted).JSON(t)
	assert.Equal(t, accepted["due_at"], joined["due_at"], "a second request joins the pending call")
	bare := e.api.do(e.id, http.MethodPost, path, nil, "Idempotency-Key", uuid.NewString(), "Content-Type", "").ok(t, http.StatusAccepted).JSON(t)
	assert.Equal(t, accepted["due_at"], bare["due_at"], "the request takes no body, so it needs no media type (§5.2.2.2.6)")
	e.api.do(e.id, http.MethodPost, path, "x", "Idempotency-Key", uuid.NewString(), "Content-Type", "text/plain").
		refused(t, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE")
	viewer := e.id
	viewer.Roles = nil
	e.api.keyed(viewer, http.MethodPost, path, nil).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
}

func TestAddendumDecisionRoute(t *testing.T) {
	e := newDocsHTTP(t)
	dismissed := e.recordOver(t, "addendum1.pdf", []byte("%PDF-1.7 a1"), nil)
	confirmed := e.recordOver(t, "addendum2.pdf", []byte("%PDF-1.7 a2"), nil)
	plain := e.recordOver(t, "letter.pdf", []byte("%PDF-1.7 letter"), nil)
	for id, reason := range map[any]string{dismissed["version_id"]: "regime_or_structure_changed", confirmed["version_id"]: "deadline_moved"} {
		_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET addendum_reasons = ARRAY[$2] WHERE id = $1`, id, reason)
		require.NoError(t, err)
	}
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET submission_deadline = '2031-01-01T00:00:00Z' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	path := func(v map[string]any) string {
		return e.path("documents", v["document_id"].(string), "versions", v["version_id"].(string), "materiality")
	}

	pending := e.api.do(e.id, http.MethodGet, e.path("documents")+"?addendum_pending=true", nil).ok(t, http.StatusOK).Items(t)
	assert.Len(t, pending, 2, "the two flagged versions wait for a decision")
	member := e.id
	member.Roles = nil
	e.api.keyed(member, http.MethodPost, path(dismissed), map[string]any{"material": false}).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.keyed(e.id, http.MethodPost, path(plain), map[string]any{"material": false}).refused(t, http.StatusConflict, "ADDENDUM_NOT_PENDING")
	e.api.keyed(e.id, http.MethodPost, path(dismissed), map[string]any{}).refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	e.api.do(e.id, http.MethodPost, path(dismissed), map[string]any{"material": false}).refused(t, http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED")

	got := e.api.keyed(e.id, http.MethodPost, path(dismissed), map[string]any{"material": false}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, false, got["version"].(map[string]any)["addendum_material"], "a dismissal records material false")
	assert.Nil(t, got["stage_id"], "and starts no Stage")
	e.api.keyed(e.id, http.MethodPost, path(dismissed), map[string]any{"material": true}).refused(t, http.StatusConflict, "ADDENDUM_ALREADY_DECIDED")

	got = e.api.keyed(e.id, http.MethodPost, path(confirmed), map[string]any{"material": true}).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, true, got["version"].(map[string]any)["addendum_material"])
	assert.NotEmpty(t, got["stage_id"], "a confirmation starts the generic Stage")
	assert.Equal(t, 1, e.generic.starts)
}
