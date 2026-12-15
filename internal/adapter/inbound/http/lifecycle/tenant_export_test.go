package lifecycle

import (
	"context"
	"encoding/binary"
	"encoding/json"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
)

// teAPI is the tenant export routes over mocked ports, with one ready export whose part holds plain.
type teAPI struct {
	router http.Handler
	tenant uuid.UUID
	export uuid.UUID
	token  string
	plain  []byte
	events []port.Event
}

func newTEAPI(t *testing.T) *teAPI {
	t.Helper()
	ctrl := gomock.NewController(t)
	a := &teAPI{tenant: uuid.New(), export: uuid.New(), plain: []byte(strings.Repeat("0123456789", 100))}
	token, sum, err := lifecycle.NewLinkToken(make([]byte, 32))
	require.NoError(t, err)
	a.token = token
	opened := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	row := lifecycle.Departure{
		TenantID: a.tenant, State: lifecycle.DepartureExportReady, ExportID: &a.export, WindowOpenedAt: &opened, ExportTokenSHA256: sum,
		Protected: "cipher", ExportManifestHash: "abc",
		ExportParts: []lifecycle.ExportPart{{PartName: "part-0001.zip", SizeBytes: int64(len(a.plain)), SHA256: "def"}},
	}
	store := lifecyclemocks.NewMockDepartureStore(ctrl)
	store.EXPECT().Departure(gomock.Any(), a.tenant).Return(row, nil).AnyTimes()
	store.EXPECT().DepartureByExport(gomock.Any(), a.export).Return(row, nil).AnyTimes()
	store.EXPECT().DepartureByExport(gomock.Any(), gomock.Any()).Return(lifecycle.Departure{}, lifecycle.ErrNotFound).AnyTimes()
	store.EXPECT().SetExportToken(gomock.Any(), a.tenant, a.export, gomock.Any()).Return(true, nil).AnyTimes()

	key := make([]byte, 32)
	sealed, err := envelope.SealAll(key, a.plain)
	require.NoError(t, err)
	object := append(binary.BigEndian.AppendUint32(nil, 3), "key"...)
	object = append(object, sealed...)
	objects := mocks.NewMockObjectStore(ctrl)
	objects.EXPECT().GetRange(gomock.Any(), lifecycle.ExportObjectKey(a.tenant, "part-0001.zip"), "", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ string, off, n int64) ([]byte, error) { return object[off : off+n], nil }).AnyTimes()
	keys := mocks.NewMockKeyService(ctrl)
	keys.EXPECT().UnwrapDataKey(gomock.Any(), a.tenant, lifecycle.DepartureTable, a.export, "key").Return(key, nil).AnyTimes()
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Decrypt(gomock.Any(), a.tenant, gomock.Any()).Return([][]byte{[]byte("owner@example.com")}, nil).AnyTimes()
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, ev ...port.Event) error {
		a.events = append(a.events, ev...)
		return nil
	}).AnyTimes()
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), a.tenant, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()

	svc := svclc.NewTenantExports(svclc.TenantExportDeps{
		Tx: tx, Store: store, Objects: objects, Keys: keys, Crypto: crypto, Outbox: outbox,
		LinkBaseURL: "https://app.example/export", Window: 24 * time.Hour,
	})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 2, DB: web.PingFunc(func(context.Context) error { return nil }),
		FreshAuthMaxAge: time.Hour, Now: func() time.Time { return refusalClock },
		Routes: Routes(Services{TenantExports: svc, Callers: Callers{NotificationRouter: router, NotificationDispatcher: dispatcher}}),
	})
	require.NoError(t, err)
	a.router = router
	return a
}

func (a *teAPI) user(method, path, roles string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("x-tenant-id", a.tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", roles)
	req.Header.Set("x-auth-time", refusalClock.Format(time.RFC3339))
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, req)
	return w
}

// public posts to the public route with no identity header at all.
func (a *teAPI) public(path, body string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, req)
	return w
}

func TestTenantExportRoutesListTheParts(t *testing.T) {
	a := newTEAPI(t)
	w := a.user(http.MethodGet, "/api/v1/tenant-export", "tenant_admin")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var got map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, a.export.String(), got["export_id"])
	assert.Equal(t, "export_ready", got["state"])
	assert.Equal(t, "abc", got["manifest_sha256"])
	assert.Len(t, got["parts"], 1)

	assert.Equal(t, http.StatusForbidden, a.user(http.MethodGet, "/api/v1/tenant-export", "tender_admin").Code, "only a Tenant Admin lists the export")
}

func TestTenantExportRoutesStreamAPartAndRecordTheDownloadOnceFromByteZero(t *testing.T) {
	a := newTEAPI(t)
	path := "/api/v1/tenant-export/parts/part-0001.zip/content"

	w := a.user(http.MethodGet, path, "tenant_admin")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, a.plain, w.Body.Bytes())
	assert.Equal(t, "application/octet-stream", w.Header().Get("Content-Type"))
	require.Len(t, a.events, 1)
	assert.Equal(t, lifecycle.ExportDownloadedEvent(a.export, "part-0001.zip", lifecycle.ChannelInterface), a.events[0].Payload)

	w = a.user(http.MethodGet, path, "tenant_admin", "Range", "bytes=10-19")
	require.Equal(t, http.StatusPartialContent, w.Code)
	assert.Equal(t, a.plain[10:20], w.Body.Bytes())
	assert.Len(t, a.events, 1, "a resumed call is not a new download")

	w = a.user(http.MethodGet, path, "tenant_admin", "Range", "bytes=0-9")
	require.Equal(t, http.StatusPartialContent, w.Code)
	assert.Len(t, a.events, 2, "a ranged call from byte zero is a download")

	w = a.user(http.MethodGet, "/api/v1/tenant-export/parts/part-0009.zip/content", "tenant_admin")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "TENANT_EXPORT_NOT_FOUND")
}

func TestTenantExportRoutesStreamToTheHolderOfTheLinkWithNoSession(t *testing.T) {
	a := newTEAPI(t)
	path := "/api/v1/public/tenant-exports/" + a.export.String() + "/parts/part-0001.zip/content"

	w := a.public(path, `{"token":"`+a.token+`"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, a.plain, w.Body.Bytes())
	require.Len(t, a.events, 1)
	assert.Equal(t, lifecycle.ChannelEmailedLink, a.events[0].Payload.(map[string]any)["channel"])

	other, _, err := lifecycle.NewLinkToken(append(make([]byte, 31), 9))
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, a.public(path, `{"token":"`+other+`"}`).Code, "another token")
	assert.Equal(t, http.StatusBadRequest, a.public(path, `{"token":"short"}`).Code, "a token that is not 256 bits")
	assert.Equal(t, http.StatusBadRequest, a.public(path, `{"token":"`+a.token+`","extra":1}`).Code, "an unknown field")
	assert.Equal(t, http.StatusNotFound, a.public("/api/v1/public/tenant-exports/"+uuid.NewString()+"/parts/part-0001.zip/content", `{"token":"`+a.token+`"}`).Code,
		"an unknown export")
	assert.Equal(t, http.StatusNotFound, a.public("/api/v1/public/tenant-exports/x/parts/part-0001.zip/content", `{"token":"`+a.token+`"}`).Code,
		"an export id that is not an id")
}

func TestTenantExportRoutesMintALinkForTheDispatcherOnly(t *testing.T) {
	a := newTEAPI(t)
	path := "/api/v1/internal/tenants/" + a.tenant.String() + "/tenant-exports/" + a.export.String() + "/link"

	w := callInternalAs(a.router, http.MethodPost, path, a.tenant.String(), dispatcher, "notification-system")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var got map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, "owner@example.com", got["recipient"])
	assert.True(t, strings.HasPrefix(got["link"].(string), "https://app.example/export/"+a.export.String()+"#"), got["link"])
	assert.Equal(t, "2027-01-02T00:00:00Z", got["expires_at"])

	w = callInternalAs(a.router, http.MethodPost, path, a.tenant.String(), router, "notification-system")
	assert.Equal(t, http.StatusForbidden, w.Code, "the router is not on the allow-list of this route")
	assert.Contains(t, w.Body.String(), "CALLER_NOT_ADMITTED")

	bad := "/api/v1/internal/tenants/" + a.tenant.String() + "/tenant-exports/x/link"
	w = callInternalAs(a.router, http.MethodPost, bad, a.tenant.String(), dispatcher, "notification-system")
	assert.Equal(t, http.StatusNotFound, w.Code)
}
