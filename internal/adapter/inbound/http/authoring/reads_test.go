package authoring

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	domauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

// §5.2.3.2.11.
func TestFileVersionRoutes(t *testing.T) {
	ctrl := gomock.NewController(t)
	source := datakey.NewSource(t)
	tenant, tender, user := uuid.New(), uuid.New(), uuid.New()
	section := domauth.Section{ID: uuid.New(), TenderID: tender, DeliverableID: uuid.New()}
	plain := []byte("the signed bond")
	bound := uuid.New()
	key := source.Key(bound)
	sealed, err := envelope.SealAll(key, plain)
	require.NoError(t, err)
	sum := sha256.Sum256(plain)
	name, media, size, wrapped := "bond.pdf", "application/pdf", int64(len(plain)), string(key.Wrapped())
	clean := domauth.ContentVersion{ID: uuid.New(), TenantID: tenant, SectionID: section.ID, ObjectKey: "tenants/t/v",
		ContentHash: hex.EncodeToString(sum[:]), FileName: &name, MediaType: &media, SizeBytes: &size, ScanState: domauth.ScanClean,
		WrappedDataKey: &wrapped, BoundVersionID: &bound}
	reason := "a virus was found"
	blocked := clean
	blocked.ID, blocked.ScanState, blocked.ScanReason = uuid.New(), domauth.ScanInfected, &reason

	tenders, store := lifecyclemocks.NewMockTenderAccess(ctrl), authoringmocks.NewMockReadStore(ctrl)
	objects, keys := mocks.NewMockObjectStore(ctrl), mocks.NewMockKeyService(ctrl)
	tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender}, nil).AnyTimes()
	store.EXPECT().Section(gomock.Any(), tenant, tender, section.ID).Return(section, nil).AnyTimes()
	store.EXPECT().Deliverable(gomock.Any(), tenant, tender, section.DeliverableID).Return(domauth.Deliverable{}, nil).AnyTimes()
	store.EXPECT().LatestKTI(gomock.Any(), tenant, tender).Return(nil, nil).AnyTimes()
	store.EXPECT().ContentVersion(gomock.Any(), tenant, section.ID, clean.ID).Return(clean, nil).AnyTimes()
	store.EXPECT().ContentVersions(gomock.Any(), tenant, section.ID, gomock.Any(), gomock.Any()).Return([]domauth.ContentVersion{blocked}, nil)
	keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, "content_version", bound, wrapped).Return(source.Unwrap(bound, key.Wrapped()), nil)
	objects.EXPECT().Get(gomock.Any(), clean.ObjectKey, "").Return(io.NopCloser(bytes.NewReader(sealed)), nil)

	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Reads: svcauth.NewReads(svcauth.ReadsDeps{Store: store, Tenders: tenders, Objects: objects, Keys: keys})}),
	})
	require.NoError(t, err)
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders/"+tender.String()+"/sections/"+section.ID.String()+"/versions"+path, nil)
		req.Header.Set("x-tenant-id", tenant.String())
		req.Header.Set("x-user-id", user.String())
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	w := get("/" + clean.ID.String())
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "/api/v1/tenders/"+tender.String()+"/sections/"+section.ID.String()+"/versions/"+clean.ID.String()+"/content",
		body["download_url"])
	assert.Contains(t, body, "expires_at")
	assert.Nil(t, body["expires_at"])
	assert.Equal(t, "clean", body["scan_state"])
	assert.Nil(t, body["scan_reason"])

	w = get("/" + clean.ID.String() + "/content")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, string(plain), w.Body.String())
	assert.Equal(t, "application/pdf", w.Header().Get("Content-Type"))
	assert.Equal(t, strconv.Itoa(len(plain)), w.Header().Get("Content-Length"))
	assert.Equal(t, "attachment; filename=bond.pdf", w.Header().Get("Content-Disposition"))

	w = get("")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var list struct {
		Items []map[string]any `json:"items"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
	require.Len(t, list.Items, 1)
	assert.Equal(t, "infected", list.Items[0]["scan_state"])
	assert.Equal(t, reason, list.Items[0]["scan_reason"])
}

func TestReadRouteRefusals(t *testing.T) {
	d := "/tenders/{tender_id}/deliverables"
	sec := "/tenders/{tender_id}/sections/{section_id}"
	serveRefusals(t, slices.Concat(
		family(http.MethodGet, d, false, false),
		family(http.MethodGet, d+"/{deliverable_id}", false, false),
		family(http.MethodGet, d+"/{deliverable_id}/sections", false, false),
		family(http.MethodGet, sec, false, false),
		family(http.MethodGet, sec+"/versions", false, false),
		family(http.MethodGet, sec+"/versions/{version_id}", false, false),
		family(http.MethodGet, sec+"/versions/{version_id}/content", false, false),
		[]refusal{
			invalid("a Deliverable list in no state", http.MethodGet, d, "?state=ajar", "", "state"),
			invalid("a Deliverable list with a Stage that is no id", http.MethodGet, d, "?stage_id=x", "", "stage_id"),
			invalid("a Deliverable list with a limit out of range", http.MethodGet, d, "?limit=101", "", "limit"),
			badCursor(d),
			invalid("a Section list with a limit out of range", http.MethodGet, d+"/{deliverable_id}/sections", "?limit=0", "", "limit"),
			badCursor(d + "/{deliverable_id}/sections"),
			invalid("a version list with a limit out of range", http.MethodGet, sec+"/versions", "?limit=0", "", "limit"),
			badCursor(sec + "/versions"),
			invalid("a work list for no step", http.MethodGet, "/deliverable-work-items", "?step=audit", "", "step"),
			invalid("a work list with a limit of 0", http.MethodGet, "/deliverable-work-items", "?limit=0", "", "limit"),
			invalid("a work list with a limit of 101", http.MethodGet, "/deliverable-work-items", "?limit=101", "", "limit"),
			invalid("a work list with a negative limit", http.MethodGet, "/deliverable-work-items", "?limit=-1", "", "limit"),
			invalid("a work list with a limit that is no number", http.MethodGet, "/deliverable-work-items", "?limit=abc", "", "limit"),
			badCursor("/deliverable-work-items"),
		},
	))
}

func TestVersionsRoute_CursorTheRouteNeverIssued_AnswersInvalidCursor(t *testing.T) {
	versions := "/tenders/{tender_id}/sections/{section_id}/versions"
	cursor := func(name string, n int) refusal {
		return refusal{name: name, method: http.MethodGet, path: at(versions, "") + "?cursor=" + web.EncodeOffset(n),
			status: http.StatusBadRequest, code: "INVALID_CURSOR"}
	}
	serveRefusals(t, []refusal{
		cursor("a cursor of 0", 0),
		cursor("a cursor of 4294967296", 1<<32),
		cursor("a cursor of 2147483648", 1<<31),
	})
}

func TestSectionsRoute_CursorAboveInt32_AnswersInvalidCursor(t *testing.T) {
	sections := "/tenders/{tender_id}/deliverables/{deliverable_id}/sections"
	serveRefusals(t, []refusal{
		{name: "a cursor of 4294967296", method: http.MethodGet, path: at(sections, "") + "?cursor=" + web.EncodeOffset(1<<32),
			status: http.StatusBadRequest, code: "INVALID_CURSOR"},
	})
}

func TestStepNamesAndEmptyIDLists(t *testing.T) {
	assert.Equal(t, "", stepName(0), "a tier no step names has no name")
	assert.Equal(t, []uuid.UUID{}, nonNil(nil), "a list with no ids answers an empty list, not null")
	id := uuid.New()
	assert.Equal(t, []uuid.UUID{id}, nonNil([]uuid.UUID{id}))
}

func TestSectionJSON_NoContentVersion_WritesCurrentVersionNull(t *testing.T) {
	t.Parallel()
	out := sectionJSON(svcauth.SectionView{ID: uuid.New()})

	raw, err := json.Marshal(out)
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))
	value, present := body["current_version"]
	assert.True(t, present, "the key is written before the first submission")
	assert.Nil(t, value)
}

func TestDeliverableRoute_ServedByTheReads_AnswersTheOutcomeOfTheRow(t *testing.T) {
	t.Parallel()
	storeDown := errors.New("deliverable read failed")
	cases := []struct {
		name       string
		wire       func(tenders *lifecyclemocks.MockTenderAccess, reads *authoringmocks.MockReadStore, tenant, tender, deliverable uuid.UUID)
		wantStatus int
		wantCode   string
	}{
		{
			name: "an unknown Tender answers TENDER_NOT_FOUND and reads no Deliverable",
			wire: func(tenders *lifecyclemocks.MockTenderAccess, _ *authoringmocks.MockReadStore, tenant, tender, _ uuid.UUID) {
				tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).DoAndReturn(
					func(_ context.Context, id identity.Identity, _ uuid.UUID, _ access.Level, _ bool) (lifecycle.Tender, error) {
						assert.Equal(t, tenant, id.TenantID)
						return lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, "")
					})
			},
			wantStatus: http.StatusNotFound, wantCode: "TENDER_NOT_FOUND",
		},
		{
			name: "a restricted Tender the caller holds no grant on answers TENDER_NOT_FOUND",
			wire: func(tenders *lifecyclemocks.MockTenderAccess, _ *authoringmocks.MockReadStore, _, tender, _ uuid.UUID) {
				tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
			},
			wantStatus: http.StatusNotFound, wantCode: "TENDER_NOT_FOUND",
		},
		{
			name: "an unavailable Tender ACL peer answers TENDER_ACL_UNAVAILABLE",
			wire: func(tenders *lifecyclemocks.MockTenderAccess, _ *authoringmocks.MockReadStore, _, tender, _ uuid.UUID) {
				tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).Return(lifecycle.Tender{}, errcode.New(errcode.TenderACLUnavailable, ""))
			},
			wantStatus: http.StatusServiceUnavailable, wantCode: "TENDER_ACL_UNAVAILABLE",
		},
		{
			name: "a failed Tender load answers INTERNAL_ERROR",
			wire: func(tenders *lifecyclemocks.MockTenderAccess, _ *authoringmocks.MockReadStore, _, tender, _ uuid.UUID) {
				tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).Return(lifecycle.Tender{}, storeDown)
			},
			wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR",
		},
		{
			name: "a Deliverable of another tenant is read under the caller's tenant and answers DELIVERABLE_NOT_FOUND",
			wire: func(tenders *lifecyclemocks.MockTenderAccess, reads *authoringmocks.MockReadStore, tenant, tender, deliverable uuid.UUID) {
				tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender, State: lifecycle.StateActive}, nil)
				reads.EXPECT().Deliverable(gomock.Any(), tenant, tender, deliverable).Return(domauth.Deliverable{}, domauth.ErrNotFound)
			},
			wantStatus: http.StatusNotFound, wantCode: "DELIVERABLE_NOT_FOUND",
		},
		{
			name: "a failed Deliverable read answers INTERNAL_ERROR",
			wire: func(tenders *lifecyclemocks.MockTenderAccess, reads *authoringmocks.MockReadStore, tenant, tender, deliverable uuid.UUID) {
				tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender, State: lifecycle.StateActive}, nil)
				reads.EXPECT().Deliverable(gomock.Any(), tenant, tender, deliverable).Return(domauth.Deliverable{}, storeDown)
			},
			wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR",
		},
		{
			name: "a failed section-count query answers INTERNAL_ERROR",
			wire: func(tenders *lifecyclemocks.MockTenderAccess, reads *authoringmocks.MockReadStore, tenant, tender, deliverable uuid.UUID) {
				tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender, State: lifecycle.StateActive}, nil)
				reads.EXPECT().Deliverable(gomock.Any(), tenant, tender, deliverable).Return(domauth.Deliverable{ID: deliverable, TenantID: tenant, TenderID: tender}, nil)
				reads.EXPECT().SectionCounts(gomock.Any(), tenant, tender, []uuid.UUID{deliverable}).Return(nil, storeDown)
			},
			wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			tenders, reads := lifecyclemocks.NewMockTenderAccess(ctrl), authoringmocks.NewMockReadStore(ctrl)
			tenant, tender, deliverable := uuid.New(), uuid.New(), uuid.New()
			tc.wire(tenders, reads, tenant, tender, deliverable)
			router, err := web.NewRouter(web.Config{
				Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
				AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
				Routes: Routes(Services{Reads: svcauth.NewReads(svcauth.ReadsDeps{Store: reads, Tenders: tenders})}),
			})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders/"+tender.String()+"/deliverables/"+deliverable.String(), nil)
			req.Header.Set("x-tenant-id", tenant.String())
			req.Header.Set("x-user-id", uuid.NewString())
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			var body map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			assert.Equal(t, tc.wantCode, body["errorCode"])
		})
	}
}

// serveWorkItems sends a work list request, as a caller of no department, through the real router over the Reads
// service; the engine cannot be read, so the list is the department list.
func serveWorkItems(t *testing.T, query string, wire func(reads *authoringmocks.MockReadStore, tenant uuid.UUID)) (int, map[string]any) {
	t.Helper()
	ctrl := gomock.NewController(t)
	engine, reads := lifecyclemocks.NewMockWorkflowEngine(ctrl), authoringmocks.NewMockReadStore(ctrl)
	engine.EXPECT().WorkListSteps(gomock.Any(), gomock.Any()).Return(nil, false, errors.New("engine unreachable"))
	tenant := uuid.New()
	wire(reads, tenant)
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Reads: svcauth.NewReads(svcauth.ReadsDeps{Store: reads, Engine: engine})}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/deliverable-work-items"+query, nil)
	req.Header.Set("x-tenant-id", tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), w.Body.String())
	return w.Code, body
}

func TestWorkItemsRoute_LimitGiven_PagesBySize(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		query     string
		available int
		wantItems int
	}{
		{name: "a limit of 1 lists one item", query: "?limit=1", available: 3, wantItems: 1},
		{name: "a limit of 100 lists a hundred items", query: "?limit=100", available: 101, wantItems: 100},
		{name: "no limit lists fifty items", query: "", available: 51, wantItems: 50},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, body := serveWorkItems(t, tc.query, func(reads *authoringmocks.MockReadStore, tenant uuid.UUID) {
				candidates := make([]portauth.WorkCandidate, tc.available)
				for i := range candidates {
					candidates[i] = portauth.WorkCandidate{Deliverable: domauth.Deliverable{ID: uuid.New(), TenderID: uuid.New(), State: domauth.DeliverableInPreparation}}
				}
				reads.EXPECT().AwaitingByDepartments(gomock.Any(), tenant, gomock.Any(), gomock.Any()).Return(candidates, nil)
				reads.EXPECT().Sections(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
			})

			require.Equal(t, http.StatusOK, status)
			assert.Len(t, body["items"], tc.wantItems)
			assert.NotNil(t, body["next_cursor"], "more items remain than the page holds")
		})
	}
}

func TestWorkItemsRoute_ReadFails_Returns500(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		wire func(reads *authoringmocks.MockReadStore, tenant uuid.UUID)
	}{
		{
			name: "a failed department read",
			wire: func(reads *authoringmocks.MockReadStore, tenant uuid.UUID) {
				reads.EXPECT().AwaitingByDepartments(gomock.Any(), tenant, gomock.Any(), gomock.Any()).Return(nil, errors.New("department read failed"))
			},
		},
		{
			name: "a failed Section read",
			wire: func(reads *authoringmocks.MockReadStore, tenant uuid.UUID) {
				reads.EXPECT().AwaitingByDepartments(gomock.Any(), tenant, gomock.Any(), gomock.Any()).Return([]portauth.WorkCandidate{
					{Deliverable: domauth.Deliverable{ID: uuid.New(), TenderID: uuid.New(), State: domauth.DeliverableInPreparation}},
				}, nil)
				reads.EXPECT().Sections(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("section read failed"))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, body := serveWorkItems(t, "", tc.wire)

			require.Equal(t, http.StatusInternalServerError, status)
			assert.Equal(t, "INTERNAL_ERROR", body["errorCode"])
			assert.NotContains(t, body, "items")
		})
	}
}

func TestWorkItemsRoute_ApproveItem_CarriesTheArtifactAndOtherItemsNull(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	engine, reads, artifacts := lifecyclemocks.NewMockWorkflowEngine(ctrl), authoringmocks.NewMockReadStore(ctrl), authoringmocks.NewMockArtifacts(ctrl)
	engine.EXPECT().WorkListSteps(gomock.Any(), gomock.Any()).Return(nil, false, errors.New("engine unreachable"))
	tenant := uuid.New()
	approving := domauth.Deliverable{ID: uuid.MustParse("00000000-0000-7000-8000-000000000001"), TenderID: uuid.New(), State: domauth.DeliverableAwaitingApproval}
	preparing := domauth.Deliverable{ID: uuid.MustParse("00000000-0000-7000-8000-000000000002"), TenderID: uuid.New(), State: domauth.DeliverableInPreparation}
	reads.EXPECT().AwaitingByDepartments(gomock.Any(), tenant, gomock.Any(), gomock.Any()).Return([]portauth.WorkCandidate{
		{Deliverable: approving}, {Deliverable: preparing}}, nil)
	reads.EXPECT().Sections(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	rendered := portauth.ArtifactSummary{ID: uuid.New(), State: "rendered", RenderedHash: "abc", RenderedAt: time.Date(2026, 12, 1, 9, 30, 0, 123000000, time.UTC)}
	artifacts.EXPECT().Live(gomock.Any(), tenant, []uuid.UUID{approving.ID}).Return(map[uuid.UUID]portauth.ArtifactSummary{approving.ID: rendered}, nil)
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Reads: svcauth.NewReads(svcauth.ReadsDeps{Store: reads, Engine: engine, Artifacts: artifacts})}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/deliverable-work-items", nil)
	req.Header.Set("x-tenant-id", tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Items []map[string]any `json:"items"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Len(t, body.Items, 2)
	assert.Equal(t, map[string]any{"id": rendered.ID.String(), "state": "rendered", "rendered_hash": "abc", "rendered_at": "2026-12-01T09:30:00.123Z"},
		body.Items[0]["artifact"])
	assert.Contains(t, body.Items[1], "artifact", "the key is present for every item")
	assert.Nil(t, body.Items[1]["artifact"])
}

func TestOutcomeJSONCarriesTheWaiverReasonOnlyWhenThereIsOne(t *testing.T) {
	waiver := uuid.New()
	cases := []struct {
		name    string
		outcome domauth.ReviewOutcome
		want    any
		present bool
	}{
		{name: "an outcome made while the rule was off", outcome: domauth.ReviewOutcome{TwoPersonRuleWaiverID: &waiver, TwoPersonRuleOffReason: new("on leave")},
			want: "on leave", present: true},
		{name: "an outcome made while the rule was on", outcome: domauth.ReviewOutcome{}},
		{name: "an outcome whose waiver reason was erased", outcome: domauth.ReviewOutcome{TwoPersonRuleWaiverID: &waiver}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, present := OutcomeJSON(tc.outcome)["two_person_rule_off_reason"]

			assert.Equal(t, tc.present, present)
			assert.Equal(t, tc.want, got)
		})
	}
}
