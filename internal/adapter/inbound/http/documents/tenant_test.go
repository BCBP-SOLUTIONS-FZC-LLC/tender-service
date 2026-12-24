package documents

import (
	"context"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	portdocmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

const tenantCompanyRecords = "cluster.local/ns/tender-app/sa/company-records"

func TestTenantRouteRefusals(t *testing.T) {
	sha := strings.Repeat("a", 64)
	item := func(extra string) string {
		return `{"items":[{"upload_id":"` + uuid.NewString() + `","name":"a.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"` + sha + `"` + extra + `}]}`
	}
	key := []string{"Idempotency-Key", "k1"}
	serveRefusals(t, []refusal{
		{name: "upload URLs with no file", method: http.MethodPost, path: "/api/v1/tenant-documents/upload-urls", body: `{"files":[]}`,
			status: 400, code: "VALIDATION_FAILED", field: "files"},
		{name: "recording with no key", method: http.MethodPost, path: "/api/v1/tenant-documents", body: item(`,"purpose":"library_item"`),
			status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "recording with an unknown field", method: http.MethodPost, path: "/api/v1/tenant-documents", body: item(`,"purpose":"library_item","x":1`),
			status: 400, code: "VALIDATION_FAILED", field: "x", headers: key},
		{name: "recording with no item", method: http.MethodPost, path: "/api/v1/tenant-documents", body: `{"items":[]}`,
			status: 400, code: "VALIDATION_FAILED", field: "items", headers: key},
		{name: "recording with a purpose that is not one", method: http.MethodPost, path: "/api/v1/tenant-documents", body: item(`,"purpose":"other"`),
			status: 400, code: "VALIDATION_FAILED", field: "items[0].purpose", headers: key},
		{name: "recording with no purpose", method: http.MethodPost, path: "/api/v1/tenant-documents", body: item(``),
			status: 400, code: "VALIDATION_FAILED", field: "items[0].purpose", headers: key},
		{name: "recording with no upload id", method: http.MethodPost, path: "/api/v1/tenant-documents",
			body:   `{"items":[{"name":"a.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"` + sha + `","purpose":"library_item"}]}`,
			status: 400, code: "VALIDATION_FAILED", field: "items[0].upload_id", headers: key},
		{name: "recording of more than the batch", method: http.MethodPost, path: "/api/v1/tenant-documents",
			body:   `{"items":[` + strings.TrimSuffix(strings.Repeat(strings.TrimSuffix(strings.TrimPrefix(item(`,"purpose":"library_item"`), `{"items":[`), `]}`)+",", 21), ",") + `]}`,
			status: 413, code: "UPLOAD_BATCH_TOO_LARGE", headers: key},
	})
}

func tenantInternalAPI(t *testing.T, store *portdocmocks.MockTenantStore) http.Handler {
	t.Helper()
	docs := svcdoc.New(svcdoc.Config{}, nil, nil, nil, nil, nil, nil, nil).WithTenantDocuments(store, nil)
	r, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "dev", DeployedPhase: builtPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Documents: docs, Callers: Callers{CompanyRecords: tenantCompanyRecords}}),
	})
	require.NoError(t, err)
	return r
}

func callTenantVersion(h http.Handler, tenant, version, principal, system string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/tenants/"+tenant+"/document-versions/"+version, nil)
	req.Header.Set("x-tenant-id", tenant)
	req.Header.Set("x-user-id", system)
	req.Header.Set("x-tenant-roles", system)
	req.Header.Set("x-forwarded-client-cert", `By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://`+principal)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestTenantVersionRead(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	store := portdocmocks.NewMockTenantStore(ctrl)
	h := tenantInternalAPI(t, store)
	tenant, version := uuid.New(), uuid.New()
	name := "answer.pdf"
	received := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	store.EXPECT().TenantView(gomock.Any(), tenant, version).Return(documents.TenantView{
		ID: version, Purpose: documents.PurposeLibraryItem, Name: &name, MediaType: "application/pdf", SizeBytes: 3,
		ContentHash: "abc", IngestState: documents.IngestReceived, ScanState: documents.ScanPending, ReceivedAt: received,
	}, nil)
	missing := uuid.New()
	store.EXPECT().TenantView(gomock.Any(), tenant, missing).Return(documents.TenantView{}, documents.ErrNotFound)

	t.Run("the Company Records Service reads a tenant-level version", func(t *testing.T) {
		w := callTenantVersion(h, tenant.String(), version.String(), tenantCompanyRecords, "iam-system")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var got map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		assert.Equal(t, version.String(), got["id"])
		assert.Equal(t, "library_item", got["tenant_purpose"])
		assert.Equal(t, false, got["deleted"])
		assert.Equal(t, "pending", got["scan_state"], "§7.2.22 the reader must not take a file that is not clean")
	})
	t.Run("a version that is not tenant-level answers not found", func(t *testing.T) {
		w := callTenantVersion(h, tenant.String(), missing.String(), tenantCompanyRecords, "iam-system")
		assert.Equal(t, http.StatusNotFound, w.Code)
		assert.Contains(t, w.Body.String(), "DOCUMENT_NOT_FOUND")
	})
	t.Run("a malformed version id answers not found", func(t *testing.T) {
		w := callTenantVersion(h, tenant.String(), "x", tenantCompanyRecords, "iam-system")
		assert.Equal(t, http.StatusNotFound, w.Code)
		assert.Contains(t, w.Body.String(), "DOCUMENT_NOT_FOUND")
	})
	t.Run("another service is not admitted", func(t *testing.T) {
		w := callTenantVersion(h, tenant.String(), version.String(), "cluster.local/ns/ops/sa/tooling", "iam-system")
		assert.Equal(t, http.StatusForbidden, w.Code)
	})
	t.Run("a caller that is not the system is refused", func(t *testing.T) {
		w := callTenantVersion(h, tenant.String(), version.String(), tenantCompanyRecords, uuid.NewString())
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}
