package authoring

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

func confirmWith(sum string) string {
	return `{"upload_id":"00000000-0000-0000-0000-000000000001","section_record_version":1,"sha256":"` + sum + `"}`
}

func TestFileUploadRoute_SeveralInvalidFields_ListsEachOfThemInOneProblem(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"an empty object", `{}`},
		{"a long name, an empty media type, an upper-case checksum and a zero size",
			`{"file_name":"` + strings.Repeat("a", 256) + `","media_type":"","sha256":"` + strings.Repeat("A", 64) + `","size_bytes":0}`},
	}
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{}),
	})
	require.NoError(t, err)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := "/api/v1/tenders/" + uuid.NewString() + "/deliverables/" + uuid.NewString() + "/file-upload-urls"
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.body))
			req.Header.Set("x-tenant-id", uuid.NewString())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", "tender_admin")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "k1")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				ErrorCode string `json:"errorCode"`
				Errors    []struct {
					Field string `json:"field"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "VALIDATION_FAILED", problem.ErrorCode)
			var fields []string
			for _, e := range problem.Errors {
				fields = append(fields, e.Field)
			}
			assert.Equal(t, []string{"file_name", "media_type", "sha256", "size_bytes"}, fields)
		})
	}
}

func TestFileRouteRefusals(t *testing.T) {
	d := "/tenders/{tender_id}/deliverables/{deliverable_id}"
	sum := strings.Repeat("a", 64)
	serveRefusals(t, slices.Concat(
		family(http.MethodPost, d+"/file-upload-urls", true, true),
		family(http.MethodPut, d+"/file", true, true),
		[]refusal{
			invalid("an upload with no name", http.MethodPost, d+"/file-upload-urls", "",
				`{"media_type":"application/pdf","size_bytes":3,"sha256":"`+sum+`"}`, "file_name", jsonKey...),
			invalid("an upload with no size", http.MethodPost, d+"/file-upload-urls", "",
				`{"file_name":"a.pdf","media_type":"application/pdf","sha256":"`+sum+`"}`, "size_bytes", jsonKey...),
			invalid("an upload with a checksum that is not lower-case hex", http.MethodPost, d+"/file-upload-urls", "",
				`{"file_name":"a.pdf","media_type":"application/pdf","size_bytes":3,"sha256":"`+strings.ToUpper(sum)+`"}`, "sha256", jsonKey...),
			invalid("an upload with a 256-character file name", http.MethodPost, d+"/file-upload-urls", "",
				`{"file_name":"`+strings.Repeat("a", 256)+`","media_type":"application/pdf","size_bytes":3,"sha256":"`+sum+`"}`, "file_name", jsonKey...),
			invalid("a confirmation with no upload", http.MethodPut, d+"/file", "", `{"sha256":"`+sum+`","section_record_version":1}`, "upload_id", jsonKey...),
			invalid("a confirmation with no Section record version", http.MethodPut, d+"/file", "",
				`{"upload_id":"00000000-0000-0000-0000-000000000001","sha256":"`+sum+`"}`, "section_record_version", jsonKey...),
			invalid("a confirmation with no checksum", http.MethodPut, d+"/file", "",
				`{"upload_id":"00000000-0000-0000-0000-000000000001","section_record_version":1}`, "sha256", jsonKey...),
			invalid("a confirmation with an upper-case checksum", http.MethodPut, d+"/file", "",
				confirmWith(strings.ToUpper(sum)), "sha256", jsonKey...),
			invalid("a confirmation with a 63-character checksum", http.MethodPut, d+"/file", "",
				confirmWith(sum[:63]), "sha256", jsonKey...),
			invalid("a confirmation with a 65-character checksum", http.MethodPut, d+"/file", "",
				confirmWith(sum+"a"), "sha256", jsonKey...),
			invalid("a confirmation with a checksum that is not hex", http.MethodPut, d+"/file", "",
				confirmWith(strings.Repeat("g", 64)), "sha256", jsonKey...),
		},
	))
}
