package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclifecycle "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

func TestAutomationRequestValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &automationHandlers{}
	cases := []struct {
		name    string
		handler gin.HandlerFunc
		body    string
		want    int
	}{
		{"a start names the outline choice", h.start, `{}`, http.StatusBadRequest},
		{"a recipient is a user or a department", h.start, `{"auto_release_outline":true,"recipients":[{"kind":"team","id":"` + uuid.NewString() + `"}]}`,
			http.StatusBadRequest},
		{"a release names a positive outline version", h.release, `{"outline_version":0}`, http.StatusBadRequest},
		{"a cancel names the record version", h.cancel, `{}`, http.StatusBadRequest},
		{"a prompt is at most 4,000 characters", h.draft, `{"user_prompt":"` + strings.Repeat("p", 4001) + `"}`, http.StatusBadRequest},
		{"a regeneration names its base", h.draft, `{"regenerate":{"base_generation_id":"g"}}`, http.StatusBadRequest},
		{"a malformed run id is not found", h.run, ``, http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body))
			ctx.Request.Header.Set("Idempotency-Key", "k")
			ctx.Request.Header.Set("Content-Type", "application/json")
			run := uuid.NewString()
			if c.want == http.StatusNotFound {
				run = "x"
			}
			ctx.Params = gin.Params{
				{Key: "tender_id", Value: uuid.NewString()}, {Key: "deliverable_id", Value: uuid.NewString()},
				{Key: "section_id", Value: uuid.NewString()}, {Key: "run_id", Value: run},
			}
			c.handler(ctx)
			assert.Equal(t, c.want, w.Code, w.Body.String())
		})
	}
}

func TestAutomationRouteRefusals(t *testing.T) {
	d := "/tenders/{tender_id}/deliverables/{deliverable_id}"
	run := "/tenders/{tender_id}/automation-runs/{run_id}"
	serveRefusals(t, slices.Concat(
		family(http.MethodPost, "/tenders/{tender_id}/sections/{section_id}/generations", true, true),
		family(http.MethodGet, "/tenders/{tender_id}/generations/g1", false, false),
		family(http.MethodPost, d+"/automation-runs", true, true),
		family(http.MethodGet, d+"/automation-runs", false, false),
		family(http.MethodPost, d+"/outline-release", true, true),
		family(http.MethodGet, run, false, false),
		family(http.MethodPost, run+"/cancel", true, true),
		[]refusal{
			invalid("a start with a recipient whose id is the nil UUID", http.MethodPost, d+"/automation-runs", "",
				`{"auto_release_outline":true,"recipients":[{"kind":"user","id":"00000000-0000-0000-0000-000000000000"}]}`, `"field":"recipients"`, jsonKey...),
			invalid("a start with a recipient that has no id", http.MethodPost, d+"/automation-runs", "",
				`{"auto_release_outline":true,"recipients":[{"kind":"department"}]}`, `"field":"recipients"`, jsonKey...),
			invalid("a release with no outline_version", http.MethodPost, d+"/outline-release", "", `{}`, `"field":"outline_version"`, jsonKey...),
			invalid("a release whose outline_version is null", http.MethodPost, d+"/outline-release", "", `{"outline_version":null}`,
				`"field":"outline_version"`, jsonKey...),
			invalid("a release whose outline_version is a string", http.MethodPost, d+"/outline-release", "", `{"outline_version":"2"}`,
				`"field":"outline_version"`, jsonKey...),
			invalid("a release whose outline_version is fractional", http.MethodPost, d+"/outline-release", "", `{"outline_version":1.5}`,
				`"field":"outline_version"`, jsonKey...),
			invalid("a draft whose prompt holds a NUL character", http.MethodPost, "/tenders/{tender_id}/sections/{section_id}/generations", "",
				`{"user_prompt":"a\u0000b"}`, `"field":"user_prompt"`, jsonKey...),
			invalid("a draft whose prompt holds a bell character", http.MethodPost, "/tenders/{tender_id}/sections/{section_id}/generations", "",
				`{"user_prompt":"a\u0007b"}`, `"field":"user_prompt"`, jsonKey...),
			invalid("a runs list with a limit out of range", http.MethodGet, d+"/automation-runs", "?limit=0", "", "limit"),
			badCursor(d + "/automation-runs"),
			{name: "progress of a generation whose id is too long", method: http.MethodGet,
				path: "/api/v1/tenders/" + uuid.NewString() + "/generations/" + strings.Repeat("g", 65), status: http.StatusNotFound, code: "GENERATION_NOT_FOUND"},
		},
	))
}

// authoringDraftRouteEnv serves the draft route through the real router over strict fakes: a call a case does not
// expect fails the test.
type authoringDraftRouteEnv struct {
	router         http.Handler
	gen            *authoringmocks.MockGeneration
	tenant, tender uuid.UUID
	section        uuid.UUID
	call           portauth.DraftCall
}

func newAuthoringDraftRouteEnv(t *testing.T) *authoringDraftRouteEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	e := &authoringDraftRouteEnv{
		gen: authoringmocks.NewMockGeneration(ctrl), tenant: uuid.New(), tender: uuid.New(), section: uuid.New(),
	}
	reads := authoringmocks.NewMockReadStore(ctrl)
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	ents := mocks.NewMockEntitlementSource(ctrl)
	entry := "scope"
	deliverable := authoring.Deliverable{
		ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender, StageID: uuid.New(), OwningDepartmentID: uuid.New(),
		Eligibility: authoring.Generatable, ProfileVersion: "pv-1",
	}
	section := authoring.Section{
		ID: e.section, TenantID: e.tenant, TenderID: e.tender, DeliverableID: deliverable.ID, EntryKey: &entry, State: authoring.SectionNotStarted,
	}
	tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelEdit, true).Return(lifecycle.Tender{ID: e.tender, State: lifecycle.StateActive}, nil)
	reads.EXPECT().Section(gomock.Any(), e.tenant, e.tender, e.section).Return(section, nil)
	reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, deliverable.ID).Return(deliverable, nil)
	reads.EXPECT().StageInstance(gomock.Any(), e.tenant, deliverable.StageID).Return(nil, nil)
	ents.EXPECT().Get(gomock.Any(), e.tenant).Return(port.Entitlements{State: "active"}, nil)
	svc := svcauth.New(svcauth.Deps{Reads: reads, Tenders: tenders, Entitlements: ents, Generation: e.gen})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Authoring: svc}),
	})
	require.NoError(t, err)
	e.router = router
	return e
}

// peerOpens answers the draft call with the stream and records the call it was opened with.
func (e *authoringDraftRouteEnv) peerOpens(stream io.ReadCloser) {
	e.gen.EXPECT().Draft(gomock.Any(), e.tenant, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ portauth.Caller, c portauth.DraftCall) (io.ReadCloser, error) {
			e.call = c
			return stream, nil
		})
}

func (e *authoringDraftRouteEnv) post(w http.ResponseWriter, body string) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tenders/"+e.tender.String()+"/sections/"+e.section.String()+"/generations", strings.NewReader(body))
	req.Header.Set("x-tenant-id", e.tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("Idempotency-Key", "k1")
	req.Header.Set("Content-Type", "application/json")
	e.router.ServeHTTP(w, req)
}

// authoringChunks is a peer stream that answers its chunks, then err; it counts the reads and notes its close.
type authoringChunks struct {
	chunks [][]byte
	err    error
	reads  int
	closed bool
}

func (s *authoringChunks) Read(p []byte) (int, error) {
	s.reads++
	if s.reads > len(s.chunks) {
		return 0, s.err
	}
	return copy(p, s.chunks[s.reads-1]), nil
}

func (s *authoringChunks) Close() error {
	s.closed = true
	return nil
}

func TestDraftRoute_PromptAtTheLimit_RelaysTheStreamWith200(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		prompt string
		body   string
	}{
		{name: "4,000 multi-byte characters", prompt: strings.Repeat("é", 4000), body: `{"user_prompt":"` + strings.Repeat("é", 4000) + `"}`},
		{name: "an empty prompt", prompt: "", body: `{"user_prompt":""}`},
		{name: "no prompt", prompt: "", body: `{}`},
		{name: "tab, line feed and carriage return are allowed", prompt: "a\tb\nc\rd", body: `{"user_prompt":"a\tb\nc\rd"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDraftRouteEnv(t)
			stream := &authoringChunks{chunks: [][]byte{[]byte("event: draft\ndata: {}\n\n")}, err: io.EOF}
			e.peerOpens(stream)
			w := httptest.NewRecorder()

			e.post(w, tc.body)

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
			assert.Equal(t, "event: draft\ndata: {}\n\n", w.Body.String())
			assert.Equal(t, tc.prompt, e.call.Prompt, "the prompt reaches the peer as sent")
			assert.True(t, stream.closed)
		})
	}
}

// authoringBrokenWriter is a client that has gone: every write to it fails.
type authoringBrokenWriter struct{ *httptest.ResponseRecorder }

func (authoringBrokenWriter) Write([]byte) (int, error) { return 0, errors.New("client disconnected") }

func TestDraftRoute_StreamEndsEarly_StopsTheRelayWithoutAnErrorBody(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		stream    *authoringChunks
		broken    bool
		wantReads int
		wantBody  string
	}{
		{name: "the peer's stream breaks after the first frame", stream: &authoringChunks{chunks: [][]byte{[]byte("event: draft\n\n")}, err: errors.New("connection reset")},
			wantReads: 2, wantBody: "event: draft\n\n"},
		{name: "the client disconnects before the second frame", stream: &authoringChunks{chunks: [][]byte{[]byte("event: draft\n\n"), []byte("event: verdict\n\n")}, err: io.EOF},
			broken: true, wantReads: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringDraftRouteEnv(t)
			e.peerOpens(tc.stream)
			rec := httptest.NewRecorder()
			var w http.ResponseWriter = rec
			if tc.broken {
				w = authoringBrokenWriter{rec}
			}

			e.post(w, `{"user_prompt":"p"}`)

			assert.Equal(t, http.StatusOK, rec.Code, "the status was sent before the stream ended")
			assert.Equal(t, tc.wantBody, rec.Body.String(), "no error body follows the frames")
			assert.Equal(t, tc.wantReads, tc.stream.reads)
			assert.True(t, tc.stream.closed, "the peer's stream is closed")
		})
	}
}

// authoringProgressRouteEnv serves the generation read through the real router over strict fakes: a call a case does
// not expect fails the test.
type authoringProgressRouteEnv struct {
	router         http.Handler
	store          *authoringmocks.MockStore
	reads          *authoringmocks.MockReadStore
	gen            *authoringmocks.MockGeneration
	tenant, tender uuid.UUID
	deliverable    authoring.Deliverable
}

func newAuthoringProgressRouteEnv(t *testing.T, tenders func(ctrl *gomock.Controller, e *authoringProgressRouteEnv) portlc.TenderAccess) *authoringProgressRouteEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	e := &authoringProgressRouteEnv{
		store: authoringmocks.NewMockStore(ctrl), reads: authoringmocks.NewMockReadStore(ctrl), gen: authoringmocks.NewMockGeneration(ctrl),
		tenant: uuid.New(), tender: uuid.New(),
	}
	e.deliverable = authoring.Deliverable{ID: uuid.New(), TenantID: e.tenant, TenderID: e.tender}
	svc := svcauth.New(svcauth.Deps{Store: e.store, Reads: e.reads, Tenders: tenders(ctrl, e), Generation: e.gen})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Authoring: svc}),
	})
	require.NoError(t, err)
	e.router = router
	return e
}

func (e *authoringProgressRouteEnv) get(generationID string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/generations/"+generationID, nil)
	req.Header.Set("x-tenant-id", e.tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func TestGenerationRoute_PeerStateWithoutAnOutlineVersion_AnswersNullOutlineStageAndReason(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		state portauth.RunState
	}{
		{name: "a peer state that has not reached an outline", state: portauth.RunState{GenerationID: "gen-1", Status: "queued"}},
		{name: "a peer state with outline sections but no version", state: portauth.RunState{
			GenerationID: "gen-1", Status: "queued", OutlineSections: []portauth.OutlineEntry{{Ref: "scope", Type: "narrative"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringProgressRouteEnv(t, func(ctrl *gomock.Controller, e *authoringProgressRouteEnv) portlc.TenderAccess {
				tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
				tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelView, false).Return(lifecycle.Tender{ID: e.tender}, nil)
				return tenders
			})
			run := authoring.Run{ID: uuid.New(), TenantID: e.tenant, DeliverableID: e.deliverable.ID}
			e.store.EXPECT().RunByGeneration(gomock.Any(), e.tenant, "gen-1").Return(run, nil)
			e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.deliverable.ID).Return(e.deliverable, nil)
			e.gen.EXPECT().Run(gomock.Any(), e.tenant, "gen-1").Return(tc.state, nil)

			w := e.get("gen-1")

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var body map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			for _, key := range []string{"outline", "stage", "reason"} {
				v, present := body[key]
				assert.True(t, present, "%s is in the body", key)
				assert.Nil(t, v, "%s is null", key)
			}
			assert.Equal(t, "gen-1", body["generation_id"])
			assert.Equal(t, "queued", body["run_status"])
			assert.Equal(t, run.ID.String(), body["automation_run_id"])
		})
	}
}

func TestGenerationRoute_RestrictedTenderWithoutAGrant_Answers404TenderNotFound(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
	}{
		{name: "a caller who holds no grant on the restricted Tender"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringProgressRouteEnv(t, func(ctrl *gomock.Controller, e *authoringProgressRouteEnv) portlc.TenderAccess {
				depts := mocks.NewMockSystemDepartments(ctrl)
				depts.EXPECT().Resolve(gomock.Any(), e.tenant).Return(access.SystemDepartments{}, nil)
				grants := mocks.NewMockGrants(ctrl)
				grants.EXPECT().Check(gomock.Any(), e.tenant, e.tender, gomock.Any(), false).Return(access.Grant{}, nil)
				store := lifecyclemocks.NewMockStore(ctrl)
				store.EXPECT().Get(gomock.Any(), e.tenant, e.tender).Return(lifecycle.Tender{ID: e.tender, TenantID: e.tenant, Restricted: true}, nil)
				return svclifecycle.NewGate(svclifecycle.NewTenders(svclifecycle.NewAccess(depts, grants, store), store, nil, nil, nil, nil))
			})

			w := e.get("gen-1")

			require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
			var problem map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "TENDER_NOT_FOUND", problem["errorCode"])
		})
	}
}

func (e *authoringProgressRouteEnv) getRun(runID uuid.UUID, departments string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders/"+e.tender.String()+"/automation-runs/"+runID.String(), nil)
	req.Header.Set("x-tenant-id", e.tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	if departments != "" {
		req.Header.Set("x-departments", departments)
	}
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func authoringRunTenderAccess(tender lifecycle.Tender, err error) func(*gomock.Controller, *authoringProgressRouteEnv) portlc.TenderAccess {
	return func(ctrl *gomock.Controller, e *authoringProgressRouteEnv) portlc.TenderAccess {
		tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
		tender.ID = e.tender
		tenders.EXPECT().Load(gomock.Any(), gomock.Any(), e.tender, access.LevelView, false).Return(tender, err)
		return tenders
	}
}

// authoringRunRealGate serves the Tender load through the real access rules over a fake store.
func authoringRunRealGate(wire func(depts *mocks.MockSystemDepartments, grants *mocks.MockGrants, store *lifecyclemocks.MockStore, e *authoringProgressRouteEnv)) func(*gomock.Controller, *authoringProgressRouteEnv) portlc.TenderAccess {
	return func(ctrl *gomock.Controller, e *authoringProgressRouteEnv) portlc.TenderAccess {
		depts, grants, store := mocks.NewMockSystemDepartments(ctrl), mocks.NewMockGrants(ctrl), lifecyclemocks.NewMockStore(ctrl)
		wire(depts, grants, store, e)
		return svclifecycle.NewGate(svclifecycle.NewTenders(svclifecycle.NewAccess(depts, grants, store), store, nil, nil, nil, nil))
	}
}

func TestRunRoute_LiveRun_AnswersTheStateAndTheLiveProgress(t *testing.T) {
	t.Parallel()
	releasedAt := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	releasedBy := uuid.New()
	version := 2
	cases := []struct {
		name        string
		released    bool
		progress    portauth.RunState
		wantState   string
		wantOutline any
	}{
		{
			name: "a run whose outline was released and has not ended reads live progress", released: true, wantState: "outline_released",
			progress: portauth.RunState{
				GenerationID: "gen-1", Status: "running", OutlineState: "released", OutlineVersion: &version,
				OutlineSections: []portauth.OutlineEntry{{Ref: "scope", Type: "narrative"}}, SectionsComplete: 1, SectionsTotal: 3,
			},
			wantOutline: map[string]any{"version": float64(2), "sections": []any{map[string]any{"ref": "scope", "type": "narrative"}}},
		},
		{
			name: "a peer state without an outline version answers a null outline", wantState: "started",
			progress:    portauth.RunState{GenerationID: "gen-1", Status: "queued", OutlineState: "none", SectionsTotal: 3},
			wantOutline: nil,
		},
		{
			name: "an outline version with no sections answers an empty section list", wantState: "started",
			progress:    portauth.RunState{GenerationID: "gen-1", Status: "running", OutlineState: "ready", OutlineVersion: &version},
			wantOutline: map[string]any{"version": float64(2), "sections": []any{}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringProgressRouteEnv(t, authoringRunTenderAccess(lifecycle.Tender{State: lifecycle.StateActive}, nil))
			generation := "gen-1"
			run := authoring.Run{
				ID: uuid.New(), TenantID: e.tenant, DeliverableID: e.deliverable.ID, GenerationID: &generation,
				StartedBy: uuid.New(), PrincipalID: uuid.New(), RecordVersion: 4, CreatedAt: releasedAt,
			}
			if tc.released {
				automatic := false
				run.OutlineReleasedAt, run.OutlineReleasedBy, run.OutlineAutomatic = &releasedAt, &releasedBy, &automatic
			}
			e.store.EXPECT().Run(gomock.Any(), e.tenant, run.ID).Return(run, nil)
			e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.deliverable.ID).Return(e.deliverable, nil)
			e.gen.EXPECT().Run(gomock.Any(), e.tenant, generation).Return(tc.progress, nil)

			w := e.getRun(run.ID, "")

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var body map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			assert.Equal(t, tc.wantState, body["state"])
			assert.Equal(t, run.ID.String(), body["id"])
			assert.Equal(t, "gen-1", body["generation_id"])
			assert.Nil(t, body["ended_at"])
			assert.Nil(t, body["end_reason"])
			if tc.released {
				assert.Equal(t, releasedBy.String(), body["outline_released_by_subject_id"])
				assert.Equal(t, "2026-03-04T05:06:07Z", body["outline_released_at"])
				assert.Equal(t, false, body["outline_released_automatically"])
			} else {
				assert.Nil(t, body["outline_released_at"])
			}
			progress, ok := body["progress"].(map[string]any)
			require.True(t, ok, "the live progress is in the body: %s", w.Body.String())
			assert.Equal(t, "gen-1", progress["generation_id"])
			assert.Equal(t, tc.progress.Status, progress["run_status"])
			assert.Equal(t, tc.progress.OutlineState, progress["outline_state"])
			assert.EqualValues(t, tc.progress.SectionsComplete, progress["sections_complete"])
			assert.EqualValues(t, tc.progress.SectionsTotal, progress["sections_total"])
			assert.Equal(t, tc.wantOutline, progress["outline"])
		})
	}
}

func TestRunJSON_ProgressNotRead_EmitsProgressAsNull(t *testing.T) {
	t.Parallel()
	generation := "gen-1"
	run := authoring.Run{ID: uuid.New(), GenerationID: &generation, CreatedAt: time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)}

	body := runDetailJSON(svcauth.RunView{Run: run})

	got, present := body["progress"]
	assert.True(t, present, "the key is present when the run ended or the progress could not be read")
	assert.Nil(t, got)

	live := runDetailJSON(svcauth.RunView{Run: run, Progress: &portauth.RunState{GenerationID: generation, Status: "running"}})
	assert.NotNil(t, live["progress"])

	assert.NotContains(t, runJSON(svcauth.RunView{Run: run}), "progress", "a start, list, cancel or release answer carries no progress")
}

func TestRunRoute_RefusedOrFailedRead_AnswersTheCodeOfTheRow(t *testing.T) {
	t.Parallel()
	boom := errors.New("database unavailable")
	cases := []struct {
		name       string
		tenders    func(*gomock.Controller, *authoringProgressRouteEnv) portlc.TenderAccess
		wire       func(e *authoringProgressRouteEnv, run authoring.Run)
		wantStatus int
		wantCode   string
	}{
		{
			name: "a Tender that does not exist in the caller's tenant answers TENDER_NOT_FOUND and reads no run",
			tenders: authoringRunRealGate(func(depts *mocks.MockSystemDepartments, _ *mocks.MockGrants, store *lifecyclemocks.MockStore, e *authoringProgressRouteEnv) {
				depts.EXPECT().Resolve(gomock.Any(), e.tenant).Return(access.SystemDepartments{}, nil)
				store.EXPECT().Get(gomock.Any(), e.tenant, e.tender).Return(lifecycle.Tender{}, lifecycle.ErrNotFound)
			}),
			wire:       func(*authoringProgressRouteEnv, authoring.Run) {},
			wantStatus: http.StatusNotFound, wantCode: "TENDER_NOT_FOUND",
		},
		{
			name: "a restricted Tender the caller holds no grant on answers TENDER_NOT_FOUND and reads no run",
			tenders: authoringRunRealGate(func(depts *mocks.MockSystemDepartments, grants *mocks.MockGrants, store *lifecyclemocks.MockStore, e *authoringProgressRouteEnv) {
				depts.EXPECT().Resolve(gomock.Any(), e.tenant).Return(access.SystemDepartments{}, nil)
				store.EXPECT().Get(gomock.Any(), e.tenant, e.tender).Return(lifecycle.Tender{ID: e.tender, TenantID: e.tenant, Restricted: true}, nil)
				grants.EXPECT().Check(gomock.Any(), e.tenant, e.tender, gomock.Any(), false).Return(access.Grant{}, nil)
			}),
			wire:       func(*authoringProgressRouteEnv, authoring.Run) {},
			wantStatus: http.StatusNotFound, wantCode: "TENDER_NOT_FOUND",
		},
		{
			name:    "a run that is not in the caller's tenant answers AUTOMATION_RUN_NOT_FOUND",
			tenders: authoringRunTenderAccess(lifecycle.Tender{State: lifecycle.StateActive}, nil),
			wire: func(e *authoringProgressRouteEnv, run authoring.Run) {
				e.store.EXPECT().Run(gomock.Any(), e.tenant, run.ID).Return(authoring.Run{}, authoring.ErrNotFound)
			},
			wantStatus: http.StatusNotFound, wantCode: "AUTOMATION_RUN_NOT_FOUND",
		},
		{
			name:    "a run whose Deliverable is not under the Tender in the path answers AUTOMATION_RUN_NOT_FOUND",
			tenders: authoringRunTenderAccess(lifecycle.Tender{State: lifecycle.StateActive}, nil),
			wire: func(e *authoringProgressRouteEnv, run authoring.Run) {
				e.store.EXPECT().Run(gomock.Any(), e.tenant, run.ID).Return(run, nil)
				e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, run.DeliverableID).Return(authoring.Deliverable{}, authoring.ErrNotFound)
			},
			wantStatus: http.StatusNotFound, wantCode: "AUTOMATION_RUN_NOT_FOUND",
		},
		{
			name:       "a failed Tender load answers INTERNAL_ERROR and reads no run",
			tenders:    authoringRunTenderAccess(lifecycle.Tender{}, boom),
			wire:       func(*authoringProgressRouteEnv, authoring.Run) {},
			wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR",
		},
		{
			name:    "a failed run read answers INTERNAL_ERROR",
			tenders: authoringRunTenderAccess(lifecycle.Tender{State: lifecycle.StateActive}, nil),
			wire: func(e *authoringProgressRouteEnv, run authoring.Run) {
				e.store.EXPECT().Run(gomock.Any(), e.tenant, run.ID).Return(authoring.Run{}, boom)
			},
			wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR",
		},
		{
			name:    "a failed Deliverable read answers INTERNAL_ERROR",
			tenders: authoringRunTenderAccess(lifecycle.Tender{State: lifecycle.StateActive}, nil),
			wire: func(e *authoringProgressRouteEnv, run authoring.Run) {
				e.store.EXPECT().Run(gomock.Any(), e.tenant, run.ID).Return(run, nil)
				e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, run.DeliverableID).Return(authoring.Deliverable{}, boom)
			},
			wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newAuthoringProgressRouteEnv(t, tc.tenders)
			run := authoring.Run{ID: uuid.New(), TenantID: e.tenant, DeliverableID: e.deliverable.ID}
			tc.wire(e, run)

			w := e.getRun(run.ID, "")

			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			var problem map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, tc.wantCode, problem["errorCode"])
			assert.NotContains(t, problem, "id", "no run is in the body")
		})
	}
}

func TestRunRoute_CallerWithViewAccess_Answers200OnAnyTenderState(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		level string
		state lifecycle.State
	}{
		{name: "a preparator on an on-hold Tender", level: "preparator", state: lifecycle.StateOnHold},
		{name: "a reviewer on an on-hold Tender", level: "reviewer", state: lifecycle.StateOnHold},
		{name: "an approver on an on-hold Tender", level: "approver", state: lifecycle.StateOnHold},
		{name: "a preparator on a closed Tender", level: "preparator", state: lifecycle.StateLost},
		{name: "a reviewer on a closed Tender", level: "reviewer", state: lifecycle.StateWithdrawn},
		{name: "an approver on a closed Tender", level: "approver", state: lifecycle.StateContracted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			department := uuid.New()
			e := newAuthoringProgressRouteEnv(t, authoringRunRealGate(func(depts *mocks.MockSystemDepartments, _ *mocks.MockGrants, store *lifecyclemocks.MockStore, e *authoringProgressRouteEnv) {
				depts.EXPECT().Resolve(gomock.Any(), e.tenant).Return(access.SystemDepartments{}, nil).Times(2)
				store.EXPECT().Get(gomock.Any(), e.tenant, e.tender).Return(lifecycle.Tender{ID: e.tender, TenantID: e.tenant, State: tc.state}, nil)
				store.EXPECT().WorkingDepartments(gomock.Any(), e.tenant, e.tender).Return([]uuid.UUID{department}, nil)
			}))
			run := authoring.Run{ID: uuid.New(), TenantID: e.tenant, DeliverableID: e.deliverable.ID, CreatedAt: time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)}
			e.store.EXPECT().Run(gomock.Any(), e.tenant, run.ID).Return(run, nil)
			e.reads.EXPECT().Deliverable(gomock.Any(), e.tenant, e.tender, e.deliverable.ID).Return(e.deliverable, nil)

			w := e.getRun(run.ID, department.String()+":"+tc.level)

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var body map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			assert.Equal(t, run.ID.String(), body["id"])
			assert.Equal(t, "starting", body["state"])
		})
	}
}
