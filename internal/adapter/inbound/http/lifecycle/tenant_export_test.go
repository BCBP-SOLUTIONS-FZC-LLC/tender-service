package lifecycle

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	libenv "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-encryption/pkg/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

// teAPI is the tenant export routes over mocked ports, with one ready export whose part holds plain.
type teAPI struct {
	router http.Handler
	tenant uuid.UUID
	export uuid.UUID
	token  string
	plain  []byte
	events []port.Event
	// keys are the data keys the service unwrapped.
	keys []*libenv.DataKey
	// enqueueErr, when set, fails every enqueue.
	enqueueErr error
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
		Protected: "cipher", ExportManifestHash: "abc", ExportLinkProtected: "link-cipher",
		ExportParts: []lifecycle.ExportPart{{PartName: "part-0001.zip", SizeBytes: int64(len(a.plain)), SHA256: "def"}},
	}
	store := lifecyclemocks.NewMockDepartureStore(ctrl)
	store.EXPECT().Departure(gomock.Any(), a.tenant).Return(row, nil).AnyTimes()
	store.EXPECT().DepartureByExport(gomock.Any(), a.export).Return(row, nil).AnyTimes()
	store.EXPECT().DepartureByExport(gomock.Any(), gomock.Any()).Return(lifecycle.Departure{}, lifecycle.ErrNotFound).AnyTimes()
	store.EXPECT().SetExportToken(gomock.Any(), a.tenant, a.export, gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()

	source, row2 := datakey.NewSource(t), uuid.New()
	key := source.Key(row2)
	sealed, err := envelope.SealAll(key, a.plain)
	require.NoError(t, err)
	object := append(binary.BigEndian.AppendUint32(nil, 3), "key"...)
	object = append(object, sealed...)
	objects := mocks.NewMockObjectStore(ctrl)
	objects.EXPECT().GetRange(gomock.Any(), lifecycle.ExportObjectKey(a.tenant, "part-0001.zip"), "", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ string, off, n int64) ([]byte, error) { return object[off : off+n], nil }).AnyTimes()
	keys := mocks.NewMockRecordKeys(ctrl)
	keys.EXPECT().UnwrapRecordsDataKey(gomock.Any(), a.tenant, lifecycle.DepartureTable, a.export, "key").DoAndReturn(
		func(context.Context, uuid.UUID, string, uuid.UUID, string) (*libenv.DataKey, error) {
			opened := source.Unwrap(row2, key.Wrapped())
			a.keys = append(a.keys, opened)
			return opened, nil
		}).AnyTimes()
	crypto := mocks.NewMockEncrypter(ctrl)
	var minted []byte
	crypto.EXPECT().Decrypt(gomock.Any(), a.tenant, gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
		out := make([][]byte, len(items))
		for i, it := range items {
			out[i] = []byte("owner@example.com")
			if it.Ciphertext == "link-cipher" {
				out[i] = minted

			}
		}
		return out, nil
	}).AnyTimes()
	crypto.EXPECT().Encrypt(gomock.Any(), a.tenant, lifecycle.DepartureTable, a.export, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, plain []byte) (string, error) {
			minted = plain
			return "link-cipher", nil
		}).AnyTimes()
	outbox := mocks.NewMockOutbox(ctrl)
	outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, ev ...port.Event) error {
		if a.enqueueErr != nil {
			return a.enqueueErr
		}
		a.events = append(a.events, ev...)
		return nil
	}).AnyTimes()
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), a.tenant, gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()

	idem := mocks.NewMockIdempotencyStore(ctrl)
	var answered *idempotency.Result
	var fingerprint string
	idem.EXPECT().Lookup(gomock.Any(), a.tenant, "k-1").DoAndReturn(func(context.Context, uuid.UUID, string) (*idempotency.Record, error) {
		if answered == nil {
			return nil, nil
		}
		return &idempotency.Record{Fingerprint: fingerprint, Result: answered}, nil
	}).AnyTimes()
	idem.EXPECT().Claim(gomock.Any(), a.tenant, "k-1", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _, fp string, _ *time.Time) (*idempotency.Record, error) {
			fingerprint = fp
			return nil, nil
		}).AnyTimes()
	idem.EXPECT().Complete(gomock.Any(), a.tenant, "k-1", gomock.Any()).DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, res idempotency.Result) error {
		answered = &res
		return nil
	}).AnyTimes()
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()

	svc := svclc.NewTenantExports(svclc.TenantExportDeps{
		Writes: write.NewRunner(tx, idem),
		Tx:     tx, Store: store, Objects: objects, RecordKeys: keys, Crypto: crypto, Outbox: outbox,
		LinkBaseURL: "https://app.example/export", Window: 24 * time.Hour, Now: func() time.Time { return opened.Add(time.Hour) },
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

func TestTenantExportRoutesStreamAPartAndRecordEveryCallWithItsRange(t *testing.T) {
	a := newTEAPI(t)
	path := "/api/v1/tenant-export/parts/part-0001.zip/content"

	w := a.user(http.MethodGet, path, "tenant_admin")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, a.plain, w.Body.Bytes())
	assert.Equal(t, "application/octet-stream", w.Header().Get("Content-Type"))
	require.Len(t, a.events, 1)
	last := int64(len(a.plain) - 1)
	assert.Equal(t, lifecycle.ExportDownloadedEvent(a.export, "part-0001.zip", lifecycle.ChannelInterface, 0, last), a.events[0].Payload)

	w = a.user(http.MethodGet, path, "tenant_admin", "Range", "bytes=10-19")
	require.Equal(t, http.StatusPartialContent, w.Code)
	assert.Equal(t, a.plain[10:20], w.Body.Bytes())
	require.Len(t, a.events, 2, "a resumed call is recorded too")
	assert.Equal(t, lifecycle.ExportDownloadedEvent(a.export, "part-0001.zip", lifecycle.ChannelInterface, 10, 19), a.events[1].Payload)

	w = a.user(http.MethodGet, path, "tenant_admin", "Range", "bytes=0-9")
	require.Equal(t, http.StatusPartialContent, w.Code)
	require.Len(t, a.events, 3)
	assert.Equal(t, lifecycle.ExportDownloadedEvent(a.export, "part-0001.zip", lifecycle.ChannelInterface, 0, 9), a.events[2].Payload)

	w = a.user(http.MethodGet, path, "tenant_admin", "Range", "bytes=5000-")
	assert.Equal(t, http.StatusRequestedRangeNotSatisfiable, w.Code)
	assert.Len(t, a.events, 3, "a call that serves no byte records nothing")

	w = a.user(http.MethodGet, "/api/v1/tenant-export/parts/part-0009.zip/content", "tenant_admin")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "TENANT_EXPORT_NOT_FOUND")

	require.NotEmpty(t, a.keys)
	for i, key := range a.keys {
		assert.True(t, datakey.Closed(key), "the data key of call %d is closed with its response", i)
	}
}

func TestTenantExportRoutesStreamToTheHolderOfTheLinkWithNoSession(t *testing.T) {
	a := newTEAPI(t)
	path := "/api/v1/public/tenant-exports/" + a.export.String() + "/parts/part-0001.zip/content"

	w := a.public(path, `{"token":"`+a.token+`"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, a.plain, w.Body.Bytes())
	require.Len(t, a.events, 1)
	assert.Equal(t, lifecycle.ChannelEmailedLink, a.events[0].Payload.(map[string]any)["channel"])

	w = a.public(path, `{"token":"`+a.token+`"}`, "Range", "bytes=100-199")
	require.Equal(t, http.StatusPartialContent, w.Code)
	require.Len(t, a.events, 2, "a resumed call by link is recorded too")
	assert.Equal(t, lifecycle.ExportDownloadedEvent(a.export, "part-0001.zip", lifecycle.ChannelEmailedLink, 100, 199), a.events[1].Payload)
	a.events = a.events[:1]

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

func TestTenantExportRoutesRefuseABodyThatCarriesNoToken(t *testing.T) {
	a := newTEAPI(t)
	path := "/api/v1/public/tenant-exports/" + a.export.String() + "/parts/part-0001.zip/content"

	for _, body := range []string{`{}`, `{"token":"` + a.token + `="}`, `{"token":"` + a.token + `A"}`, `{"token":12}`, `{`,
		`{"token":"` + a.token + `"}{}`} {
		w := a.public(path, body)
		assert.Equal(t, http.StatusBadRequest, w.Code, body)
		assert.Contains(t, w.Body.String(), "VALIDATION_FAILED", body)
	}
	assert.Empty(t, a.events)
}

func TestTenantExportRoutesRecordOneSpanForSeveralRanges(t *testing.T) {
	a := newTEAPI(t)

	w := a.user(http.MethodGet, "/api/v1/tenant-export/parts/part-0001.zip/content", "tenant_admin", "Range", "bytes=0-9,100-109")

	require.Equal(t, http.StatusPartialContent, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "multipart/byteranges")
	require.Len(t, a.events, 1)
	assert.Equal(t, lifecycle.ExportDownloadedEvent(a.export, "part-0001.zip", lifecycle.ChannelInterface, 0, 109), a.events[0].Payload)
}

func TestTenantExportRoutesStreamNoByteWhenTheDownloadCannotBeRecorded(t *testing.T) {
	a := newTEAPI(t)
	a.enqueueErr = errors.New("outbox down")

	w := a.user(http.MethodGet, "/api/v1/tenant-export/parts/part-0001.zip/content", "tenant_admin")

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), "INTERNAL_ERROR")
	assert.NotContains(t, w.Body.String(), "0123456789")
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

func TestTenantExportRoutesReturnTheSameLinkToARetriedKeyedRequest(t *testing.T) {
	a := newTEAPI(t)
	path := "/api/v1/internal/tenants/" + a.tenant.String() + "/tenant-exports/" + a.export.String() + "/link"
	send := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("x-tenant-id", a.tenant.String())
		req.Header.Set("x-user-id", "notification-system")
		req.Header.Set("x-tenant-roles", "notification-system")
		req.Header.Set("x-forwarded-client-cert", `By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://`+dispatcher)
		req.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		a.router.ServeHTTP(w, req)
		return w
	}
	first := send("k-1")
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	again := send("k-1")
	require.Equal(t, http.StatusOK, again.Code, again.Body.String())
	assert.JSONEq(t, first.Body.String(), again.Body.String())

	assert.Equal(t, http.StatusBadRequest, send(strings.Repeat("k", 300)).Code, "a key that is not a valid key")
}

func TestTenantExportRoutesRecordExactlyTheBytesAConditionalOrRangedCallServes(t *testing.T) {
	const none = -1
	cases := []struct {
		name     string
		headers  []string
		status   int
		from, to int // the bytes served and recorded; none for a call that serves nothing
	}{
		{"no header", nil, http.StatusOK, 0, 999},
		{"one range", []string{"Range", "bytes=10-19"}, http.StatusPartialContent, 10, 19},
		{"a range with spaces", []string{"Range", "bytes= 10 - 19"}, http.StatusPartialContent, 10, 19},
		{"If-Range with a range outside the part", []string{"Range", "bytes=999999-", "If-Range", `"x"`}, http.StatusOK, 0, 999},
		{"If-Range with one byte", []string{"Range", "bytes=0-0", "If-Range", `"x"`}, http.StatusOK, 0, 999},
		{"If-Range with a date", []string{"Range", "bytes=0-0", "If-Range", "Fri, 01 Jan 2027 00:00:00 GMT"}, http.StatusOK, 0, 999},
		{"If-None-Match", []string{"If-None-Match", "*"}, http.StatusOK, 0, 999},
		{"If-Match", []string{"If-Match", `"x"`}, http.StatusOK, 0, 999},
		{"If-Unmodified-Since", []string{"If-Unmodified-Since", "Fri, 01 Jan 2027 00:00:00 GMT"}, http.StatusOK, 0, 999},
		{"If-Match with a range", []string{"Range", "bytes=10-19", "If-Match", `"x"`}, http.StatusPartialContent, 10, 19},
		{"a range outside the part", []string{"Range", "bytes=999999-"}, http.StatusRequestedRangeNotSatisfiable, none, none},
		{"a malformed range after a good one", []string{"Range", "bytes=0-9,abc"}, http.StatusRequestedRangeNotSatisfiable, none, none},
		{"another range unit", []string{"Range", "items=0-1"}, http.StatusRequestedRangeNotSatisfiable, none, none},
		{"an empty suffix", []string{"Range", "bytes=-0"}, http.StatusPartialContent, none, none},
		{"more ranges than are honoured", []string{"Range", "bytes=" + strings.Repeat("0-0,", 200) + "0-0"}, http.StatusOK, 0, 999},
	}
	routes := map[string]func(a *teAPI, headers []string) *httptest.ResponseRecorder{
		lifecycle.ChannelInterface: func(a *teAPI, headers []string) *httptest.ResponseRecorder {
			return a.user(http.MethodGet, "/api/v1/tenant-export/parts/part-0001.zip/content", "tenant_admin", headers...)
		},
		lifecycle.ChannelEmailedLink: func(a *teAPI, headers []string) *httptest.ResponseRecorder {
			return a.public("/api/v1/public/tenant-exports/"+a.export.String()+"/parts/part-0001.zip/content", `{"token":"`+a.token+`"}`, headers...)
		},
	}
	for channel, call := range routes {
		for _, tc := range cases {
			t.Run(channel+"/"+tc.name, func(t *testing.T) {
				a := newTEAPI(t)
				w := call(a, tc.headers)
				assert.Equal(t, tc.status, w.Code)
				if tc.from == none {
					if tc.status == http.StatusPartialContent {
						assert.Empty(t, w.Body.Bytes())
					}
					assert.Empty(t, a.events, "a call that serves no byte records nothing")
					return
				}
				assert.Equal(t, a.plain[tc.from:tc.to+1], w.Body.Bytes())
				require.Len(t, a.events, 1)
				assert.Equal(t, lifecycle.ExportDownloadedEvent(a.export, "part-0001.zip", channel, int64(tc.from), int64(tc.to)), a.events[0].Payload)
			})
		}
	}
}
