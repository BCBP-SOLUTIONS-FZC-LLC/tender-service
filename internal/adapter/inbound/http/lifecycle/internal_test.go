package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

const (
	delegation = "cluster.local/ns/delegation/sa/delegation"
	operator   = "cluster.local/ns/ops/sa/tooling"
	router     = "cluster.local/ns/notification/sa/notification-router"
	dispatcher = "cluster.local/ns/notification/sa/notification-dispatcher"
	reporting  = "cluster.local/ns/tender-app/sa/tender-reporting"
)

func internalAPI(t *testing.T) (*lifecyclemocks.MockStore, *mocks.MockOutbox, http.Handler) {
	t.Helper()
	store, out, _, h := internalAPIWithGrants(t)
	return store, out, h
}

func internalAPIWithGrants(t *testing.T) (*lifecyclemocks.MockStore, *mocks.MockOutbox, *mocks.MockGrants, http.Handler) {
	t.Helper()
	ctrl := gomock.NewController(t)
	store, out, grants := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockOutbox(ctrl), mocks.NewMockGrants(ctrl)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "dev", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{
			Internal: svclc.NewInternal(tx, store, out, grants),
			Callers: Callers{
				Delegation: delegation, Operator: operator, NotificationRouter: router, NotificationDispatcher: dispatcher,
			},
		}),
	})
	require.NoError(t, err)
	return store, out, grants, r
}

func callInternal(h http.Handler, method, path, tenant, principal string) *httptest.ResponseRecorder {
	return callInternalAs(h, method, path, tenant, principal, "iam-system")
}

func callInternalAs(h http.Handler, method, path, tenant, principal, system string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("x-tenant-id", tenant)
	req.Header.Set("x-user-id", system)
	req.Header.Set("x-tenant-roles", system)
	req.Header.Set("x-forwarded-client-cert", `By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://`+principal)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestTenderExists(t *testing.T) {
	store, _, h := internalAPI(t)
	tenant, tender := uuid.New(), uuid.New()
	store.EXPECT().Exists(gomock.Any(), tenant, tender).Return(true, false, nil)
	base := "/api/v1/internal/tenants/" + tenant.String() + "/tenders/"

	w := callInternal(h, http.MethodGet, base+tender.String()+"/exists", tenant.String(), delegation)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, `{"exists":true,"live":false}`, w.Body.String(), "a terminal Tender exists and is not live")

	w = callInternal(h, http.MethodGet, base+"not-a-uuid/exists", tenant.String(), delegation)
	assert.JSONEq(t, `{"exists":false,"live":false}`, w.Body.String(), "a malformed id does not exist")

	w = callInternal(h, http.MethodGet, base+tender.String()+"/exists", tenant.String(), operator)
	assert.Equal(t, http.StatusForbidden, w.Code, "only the Delegation Service is admitted")
}

func contextTender(tenant uuid.UUID, restricted bool) lifecycle.Tender {
	deadline := time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC)
	name := "Gulf Roads Authority"
	return lifecycle.Tender{
		ID: uuid.New(), TenantID: tenant, State: lifecycle.StateActive, Title: "Bridge works", ClientName: &name,
		Restricted: restricted, SubmissionDeadline: &deadline,
	}
}

func callContext(h http.Handler, tenant, tender uuid.UUID, query, principal, system string) *httptest.ResponseRecorder {
	path := "/api/v1/internal/tenants/" + tenant.String() + "/tenders/" + tender.String() + "/notification-context" + query
	return callInternalAs(h, http.MethodGet, path, tenant.String(), principal, system)
}

func TestNotificationContextAnswersTheDetailsOfAnUnrestrictedTender(t *testing.T) {
	store, _, _, h := internalAPIWithGrants(t)
	tenant := uuid.New()
	tender := contextTender(tenant, false)
	store.EXPECT().Get(gomock.Any(), tenant, tender.ID).Return(tender, nil).Times(2)

	for _, principal := range []string{router, dispatcher} {
		w := callContext(h, tenant, tender.ID, "", principal, "notification-system")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.JSONEq(t, `{"tender_id":"`+tender.ID.String()+`","state":"active","restricted":false,
			"submission_deadline":"2026-12-20T09:30:00Z","deep_link_path":"/tenders/`+tender.ID.String()+`",
			"details_withheld":false,"title":"Bridge works","client_name":"Gulf Roads Authority"}`, w.Body.String(), principal)
	}
}

func TestNotificationContextOfARestrictedTender(t *testing.T) {
	user := uuid.New()
	tests := []struct {
		name     string
		query    string
		grant    *access.Grant
		withheld bool
	}{
		{name: "a person with a view grant", query: "?user_id=" + user.String(), grant: &access.Grant{Level: access.LevelView}},
		{name: "a person with no grant", query: "?user_id=" + user.String(), grant: &access.Grant{}, withheld: true},
		{name: "no person", query: "", withheld: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, _, grants, h := internalAPIWithGrants(t)
			tenant := uuid.New()
			tender := contextTender(tenant, true)
			store.EXPECT().Get(gomock.Any(), tenant, tender.ID).Return(tender, nil)
			if tt.grant != nil {
				grants.EXPECT().Check(gomock.Any(), tenant, tender.ID, user, false).Return(*tt.grant, nil)
			}

			w := callContext(h, tenant, tender.ID, tt.query, router, "notification-system")

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var body map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			assert.Equal(t, true, body["restricted"])
			assert.Equal(t, tt.withheld, body["details_withheld"])
			assert.Equal(t, "/tenders/"+tender.ID.String(), body["deep_link_path"])
			if tt.withheld {
				assert.Contains(t, body, "title", "the withheld fields are present and null")
				assert.Nil(t, body["title"])
				assert.Contains(t, body, "client_name")
				assert.Nil(t, body["client_name"])
				return
			}
			assert.Equal(t, "Bridge works", body["title"])
			assert.Equal(t, "Gulf Roads Authority", body["client_name"])
		})
	}
}

func TestNotificationContextRefusals(t *testing.T) {
	tenant, tender := uuid.New(), uuid.New()
	user := uuid.New()
	t.Run("an unknown Tender", func(t *testing.T) {
		store, _, _, h := internalAPIWithGrants(t)
		store.EXPECT().Get(gomock.Any(), tenant, tender).Return(lifecycle.Tender{}, lifecycle.ErrNotFound)
		w := callContext(h, tenant, tender, "", router, "notification-system")
		assert.Equal(t, http.StatusNotFound, w.Code)
		assert.Contains(t, w.Body.String(), "TENDER_NOT_FOUND")
	})
	t.Run("a Tender id that is not a UUID", func(t *testing.T) {
		_, _, _, h := internalAPIWithGrants(t)
		path := "/api/v1/internal/tenants/" + tenant.String() + "/tenders/not-a-uuid/notification-context"
		w := callInternalAs(h, http.MethodGet, path, tenant.String(), router, "notification-system")
		assert.Equal(t, http.StatusNotFound, w.Code)
		assert.Contains(t, w.Body.String(), "TENDER_NOT_FOUND")
	})
	t.Run("a user_id that is not a UUID", func(t *testing.T) {
		_, _, _, h := internalAPIWithGrants(t)
		w := callContext(h, tenant, tender, "?user_id=not-a-uuid", router, "notification-system")
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "VALIDATION_FAILED")
		assert.Contains(t, w.Body.String(), "user_id")
	})
	t.Run("the grant service is unavailable", func(t *testing.T) {
		store, _, grants, h := internalAPIWithGrants(t)
		restricted := contextTender(tenant, true)
		store.EXPECT().Get(gomock.Any(), tenant, restricted.ID).Return(restricted, nil)
		grants.EXPECT().Check(gomock.Any(), tenant, restricted.ID, user, false).Return(access.Grant{}, errcode.New(errcode.TenderACLUnavailable, ""))
		w := callContext(h, tenant, restricted.ID, "?user_id="+user.String(), router, "notification-system")
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Contains(t, w.Body.String(), "TENDER_ACL_UNAVAILABLE")
	})
	t.Run("a principal that is not admitted", func(t *testing.T) {
		_, _, _, h := internalAPIWithGrants(t)
		for _, principal := range []string{delegation, operator} {
			w := callContext(h, tenant, tender, "", principal, "notification-system")
			assert.Equal(t, http.StatusForbidden, w.Code, principal)
			assert.Contains(t, w.Body.String(), "CALLER_NOT_ADMITTED")
		}
	})
	t.Run("iam-system on the Notification route", func(t *testing.T) {
		_, _, _, h := internalAPIWithGrants(t)
		w := callContext(h, tenant, tender, "", router, "iam-system")
		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Contains(t, w.Body.String(), "IDENTITY_MISSING")
	})
	t.Run("a path tenant that differs from x-tenant-id", func(t *testing.T) {
		_, _, _, h := internalAPIWithGrants(t)
		path := "/api/v1/internal/tenants/" + uuid.NewString() + "/tenders/" + tender.String() + "/notification-context"
		w := callInternalAs(h, http.MethodGet, path, tenant.String(), router, "notification-system")
		assert.Equal(t, http.StatusForbidden, w.Code)
		assert.Contains(t, w.Body.String(), "TENANT_PATH_MISMATCH")
	})
}

func TestOtherInternalRoutesRefuseTheNotificationSystemUser(t *testing.T) {
	_, _, _, h := internalAPIWithGrants(t)
	tenant, tender := uuid.New(), uuid.New()
	base := "/api/v1/internal/tenants/" + tenant.String()

	w := callInternalAs(h, http.MethodGet, base+"/tenders/"+tender.String()+"/exists", tenant.String(), delegation, "notification-system")
	assert.Equal(t, http.StatusUnauthorized, w.Code, "exists admits iam-system only")
	w = callInternalAs(h, http.MethodPost, base+"/restrictions:republish", tenant.String(), operator, "notification-system")
	assert.Equal(t, http.StatusUnauthorized, w.Code, "republish admits iam-system only")
	w = callInternalAs(h, http.MethodGet, base+"/tenders/"+tender.String()+"/exists", tenant.String(), router, "iam-system")
	assert.Equal(t, http.StatusForbidden, w.Code, "a Notification principal is not on the exists allow-list")
}

func TestRestrictionRepublish(t *testing.T) {
	store, out, h := internalAPI(t)
	tenant := uuid.New()
	store.EXPECT().RestrictedForRepublish(gomock.Any(), tenant, uuid.Nil, gomock.Any()).Return(map[uuid.UUID]int64{uuid.New(): 4, uuid.New(): 9}, nil)
	store.EXPECT().GetForUpdate(gomock.Any(), tenant, gomock.Any()).Return(lifecycle.Tender{}, nil).Times(2)
	out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
		assert.Len(t, evs, 2)
		assert.Equal(t, "TenderRestricted", evs[0].Type)
		return nil
	})
	w := callInternal(h, http.MethodPost, "/api/v1/internal/tenants/"+tenant.String()+"/restrictions:republish", tenant.String(), operator)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	var body map[string]int
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, 2, body["tender_count"])
}

func TestInternalRoutesAnswerAStoreFailureAsAServerError(t *testing.T) {
	store, _, h := internalAPI(t)
	tenant, tender := uuid.New(), uuid.New()
	store.EXPECT().Exists(gomock.Any(), tenant, tender).Return(false, false, errors.New("database down"))
	store.EXPECT().RestrictedForRepublish(gomock.Any(), tenant, uuid.Nil, gomock.Any()).Return(nil, errors.New("database down"))
	base := "/api/v1/internal/tenants/" + tenant.String()

	w := callInternal(h, http.MethodGet, base+"/tenders/"+tender.String()+"/exists", tenant.String(), delegation)
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	w = callInternal(h, http.MethodPost, base+"/restrictions:republish", tenant.String(), operator)
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
}

type exportStores struct {
	tenders    *lifecyclemocks.MockExportStore
	authoring  *authoringmocks.MockExportStore
	commercial *commercialmocks.MockExportStore
}

// exportAPI is the router at release phase 2, where the reporting export is registered.
func exportAPI(t *testing.T, phase int) (exportStores, http.Handler) {
	t.Helper()
	ctrl := gomock.NewController(t)
	st := exportStores{lifecyclemocks.NewMockExportStore(ctrl), authoringmocks.NewMockExportStore(ctrl), commercialmocks.NewMockExportStore(ctrl)}
	tx := mocks.NewMockSnapshotRunner(ctrl)
	tx.EXPECT().RunSnapshot(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	st.tenders.EXPECT().SnapshotTime(gomock.Any()).Return(time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC), nil).AnyTimes()
	r, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "dev", DeployedPhase: phase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{
			Reporting: svclc.NewReporting(tx, st.tenders, st.authoring, st.commercial),
			Callers:   Callers{Operator: operator, TenderReporting: reporting},
		}),
	})
	require.NoError(t, err)
	return st, r
}

func callExport(h http.Handler, tenant uuid.UUID, query, principal string) *httptest.ResponseRecorder {
	return callInternal(h, http.MethodGet, "/api/v1/internal/tenants/"+tenant.String()+"/reporting-export"+query, tenant.String(), principal)
}

func TestReportingExportAnswersEachKindWithTheFieldsOfItsSchema(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	id, tender, dept, client := uuid.UUID{1}, uuid.UUID{2}, uuid.UUID{3}, uuid.UUID{4}
	tests := []struct {
		kind  string
		setup func(st exportStores)
		want  string
	}{
		{"tender", func(st exportStores) {
			held := "active"
			value, cur := "1000.50", "AED"
			st.tenders.EXPECT().ExportTenders(gomock.Any(), gomock.Any(), nil, 501).Return([]portlc.ExportTender{{
				ID: id, State: "on_hold", HeldFromState: &held, ClientID: &client, Restricted: true, EstimatedValue: &value,
				EstimatedValueCurrency: &cur, ReceivedAt: at, StateChangedAt: at, SharedDepartmentIDs: []uuid.UUID{dept},
				DepartmentsVersion: 3, ChainSeq: 12,
			}}, nil)
		}, `{"tender_id":"01000000-0000-0000-0000-000000000000","state":"on_hold","held_from_state":"active",
			"client_id":"04000000-0000-0000-0000-000000000000","sector":null,"region":null,"estimated_value":"1000.50",
			"estimated_value_currency":"AED","restricted":true,"bd_owner_user_id":null,
			"shared_department_ids":["03000000-0000-0000-0000-000000000000"],"departments_version":3,
			"received_at":"2026-12-01T09:30:00Z","submission_deadline":null,"state_changed_at":"2026-12-01T09:30:00Z",
			"terminal_at":null,"chain_seq":12}`},
		{"deliverable", func(st exportStores) {
			st.authoring.EXPECT().ExportDeliverables(gomock.Any(), gomock.Any(), nil, 501).Return([]portauth.ExportDeliverable{{
				ID: id, TenderID: tender, StageID: dept, Key: "offer", OwningDepartmentID: dept, State: "in_review",
				OwnerUserID: &client, DueAt: &at, RecordVersion: 4, OccurredAt: at, ChainSeq: 7,
			}}, nil)
		}, `{"tender_id":"02000000-0000-0000-0000-000000000000","deliverable_id":"01000000-0000-0000-0000-000000000000",
			"stage_id":"03000000-0000-0000-0000-000000000000","package_id":null,"deliverable_key":"offer",
			"owning_department_id":"03000000-0000-0000-0000-000000000000","contributing_department_ids":[],"state":"in_review",
			"prepare_node_key":null,"review_node_key":null,"approve_node_key":null,
			"owner_user_id":"04000000-0000-0000-0000-000000000000","due_at":"2026-12-01T09:30:00Z","record_version":4,
			"chain_seq":7,"occurred_at":"2026-12-01T09:30:00Z"}`},
		{"section", func(st exportStores) {
			st.authoring.EXPECT().ExportSections(gomock.Any(), gomock.Any(), nil, 501).Return([]portauth.ExportSection{{
				ID: id, TenderID: tender, DeliverableID: dept, State: "approved", OccurredAt: at, ChainSeq: 9,
			}}, nil)
		}, `{"tender_id":"02000000-0000-0000-0000-000000000000","deliverable_id":"03000000-0000-0000-0000-000000000000",
			"section_id":"01000000-0000-0000-0000-000000000000","section_state":"approved",
			"occurred_at":"2026-12-01T09:30:00Z","chain_seq":9}`},
		{"record", func(st exportStores) {
			kind := "main_offer"
			st.commercial.EXPECT().ExportRecords(gomock.Any(), gomock.Any(), nil, 501).Return([]portcomm.ExportRecord{{
				Type: "submission", ID: id, TenderID: tender, Kind: &kind, OccurredAt: at, ChainSeq: 5,
			}}, nil)
		}, `{"record_type":"submission","record_id":"01000000-0000-0000-0000-000000000000",
			"tender_id":"02000000-0000-0000-0000-000000000000","deliverable_id":null,"kind":"main_offer","state":null,
			"occurred_at":"2026-12-01T09:30:00Z","chain_seq":5}`},
		{"outcome", func(st exportStores) {
			amount, cur, awarded := "5000.25", "AED", "90000.00"
			st.commercial.EXPECT().ExportOutcomes(gomock.Any(), gomock.Any(), nil, 501).Return([]commercial.Outcome{{
				ID: id, TenderID: tender, ChainSeq: 8, FinalState: "won", ClosedOn: "2026-12-01", AwardedValue: &awarded, Currency: &cur,
				BidCostAmount: &amount, BidCostCurrency: &cur, BidCostByCategory: json.RawMessage(`{"travel":"5000.25"}`), RecordVersion: 2, OccurredAt: at,
			}}, nil)
		}, `{"tender_id":"02000000-0000-0000-0000-000000000000","outcome_id":"01000000-0000-0000-0000-000000000000",
			"client_id":null,"sector":null,"region":null,"final_state":"won","submitted_at":null,"closed_on":"2026-12-01",
			"reason_category":null,"estimated_value":null,"awarded_value":"90000.00","currency":"AED","bid_cost_hours":null,
			"bid_cost_amount":"5000.25","bid_cost_currency":"AED","bid_cost_by_category":{"travel":"5000.25"},"withdrawn_by":null,
			"competitors":[],"restricted":false,"record_version":2,
			"chain_seq":8,"occurred_at":"2026-12-01T09:30:00Z"}`},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			st, h := exportAPI(t, 2)
			tt.setup(st)
			tenant := uuid.New()
			w := callExport(h, tenant, "?kind="+tt.kind, reporting)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var body struct {
				Kind       string            `json:"kind"`
				AsOf       time.Time         `json:"as_of"`
				Items      []json.RawMessage `json:"items"`
				NextCursor *string           `json:"next_cursor"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			assert.Equal(t, tt.kind, body.Kind)
			assert.False(t, body.AsOf.IsZero())
			assert.Nil(t, body.NextCursor, "the last page answers a null next_cursor")
			require.Len(t, body.Items, 1)
			assert.JSONEq(t, tt.want, string(body.Items[0]))
		})
	}
}

func TestReportingExportPagesByTheCursorItAnswers(t *testing.T) {
	st, h := exportAPI(t, 2)
	tenant := uuid.New()
	first, second, third := uuid.UUID{1}, uuid.UUID{2}, uuid.UUID{3}
	st.authoring.EXPECT().ExportSections(gomock.Any(), tenant, nil, 3).
		Return([]portauth.ExportSection{{ID: first}, {ID: second}, {ID: third}}, nil)
	w := callExport(h, tenant, "?kind=section&limit=2", reporting)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var page struct {
		Items      []map[string]any `json:"items"`
		NextCursor string           `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	require.Len(t, page.Items, 2)
	require.NotEmpty(t, page.NextCursor)

	st.authoring.EXPECT().ExportSections(gomock.Any(), tenant, &second, 3).Return([]portauth.ExportSection{{ID: third}}, nil)
	w = callExport(h, tenant, "?kind=section&limit=2&cursor="+page.NextCursor, reporting)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"next_cursor":null`)
}

func TestReportingExportRefusals(t *testing.T) {
	tenant := uuid.New()
	tests := []struct {
		name, query, principal string
		status                 int
		code                   string
	}{
		{"no kind", "", reporting, http.StatusBadRequest, "VALIDATION_FAILED"},
		{"an unknown kind", "?kind=vendor", reporting, http.StatusBadRequest, "VALIDATION_FAILED"},
		{"a limit of zero", "?kind=tender&limit=0", reporting, http.StatusBadRequest, "VALIDATION_FAILED"},
		{"a limit over 500", "?kind=tender&limit=501", reporting, http.StatusBadRequest, "VALIDATION_FAILED"},
		{"a limit that is no number", "?kind=tender&limit=many", reporting, http.StatusBadRequest, "VALIDATION_FAILED"},
		{"a cursor that is no id", "?kind=tender&cursor=!!", reporting, http.StatusBadRequest, "INVALID_CURSOR"},
		{"a cursor of the wrong length", "?kind=tender&cursor=AQID", reporting, http.StatusBadRequest, "INVALID_CURSOR"},
		{"another workload", "?kind=tender", operator, http.StatusForbidden, "CALLER_NOT_ADMITTED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, h := exportAPI(t, 2)
			w := callExport(h, tenant, tt.query, tt.principal)
			require.Equal(t, tt.status, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), tt.code)
		})
	}
	t.Run("a caller that is not the system user", func(t *testing.T) {
		_, h := exportAPI(t, 2)
		path := "/api/v1/internal/tenants/" + tenant.String() + "/reporting-export?kind=tender"
		w := callInternalAs(h, http.MethodGet, path, tenant.String(), reporting, "tender_admin")
		assert.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "IDENTITY_MISSING")
	})
	t.Run("a system user without the role", func(t *testing.T) {
		_, h := exportAPI(t, 2)
		path := "/api/v1/internal/tenants/" + tenant.String() + "/reporting-export?kind=tender"
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("x-tenant-id", tenant.String())
		req.Header.Set("x-user-id", "iam-system")
		req.Header.Set("x-tenant-roles", "tender_admin")
		req.Header.Set("x-forwarded-client-cert", `By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://`+reporting)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "ROLE_INSUFFICIENT")
	})
	t.Run("a path tenant that differs from the header", func(t *testing.T) {
		_, h := exportAPI(t, 2)
		path := "/api/v1/internal/tenants/" + tenant.String() + "/reporting-export?kind=tender"
		w := callInternal(h, http.MethodGet, path, uuid.NewString(), reporting)
		assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "TENANT_PATH_MISMATCH")
	})
}

func TestReportingExportIsNotServedBeforeReleasePhaseTwo(t *testing.T) {
	_, h := exportAPI(t, 1)
	tenant := uuid.New()
	w := callExport(h, tenant, "?kind=tender", reporting)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestReportingExportAnswersAStoreFailureAsAServerError(t *testing.T) {
	st, h := exportAPI(t, 2)
	st.tenders.EXPECT().ExportTenders(gomock.Any(), gomock.Any(), nil, 501).Return(nil, errors.New("database down"))
	w := callExport(h, uuid.New(), "?kind=tender", reporting)
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
}
