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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestFailureRouteRefusals(t *testing.T) {
	failure := uuid.NewString()
	key := []string{"Idempotency-Key", "k1"}
	var rows []refusal
	for _, action := range []string{"replay", "dismiss"} {
		rows = append(rows,
			refusal{name: "a " + action + " of a malformed failure", method: http.MethodPost, path: "/api/v1/terminal-failures/x/" + action, body: `{}`,
				status: 404, code: "TERMINAL_FAILURE_NOT_FOUND", headers: key},
			refusal{name: "a " + action + " with a body that is not JSON", method: http.MethodPost, path: "/api/v1/terminal-failures/" + failure + "/" + action, body: "x",
				status: 415, code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
			refusal{name: "a " + action + " without a key", method: http.MethodPost, path: "/api/v1/terminal-failures/" + failure + "/" + action, body: `{}`,
				status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
			refusal{name: "a " + action + " with an unknown field", method: http.MethodPost, path: "/api/v1/terminal-failures/" + failure + "/" + action, body: `{"extra":1}`,
				status: 400, code: "VALIDATION_FAILED", field: "extra", headers: key},
		)
	}
	serveRefusals(t, rows)
}

func TestFailureListAnswersAStoreFailureAsAServerError(t *testing.T) {
	ctrl := gomock.NewController(t)
	store := lifecyclemocks.NewMockFailureStore(ctrl)
	store.EXPECT().Failures(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errors.New("database down"))
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Failures: svclc.NewFailures(svclc.NewAccess(nil, nil, lifecyclemocks.NewMockStore(ctrl)), store, nil, nil, nil)}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/terminal-failures", nil)
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tender_admin")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
}

// failureAPI is the terminal-failure routes over mocked ports, to the point a test sets each port's answer.
type failureAPI struct {
	router  http.Handler
	store   *lifecyclemocks.MockFailureStore
	tenders *lifecyclemocks.MockStore
	log     *mocks.MockEvidenceLog
	crypto  *mocks.MockEncrypter
	tenant  uuid.UUID
	failure lifecycle.Failure
}

func newFailureAPI(t *testing.T) *failureAPI {
	t.Helper()
	ctrl := gomock.NewController(t)
	a := &failureAPI{
		store: lifecyclemocks.NewMockFailureStore(ctrl), tenders: lifecyclemocks.NewMockStore(ctrl),
		log: mocks.NewMockEvidenceLog(ctrl), crypto: mocks.NewMockEncrypter(ctrl), tenant: uuid.MustParse(adminHeaders["x-tenant-id"]),
	}
	tender, stage := uuid.New(), uuid.New()
	a.failure = lifecycle.Failure{ID: uuid.New(), TenantID: a.tenant, TenderID: &tender, Operation: "stage_start", SubjectID: &stage, Attempts: 24}
	keys := mocks.NewMockIdempotencyStore(ctrl)
	keys.EXPECT().Claim(gomock.Any(), a.tenant, gomock.Any(), gomock.Any(), nil).Return(nil, nil).AnyTimes()
	keys.EXPECT().Complete(gomock.Any(), a.tenant, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	failures := svclc.NewFailures(svclc.NewAccess(nil, mocks.NewMockGrants(ctrl), a.tenders), a.store, write.NewRunner(tx, keys), a.log, a.crypto)
	r, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "dev", DeployedPhase: 1, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Failures: failures}),
	})
	require.NoError(t, err)
	a.router = r
	return a
}

// visible lets the caller read the failure and finds no restricted Tender among its rows.
func (a *failureAPI) visible() {
	a.store.EXPECT().Failure(gomock.Any(), a.tenant, a.failure.ID).Return(a.failure, nil).AnyTimes()
	a.store.EXPECT().RestrictedTenders(gomock.Any(), a.tenant, gomock.Any()).Return(nil, nil).AnyTimes()
}

// locked lets the transaction lock the Tender and the failure.
func (a *failureAPI) locked() {
	a.tenders.EXPECT().GetForUpdate(gomock.Any(), a.tenant, *a.failure.TenderID).Return(lifecycle.Tender{}, nil)
	a.store.EXPECT().LockFailure(gomock.Any(), a.tenant, a.failure.ID).Return(a.failure, nil)
}

func (a *failureAPI) replay(body string, extra map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/terminal-failures/"+a.failure.ID.String()+"/replay", strings.NewReader(body))
	for k, v := range adminHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("Idempotency-Key", "k1")
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, req)
	return w
}

func problemFields(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	var p struct {
		Errors []struct {
			Field string `json:"field"`
		} `json:"validationErrors"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &p), w.Body.String())
	out := make([]string, len(p.Errors))
	for i, e := range p.Errors {
		out[i] = e.Field
	}
	return out
}

func TestFailureReplayRoute_Refused_AnswersTheProblemBeforeAnyWrite(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		headers map[string]string
		arrange func(a *failureAPI)
		status  int
		code    string
		field   *string
	}{
		{name: "a caller without the Tender Admin role, a tenant admin alone included", body: `{}`,
			headers: map[string]string{"x-tenant-roles": "tenant_admin"}, status: 403, code: "ROLE_INSUFFICIENT"},
		{name: "a failure with no record", body: `{}`, status: 404, code: "TERMINAL_FAILURE_NOT_FOUND", arrange: func(a *failureAPI) {
			a.store.EXPECT().Failure(gomock.Any(), a.tenant, a.failure.ID).Return(lifecycle.Failure{}, lifecycle.ErrNotFound)
		}},
		{name: "an empty body", body: ``, status: 400, code: "VALIDATION_FAILED", field: new("")},
		{name: "a note of 2001 characters", body: `{"note":"` + strings.Repeat("n", 2001) + `"}`, status: 400, code: "VALIDATION_FAILED", field: new("note")},
		{name: "a failure read that fails", body: `{}`, status: 500, code: "INTERNAL_ERROR", arrange: func(a *failureAPI) {
			a.store.EXPECT().Failure(gomock.Any(), a.tenant, a.failure.ID).Return(lifecycle.Failure{}, errors.New("database down"))
		}},
		{name: "a restricted-Tender lookup that fails", body: `{}`, status: 500, code: "INTERNAL_ERROR", arrange: func(a *failureAPI) {
			a.store.EXPECT().Failure(gomock.Any(), a.tenant, a.failure.ID).Return(a.failure, nil)
			a.store.EXPECT().RestrictedTenders(gomock.Any(), a.tenant, gomock.Any()).Return(nil, errors.New("database down"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newFailureAPI(t)
			if tc.arrange != nil {
				tc.arrange(a)
			}
			w := a.replay(tc.body, tc.headers)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.code, errorCode(w))
			if tc.field != nil {
				fields := problemFields(t, w)
				require.NotEmpty(t, fields, w.Body.String())
				assert.Equal(t, *tc.field, fields[0])
			}
		})
	}
}

func TestFailureReplayRoute_PortFails_AnswersTheProblemOfTheFailure(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		arrange func(a *failureAPI)
		status  int
		code    string
	}{
		{name: "the encryption service is unavailable for the note", body: `{"note":"binding fixed"}`, status: 503, code: "ENCRYPTION_UNAVAILABLE", arrange: func(a *failureAPI) {
			a.visible()
			a.crypto.EXPECT().Encrypt(gomock.Any(), a.tenant, gomock.Any(), gomock.Any(), gomock.Any()).Return("", errcode.New(errcode.EncryptionUnavailable, ""))
		}},
		{name: "the failure is gone at lock time", body: `{}`, status: 404, code: "TERMINAL_FAILURE_NOT_FOUND", arrange: func(a *failureAPI) {
			a.visible()
			a.tenders.EXPECT().GetForUpdate(gomock.Any(), a.tenant, *a.failure.TenderID).Return(lifecycle.Tender{}, nil)
			a.store.EXPECT().LockFailure(gomock.Any(), a.tenant, a.failure.ID).Return(lifecycle.Failure{}, lifecycle.ErrNotFound)
		}},
		{name: "the Tender is gone at lock time", body: `{}`, status: 404, code: "TERMINAL_FAILURE_NOT_FOUND", arrange: func(a *failureAPI) {
			a.visible()
			a.tenders.EXPECT().GetForUpdate(gomock.Any(), a.tenant, *a.failure.TenderID).Return(lifecycle.Tender{}, lifecycle.ErrNotFound)
		}},
		{name: "the Stage call re-arm write fails", body: `{}`, status: 500, code: "INTERNAL_ERROR", arrange: func(a *failureAPI) {
			a.visible()
			a.locked()
			a.store.EXPECT().RearmStageCall(gomock.Any(), a.tenant, *a.failure.SubjectID).Return(errors.New("database down"))
		}},
		{name: "the resolve write fails", body: `{}`, status: 500, code: "INTERNAL_ERROR", arrange: func(a *failureAPI) {
			a.visible()
			a.locked()
			a.store.EXPECT().RearmStageCall(gomock.Any(), a.tenant, *a.failure.SubjectID).Return(nil)
			a.store.EXPECT().ResolveFailure(gomock.Any(), a.tenant, a.failure.ID, gomock.Any(), lifecycle.ResolutionReplayed).Return(lifecycle.Failure{}, errors.New("database down"))
		}},
		{name: "the evidence append fails", body: `{}`, status: 500, code: "INTERNAL_ERROR", arrange: func(a *failureAPI) {
			a.visible()
			a.locked()
			a.store.EXPECT().RearmStageCall(gomock.Any(), a.tenant, *a.failure.SubjectID).Return(nil)
			a.store.EXPECT().ResolveFailure(gomock.Any(), a.tenant, a.failure.ID, gomock.Any(), lifecycle.ResolutionReplayed).Return(a.failure, nil)
			a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, errors.New("database down"))
		}},
		{name: "the detail read after the commit fails", body: `{}`, status: 500, code: "INTERNAL_ERROR", arrange: func(a *failureAPI) {
			a.store.EXPECT().RestrictedTenders(gomock.Any(), a.tenant, gomock.Any()).Return(nil, nil).AnyTimes()
			reads := 0
			a.store.EXPECT().Failure(gomock.Any(), a.tenant, a.failure.ID).DoAndReturn(
				func(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Failure, error) {
					reads++
					if reads == 3 {
						return lifecycle.Failure{}, errors.New("database down")
					}
					return a.failure, nil
				}).Times(3)
			a.locked()
			a.store.EXPECT().RearmStageCall(gomock.Any(), a.tenant, *a.failure.SubjectID).Return(nil)
			a.store.EXPECT().ResolveFailure(gomock.Any(), a.tenant, a.failure.ID, gomock.Any(), lifecycle.ResolutionReplayed).Return(a.failure, nil)
			a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newFailureAPI(t)
			tc.arrange(a)
			w := a.replay(tc.body, nil)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.code, errorCode(w))
		})
	}
}

func TestFailureReplayRoute_NoteOf2000Characters_KeepsTheNoteOnlyAsEvidenceText(t *testing.T) {
	a := newFailureAPI(t)
	note := strings.Repeat("n", 2000)
	a.visible()
	a.locked()
	a.crypto.EXPECT().Encrypt(gomock.Any(), a.tenant, gomock.Any(), gomock.Any(), []byte(`{"note":"`+note+`"}`)).Return("vault:v1:note", nil)
	a.store.EXPECT().RearmStageCall(gomock.Any(), a.tenant, *a.failure.SubjectID).Return(nil)
	a.store.EXPECT().ResolveFailure(gomock.Any(), a.tenant, a.failure.ID, gomock.Any(), lifecycle.ResolutionReplayed).Return(a.failure, nil)
	var draft evidence.Draft
	a.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		draft = d
		return evidence.Entry{}, nil
	})

	w := a.replay(`{"note":"`+note+`"}`, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), note, "the answer never carries the note")
	require.NotNil(t, draft.Text)
	assert.Equal(t, "vault:v1:note", draft.Text.Protected, "the note is kept sealed, as the entry's text")
	assert.Equal(t, evidence.HashText(`{"note":"`+note+`"}`), draft.Text.SHA256)
	assert.NotContains(t, draft.Payload, "note", "the payload holds no note")
	assert.Equal(t, draft.Text.SHA256, draft.Payload["text_sha256"])
}

func (a *failureAPI) postDismiss(body string, extra map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/terminal-failures/"+a.failure.ID.String()+"/dismiss", strings.NewReader(body))
	for k, v := range adminHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("Idempotency-Key", "k1")
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, req)
	return w
}

func TestFailureDismissRoute_Refused_AnswersTheProblemBeforeAnyWrite(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		headers map[string]string
		arrange func(a *failureAPI)
		status  int
		code    string
		field   *string
	}{
		{name: "a caller without the Tender Admin role, a tenant admin alone included", body: `{}`,
			headers: map[string]string{"x-tenant-roles": "tenant_admin"}, status: 403, code: "ROLE_INSUFFICIENT"},
		{name: "a failure with no record", body: `{}`, status: 404, code: "TERMINAL_FAILURE_NOT_FOUND", arrange: func(a *failureAPI) {
			a.store.EXPECT().Failure(gomock.Any(), a.tenant, a.failure.ID).Return(lifecycle.Failure{}, lifecycle.ErrNotFound)
		}},
		{name: "a note of 2001 characters", body: `{"note":"` + strings.Repeat("n", 2001) + `"}`, status: 400, code: "VALIDATION_FAILED", field: new("note")},
		{name: "a note that is an empty string", body: `{"note":""}`, status: 400, code: "VALIDATION_FAILED", field: new("note")},
		{name: "a failure read that fails", body: `{}`, status: 500, code: "INTERNAL_ERROR", arrange: func(a *failureAPI) {
			a.store.EXPECT().Failure(gomock.Any(), a.tenant, a.failure.ID).Return(lifecycle.Failure{}, errors.New("database down"))
		}},
		{name: "a restricted-Tender lookup that fails", body: `{}`, status: 500, code: "INTERNAL_ERROR", arrange: func(a *failureAPI) {
			a.store.EXPECT().Failure(gomock.Any(), a.tenant, a.failure.ID).Return(a.failure, nil)
			a.store.EXPECT().RestrictedTenders(gomock.Any(), a.tenant, gomock.Any()).Return(nil, errors.New("database down"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newFailureAPI(t)
			if tc.arrange != nil {
				tc.arrange(a)
			}
			w := a.postDismiss(tc.body, tc.headers)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.code, errorCode(w))
			if tc.field != nil {
				fields := problemFields(t, w)
				require.NotEmpty(t, fields, w.Body.String())
				assert.Equal(t, *tc.field, fields[0])
			}
		})
	}
}

func TestFailureDismissRoute_PortFails_AnswersTheProblemOfTheFailure(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		arrange func(a *failureAPI)
		status  int
		code    string
	}{
		{name: "the encryption service is unavailable for the note", body: `{"note":"not needed"}`, status: 503, code: "ENCRYPTION_UNAVAILABLE", arrange: func(a *failureAPI) {
			a.visible()
			a.crypto.EXPECT().Encrypt(gomock.Any(), a.tenant, gomock.Any(), gomock.Any(), gomock.Any()).Return("", errcode.New(errcode.EncryptionUnavailable, ""))
		}},
		{name: "the failure is gone at lock time", body: `{}`, status: 404, code: "TERMINAL_FAILURE_NOT_FOUND", arrange: func(a *failureAPI) {
			a.visible()
			a.tenders.EXPECT().GetForUpdate(gomock.Any(), a.tenant, *a.failure.TenderID).Return(lifecycle.Tender{}, nil)
			a.store.EXPECT().LockFailure(gomock.Any(), a.tenant, a.failure.ID).Return(lifecycle.Failure{}, lifecycle.ErrNotFound)
		}},
		{name: "the Tender is gone at lock time", body: `{}`, status: 404, code: "TERMINAL_FAILURE_NOT_FOUND", arrange: func(a *failureAPI) {
			a.visible()
			a.tenders.EXPECT().GetForUpdate(gomock.Any(), a.tenant, *a.failure.TenderID).Return(lifecycle.Tender{}, lifecycle.ErrNotFound)
		}},
		{name: "the resolve write fails", body: `{}`, status: 500, code: "INTERNAL_ERROR", arrange: func(a *failureAPI) {
			a.visible()
			a.locked()
			a.store.EXPECT().ResolveFailure(gomock.Any(), a.tenant, a.failure.ID, gomock.Any(), lifecycle.ResolutionDismissed).Return(lifecycle.Failure{}, errors.New("database down"))
		}},
		{name: "the evidence append fails", body: `{}`, status: 500, code: "INTERNAL_ERROR", arrange: func(a *failureAPI) {
			a.visible()
			a.locked()
			a.store.EXPECT().ResolveFailure(gomock.Any(), a.tenant, a.failure.ID, gomock.Any(), lifecycle.ResolutionDismissed).Return(a.failure, nil)
			a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, errors.New("database down"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newFailureAPI(t)
			tc.arrange(a)
			w := a.postDismiss(tc.body, nil)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.code, errorCode(w))
		})
	}
}

func TestFailureDismissRoute_Accepted_DismissesAndKeepsTheNoteOnlyAsEvidenceText(t *testing.T) {
	long := strings.Repeat("n", 2000)
	cases := []struct {
		name   string
		body   string
		sealed string
	}{
		{name: "a note of 2000 characters", body: `{"note":"` + long + `"}`, sealed: `{"note":"` + long + `"}`},
		{name: "a note that is null", body: `{"note":null}`},
		{name: "a body with no note", body: `{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newFailureAPI(t)
			a.visible()
			a.locked()
			if tc.sealed != "" {
				a.crypto.EXPECT().Encrypt(gomock.Any(), a.tenant, gomock.Any(), gomock.Any(), []byte(tc.sealed)).Return("vault:v1:note", nil)
			}
			a.store.EXPECT().ResolveFailure(gomock.Any(), a.tenant, a.failure.ID, gomock.Any(), lifecycle.ResolutionDismissed).Return(a.failure, nil)
			var draft evidence.Draft
			a.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
				draft = d
				return evidence.Entry{}, nil
			})

			w := a.postDismiss(tc.body, nil)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var got map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			assert.Equal(t, a.failure.ID.String(), got["id"])
			assert.NotContains(t, w.Body.String(), "nnnnnnnn", "the answer never carries the note")
			assert.Equal(t, lifecycle.ResolutionDismissed, draft.Payload["resolution"])
			assert.NotContains(t, draft.Payload, "note", "the payload holds no note")
			if tc.sealed == "" {
				assert.Nil(t, draft.Text, "no note, no sealed text")
				assert.NotContains(t, draft.Payload, "text_sha256")
			} else {
				require.NotNil(t, draft.Text)
				assert.Equal(t, "vault:v1:note", draft.Text.Protected)
				assert.Equal(t, evidence.HashText(tc.sealed), draft.Text.SHA256)
				assert.Equal(t, draft.Text.SHA256, draft.Payload["text_sha256"])
			}
		})
	}
}

func (a *failureAPI) list(query string, extra map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/terminal-failures"+query, nil)
	for k, v := range adminHeaders {
		req.Header.Set(k, v)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, req)
	return w
}

func TestFailureGetRoute_UnappliedStepRecord_LeavesTheSealedCommentsOutOfTheAnswer(t *testing.T) {
	a := newFailureAPI(t)
	a.failure.Operation = "step_deferral_unapplied"
	a.failure.Inputs = []byte(`{"deliverable_id":"d1","node_key":"Eng/Review","` + lifecycle.InputSealedComments + `":[{"section_id":"s1","id":"c1","protected":"vault:v1:secret"}]}`)
	a.visible()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/terminal-failures/"+a.failure.ID.String(), nil)
	for k, v := range adminHeaders {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()

	a.router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var got struct {
		Inputs map[string]any `json:"inputs"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, "d1", got.Inputs["deliverable_id"], "the identifiers stay in the answer")
	assert.NotContains(t, got.Inputs, lifecycle.InputSealedComments, "the sealed comments are a replay payload (§7.3.26 item 8)")
	assert.NotContains(t, w.Body.String(), "vault:v1:secret")
}

func TestFailureListRoute_CallerWithoutTenderAdminRole_Returns403(t *testing.T) {
	cases := []struct {
		name  string
		roles string
	}{
		{name: "a tenant admin alone", roles: "tenant_admin"},
		{name: "a caller with no role", roles: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newFailureAPI(t)
			w := a.list("", map[string]string{"x-tenant-roles": tc.roles})
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			assert.Equal(t, "ROLE_INSUFFICIENT", errorCode(w))
		})
	}
}

func TestFailureListRoute_LimitAndOperationAtTheirBounds_Returns200(t *testing.T) {
	cases := []struct {
		name      string
		query     string
		wantLimit int
		wantOp    *string
	}{
		{name: "a limit of 1", query: "?limit=1", wantLimit: 1},
		{name: "a limit of 100", query: "?limit=100", wantLimit: 100},
		{name: "an operation of exactly 64 characters", query: "?operation=" + strings.Repeat("o", 64), wantLimit: 50, wantOp: new(strings.Repeat("o", 64))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newFailureAPI(t)
			a.visible()
			var got lifecycle.FailureFilter
			a.store.EXPECT().Failures(gomock.Any(), a.tenant, gomock.Any()).DoAndReturn(
				func(_ context.Context, _ uuid.UUID, f lifecycle.FailureFilter) ([]lifecycle.Failure, error) {
					got = f
					return []lifecycle.Failure{a.failure}, nil
				})
			w := a.list(tc.query, nil)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.Equal(t, tc.wantLimit+1, got.Limit, "the service reads one more row than the page to know whether another follows")
			assert.Equal(t, tc.wantOp, got.Operation)
			var body struct {
				Items []map[string]any `json:"items"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			require.Len(t, body.Items, 1)
			assert.Equal(t, a.failure.ID.String(), body.Items[0]["id"])
		})
	}
}
