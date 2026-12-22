package authoring

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
)

func TestSectionRouteRefusals(t *testing.T) {
	draft := "/tenders/{tender_id}/sections/{section_id}/draft"
	versions := "/tenders/{tender_id}/sections/{section_id}/versions"
	serveRefusals(t, slices.Concat(
		family(http.MethodGet, draft, false, false),
		family(http.MethodPut, draft, true, false),
		family(http.MethodDelete, draft, false, false),
		family(http.MethodPost, versions, true, true),
		[]refusal{
			invalid("a draft save with no text", http.MethodPut, draft, "", `{"record_version":0}`, "text"),
			invalid("a draft save with a control character", http.MethodPut, draft, "", `{"text":"a\u0000b","record_version":0}`, "text"),
			{name: "a draft save over the length bound", method: http.MethodPut, path: at(draft, ""), status: http.StatusRequestEntityTooLarge,
				code: "PAYLOAD_TOO_LARGE", body: `{"text":"` + strings.Repeat("a", draftMaxRunes+1) + `","record_version":0}`, headers: jsonKey},
			invalid("a draft save with no record version", http.MethodPut, draft, "", `{"text":"x"}`, "record_version"),
			invalid("a draft save with a negative record version", http.MethodPut, draft, "", `{"text":"x","record_version":-1}`, "record_version"),
			invalid("a draft discard with no record version", http.MethodDelete, draft, "", ``, "record_version"),
			invalid("a draft discard with a record version that is no number", http.MethodDelete, draft, "?record_version=abc", ``, "record_version"),
			invalid("a draft discard with a fractional record version", http.MethodDelete, draft, "?record_version=1.5", ``, "record_version"),
			invalid("a draft discard with a record version above int64", http.MethodDelete, draft, "?record_version=9223372036854775808", ``, "record_version"),
			invalid("a submission with no Section record version", http.MethodPost, versions, "", `{"source":"draft","draft_record_version":1}`, "section_record_version", jsonKey...),
			invalid("a submission from neither draft nor generation", http.MethodPost, versions, "", `{"source":"memory","section_record_version":1}`, "source", jsonKey...),
			invalid("a submission from a draft with no draft version", http.MethodPost, versions, "", `{"source":"draft","section_record_version":1}`, "draft_record_version", jsonKey...),
			invalid("a submission from a generation with no id", http.MethodPost, versions, "", `{"source":"generation","section_record_version":1}`, "generation_id", jsonKey...),
			invalid("a submission from a generation whose id is 65 characters", http.MethodPost, versions, "",
				`{"source":"generation","section_record_version":1,"generation_id":"`+strings.Repeat("g", 65)+`"}`, "generation_id", jsonKey...),
		},
	))
}

func TestSaveDraftRoute_ServedByTheService_AnswersTheOutcomeOfTheRow(t *testing.T) {
	t.Parallel()
	savedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	storeDown := errors.New("stage instance read failed")
	cases := []struct {
		name       string
		body       string
		holder     func(cache *mocks.MockCache, reads *authoringmocks.MockReadStore, key string, stage uuid.UUID)
		store      func(store *authoringmocks.MockStore, tenant, section, user uuid.UUID)
		wantStatus int
		wantCode   string
	}{
		{
			name: "empty text with a valid record version is saved as an empty draft",
			body: `{"text":"","record_version":0}`,
			holder: func(cache *mocks.MockCache, _ *authoringmocks.MockReadStore, key string, _ uuid.UUID) {
				cache.EXPECT().Get(gomock.Any(), key).Return([]byte{byte(domauth.TierPrepare)}, true)
			},
			store: func(store *authoringmocks.MockStore, tenant, section, user uuid.UUID) {
				store.EXPECT().InsertDraft(gomock.Any(), domauth.Draft{TenantID: tenant, SectionID: section, SavedBy: user, Protected: "protected"}).Return(
					domauth.Draft{TenantID: tenant, SectionID: section, SavedBy: user, Protected: "protected", RecordVersion: 1, UpdatedAt: savedAt}, true, nil)
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "a failed read of the stage instance on a holder cache miss answers INTERNAL_ERROR and writes nothing",
			body: `{"text":"x","record_version":0}`,
			holder: func(cache *mocks.MockCache, reads *authoringmocks.MockReadStore, key string, stage uuid.UUID) {
				cache.EXPECT().Get(gomock.Any(), key).Return(nil, false)
				reads.EXPECT().StageInstance(gomock.Any(), gomock.Any(), stage).Return(nil, storeDown)
			},
			store:      func(*authoringmocks.MockStore, uuid.UUID, uuid.UUID, uuid.UUID) {},
			wantStatus: http.StatusInternalServerError,
			wantCode:   "INTERNAL_ERROR",
		},
		{
			name: "a text of exactly the bound is saved",
			body: `{"text":"` + strings.Repeat("a", draftMaxRunes) + `","record_version":0}`,
			holder: func(cache *mocks.MockCache, _ *authoringmocks.MockReadStore, key string, _ uuid.UUID) {
				cache.EXPECT().Get(gomock.Any(), key).Return([]byte{byte(domauth.TierPrepare)}, true)
			},
			store: func(store *authoringmocks.MockStore, tenant, section, user uuid.UUID) {
				store.EXPECT().InsertDraft(gomock.Any(), gomock.Any()).Return(
					domauth.Draft{TenantID: tenant, SectionID: section, SavedBy: user, Protected: "protected", RecordVersion: 1, UpdatedAt: savedAt}, true, nil)
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "a Stage with no live instance has no step holder",
			body: `{"text":"x","record_version":0}`,
			holder: func(cache *mocks.MockCache, reads *authoringmocks.MockReadStore, key string, stage uuid.UUID) {
				cache.EXPECT().Get(gomock.Any(), key).Return(nil, false)
				reads.EXPECT().StageInstance(gomock.Any(), gomock.Any(), stage).Return(nil, nil)
				cache.EXPECT().Set(gomock.Any(), key, gomock.Any(), gomock.Any()).AnyTimes()
			},
			store:      func(*authoringmocks.MockStore, uuid.UUID, uuid.UUID, uuid.UUID) {},
			wantStatus: http.StatusForbidden,
			wantCode:   "NOT_STEP_HOLDER",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var sent struct{ Text string }
			require.NoError(t, json.Unmarshal([]byte(tc.body), &sent))
			ctrl := gomock.NewController(t)
			tx := mocks.NewMockTransactor(ctrl)
			tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
			store, reads, tenders := authoringmocks.NewMockStore(ctrl), authoringmocks.NewMockReadStore(ctrl), lifecyclemocks.NewMockTenderAccess(ctrl)
			cache, crypto := mocks.NewMockCache(ctrl), mocks.NewMockEncrypter(ctrl)
			tenant, user, tender, department := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			deliverable := domauth.Deliverable{
				ID: uuid.New(), TenantID: tenant, TenderID: tender, StageID: uuid.New(), OwningDepartmentID: department,
				State: domauth.DeliverableInPreparation,
			}
			section := domauth.Section{
				ID: uuid.New(), TenantID: tenant, TenderID: tender, DeliverableID: deliverable.ID,
				State: domauth.SectionDrafting, Tiers: []domauth.Tier{domauth.TierPrepare},
			}
			tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelEdit, true).DoAndReturn(
				func(_ context.Context, id identity.Identity, _ uuid.UUID, _ access.Level, _ bool) (lifecycle.Tender, error) {
					require.Equal(t, tenant, id.TenantID)
					return lifecycle.Tender{ID: tender, State: lifecycle.StateActive}, nil
				})
			reads.EXPECT().Section(gomock.Any(), tenant, tender, section.ID).Return(section, nil)
			reads.EXPECT().Deliverable(gomock.Any(), tenant, tender, deliverable.ID).Return(deliverable, nil)
			tc.holder(cache, reads, svcauth.StepHolderKey(tenant, deliverable.ID, user), deliverable.StageID)
			if tc.wantStatus == http.StatusOK {
				crypto.EXPECT().Encrypt(gomock.Any(), tenant, "section_draft", section.ID, []byte(sent.Text)).Return("protected", nil)
			}
			tc.store(store, tenant, section.ID, user)
			svc := svcauth.New(svcauth.Deps{Tx: tx, Store: store, Reads: reads, Tenders: tenders, Cache: cache, Crypto: crypto})
			router, err := web.NewRouter(web.Config{
				Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
				AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
				Routes: Routes(Services{Authoring: svc}),
			})
			require.NoError(t, err)
			path := "/api/v1/tenders/" + tender.String() + "/sections/" + section.ID.String() + "/draft"
			req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(tc.body))
			req.Header.Set("x-tenant-id", tenant.String())
			req.Header.Set("x-user-id", user.String())
			req.Header.Set("x-departments", department.String()+":preparator")
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			var body map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			if tc.wantCode != "" {
				assert.Equal(t, tc.wantCode, body["errorCode"])
				return
			}
			assert.Equal(t, sent.Text, body["text"])
			assert.EqualValues(t, 1, body["record_version"])
			assert.Equal(t, section.ID.String(), body["section_id"])
			assert.Equal(t, user.String(), body["saved_by_subject_id"])
		})
	}
}

// authoringGetDraftWiring holds the fakes and rows one GET draft case scripts: a call a case does not expect fails the test.
type authoringGetDraftWiring struct {
	tenders      *lifecyclemocks.MockTenderAccess
	reads        *authoringmocks.MockReadStore
	store        *authoringmocks.MockStore
	crypto       *mocks.MockEncrypter
	tenant       uuid.UUID
	callerTenant uuid.UUID
	tender       uuid.UUID
	section      domauth.Section
	deliverable  domauth.Deliverable
	draft        domauth.Draft
}

func (w *authoringGetDraftWiring) loadsTender() {
	w.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), w.tender, access.LevelEdit, true).Return(lifecycle.Tender{ID: w.tender, State: lifecycle.StateActive}, nil)
}

func (w *authoringGetDraftWiring) readsSection() {
	w.reads.EXPECT().Section(gomock.Any(), w.callerTenant, w.tender, w.section.ID).Return(w.section, nil)
}

func (w *authoringGetDraftWiring) readsDeliverable() {
	w.reads.EXPECT().Deliverable(gomock.Any(), w.callerTenant, w.tender, w.deliverable.ID).Return(w.deliverable, nil)
}

func (w *authoringGetDraftWiring) readsDraft() {
	w.store.EXPECT().Draft(gomock.Any(), w.callerTenant, w.section.ID).Return(w.draft, nil)
}

func TestDraftRoute_ServedByTheService_AnswersTheOutcomeOfTheRow(t *testing.T) {
	t.Parallel()
	storeDown := errors.New("store read failed")
	cases := []struct {
		name        string
		otherTenant bool
		wire        func(w *authoringGetDraftWiring)
		wantStatus  int
		wantCode    string
	}{
		{
			name: "a Tender id that is no Tender answers TENDER_NOT_FOUND and reads nothing else",
			wire: func(w *authoringGetDraftWiring) {
				w.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), w.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
			},
			wantStatus: http.StatusNotFound, wantCode: "TENDER_NOT_FOUND",
		},
		{
			name: "an unavailable department catalogue answers DEPARTMENTS_UNAVAILABLE and reads nothing else",
			wire: func(w *authoringGetDraftWiring) {
				w.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), w.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(errcode.DepartmentsUnavailable, ""))
			},
			wantStatus: http.StatusServiceUnavailable, wantCode: "DEPARTMENTS_UNAVAILABLE",
		},
		{
			name: "a Section that is no Section of the Tender answers SECTION_NOT_FOUND and reads no draft",
			wire: func(w *authoringGetDraftWiring) {
				w.loadsTender()
				w.reads.EXPECT().Section(gomock.Any(), w.callerTenant, w.tender, w.section.ID).Return(domauth.Section{}, domauth.ErrNotFound)
			},
			wantStatus: http.StatusNotFound, wantCode: "SECTION_NOT_FOUND",
		},
		{
			name:        "a Section id of another tenant answers SECTION_NOT_FOUND and reads no draft",
			otherTenant: true,
			wire: func(w *authoringGetDraftWiring) {
				w.loadsTender()
				w.reads.EXPECT().Section(gomock.Any(), w.callerTenant, w.tender, w.section.ID).DoAndReturn(
					func(_ context.Context, tenant, _, _ uuid.UUID) (domauth.Section, error) {
						if tenant != w.section.TenantID {
							return domauth.Section{}, domauth.ErrNotFound
						}
						return w.section, nil
					})
			},
			wantStatus: http.StatusNotFound, wantCode: "SECTION_NOT_FOUND",
		},
		{
			name: "a draft that cannot be decrypted answers ENCRYPTION_UNAVAILABLE with no text",
			wire: func(w *authoringGetDraftWiring) {
				w.loadsTender()
				w.readsSection()
				w.readsDeliverable()
				w.readsDraft()
				w.crypto.EXPECT().Decrypt(gomock.Any(), w.callerTenant, gomock.Any()).Return(nil, errcode.New(errcode.EncryptionUnavailable, ""))
			},
			wantStatus: http.StatusServiceUnavailable, wantCode: "ENCRYPTION_UNAVAILABLE",
		},
		{
			name: "a failed Tender read answers INTERNAL_ERROR",
			wire: func(w *authoringGetDraftWiring) {
				w.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), w.tender, access.LevelEdit, true).Return(lifecycle.Tender{}, storeDown)
			},
			wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR",
		},
		{
			name: "a failed Section read answers INTERNAL_ERROR",
			wire: func(w *authoringGetDraftWiring) {
				w.loadsTender()
				w.reads.EXPECT().Section(gomock.Any(), w.callerTenant, w.tender, w.section.ID).Return(domauth.Section{}, storeDown)
			},
			wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR",
		},
		{
			name: "a failed Deliverable read answers INTERNAL_ERROR",
			wire: func(w *authoringGetDraftWiring) {
				w.loadsTender()
				w.readsSection()
				w.reads.EXPECT().Deliverable(gomock.Any(), w.callerTenant, w.tender, w.deliverable.ID).Return(domauth.Deliverable{}, storeDown)
			},
			wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR",
		},
		{
			name: "a failed draft read answers INTERNAL_ERROR with no text",
			wire: func(w *authoringGetDraftWiring) {
				w.loadsTender()
				w.readsSection()
				w.readsDeliverable()
				w.store.EXPECT().Draft(gomock.Any(), w.callerTenant, w.section.ID).Return(domauth.Draft{}, storeDown)
			},
			wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			w := &authoringGetDraftWiring{
				tenders: lifecyclemocks.NewMockTenderAccess(ctrl), reads: authoringmocks.NewMockReadStore(ctrl),
				store: authoringmocks.NewMockStore(ctrl), crypto: mocks.NewMockEncrypter(ctrl),
				tenant: uuid.New(), tender: uuid.New(),
			}
			w.callerTenant = w.tenant
			if tc.otherTenant {
				w.callerTenant = uuid.New()
			}
			w.deliverable = domauth.Deliverable{ID: uuid.New(), TenantID: w.tenant, TenderID: w.tender, StageID: uuid.New(), OwningDepartmentID: uuid.New(), State: domauth.DeliverableInPreparation}
			w.section = domauth.Section{ID: uuid.New(), TenantID: w.tenant, TenderID: w.tender, DeliverableID: w.deliverable.ID, State: domauth.SectionDrafting}
			w.draft = domauth.Draft{TenantID: w.tenant, SectionID: w.section.ID, SavedBy: uuid.New(), Protected: "protected", RecordVersion: 1}
			tc.wire(w)
			svc := svcauth.New(svcauth.Deps{Reads: w.reads, Store: w.store, Tenders: w.tenders, Crypto: w.crypto})
			router, err := web.NewRouter(web.Config{
				Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
				AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
				Routes: Routes(Services{Authoring: svc}),
			})
			require.NoError(t, err)
			path := "/api/v1/tenders/" + w.tender.String() + "/sections/" + w.section.ID.String() + "/draft"
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("x-tenant-id", w.callerTenant.String())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", identity.RoleTenderAdmin)
			rec := httptest.NewRecorder()

			router.ServeHTTP(rec, req)

			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			var body map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, tc.wantCode, body["errorCode"])
			assert.NotContains(t, body, "text", "a refusal carries no draft text")
		})
	}
}
