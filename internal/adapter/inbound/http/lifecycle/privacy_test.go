package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

func TestPrivacyRouteRefusals(t *testing.T) {
	key := []string{"Idempotency-Key", "k1"}
	erasure, access := "/api/v1/privacy/erasure-requests", "/api/v1/privacy/subject-access-requests"
	var rows []refusal
	for _, p := range []string{erasure, access} {
		rows = append(rows,
			refusal{name: "a filing without a key at " + p, method: http.MethodPost, path: p, body: `{}`, status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
			refusal{name: "a filing with a body that is not JSON at " + p, method: http.MethodPost, path: p, body: "x", status: 415,
				code: "UNSUPPORTED_MEDIA_TYPE", headers: []string{"Content-Type", "text/plain"}},
			refusal{name: "a filing with an unknown field at " + p, method: http.MethodPost, path: p, body: `{"extra":1}`, status: 400,
				code: "VALIDATION_FAILED", field: "extra", headers: key},
			refusal{name: "a filing with a user that is not an id at " + p, method: http.MethodPost, path: p, body: `{"user_id":"x"}`, status: 400,
				code: "VALIDATION_FAILED", field: "user_id", headers: key},
			refusal{name: "a read of a malformed request at " + p, method: http.MethodGet, path: p + "/x", status: 404, code: "PRIVACY_REQUEST_NOT_FOUND"},
		)
	}
	rows = append(rows,
		refusal{name: "a download of a malformed request", method: http.MethodGet, path: access + "/x/export", status: 404, code: "PRIVACY_REQUEST_NOT_FOUND"},
		refusal{name: "a filing without a fresh sign-in", method: http.MethodPost, path: erasure, body: `{}`, status: 401, code: "FRESH_AUTHENTICATION_REQUIRED",
			headers: append([]string{"x-auth-time", refusalClock.Add(-2 * time.Hour).Format(time.RFC3339)}, key...)},
		refusal{name: "a subject access filing with a stale sign-in", method: http.MethodPost, path: access, body: `{}`, status: 401,
			code: "FRESH_AUTHENTICATION_REQUIRED", headers: append([]string{"x-auth-time", refusalClock.Add(-2 * time.Hour).Format(time.RFC3339)}, key...)},
		refusal{name: "a subject access filing with no sign-in time", method: http.MethodPost, path: access, body: `{}`, status: 401,
			code: "FRESH_AUTHENTICATION_REQUIRED", headers: append([]string{"x-auth-time", ""}, key...)},
	)
	prvServeRefusals(t, rows)
}

// prvServeRefusals is serveRefusals with phase 2 deployed, where the privacy routes are registered.
func prvServeRefusals(t *testing.T, rows []refusal) {
	t.Helper()
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 2, DB: web.PingFunc(func(context.Context) error { return nil }),
		FreshAuthMaxAge: time.Hour, Now: func() time.Time { return refusalClock },
		Routes: Routes(Services{}),
	})
	require.NoError(t, err)
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			req := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
			req.Header.Set("x-tenant-id", uuid.NewString())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", "tenant_admin")
			req.Header.Set("x-auth-time", refusalClock.Format(time.RFC3339))
			req.Header.Set("Content-Type", "application/json")
			for i := 0; i+1 < len(r.headers); i += 2 {
				req.Header.Set(r.headers[i], r.headers[i+1])
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, r.status, w.Code, w.Body.String())
			var problem map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, r.code, problem["errorCode"])
			if r.field != "" {
				assert.Contains(t, w.Body.String(), r.field)
			}
		})
	}
}

// privacyAPI is the privacy routes over mocked ports.
type privacyAPI struct {
	router http.Handler
	store  *lifecyclemocks.MockPrivacyStore
	rows   map[uuid.UUID]lifecycle.PrivacyRequest
	tenant uuid.UUID
	user   uuid.UUID
}

func newPrivacyAPI(t *testing.T) *privacyAPI {
	t.Helper()
	ctrl := gomock.NewController(t)
	a := &privacyAPI{store: lifecyclemocks.NewMockPrivacyStore(ctrl), rows: map[uuid.UUID]lifecycle.PrivacyRequest{}, tenant: uuid.New(), user: uuid.New()}
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	keys.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return((*idempotency.Record)(nil), nil).AnyTimes()
	keys.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return((*idempotency.Record)(nil), nil).AnyTimes()
	keys.EXPECT().Complete(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		return evidence.Entry{Draft: d}, nil
	}).AnyTimes()
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, ...port.Event) error { return nil }).AnyTimes()
	a.store.EXPECT().UserKnown(gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
	a.store.EXPECT().InsertPrivacyRequest(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, in lifecycle.PrivacyRequest) (lifecycle.PrivacyRequest, error) {
			in.State, in.CreatedAt = lifecycle.PrivacyPending, time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
			a.rows[in.ID] = in
			return in, nil
		}).AnyTimes()
	a.store.EXPECT().PrivacyRequest(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, id uuid.UUID) (lifecycle.PrivacyRequest, error) {
			got, ok := a.rows[id]
			if !ok {
				return got, lifecycle.ErrNotFound
			}
			return got, nil
		}).AnyTimes()
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 2, DB: web.PingFunc(func(context.Context) error { return nil }),
		FreshAuthMaxAge: time.Hour, Now: func() time.Time { return refusalClock },
		Routes: Routes(Services{Privacy: svclc.NewPrivacy(svclc.PrivacyDeps{Tx: tx, Store: a.store, Evidence: log, Outbox: outbox, Writes: write.NewRunner(tx, keys)})}),
	})
	require.NoError(t, err)
	a.router = router
	return a
}

func (a *privacyAPI) call(method, path, body string, roles string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("x-tenant-id", a.tenant.String())
	req.Header.Set("x-user-id", a.user.String())
	req.Header.Set("x-tenant-roles", roles)
	req.Header.Set("x-auth-time", refusalClock.Format(time.RFC3339))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", uuid.NewString())
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, req)
	return w
}

func TestPrivacyRoutesFileAndReadRequests(t *testing.T) {
	a := newPrivacyAPI(t)
	user := uuid.New()

	filed := a.call(http.MethodPost, "/api/v1/privacy/erasure-requests",
		`{"subject_kind":"user","user_id":"`+user.String()+`","basis":"data_subject_request","reference":"TICKET-7"}`, "tenant_owner")

	require.Equal(t, http.StatusAccepted, filed.Code, filed.Body.String())
	var got map[string]any
	require.NoError(t, json.Unmarshal(filed.Body.Bytes(), &got))
	assert.Equal(t, "pending", got["state"])
	assert.Equal(t, "erasure", got["kind"])
	assert.Equal(t, "TICKET-7", got["reference"])
	assert.Nil(t, got["completed_at"])
	id := got["id"].(string)

	read := a.call(http.MethodGet, "/api/v1/privacy/erasure-requests/"+id, "", "tenant_admin")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())

	wrongKind := a.call(http.MethodGet, "/api/v1/privacy/subject-access-requests/"+id, "", "tenant_admin")
	assert.Equal(t, http.StatusNotFound, wrongKind.Code, "an erasure request is not read as a subject access request")

	notAdmin := a.call(http.MethodGet, "/api/v1/privacy/erasure-requests/"+id, "", "tender_admin")
	assert.Equal(t, http.StatusForbidden, notAdmin.Code)

	long := a.call(http.MethodPost, "/api/v1/privacy/erasure-requests",
		`{"subject_kind":"user","user_id":"`+user.String()+`","basis":"data_subject_request","reference":"`+strings.Repeat("r", 101)+`"}`, "tenant_admin")
	assert.Equal(t, http.StatusBadRequest, long.Code, long.Body.String())
	assert.Contains(t, long.Body.String(), `"field":"reference"`)
}

func TestPrivacyRoutesFileASubjectAccessRequest(t *testing.T) {
	a := newPrivacyAPI(t)

	filed := a.call(http.MethodPost, "/api/v1/privacy/subject-access-requests", `{"user_id":"`+uuid.NewString()+`","reference":"SAR-3"}`, "tenant_admin")

	require.Equal(t, http.StatusAccepted, filed.Code, filed.Body.String())
	var got map[string]any
	require.NoError(t, json.Unmarshal(filed.Body.Bytes(), &got))
	assert.Equal(t, "subject_access", got["kind"])
	assert.Nil(t, got["export_expires_at"])

	id := got["id"].(string)
	wrongKind := a.call(http.MethodGet, "/api/v1/privacy/erasure-requests/"+id, "", "tenant_admin")
	assert.Equal(t, http.StatusNotFound, wrongKind.Code, "a subject access request is not read as an erasure request")
	assert.Contains(t, wrongKind.Body.String(), "PRIVACY_REQUEST_NOT_FOUND")

	old := httptest.NewRequest(http.MethodGet, "/api/v1/privacy/subject-access-requests/"+id, nil)
	for h, v := range map[string]string{"x-tenant-id": a.tenant.String(), "x-user-id": a.user.String(), "x-tenant-roles": "tenant_admin",
		"x-auth-time": refusalClock.Add(-48 * time.Hour).Format(time.RFC3339)} {
		old.Header.Set(h, v)
	}
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, old)
	assert.Equal(t, http.StatusOK, w.Code, "a read needs no fresh sign-in: %s", w.Body.String())
}

func TestPrivacyRoutesStreamTheExport(t *testing.T) {
	ctrl := gomock.NewController(t)
	tenant, user, requestID := uuid.New(), uuid.New(), uuid.New()
	key := "tenants/" + tenant.String() + "/privacy/" + requestID.String() + "/export.json"
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	plain := []byte(`{"request_id":"x"}`)
	size, sum := int64(len(plain)), sha256.Sum256(plain)
	hash := hex.EncodeToString(sum[:])
	store := lifecyclemocks.NewMockPrivacyStore(ctrl)
	store.EXPECT().PrivacyRequest(gomock.Any(), tenant, requestID).Return(lifecycle.PrivacyRequest{
		ID: requestID, TenantID: tenant, Kind: lifecycle.PrivacyKindSubjectAccess, State: lifecycle.PrivacyCompleted, ExportObjectKey: &key,
		ExportPlainSize: &size, ExportPlainHash: &hash, RequestedBy: user,
	}, nil)
	keyData := datakey.New(t)
	sealed, err := envelope.SealAll(keyData, plain)
	require.NoError(t, err)
	body := append(binary.BigEndian.AppendUint32(nil, uint32(len("wrapped"))), append([]byte("wrapped"), sealed...)...)
	objects := mocks.NewMockObjectStore(ctrl)
	objects.EXPECT().Get(gomock.Any(), key, "").Return(io.NopCloser(bytes.NewReader(body)), nil)
	keys := mocks.NewMockRecordKeys(ctrl)
	keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), tenant, "privacy_request", requestID, "wrapped").Return(keyData, nil)
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 2, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Exports: svclc.NewSubjectExports(svclc.SubjectExportDeps{Tx: tx, Store: store, RecordKeys: keys, Objects: objects})}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/privacy/subject-access-requests/"+requestID.String()+"/export", nil)
	req.Header.Set("x-tenant-id", tenant.String())
	req.Header.Set("x-user-id", user.String())
	req.Header.Set("x-tenant-roles", "tenant_owner")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, `{"request_id":"x"}`, w.Body.String())
	assert.Contains(t, w.Header().Get("Content-Type"), "application/json")
	assert.Equal(t, `attachment; filename="subject-access-export-`+requestID.String()+`.json"`, w.Header().Get("Content-Disposition"))
}

func TestPrivacyRoutesAnswerAServiceRefusal(t *testing.T) {
	a := newPrivacyAPI(t)
	id := uuid.NewString()
	cases := []struct{ name, method, path, body string }{
		{"an erasure filing", http.MethodPost, "/api/v1/privacy/erasure-requests", `{"subject_kind":"user","user_id":"` + id + `","basis":"data_subject_request","reference":"R"}`},
		{"a subject access filing", http.MethodPost, "/api/v1/privacy/subject-access-requests", `{"user_id":"` + id + `","reference":"R"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := a.call(c.method, c.path, c.body, "tender_admin")

			assert.Equal(t, http.StatusForbidden, w.Code, "a caller who is no Tenant Admin is refused by the service")
			assert.Empty(t, a.rows)
		})
	}
}

func TestPrivacyDownloadAnswersAServiceRefusal(t *testing.T) {
	ctrl := gomock.NewController(t)
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 2, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Exports: svclc.NewSubjectExports(svclc.SubjectExportDeps{Tx: mocks.NewMockTransactor(ctrl)})}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/privacy/subject-access-requests/"+uuid.NewString()+"/export", nil)
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tender_admin")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
}
