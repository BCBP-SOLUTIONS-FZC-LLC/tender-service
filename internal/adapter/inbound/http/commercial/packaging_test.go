package commercial

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

// pkgh is the packaging routes over a Packaging service whose ports are mocks. Every transaction runs its function in
// place, no idempotency key is held, and the caller is a Tender Admin.
type pkgh struct {
	router  http.Handler
	store   *commercialmocks.MockPackageStore
	tenders *lifecyclemocks.MockTenderAccess
	checks  *commercialmocks.MockPackageRequestChecks
	keys    *commercialmocks.MockKeyInfoReader
	objects *mocks.MockPackageObjects
	crypto  *mocks.MockRecordKeys
	tender  uuid.UUID
	tenant  uuid.UUID
}

func newPkgh(t *testing.T) *pkgh {
	t.Helper()
	ctrl := gomock.NewController(t)
	h := &pkgh{
		store: commercialmocks.NewMockPackageStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
		checks: commercialmocks.NewMockPackageRequestChecks(ctrl), keys: commercialmocks.NewMockKeyInfoReader(ctrl),
		objects: mocks.NewMockPackageObjects(ctrl), crypto: mocks.NewMockRecordKeys(ctrl), tender: uuid.New(), tenant: uuid.New(),
	}
	tx := mocks.NewMockTransactor(ctrl)
	run := func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(run).AnyTimes()
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	idem := mocks.NewMockIdempotencyStore(ctrl)
	idem.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	idem.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	idem.EXPECT().Complete(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ evidence.Draft) (evidence.Entry, error) {
		return evidence.Entry{}, nil
	}).AnyTimes()
	svc := svccomm.NewPackaging(svccomm.PackagingDeps{
		Tx: tx, Store: h.store, Tenders: h.tenders, Checks: h.checks, Keys: h.keys, Objects: h.objects, RecordKeys: h.crypto,
		Evidence: log, Writes: write.NewRunner(tx, idem), MaxFiles: 10, MaxBytes: 1 << 30,
	})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: builtPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Packaging: svc}),
	})
	require.NoError(t, err)
	h.router = router
	return h
}

// loads makes the access port answer the Tender in the given state.
func (h *pkgh) loads(state lifecycle.State) {
	tender := lifecycle.Tender{ID: h.tender, TenantID: h.tenant, State: state, RecordVersion: 4}
	h.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), h.tender, gomock.Any(), gomock.Any()).Return(tender, nil).AnyTimes()
	h.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), h.tender).Return(tender, nil).AnyTimes()
	h.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
}

func (h *pkgh) do(method, path, body string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	req.Header.Set("x-tenant-id", h.tenant.String())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tender_admin")
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	return w
}

func (h *pkgh) rules() string { return "/tenders/" + h.tender.String() + "/packaging-rules" }

func (h *pkgh) base() string { return "/tenders/" + h.tender.String() + "/submission-packages" }

func (h *pkgh) item(id uuid.UUID) string { return h.base() + "/" + id.String() }

func pkghPackage(tender uuid.UUID, state string) commercial.SubmissionPackage {
	return commercial.SubmissionPackage{
		ID: uuid.New(), TenderID: tender, Kind: kindMainOffer, State: state, RulesSource: commercial.RulesFromNone, RulesHash: "h",
		RecordVersion: 2, CreatedAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
	}
}

func TestPackagingRefusalsBeforeAnyService(t *testing.T) {
	tender, pkg := uuid.NewString(), uuid.NewString()
	base := "/api/v1/tenders/" + tender + "/submission-packages"
	valid := `{"kind":"main_offer","artifact_ids":["` + uuid.NewString() + `"]}`
	key := []string{"Idempotency-Key", "k1"}
	text := []string{"Content-Type", "text/plain"}
	serveRefusals(t, []refusal{
		{name: "rules of a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/packaging-rules", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "set rules of a malformed Tender", method: http.MethodPut, path: "/api/v1/tenders/x/packaging-rules", body: `{"record_version":1}`, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "list of a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/submission-packages", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "request on a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/submission-packages", body: valid, headers: key, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "get of a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/submission-packages/" + pkg, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "get of a malformed package", method: http.MethodGet, path: base + "/x", status: 404, code: "SUBMISSION_PACKAGE_NOT_FOUND"},
		{name: "download of a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/submission-packages/" + pkg + "/content", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "download of a malformed package", method: http.MethodGet, path: base + "/x/content", status: 404, code: "SUBMISSION_PACKAGE_NOT_FOUND"},

		{name: "set rules without a media type", method: http.MethodPut, path: "/api/v1/tenders/" + tender + "/packaging-rules", body: `{"record_version":1}`, headers: text, status: 415, code: "UNSUPPORTED_MEDIA_TYPE"},
		{name: "set rules without a record version", method: http.MethodPut, path: "/api/v1/tenders/" + tender + "/packaging-rules", body: `{}`, status: 400, code: "VALIDATION_FAILED", field: "record_version"},
		{name: "set rules with an unknown field", method: http.MethodPut, path: "/api/v1/tenders/" + tender + "/packaging-rules", body: `{"record_version":1,"x":1}`, status: 400, code: "VALIDATION_FAILED", field: "x"},

		{name: "request without a key", method: http.MethodPost, path: base, body: valid, status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "request with the wrong media type", method: http.MethodPost, path: base, body: valid, headers: append(text, key...), status: 415, code: "UNSUPPORTED_MEDIA_TYPE"},
		{name: "request with an unknown field", method: http.MethodPost, path: base, body: `{"kind":"main_offer","artifact_ids":[],"x":1}`, headers: key, status: 400, code: "VALIDATION_FAILED", field: "x"},
		{name: "request without a kind", method: http.MethodPost, path: base, body: `{"artifact_ids":["` + uuid.NewString() + `"]}`, headers: key, status: 400, code: "VALIDATION_FAILED", field: "kind"},
		{name: "request with another kind", method: http.MethodPost, path: base, body: `{"kind":"correction","artifact_ids":["` + uuid.NewString() + `"]}`, headers: key, status: 400, code: "VALIDATION_FAILED", field: "kind"},
		{name: "request with another envelope", method: http.MethodPost, path: base, body: `{"kind":"main_offer","envelope":"x","artifact_ids":["` + uuid.NewString() + `"]}`, headers: key, status: 400, code: "VALIDATION_FAILED", field: "envelope"},
		{name: "request without artifacts", method: http.MethodPost, path: base, body: `{"kind":"revised_offer"}`, headers: key, status: 400, code: "VALIDATION_FAILED", field: "artifact_ids"},
		{name: "request with a body that does not parse", method: http.MethodPost, path: base, body: `{"kind":`, headers: key, status: 400, code: "VALIDATION_FAILED"},
		{name: "request with an artifact id that is no id", method: http.MethodPost, path: base, body: `{"kind":"main_offer","artifact_ids":["x"]}`, headers: key, status: 400, code: "VALIDATION_FAILED"},
		{name: "list with a bad limit", method: http.MethodGet, path: base + "?limit=0", status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "list with a bad cursor", method: http.MethodGet, path: base + "?cursor=%25", status: 400, code: "INVALID_CURSOR"},
	})
}

func TestPackagingRulesGetAndSet(t *testing.T) {
	for _, tc := range []struct {
		name, method, body string
	}{
		{name: "get", method: http.MethodGet},
		{name: "set clears the rules", method: http.MethodPut, body: `{"rules":null,"record_version":4}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPkgh(t)
			h.loads(lifecycle.StateActive)
			h.store.EXPECT().Rules(gomock.Any(), h.tenant, h.tender).Return(portcomm.RulesInForce{}, nil).AnyTimes()
			h.store.EXPECT().SetRules(gomock.Any(), h.tenant, h.tender, int64(4), gomock.Nil()).Return(int64(5), nil).AnyTimes()
			h.keys.EXPECT().LatestKeyInformation(gomock.Any(), h.tenant, h.tender).Return(documents.KeyVersion{}, documents.KeyInformation{}, documents.ErrNotFound).AnyTimes()

			w := h.do(tc.method, h.rules(), tc.body)

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			got := decodeBody(t, w)
			assert.Equal(t, "none", got["rules_source"])
			assert.Nil(t, got["rules"])
			assert.Equal(t, []any{}, got["submission_mechanics"])
			assert.EqualValues(t, 4, got["record_version"])
		})
	}
}

func TestPackagingRoutesRenderTheRefusalOfTheAccessCheck(t *testing.T) {
	for _, tc := range []struct{ name, method, body string }{
		{name: "get rules", method: http.MethodGet},
		{name: "set rules", method: http.MethodPut, body: `{"record_version":1}`},
		{name: "list", method: http.MethodGet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPkgh(t)
			h.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), h.tender, gomock.Any(), gomock.Any()).
				Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))
			path := h.rules()
			if tc.name == "list" {
				path = h.base()
			}

			w := h.do(tc.method, path, tc.body)

			require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
			assert.Equal(t, "TENDER_NOT_FOUND", decodeBody(t, w)["errorCode"])
		})
	}
}

func TestPackagingRulesJSON(t *testing.T) {
	set := rulesJSON(svccomm.RulesView{
		Rules: json.RawMessage(`{"entries":[]}`), Source: "tender", Hash: "abc", RecordVersion: 7,
		Mechanics: []svccomm.Mechanic{{FieldKey: "portal", Value: "https://x", Verification: "verified"}},
	})
	raw, err := json.Marshal(set)
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.Equal(t, map[string]any{"entries": []any{}}, got["rules"])
	assert.Equal(t, "abc", got["rules_hash"])
	assert.Equal(t, []any{map[string]any{"field_key": "portal", "value": "https://x", "verification": "verified"}}, got["submission_mechanics"])

	none := rulesJSON(svccomm.RulesView{Source: "none", Mechanics: []svccomm.Mechanic{}})
	assert.NotContains(t, none, "rules_hash")
	assert.Nil(t, none["rules"])
}

func TestPackagingRequestAnswers202WithThePackage(t *testing.T) {
	h := newPkgh(t)
	h.loads(lifecycle.StateActive)
	art := uuid.New()
	h.checks.EXPECT().CheckPackageRequest(gomock.Any(), gomock.Any(), kindMainOffer, gomock.Nil(), []uuid.UUID{art}).Return(nil)
	h.store.EXPECT().UncleanFileStates(gomock.Any(), h.tenant, []uuid.UUID{art}, gomock.Any()).Return(nil, nil)
	h.store.EXPECT().Rules(gomock.Any(), h.tenant, h.tender).Return(portcomm.RulesInForce{}, nil)
	h.store.EXPECT().Supersede(gomock.Any(), h.tenant, h.tender, kindMainOffer, gomock.Nil()).Return(nil)
	h.store.EXPECT().Insert(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, p commercial.SubmissionPackage) (commercial.SubmissionPackage, error) {
		return p, nil
	})
	stored := pkghPackage(h.tender, commercial.PackageAssembling)
	stored.Envelope = new("technical")
	h.store.EXPECT().Get(gomock.Any(), h.tenant, h.tender, gomock.Any()).Return(stored, nil)

	w := h.do(http.MethodPost, h.base(), `{"kind":"main_offer","artifact_ids":["`+art.String()+`","`+art.String()+`"]}`, "Idempotency-Key", "k1")

	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, stored.ID.String(), got["id"])
	assert.Equal(t, "assembling", got["state"])
	assert.Equal(t, "technical", got["envelope"])
	assert.NotContains(t, got, "manifest")
	assert.NotContains(t, got, "checks")
}

func TestPackagingRequestRendersTheRefusalOfTheService(t *testing.T) {
	h := newPkgh(t)
	h.loads(lifecycle.StateAssessing)

	w := h.do(http.MethodPost, h.base(), `{"kind":"main_offer","artifact_ids":["`+uuid.NewString()+`"]}`, "Idempotency-Key", "k1")

	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, "SUBMISSION_NOT_ALLOWED_IN_STATE", decodeBody(t, w)["errorCode"])
}

func TestPackagingGetAnswersThePackageOrTheRefusal(t *testing.T) {
	h := newPkgh(t)
	h.loads(lifecycle.StateActive)
	assembled := pkghPackage(h.tender, commercial.PackageAssembled)
	assembled.Manifest = []commercial.ManifestEntry{{Path: "a.pdf"}}
	assembled.Checks = []commercial.Check{{RuleKind: "package_size", Passed: true}}
	h.store.EXPECT().Get(gomock.Any(), h.tenant, h.tender, assembled.ID).Return(assembled, nil)
	missing := uuid.New()
	h.store.EXPECT().Get(gomock.Any(), h.tenant, h.tender, missing).Return(commercial.SubmissionPackage{}, commercial.ErrPackageNotFound)

	w := h.do(http.MethodGet, h.item(assembled.ID), "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeBody(t, w)
	assert.Equal(t, "assembled", got["state"])
	assert.Contains(t, got, "manifest")
	assert.Contains(t, got, "checks")

	w = h.do(http.MethodGet, h.item(missing), "")
	require.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, "SUBMISSION_PACKAGE_NOT_FOUND", decodeBody(t, w)["errorCode"])
}

func TestPackagingListPagesWithNextCursor(t *testing.T) {
	h := newPkgh(t)
	h.loads(lifecycle.StateActive)
	first, second := pkghPackage(h.tender, commercial.PackageAssembled), pkghPackage(h.tender, commercial.PackageFailed)
	first.Manifest = []commercial.ManifestEntry{{Path: "a.pdf"}}
	first.ArtifactIDs = []uuid.UUID{uuid.New()}
	second.CreatedAt = first.CreatedAt.Add(-time.Hour)
	var seen []*portcomm.PackageCursor
	h.store.EXPECT().List(gomock.Any(), h.tenant, h.tender, gomock.Any(), 2).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, after *portcomm.PackageCursor, _ int) ([]commercial.SubmissionPackage, error) {
			seen = append(seen, after)
			if after == nil {
				return []commercial.SubmissionPackage{first, second}, nil
			}
			return []commercial.SubmissionPackage{second}, nil
		}).Times(2)

	w := h.do(http.MethodGet, h.base()+"?limit=1", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	page := decodeBody(t, w)
	items := page["items"].([]any)
	require.Len(t, items, 1)
	row := items[0].(map[string]any)
	assert.Equal(t, first.ID.String(), row["id"])
	assert.NotContains(t, row, "manifest", "a list row holds no manifest")
	assert.Equal(t, []any{}, row["native_file_version_ids"])
	cursor, _ := page["next_cursor"].(string)
	require.NotEmpty(t, cursor)

	w = h.do(http.MethodGet, h.base()+"?limit=1&cursor="+cursor, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, decodeBody(t, w), "next_cursor")
	require.Len(t, seen, 2)
	assert.Nil(t, seen[0])
	require.NotNil(t, seen[1])
	assert.Equal(t, first.ID, seen[1].ID)
	assert.True(t, first.CreatedAt.Equal(seen[1].At))
}

func TestPackageJSONOptionalFields(t *testing.T) {
	base := pkghPackage(uuid.New(), commercial.PackageAssembling)
	full := pkghPackage(base.TenderID, commercial.PackageAssembled)
	env, count, size, reason, hash, at := "technical", 2, int64(10), "why", "hh", time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	full.Envelope, full.FailedCheckCount, full.SizeBytes, full.FailureReason, full.PackageHash, full.AssembledAt = &env, &count, &size, &reason, &hash, &at
	full.Manifest, full.Checks = []commercial.ManifestEntry{}, []commercial.Check{}
	keys := func(m map[string]any) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		return out
	}

	for _, k := range []string{"envelope", "failed_check_count", "package_hash", "size_bytes", "failure_reason", "assembled_at", "manifest", "checks"} {
		assert.NotContains(t, keys(packageJSON(base, true)), k)
		assert.Contains(t, keys(packageJSON(full, true)), k)
	}
	assert.NotContains(t, keys(packageJSON(full, false)), "manifest", "a list row holds no manifest")
	assert.NotContains(t, keys(packageJSON(full, false)), "checks")
	failed := full
	failed.State = commercial.PackageFailed
	assert.NotContains(t, keys(packageJSON(failed, true)), "manifest", "only an assembled package shows its manifest")
	assert.NotContains(t, keys(packageJSON(failed, true)), "checks")
	assert.Equal(t, "failed", packageJSON(failed, true)["state"])
	assert.Equal(t, &reason, packageJSON(failed, true)["failure_reason"])
	assert.Equal(t, []uuid.UUID{}, packageJSON(base, true)["artifact_ids"])
}

func TestByteRange(t *testing.T) {
	const size = 100
	tests := []struct {
		header       string
		want         *svccomm.ByteRange
		satisfiable  bool
		descriptions string
	}{
		{header: "bytes=0-9", want: &svccomm.ByteRange{Start: 0, Length: 10}, satisfiable: true},
		{header: "bytes=5-", want: &svccomm.ByteRange{Start: 5, Length: 95}, satisfiable: true},
		{header: "bytes=-5", want: &svccomm.ByteRange{Start: 95, Length: 5}, satisfiable: true},
		{header: "bytes=-500", want: &svccomm.ByteRange{Start: 0, Length: 100}, satisfiable: true},
		{header: "bytes=90-500", want: &svccomm.ByteRange{Start: 90, Length: 10}, satisfiable: true},
		{header: "bytes=99-99", want: &svccomm.ByteRange{Start: 99, Length: 1}, satisfiable: true},
		{header: "bytes=100-", want: nil, satisfiable: false},
		{header: "bytes=100-120", want: nil, satisfiable: false},
		{header: "items=0-9", satisfiable: true},
		{header: "bytes=0-9,20-29", satisfiable: true},
		{header: "bytes=5", satisfiable: true},
		{header: "bytes=-0", satisfiable: true},
		{header: "bytes=--5", satisfiable: true},
		{header: "bytes=-x", satisfiable: true},
		{header: "bytes=x-5", satisfiable: true},
		{header: "bytes=-1-5", satisfiable: true},
		{header: "bytes=9-5", satisfiable: true},
		{header: "bytes=5-x", satisfiable: true},
		{header: "bytes=", satisfiable: true},
	}
	for _, tc := range tests {
		t.Run(tc.header, func(t *testing.T) {
			got, ok := byteRange(tc.header, size)
			assert.Equal(t, tc.satisfiable, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

// pkghArchive stores plain as the one sealed object of an assembled package the mocks answer.
func (h *pkgh) archive(t *testing.T, plain []byte) commercial.SubmissionPackage {
	t.Helper()
	key := datakey.New(t)
	sealed, err := envelope.SealAll(key, plain)
	require.NoError(t, err)
	p := pkghPackage(h.tender, commercial.PackageAssembled)
	objectKey, size, sum := "pkg/"+p.ID.String(), int64(len(plain)), sha256.Sum256(plain)
	hash := hex.EncodeToString(sum[:])
	p.ObjectKey, p.SizeBytes, p.PackageHash = &objectKey, &size, &hash
	h.store.EXPECT().Get(gomock.Any(), h.tenant, h.tender, p.ID).Return(p, nil).AnyTimes()
	h.objects.EXPECT().Head(gomock.Any(), objectKey).Return(port.PackageObjectInfo{Size: int64(len(sealed)), Metadata: map[string]string{"wrapped-data-key": "w"}}, nil).AnyTimes()
	h.crypto.EXPECT().UnwrapRecordsDataKey(gomock.Any(), h.tenant, svccomm.TablePackage, p.ID, "w").Return(key, nil).AnyTimes()
	h.objects.EXPECT().Open(gomock.Any(), objectKey).DoAndReturn(func(context.Context, string) (io.ReadCloser, map[string]string, error) {
		return io.NopCloser(bytes.NewReader(sealed)), nil, nil
	}).AnyTimes()
	h.objects.EXPECT().ReadRange(gomock.Any(), objectKey, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, off, n int64) ([]byte, error) { return sealed[off : off+n], nil }).AnyTimes()
	return p
}

func TestPackagingDownload(t *testing.T) {
	plain := []byte("0123456789abcdefghij")
	tests := []struct {
		name, rangeHeader string
		status            int
		body, contentLen  string
		contentRange      string
	}{
		{name: "whole archive", status: 200, body: string(plain), contentLen: "20"},
		{name: "first ten bytes", rangeHeader: "bytes=0-9", status: 206, body: "0123456789", contentLen: "10", contentRange: "bytes 0-9/20"},
		{name: "open ended", rangeHeader: "bytes=15-", status: 206, body: "fghij", contentLen: "5", contentRange: "bytes 15-19/20"},
		{name: "suffix", rangeHeader: "bytes=-3", status: 206, body: "hij", contentLen: "3", contentRange: "bytes 17-19/20"},
		{name: "ignored form sends everything", rangeHeader: "bytes=0-1,4-5", status: 200, body: string(plain), contentLen: "20"},
		{name: "start beyond the archive", rangeHeader: "bytes=20-", status: 416, contentRange: "bytes */20"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newPkgh(t)
			h.loads(lifecycle.StateActive)
			p := h.archive(t, plain)
			headers := []string{}
			if tc.rangeHeader != "" {
				headers = append(headers, "Range", tc.rangeHeader)
			}

			w := h.do(http.MethodGet, h.item(p.ID)+"/content", "", headers...)

			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.contentRange, w.Header().Get("Content-Range"))
			if tc.status == http.StatusRequestedRangeNotSatisfiable {
				return
			}
			assert.Equal(t, tc.body, w.Body.String())
			assert.Equal(t, tc.contentLen, w.Header().Get("Content-Length"))
			assert.Equal(t, "bytes", w.Header().Get("Accept-Ranges"))
			assert.Equal(t, `attachment; filename="submission-package-`+p.ID.String()+`.zip"`, w.Header().Get("Content-Disposition"))
			assert.Equal(t, "application/zip", w.Header().Get("Content-Type"))
		})
	}
}

func TestPackagingDownloadRefusals(t *testing.T) {
	t.Run("a package that is not assembled", func(t *testing.T) {
		h := newPkgh(t)
		h.loads(lifecycle.StateActive)
		p := pkghPackage(h.tender, commercial.PackageAssembling)
		h.store.EXPECT().Get(gomock.Any(), h.tenant, h.tender, p.ID).Return(p, nil).Times(2)

		w := h.do(http.MethodGet, h.item(p.ID)+"/content", "", "Range", "bytes=0-1")

		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, "SUBMISSION_PACKAGE_NOT_READY", decodeBody(t, w)["errorCode"])
	})
	t.Run("an unknown package", func(t *testing.T) {
		h := newPkgh(t)
		h.loads(lifecycle.StateActive)
		id := uuid.New()
		h.store.EXPECT().Get(gomock.Any(), h.tenant, h.tender, id).Return(commercial.SubmissionPackage{}, commercial.ErrPackageNotFound)

		w := h.do(http.MethodGet, h.item(id)+"/content", "")

		require.Equal(t, http.StatusNotFound, w.Code)
		assert.Equal(t, "SUBMISSION_PACKAGE_NOT_FOUND", decodeBody(t, w)["errorCode"])
	})
	t.Run("an archive missing from the object store", func(t *testing.T) {
		h := newPkgh(t)
		h.loads(lifecycle.StateActive)
		p := pkghPackage(h.tender, commercial.PackageAssembled)
		key, size, hash := "k", int64(5), "h"
		p.ObjectKey, p.SizeBytes, p.PackageHash = &key, &size, &hash
		h.store.EXPECT().Get(gomock.Any(), h.tenant, h.tender, p.ID).Return(p, nil).Times(2)
		h.objects.EXPECT().Head(gomock.Any(), key).Return(port.PackageObjectInfo{}, port.ErrObjectMissing)

		w := h.do(http.MethodGet, h.item(p.ID)+"/content", "")

		require.GreaterOrEqual(t, w.Code, 500, w.Body.String())
		assert.Equal(t, "PACKAGE_INTEGRITY_FAILED", decodeBody(t, w)["errorCode"])
	})
	t.Run("a range the service refuses", func(t *testing.T) {
		h := newPkgh(t)
		h.loads(lifecycle.StateActive)
		p := pkghPackage(h.tender, commercial.PackageAssembled)
		key, hash, big, small := "k", "h", int64(100), int64(10)
		p.ObjectKey, p.PackageHash, p.SizeBytes = &key, &hash, &big
		shrunk := p
		shrunk.SizeBytes = &small
		gomock.InOrder(
			h.store.EXPECT().Get(gomock.Any(), h.tenant, h.tender, p.ID).Return(p, nil),
			h.store.EXPECT().Get(gomock.Any(), h.tenant, h.tender, p.ID).Return(shrunk, nil),
		)

		w := h.do(http.MethodGet, h.item(p.ID)+"/content", "", "Range", "bytes=50-")

		require.Equal(t, http.StatusRequestedRangeNotSatisfiable, w.Code)
		assert.Equal(t, "bytes */10", w.Header().Get("Content-Range"), "the size is the one the service read, not the one the handler read first")
	})
}
