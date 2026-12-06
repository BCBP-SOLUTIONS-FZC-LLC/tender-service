package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestStepRouteRefusals(t *testing.T) {
	base := "/api/v1/tenders/" + uuid.NewString() + "/workflows/" + uuid.NewString() + "/steps/"
	step := uuid.NewString()
	key := map[string]string{"Idempotency-Key": "k"}
	tests := []struct {
		name, path, body string
		extra            map[string]string
		code             string
	}{
		{name: "completion without a key", path: step + "/completion", body: `{"outcome":"done","record_version":1}`, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "completion without an outcome", path: step + "/completion", body: `{"record_version":1}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "completion with an outcome over 100", path: step + "/completion", body: `{"outcome":"` + strings.Repeat("a", 101) + `","record_version":1}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "completion without a version", path: step + "/completion", body: `{"outcome":"done"}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "completion of a malformed step", path: "x/completion", body: `{}`, extra: key, code: "STEP_NOT_FOUND"},
		{name: "override without a user", path: step + "/assignee-override", body: `{"record_version":1}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "override with a reason over 500", path: step + "/assignee-override", body: `{"new_user_id":"` + uuid.NewString() + `","reason":"` + strings.Repeat("a", 501) + `","record_version":1}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "override without a version", path: step + "/assignee-override", body: `{"new_user_id":"` + uuid.NewString() + `"}`, extra: key, code: "VALIDATION_FAILED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newTenderAPI(t).do(http.MethodPost, base+tt.path, tt.body, tt.extra)
			assert.Equal(t, tt.code, errorCode(w), w.Body.String())
		})
	}
}

func TestStepPathAndBodyRefusals(t *testing.T) {
	tender, stage, step := uuid.NewString(), uuid.NewString(), uuid.NewString()
	steps := "/api/v1/tenders/" + tender + "/workflows/" + stage + "/steps"
	key := []string{"Idempotency-Key", "k1"}
	var rows []refusal
	valid := map[string]string{"completion": `{"outcome":"done","record_version":1}`,
		"assignee-override": `{"new_user_id":"` + uuid.NewString() + `","record_version":1}`}
	for _, action := range []string{"completion", "assignee-override"} {
		rows = append(rows,
			refusal{name: "a " + action + " on a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/workflows/" + stage + "/steps/" + step + "/" + action,
				body: `{}`, status: 404, code: "TENDER_NOT_FOUND", headers: key},
			refusal{name: "a " + action + " on a malformed Stage", method: http.MethodPost, path: "/api/v1/tenders/" + tender + "/workflows/x/steps/" + step + "/" + action,
				body: `{}`, status: 404, code: "STAGE_NOT_FOUND", headers: key},
			refusal{name: "a " + action + " on a malformed step", method: http.MethodPost, path: steps + "/x/" + action, body: `{}`, status: 404,
				code: "STEP_NOT_FOUND", headers: key},
			refusal{name: "a " + action + " with a body that is not JSON", method: http.MethodPost, path: steps + "/" + step + "/" + action, body: "x", status: 415,
				code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
			refusal{name: "a " + action + " with an unknown field", method: http.MethodPost, path: steps + "/" + step + "/" + action, body: `{"extra":1}`, status: 400,
				code: "VALIDATION_FAILED", field: "extra", headers: key},
			refusal{name: "a " + action + " without a key", method: http.MethodPost, path: steps + "/" + step + "/" + action, body: valid[action],
				status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		)
	}
	rows = append(rows,
		refusal{name: "a step list on a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/workflows/" + stage + "/steps", status: 404, code: "TENDER_NOT_FOUND"},
		refusal{name: "a completion with an outcome that is too long", method: http.MethodPost, path: steps + "/" + step + "/completion",
			body: `{"outcome":"` + strings.Repeat("o", 101) + `","record_version":1}`, status: 400, code: "VALIDATION_FAILED", field: "outcome", headers: key},
	)
	serveRefusals(t, rows)
}

// lifecycleStepAPI is the step routes over a Tender in the active state, with every port a mock. The Stage and task
// reads are expected by the test, through stageRead and taskRead.
type lifecycleStepAPI struct {
	router                            http.Handler
	store                             *lifecyclemocks.MockStore
	keys                              *mocks.MockIdempotencyStore
	actions                           *lifecyclemocks.MockStepActions
	owned                             *authoringmocks.MockOwnedNodes
	path                              string
	tenant, tender, stage, step, inst uuid.UUID
}

func newLifecycleStepAPI(t *testing.T) *lifecycleStepAPI {
	t.Helper()
	ctrl := gomock.NewController(t)
	a := &lifecycleStepAPI{
		store: lifecyclemocks.NewMockStore(ctrl), keys: mocks.NewMockIdempotencyStore(ctrl),
		actions: lifecyclemocks.NewMockStepActions(ctrl), owned: authoringmocks.NewMockOwnedNodes(ctrl),
		tenant: uuid.MustParse(adminHeaders["x-tenant-id"]), tender: uuid.New(), stage: uuid.New(), step: uuid.New(), inst: uuid.New(),
	}
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{}, nil).AnyTimes()
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	tenders := svclc.NewTenders(svclc.NewAccess(depts, mocks.NewMockGrants(ctrl), a.store), a.store, mocks.NewMockEvidenceLog(ctrl),
		mocks.NewMockOutbox(ctrl), write.NewRunner(tx, a.keys), mocks.NewMockEncrypter(ctrl))
	steps := svclc.NewSteps(tenders, lifecyclemocks.NewMockWorkflowEngine(ctrl), a.actions, a.owned, mocks.NewMockProfileSource(ctrl),
		mocks.NewMockCache(ctrl), 0)
	r, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "dev", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Tenders: tenders, Steps: steps}),
	})
	require.NoError(t, err)
	a.router = r
	a.path = "/api/v1/tenders/" + a.tender.String() + "/workflows/" + a.stage.String() + "/steps/" + a.step.String() + "/assignee-override"
	a.keys.EXPECT().Lookup(gomock.Any(), a.tenant, gomock.Any()).Return(nil, nil).AnyTimes()
	a.store.EXPECT().Get(gomock.Any(), a.tenant, a.tender).Return(lifecycle.Tender{ID: a.tender, TenantID: a.tenant, State: lifecycle.StateActive}, nil).AnyTimes()
	return a
}

func (a *lifecycleStepAPI) stageRead() {
	a.store.EXPECT().Stage(gomock.Any(), a.tenant, a.tender, a.stage).Return(lifecycle.Stage{ID: a.stage, TenderID: a.tender, InstanceID: &a.inst}, nil)
}

func (a *lifecycleStepAPI) taskRead() {
	a.actions.EXPECT().Task(gomock.Any(), gomock.Any(), a.step).Return(portlc.Task{ID: a.step, InstanceID: a.inst, NodeKey: "Ops/Check"}, nil)
}

func (a *lifecycleStepAPI) post(body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, a.path, strings.NewReader(body))
	for k, v := range adminHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("Idempotency-Key", "k1")
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, req)
	return w
}

func TestAssigneeOverrideRoute_BodyMissingEveryRequiredField_ListsBothInOrder(t *testing.T) {
	w := newLifecycleStepAPI(t).post(`{}`)

	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	var problem struct {
		ErrorCode string `json:"errorCode"`
		Errors    []struct {
			Field string `json:"field"`
		} `json:"validationErrors"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
	assert.Equal(t, "VALIDATION_FAILED", problem.ErrorCode)
	require.Len(t, problem.Errors, 2, w.Body.String())
	assert.Equal(t, "new_user_id", problem.Errors[0].Field)
	assert.Equal(t, "record_version", problem.Errors[1].Field)
}

func TestAssigneeOverrideRoute_DependencyFails_Returns500(t *testing.T) {
	cases := []struct {
		name  string
		setup func(a *lifecycleStepAPI)
	}{
		{name: "the owned-node lookup fails", setup: func(a *lifecycleStepAPI) {
			a.stageRead()
			a.taskRead()
			a.owned.EXPECT().NodeOwned(gomock.Any(), a.tenant, a.tender, a.stage, "Ops/Check").Return(false, errors.New("db down"))
		}},
		{name: "the stage read fails", setup: func(a *lifecycleStepAPI) {
			a.store.EXPECT().Stage(gomock.Any(), a.tenant, a.tender, a.stage).Return(lifecycle.Stage{}, errors.New("db down"))
		}},
		{name: "the key claim fails", setup: func(a *lifecycleStepAPI) {
			a.stageRead()
			a.taskRead()
			a.owned.EXPECT().NodeOwned(gomock.Any(), a.tenant, a.tender, a.stage, "Ops/Check").Return(false, nil)
			a.keys.EXPECT().Claim(gomock.Any(), a.tenant, "k1", gomock.Any(), gomock.Any()).Return(nil, errors.New("db down"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newLifecycleStepAPI(t)
			tc.setup(a)

			w := a.post(`{"new_user_id":"` + uuid.NewString() + `","record_version":4}`)

			require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
			assert.Equal(t, "INTERNAL_ERROR", errorCode(w))
		})
	}
}
