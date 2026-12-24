package documents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	apispec "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/api"
	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/envelope"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/test/datakey"
)

// builtPhase is the latest release phase the module's routes belong to.
const builtPhase = 2

func TestRoutesAreDeployedSpecOperations(t *testing.T) {
	routes := Routes(Services{})
	doc, err := openapi3.NewLoader().LoadFromData(apispec.OpenAPI)
	require.NoError(t, err)
	for _, phase := range []int{1, builtPhase} {
		r, err := web.NewRouter(web.Config{
			Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
			AppEnv: "dev", DeployedPhase: phase, DB: web.PingFunc(func(context.Context) error { return nil }),
			Routes: routes,
		})
		require.NoError(t, err, "every route is an operation of api/openapi.yaml")
		registered := map[string]bool{}
		for _, rt := range r.Routes() {
			registered[rt.Method+" "+rt.Path] = true
		}
		for _, rt := range routes.User {
			assert.Equal(t, rt.Phase <= phase, registered[rt.Method+" "+web.UserPrefix+rt.Path], "phase %d: %s", phase, rt.Path)
			method, path, _ := strings.Cut(web.SpecOperation(web.UserPrefix, rt), " ")
			fresh, _ := doc.Paths.Find(path).GetOperation(method).Extensions["x-fresh-auth"].(bool)
			assert.Equal(t, fresh, rt.FreshAuth, path)
		}
		for _, rt := range routes.Internal {
			assert.Equal(t, rt.Phase <= phase, registered[rt.Method+" "+web.InternalPrefix+rt.Path], "phase %d: %s", phase, rt.Path)
		}
	}
}

// §7.2.19: a download whose bytes fail the check against the row is never taken as complete: a failure found before the
// headers is an error answer, a later one breaks the connection off.
func TestADownloadThatFailsTheCheckIsBrokenOff(t *testing.T) {
	source := datakey.NewSource(t)
	for name, size := range map[string]int{"an empty file": 0, "one part": 64, "two parts": envelope.PartSize + 64} {
		ctrl := gomock.NewController(t)
		tenant, tender, row, document := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		sealingKey := source.Key(row)
		plain := bytes.Repeat([]byte("a"), size)
		sealed, err := envelope.SealAll(sealingKey, plain)
		require.NoError(t, err)
		other := sha256.Sum256(bytes.Repeat([]byte("b"), max(size, 1)))
		wrapped, objectVersion, fileName := "w", "v1", "a.bin"
		version := documents.Version{ID: row, TenantID: tenant, TenderID: &tender, DocumentID: document, ObjectKey: "tenants/x/" + row.String(),
			ObjectVersionID: &objectVersion, WrappedDataKey: &wrapped, SizeBytes: int64(size), ContentHash: hex.EncodeToString(other[:]),
			ScanState: documents.ScanClean, Name: &fileName, MediaType: "application/octet-stream"}

		tenders, store := lifecyclemocks.NewMockTenderAccess(ctrl), docmocks.NewMockStore(ctrl)
		objects, keys := mocks.NewMockObjectStore(ctrl), mocks.NewMockKeyService(ctrl)
		tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender}, nil)
		store.EXPECT().Get(gomock.Any(), tenant, row).Return(version, nil)
		keys.EXPECT().UnwrapDataKey(gomock.Any(), tenant, "document_version", row, wrapped).Return(source.Unwrap(row, sealingKey.Wrapped()), nil)
		objects.EXPECT().Get(gomock.Any(), version.ObjectKey, objectVersion).Return(io.NopCloser(bytes.NewReader(sealed)), nil)
		docs := svcdoc.New(svcdoc.Config{}, tenders, store, objects, nil, nil, nil, nil).WithKeys(keys)

		router, err := web.NewRouter(web.Config{
			Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
			AppEnv: "test", DeployedPhase: builtPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
			Routes: Routes(Services{Documents: docs}),
		})
		require.NoError(t, err)
		server := httptest.NewServer(router)
		t.Cleanup(server.Close)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/tenders/"+tender.String()+"/documents/"+
			document.String()+"/versions/"+row.String()+"/content", nil)
		require.NoError(t, err)
		req.Header.Set("x-tenant-id", tenant.String())
		req.Header.Set("x-user-id", uuid.NewString())
		req.Header.Set("x-tenant-roles", "tender_admin")
		res, err := server.Client().Do(req)
		require.NoError(t, err, name)
		got, err := io.ReadAll(res.Body)
		require.NoError(t, res.Body.Close())
		if size <= envelope.PartSize {
			require.NoError(t, err, name)
			assert.Equal(t, http.StatusInternalServerError, res.StatusCode, name)
			assert.Contains(t, string(got), "INTERNAL_ERROR", name)
			continue
		}
		require.ErrorIs(t, err, io.ErrUnexpectedEOF, name)
		assert.Less(t, len(got), size, name)
	}
}

// refusal is one request the module's routes answer with an error before any service is called.
type refusal struct {
	name, method, path, body string
	status                   int
	code                     string
	field                    string
	headers                  []string
}

// serveRefusals sends each request through the real router as a Tender Admin, over routes whose services are absent.
func serveRefusals(t *testing.T, rows []refusal) {
	t.Helper()
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: builtPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{}),
	})
	require.NoError(t, err)
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			req := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
			req.Header.Set("x-tenant-id", uuid.NewString())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", "tender_admin")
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

func TestUploadAndRecordingRefusals(t *testing.T) {
	tender := "/api/v1/tenders/" + uuid.NewString() + "/documents"
	file := `{"client_file_id":"a","name":"a.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"` + strings.Repeat("a", 64) + `"}`
	many := strings.TrimSuffix(strings.Repeat(file+",", 21), ",")
	recorded := func(extra string) string {
		return `{"documents":[{"upload_id":"` + uuid.NewString() + `","name":"a.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"` +
			strings.Repeat("a", 64) + `"` + extra + `}]}`
	}
	key := []string{"Idempotency-Key", "k1"}
	text := []string{"Content-Type", "text/plain"}
	serveRefusals(t, []refusal{
		{name: "upload URLs for a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/documents/upload-urls", body: `{}`,
			status: 404, code: "TENDER_NOT_FOUND"},
		{name: "upload URLs with a body that is not JSON", method: http.MethodPost, path: tender + "/upload-urls", body: `x`,
			status: 415, code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "upload URLs with an unknown field", method: http.MethodPost, path: tender + "/upload-urls", body: `{"files":[` + file + `],"extra":1}`,
			status: 400, code: "VALIDATION_FAILED", field: "extra"},
		{name: "upload URLs with no file", method: http.MethodPost, path: tender + "/upload-urls", body: `{"files":[]}`,
			status: 400, code: "VALIDATION_FAILED", field: "files"},
		{name: "upload URLs for more than the batch", method: http.MethodPost, path: tender + "/upload-urls", body: `{"files":[` + many + `]}`,
			status: 413, code: "UPLOAD_BATCH_TOO_LARGE"},
		{name: "upload URLs for a file with no name", method: http.MethodPost, path: tender + "/upload-urls", body: `{"files":[{"client_file_id":"a"}]}`,
			status: 400, code: "VALIDATION_FAILED", field: "files[0].name"},
		{name: "archive URL for a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/documents/archive-upload-urls", body: `{}`,
			status: 404, code: "TENDER_NOT_FOUND"},
		{name: "archive URL with a body that is not JSON", method: http.MethodPost, path: tender + "/archive-upload-urls", body: `x`,
			status: 415, code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "archive URL with an unknown field", method: http.MethodPost, path: tender + "/archive-upload-urls", body: `{"extra":1}`,
			status: 400, code: "VALIDATION_FAILED", field: "extra"},
		{name: "archive URL for a file with no size", method: http.MethodPost, path: tender + "/archive-upload-urls", body: `{"name":"a.zip"}`,
			status: 400, code: "VALIDATION_FAILED", field: "size_bytes"},
		{name: "recording for a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/documents", body: recorded(""),
			status: 404, code: "TENDER_NOT_FOUND", headers: key},
		{name: "recording with a body that is not JSON", method: http.MethodPost, path: tender, body: `x`,
			status: 415, code: "UNSUPPORTED_MEDIA_TYPE", headers: append(text, key...)},
		{name: "recording without a key", method: http.MethodPost, path: tender, body: recorded(""),
			status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "recording with an unknown field", method: http.MethodPost, path: tender, body: `{"documents":[],"extra":1}`,
			status: 400, code: "VALIDATION_FAILED", field: "extra", headers: key},
		{name: "recording a document with an unknown field", method: http.MethodPost, path: tender, body: recorded(`,"bogus":1`),
			status: 400, code: "VALIDATION_FAILED", field: "bogus", headers: key},
		{name: "recording no document", method: http.MethodPost, path: tender, body: `{"documents":[]}`,
			status: 400, code: "VALIDATION_FAILED", field: "documents", headers: key},
		{name: "recording a file with no upload id", method: http.MethodPost, path: tender,
			body:   `{"documents":[{"name":"a.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"` + strings.Repeat("a", 64) + `"}]}`,
			status: 400, code: "VALIDATION_FAILED", field: "documents[0].upload_id", headers: key},
		{name: "recording a kind that is neither file nor archive", method: http.MethodPost, path: tender, body: recorded(`,"kind":"folder"`),
			status: 400, code: "VALIDATION_FAILED", field: "documents[0].kind", headers: key},
		{name: "recording a vendor offer", method: http.MethodPost, path: tender, body: recorded(`,"vendor_id":"` + uuid.NewString() + `"`),
			status: 400, code: "VALIDATION_FAILED", field: "documents[0].vendor_id", headers: key},
		{name: "recording a role that is too long", method: http.MethodPost, path: tender, body: recorded(`,"document_role":"` + strings.Repeat("r", 65) + `"`),
			status: 400, code: "VALIDATION_FAILED", field: "documents[0].document_role", headers: key},
	})
}

func TestRequestBounds_AnswerTheFailingFieldBeforeAnyService(t *testing.T) {
	tender := "/api/v1/tenders/" + uuid.NewString()
	docs := tender + "/documents"
	doc := docs + "/" + uuid.NewString()
	field := tender + "/key-information/fields/bid_bond"
	mark := tender + "/returnables/bid_bond/mark"
	key := []string{"Idempotency-Key", "k1"}
	hash := strings.Repeat("a", 64)
	var rows []refusal
	invalid := func(method, path, body string, headers []string, fields ...string) {
		for _, f := range fields {
			rows = append(rows, refusal{name: method + " " + path + " " + body + " " + f, method: method, path: path, body: body,
				status: http.StatusBadRequest, code: "VALIDATION_FAILED", field: `"` + f + `"`, headers: headers})
		}
	}
	for _, body := range []string{`{}`, `{"files":null}`} {
		invalid(http.MethodPost, docs+"/upload-urls", body, nil, "files")
	}
	invalid(http.MethodPost, docs+"/upload-urls", `{"files":[null]}`, nil,
		"files[0].client_file_id", "files[0].name", "files[0].size_bytes", "files[0].media_type", "files[0].sha256")
	invalid(http.MethodPost, docs+"/archive-upload-urls", `{"name":"a.zip","size_bytes":1}`, nil, "media_type", "sha256")
	invalid(http.MethodPost, docs, `{"documents":[{"upload_id":"`+uuid.NewString()+`"}]}`, key,
		"documents[0].name", "documents[0].size_bytes", "documents[0].media_type", "documents[0].sha256")
	for _, role := range []string{"", "a\\u0007b"} {
		invalid(http.MethodPost, docs, `{"documents":[{"upload_id":"`+uuid.NewString()+
			`","name":"a.pdf","size_bytes":1,"media_type":"a/b","sha256":"`+hash+`","document_role":"`+role+`"}]}`, key, "documents[0].document_role")
	}
	for _, v := range []string{"0", "-1", "abc", "1.5", ""} {
		invalid(http.MethodGet, tender+"/key-information?version_no="+v, "", nil, "version_no")
	}
	for _, v := range []string{"0", "101", "-1", "abc"} {
		invalid(http.MethodGet, tender+"/key-information/versions?limit="+v, "", nil, "limit")
		invalid(http.MethodGet, doc+"/versions?limit="+v, "", nil, "limit")
		invalid(http.MethodGet, docs+"?limit="+v, "", nil, "limit")
	}
	for _, v := range []string{`"field_revision":0`, `"kti_version_no":0,"field_revision":0`, `"kti_version_no":-1,"field_revision":0`} {
		invalid(http.MethodPatch, field, `{`+v+`,"change":"confirm"}`, nil, "kti_version_no")
		invalid(http.MethodPut, mark, `{`+v+`,"status":"supplied"}`, nil, "kti_version_no")
	}
	for _, v := range []string{`"kti_version_no":1`, `"kti_version_no":1,"field_revision":-1`} {
		invalid(http.MethodPatch, field, `{`+v+`,"change":"confirm"}`, nil, "field_revision")
		invalid(http.MethodPut, mark, `{`+v+`,"status":"supplied"}`, nil, "field_revision")
	}
	invalid(http.MethodPatch, field, `{"kti_version_no":1,"field_revision":0}`, nil, "change")
	for _, v := range []string{``, `,"status":null`, `,"status":""`, `,"status":"done"`} {
		invalid(http.MethodPut, mark, `{"kti_version_no":1,"field_revision":0`+v+`}`, nil, "status")
	}
	invalid(http.MethodPost, "/api/v1/tenant-documents/upload-urls", `{"files":[],"extra":1}`, nil, "extra")

	encode := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for _, cursor := range []string{"!!!", encode("x"), encode(`{"i":"` + uuid.Nil.String() + `","a":"2026-01-01T00:00:00Z"}`), encode(`{"i":"` + uuid.NewString() + `"}`)} {
		rows = append(rows, refusal{name: "a list cursor " + cursor, method: http.MethodGet, path: docs + "?cursor=" + cursor,
			status: http.StatusBadRequest, code: "INVALID_CURSOR"})
	}
	version := uuid.NewString()
	for name, path := range map[string]string{
		"document": docs + "/x/versions/" + version, "version": doc + "/versions/x",
	} {
		for _, action := range []string{"/restore", "/move", "/retry"} {
			rows = append(rows, refusal{name: action + " of a malformed " + name, method: http.MethodPost, path: path + action, body: `{}`,
				status: http.StatusNotFound, code: "DOCUMENT_VERSION_NOT_FOUND", headers: key})
		}
	}
	serveRefusals(t, rows)
}

// The boundaries of one file of an upload or recording request (OpenAPI UploadUrlRequest).
func TestUploadFileBounds(t *testing.T) {
	media := "a/" + strings.Repeat("b", 253)
	good := func() uploadJSON {
		id, name, size, mt, hash := strings.Repeat("é", 100), strings.Repeat("é", 500), int64(1), media, strings.Repeat("0f", 32)
		return uploadJSON{ClientFileID: &id, Name: &name, SizeBytes: &size, MediaType: &mt, SHA256: &hash}
	}
	_, bad := good().upload("", true)
	assert.Empty(t, bad, "every value at its upper bound, and the smallest size, is accepted")
	for name, c := range map[string]struct {
		change func(*uploadJSON)
		field  string
	}{
		"a client file id of 101":  {func(u *uploadJSON) { s := strings.Repeat("é", 101); u.ClientFileID = &s }, "client_file_id"},
		"a name of 501":            {func(u *uploadJSON) { s := strings.Repeat("é", 501); u.Name = &s }, "name"},
		"an empty name":            {func(u *uploadJSON) { s := ""; u.Name = &s }, "name"},
		"a name with a control":    {func(u *uploadJSON) { s := "a\x07b"; u.Name = &s }, "name"},
		"a name that is not UTF-8": {func(u *uploadJSON) { s := "a\xffb"; u.Name = &s }, "name"},
		"a negative size":          {func(u *uploadJSON) { n := int64(-1); u.SizeBytes = &n }, "size_bytes"},
		"a media type of 256":      {func(u *uploadJSON) { s := media + "b"; u.MediaType = &s }, "media_type"},
		"an upper-case media type": {func(u *uploadJSON) { s := "Application/pdf"; u.MediaType = &s }, "media_type"},
		"a media type of 3 parts":  {func(u *uploadJSON) { s := "a/b/c"; u.MediaType = &s }, "media_type"},
		"a media type of 1 part":   {func(u *uploadJSON) { s := "zip"; u.MediaType = &s }, "media_type"},
		"a hash of 63":             {func(u *uploadJSON) { s := strings.Repeat("a", 63); u.SHA256 = &s }, "sha256"},
		"a hash of 65":             {func(u *uploadJSON) { s := strings.Repeat("a", 65); u.SHA256 = &s }, "sha256"},
		"a hash that is not hex":   {func(u *uploadJSON) { s := strings.Repeat("g", 64); u.SHA256 = &s }, "sha256"},
	} {
		u := good()
		c.change(&u)
		_, bad := u.upload("", true)
		if assert.Len(t, bad, 1, name) {
			assert.Equal(t, c.field, bad[0].Field, name)
		}
	}
}

func TestRecordingOfAVendorOfferFromPhase2_HalfAPair_NamesTheMissingField(t *testing.T) {
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: 2, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{DeployedPhase: 2}),
	})
	require.NoError(t, err)
	id := uuid.NewString()
	for name, c := range map[string]struct{ extra, field, other string }{
		"package without vendor": {extra: `,"package_id":"` + id + `"`, field: "documents[0].vendor_id", other: "documents[0].package_id"},
		"vendor without package": {extra: `,"vendor_id":"` + id + `"`, field: "documents[0].package_id", other: "documents[0].vendor_id"},
		"a partner":              {extra: `,"partner_id":"` + id + `","package_id":"` + id + `","vendor_id":"` + id + `"`, field: "documents[0].partner_id", other: "documents[0].package_id"},
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"documents":[{"upload_id":"` + uuid.NewString() + `","name":"a.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"` +
				strings.Repeat("a", 64) + `"` + c.extra + `}]}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/tenders/"+uuid.NewString()+"/documents", strings.NewReader(body))
			req.Header.Set("x-tenant-id", uuid.NewString())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", "tender_admin")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "k1")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), c.field)
			assert.NotContains(t, w.Body.String(), c.other)
		})
	}
}

func TestOfferFields_PartnerDocument(t *testing.T) {
	id := uuid.New()
	fields := func(bad []*errcode.FieldError) []string {
		var out []string
		for _, f := range bad {
			out = append(out, f.Field)
		}
		return out
	}
	t.Run("phase 1 refuses a partner like every other vendor-offer field", func(t *testing.T) {
		assert.Equal(t, []string{"d.partner_id"}, fields((&handlers{phase: 1}).offerFields("d.", nil, nil, &id)))
	})
	t.Run("phase 1 names every field that was sent", func(t *testing.T) {
		assert.Equal(t, []string{"d.vendor_id"}, fields((&handlers{phase: 1}).offerFields("d.", nil, &id, nil)))
		assert.Equal(t, []string{"d.package_id", "d.vendor_id"}, fields((&handlers{phase: 1}).offerFields("d.", &id, &id, nil)))
	})
	t.Run("from phase 2 a partner alone is a partner's document", func(t *testing.T) {
		assert.Empty(t, (&handlers{phase: 2}).offerFields("d.", nil, nil, &id))
	})
	t.Run("a partner with a Package or a vendor is refused", func(t *testing.T) {
		assert.Equal(t, []string{"d.partner_id"}, fields((&handlers{phase: 2}).offerFields("d.", &id, &id, &id)))
		assert.Equal(t, []string{"d.vendor_id", "d.partner_id"}, fields((&handlers{phase: 2}).offerFields("d.", &id, nil, &id)))
	})
	t.Run("a vendor offer with no partner is checked as before", func(t *testing.T) {
		assert.Empty(t, (&handlers{phase: 2}).offerFields("d.", &id, &id, nil))
	})
}

func TestVersionsJSON_PartnerVersion_ShowsPartnerID(t *testing.T) {
	partner := uuid.New()
	out := versionsJSON([]documents.Version{{ID: uuid.New(), PartnerID: &partner}, {ID: uuid.New()}})
	require.Len(t, out, 2)
	assert.Equal(t, &partner, out[0]["partner_id"])
	v, ok := out[1]["partner_id"]
	assert.True(t, ok, "the key is present with a null value")
	assert.Equal(t, (*uuid.UUID)(nil), v)
}

func TestVersionsJSONShowsTheScanState(t *testing.T) {
	out := versionsJSON([]documents.Version{{ID: uuid.New(), ScanState: documents.ScanInfected}})
	require.Len(t, out, 1)
	assert.Equal(t, documents.ScanInfected, out[0]["scan_state"])
}

func TestArchiveUploadURLs_BadName_RefusesOnlyTheName(t *testing.T) {
	t.Parallel()
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{}),
	})
	require.NoError(t, err)
	rest := `"size_bytes":3,"media_type":"application/zip","sha256":"` + strings.Repeat("a", 64) + `"`
	cases := []struct {
		name string
		body string
	}{
		{name: "name missing", body: `{` + rest + `}`},
		{name: "name empty", body: `{"name":"",` + rest + `}`},
		{name: "name of 501 characters", body: `{"name":"` + strings.Repeat("a", 501) + `",` + rest + `}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/tenders/"+uuid.NewString()+"/documents/archive-upload-urls", strings.NewReader(tc.body))
			req.Header.Set("x-tenant-id", uuid.NewString())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", "tender_admin")
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "VALIDATION_FAILED", problem["errorCode"])
			assert.Equal(t, []string{"name"}, documentsProblemFields(t, problem))
		})
	}
}

func TestListAndReadRefusals(t *testing.T) {
	tender := uuid.NewString()
	doc := "/api/v1/tenders/" + tender + "/documents/" + uuid.NewString()
	serveRefusals(t, []refusal{
		{name: "a list for a role that is too long", method: http.MethodGet, path: "/api/v1/tenders/" + tender + "/documents?document_role=" + strings.Repeat("r", 65),
			status: 400, code: "VALIDATION_FAILED", field: "document_role"},
		{name: "versions of a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/documents/" + uuid.NewString() + "/versions",
			status: 404, code: "TENDER_NOT_FOUND"},
		{name: "versions of a malformed Document", method: http.MethodGet, path: "/api/v1/tenders/" + tender + "/documents/x/versions",
			status: 404, code: "DOCUMENT_NOT_FOUND"},
		{name: "versions with a limit out of range", method: http.MethodGet, path: doc + "/versions?limit=101",
			status: 400, code: "VALIDATION_FAILED", field: "limit"},
		{name: "content of a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/documents/" + uuid.NewString() + "/versions/" + uuid.NewString() + "/content",
			status: 404, code: "TENDER_NOT_FOUND"},
		{name: "content of a malformed Document", method: http.MethodGet, path: "/api/v1/tenders/" + tender + "/documents/x/versions/" + uuid.NewString() + "/content",
			status: 404, code: "DOCUMENT_VERSION_NOT_FOUND"},
		{name: "content of a malformed version", method: http.MethodGet, path: doc + "/versions/x/content",
			status: 404, code: "DOCUMENT_VERSION_NOT_FOUND"},
	})
}

func TestDeletedViewCursorKeysOnThePurgeTime(t *testing.T) {
	due := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	last := documents.Version{ID: uuid.New(), PurgeDueAt: &due, ReceivedAt: due.Add(-24 * time.Hour)}
	raw, err := base64.RawURLEncoding.DecodeString(encodeListCursor(portdoc.ListFilter{View: documents.ViewDeleted}, last))
	require.NoError(t, err)
	var cur listCursorJSON
	require.NoError(t, json.Unmarshal(raw, &cur))
	require.NotNil(t, cur.At)
	assert.True(t, due.Equal(*cur.At), "a deleted page resumes after the purge time, not the received time")
	assert.Equal(t, last.ID, cur.ID)
	assert.Nil(t, cur.Name)
}

// documentsListProblem sends one list request as a Tender Admin over absent services and returns the status and problem.
func documentsListProblem(t *testing.T, query string) (int, map[string]any) {
	t.Helper()
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders/"+uuid.NewString()+"/documents?"+query, nil)
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tender_admin")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	var problem map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem), w.Body.String())
	return w.Code, problem
}

// documentsProblemFields lists the field of each validation error of a problem (LLD §17.1.1 rule 7).
func documentsProblemFields(t *testing.T, problem map[string]any) []string {
	t.Helper()
	errs, _ := problem["validationErrors"].([]any)
	var fields []string
	for _, e := range errs {
		fields = append(fields, e.(map[string]any)["field"].(string))
	}
	return fields
}

func TestListQuery_BadValue_NamesTheField(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, query, field string
	}{
		{name: "ingest_state outside the four states", query: "ingest_state=bogus", field: "ingest_state"},
		{name: "addendum_pending that is not a boolean", query: "addendum_pending=maybe", field: "addendum_pending"},
		{name: "name of one character", query: "name=a", field: "name"},
		{name: "name of 101 characters", query: "name=" + strings.Repeat("a", 101), field: "name"},
		{name: "name of 101 multibyte characters", query: "name=" + strings.Repeat("é", 101), field: "name"},
		{name: "name holding a control character", query: "name=ab%00cd", field: "name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, problem := documentsListProblem(t, tc.query)
			require.Equal(t, http.StatusBadRequest, status)
			assert.Equal(t, "VALIDATION_FAILED", problem["errorCode"])
			assert.Equal(t, []string{tc.field}, documentsProblemFields(t, problem))
		})
	}
}

func TestListQuery_SeveralBadValues_ListsOneErrorPerField(t *testing.T) {
	t.Parallel()
	status, problem := documentsListProblem(t, "view=archive&limit=0&name=a")
	require.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "VALIDATION_FAILED", problem["errorCode"])
	assert.ElementsMatch(t, []string{"view", "limit", "name"}, documentsProblemFields(t, problem))
}

func TestListCursor_NameFilter_KeysOnTheLastNameAndID(t *testing.T) {
	t.Parallel()
	name := "Alpha.pdf"
	cases := []struct {
		name     string
		last     documents.Version
		wantName string
	}{
		{name: "last item with a name", last: documents.Version{ID: uuid.New(), Name: &name}, wantName: name},
		{name: "last item with no name", last: documents.Version{ID: uuid.New()}, wantName: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw, err := base64.RawURLEncoding.DecodeString(encodeListCursor(portdoc.ListFilter{NameContains: &name, View: documents.ViewCurrent}, tc.last))
			require.NoError(t, err)
			var cur listCursorJSON
			require.NoError(t, json.Unmarshal(raw, &cur))
			require.NotNil(t, cur.Name, "an empty name still keys the page")
			assert.Equal(t, tc.wantName, *cur.Name)
			assert.Equal(t, tc.last.ID, cur.ID)
			assert.Nil(t, cur.At)
		})
	}
}

// The spec's limit on a cursor takes every cursor the name filter can issue: a name is at most 500 characters, and
// "<" is written as six bytes.
func TestListCursorOfTheLongestNameFitsTheSpecsLimit(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromData(apispec.OpenAPI)
	require.NoError(t, err)
	limit := *doc.Components.Parameters["CursorQuery"].Value.Schema.Value.MaxLength
	filter := "ab"

	for _, unit := range []string{"ع", "标", "𠜎", "<"} {
		name := strings.Repeat(unit, 500)
		cursor := encodeListCursor(portdoc.ListFilter{NameContains: &filter}, documents.Version{ID: uuid.New(), Name: &name})
		assert.LessOrEqual(t, uint64(len(cursor)), limit, "a name of 500 %q", unit)
	}
}

func TestBatchAndFileValidation(t *testing.T) {
	ok := "a.pdf"
	size := int64(10)
	mt := "application/pdf"
	hash := strings.Repeat("a", 64)
	_, bad := uploadJSON{Name: &ok, SizeBytes: &size, MediaType: &mt, SHA256: &hash}.upload("", false)
	assert.Empty(t, bad)
	upper := strings.Repeat("A", 64)
	zero := int64(0)
	_, bad = uploadJSON{Name: &ok, SizeBytes: &zero, MediaType: &ok, SHA256: &upper}.upload("files[0].", true)
	fields := map[string]bool{}
	for _, fe := range bad {
		fields[fe.Field] = true
	}
	assert.Equal(t, map[string]bool{"files[0].client_file_id": true, "files[0].size_bytes": true, "files[0].media_type": true, "files[0].sha256": true}, fields)
}

func TestRecordBody_ErrorsInSeveralItems_ListsEveryFailingField(t *testing.T) {
	t.Parallel()
	good := func() string {
		return `{"upload_id":"` + uuid.NewString() + `","name":"a.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"` + strings.Repeat("a", 64) + `"}`
	}
	badName := `{"upload_id":"` + uuid.NewString() + `","name":"","size_bytes":3,"media_type":"application/pdf","sha256":"` + strings.Repeat("a", 64) + `"}`
	badHash := `{"upload_id":"` + uuid.NewString() + `","name":"c.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"` + strings.Repeat("A", 64) + `"}`
	noUpload := `{"name":"d.pdf","size_bytes":0,"media_type":"application/pdf","sha256":"` + strings.Repeat("a", 64) + `"}`
	body := `{"documents":[` + strings.Join([]string{badName, good(), badHash, noUpload}, ",") + `]}`
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tenders/"+uuid.NewString()+"/documents", strings.NewReader(body))
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tender_admin")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", uuid.NewString())
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	var problem map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
	assert.Equal(t, "VALIDATION_FAILED", problem["errorCode"])
	assert.ElementsMatch(t, []string{"documents[0].name", "documents[2].sha256", "documents[3].size_bytes", "documents[3].upload_id"},
		documentsProblemFields(t, problem), "every failing field of every item is listed, and the valid item is not")
}
