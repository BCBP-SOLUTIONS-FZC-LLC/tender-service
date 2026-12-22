package sealing

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
)

func TestSubmissionRouteRefusals(t *testing.T) {
	h := &submissionHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	submission := gin.Param{Key: "submission_id", Value: uuid.NewString()}
	valid := `"kind":"client_letter","channel":"email","sent_at":"2026-12-01T09:30:00Z"`
	tests := []struct {
		name string
		w    *httptest.ResponseRecorder
		code string
	}{
		{"record without a key", call(h.record, http.MethodPost, "", `{`+valid+`}`, false, tender), "IDEMPOTENCY_KEY_REQUIRED"},
		{"record without a kind", call(h.record, http.MethodPost, "", `{"channel":"email","sent_at":"2026-12-01T09:30:00Z"}`, true, tender), "VALIDATION_FAILED"},
		{"record with an unknown kind", call(h.record, http.MethodPost, "", `{"kind":"memo","channel":"email","sent_at":"2026-12-01T09:30:00Z"}`, true, tender), "VALIDATION_FAILED"},
		{"record without a channel", call(h.record, http.MethodPost, "", `{"kind":"client_letter","sent_at":"2026-12-01T09:30:00Z"}`, true, tender), "VALIDATION_FAILED"},
		{"record without a time", call(h.record, http.MethodPost, "", `{"kind":"client_letter","channel":"email"}`, true, tender), "VALIDATION_FAILED"},
		{"record with a channel over 32 characters", call(h.record, http.MethodPost, "",
			`{"kind":"client_letter","channel":"`+strings.Repeat("c", 33)+`","sent_at":"2026-12-01T09:30:00Z"}`, true, tender), "VALIDATION_FAILED"},
		{"record with an unknown field", call(h.record, http.MethodPost, "", `{`+valid+`,"extra":1}`, true, tender), "VALIDATION_FAILED"},
		{"record with an unknown envelope", call(h.record, http.MethodPost, "", `{`+valid+`,"envelope":"legal"}`, true, tender), "VALIDATION_FAILED"},
		{"record with a bad input hash", call(h.record, http.MethodPost, "", `{`+valid+`,"external_inputs":[{"name":"a","hash":"abc"}]}`, true, tender), "VALIDATION_FAILED"},
		{"record on a malformed Tender", call(h.record, http.MethodPost, "", `{}`, true, gin.Param{Key: "tender_id", Value: "x"}), "TENDER_NOT_FOUND"},
		{"record with a media type", func() *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{}`))
			c.Request.Header.Set("Content-Type", "text/plain")
			c.Params = gin.Params{tender}
			h.record(c)
			return w
		}(), "UNSUPPORTED_MEDIA_TYPE"},
		{"content of a malformed record", call(h.content, http.MethodGet, "", "", false, tender, gin.Param{Key: "submission_id", Value: "x"}), "SUBMISSION_NOT_FOUND"},
		{"content on a malformed Tender", call(h.content, http.MethodGet, "", "", false, gin.Param{Key: "tender_id", Value: "x"}, submission), "TENDER_NOT_FOUND"},
		{"correct without a channel", call(h.correct, http.MethodPost, "", `{"sent_at":"2026-12-01T09:30:00Z"}`, true, tender, submission), "VALIDATION_FAILED"},
		{"correct a malformed record", call(h.correct, http.MethodPost, "", `{}`, true, tender, gin.Param{Key: "submission_id", Value: "x"}), "SUBMISSION_NOT_FOUND"},
		{"get a malformed record", call(h.get, http.MethodGet, "", "", false, tender, gin.Param{Key: "submission_id", Value: "x"}), "SUBMISSION_NOT_FOUND"},
		{"list with an unknown kind", call(h.list, http.MethodGet, "?kind=memo", "", false, tender), "VALIDATION_FAILED"},
		{"list with a bad package", call(h.list, http.MethodGet, "?package_id=x", "", false, tender), "VALIDATION_FAILED"},
		{"list with a bad flag", call(h.list, http.MethodGet, "?include_corrected=maybe", "", false, tender), "VALIDATION_FAILED"},
		{"list with a bad cursor", call(h.list, http.MethodGet, "?cursor=@@", "", false, tender), "INVALID_CURSOR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.code, code(tt.w), tt.w.Body.String())
		})
	}
}

func TestSubmissionRequestsRefusedBeforeTheService(t *testing.T) {
	serveRefusals(t, []refusal{
		{name: "a list for a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/submissions", status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a content request for a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/submissions/" + uuid.NewString() + "/content",
			status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a correction of a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/submissions/" + uuid.NewString() + "/correction",
			body: `{}`, status: 404, code: "TENDER_NOT_FOUND"},
		{name: "a correction with a body that is not JSON", method: http.MethodPost,
			path:   "/api/v1/tenders/" + uuid.NewString() + "/submissions/" + uuid.NewString() + "/correction",
			status: 415, code: "UNSUPPORTED_MEDIA_TYPE", body: `x`, headers: []string{"Content-Type", "text/plain"}},
	})
}

func TestPackageIssueRefusals(t *testing.T) {
	h := &submissionHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	pkg := gin.Param{Key: "package_id", Value: uuid.NewString()}
	valid := `"channel":"email","sent_at":"2026-12-01T09:30:00Z","record_version":1`
	inv := `,"invitation_ids":["` + uuid.NewString() + `"]`
	dup := uuid.NewString()
	ids := make([]string, 51)
	for i := range ids {
		ids[i] = `"` + uuid.NewString() + `"`
	}
	many := "[" + strings.Join(ids, ",") + "]"
	tests := []struct {
		name string
		w    *httptest.ResponseRecorder
		code string
	}{
		{"an issue without a key", call(h.issue, http.MethodPost, "", `{`+valid+inv+`}`, false, tender, pkg), "IDEMPOTENCY_KEY_REQUIRED"},
		{"an issue without a channel", call(h.issue, http.MethodPost, "", `{"sent_at":"2026-12-01T09:30:00Z","record_version":1`+inv+`}`, true, tender, pkg), "VALIDATION_FAILED"},
		{"an issue without a time", call(h.issue, http.MethodPost, "", `{"channel":"email","record_version":1`+inv+`}`, true, tender, pkg), "VALIDATION_FAILED"},
		{"an issue without a version", call(h.issue, http.MethodPost, "", `{"channel":"email","sent_at":"2026-12-01T09:30:00Z"`+inv+`}`, true, tender, pkg), "VALIDATION_FAILED"},
		{"an issue without invitations", call(h.issue, http.MethodPost, "", `{`+valid+`}`, true, tender, pkg), "VALIDATION_FAILED"},
		{"an issue naming an invitation twice", call(h.issue, http.MethodPost, "", `{`+valid+`,"invitation_ids":["`+dup+`","`+dup+`"]}`, true, tender, pkg), "VALIDATION_FAILED"},
		{"an issue naming more than 50 invitations", call(h.issue, http.MethodPost, "", `{`+valid+`,"invitation_ids":`+many+`}`, true, tender, pkg), "VALIDATION_FAILED"},
		{"an issue with an unknown field", call(h.issue, http.MethodPost, "", `{`+valid+inv+`,"kind":"vendor_package"}`, true, tender, pkg), "VALIDATION_FAILED"},
		{"an issue with a bad input hash", call(h.issue, http.MethodPost, "", `{`+valid+inv+`,"external_inputs":[{"name":"a","hash":"abc"}]}`, true, tender, pkg), "VALIDATION_FAILED"},
		{"an issue on a malformed Tender", call(h.issue, http.MethodPost, "", `{}`, true, gin.Param{Key: "tender_id", Value: "x"}, pkg), "TENDER_NOT_FOUND"},
		{"an issue of a malformed Package", call(h.issue, http.MethodPost, "", `{}`, true, tender, gin.Param{Key: "package_id", Value: "x"}), "PACKAGE_NOT_FOUND"},
		{"an issue with a media type", func() *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{}`))
			c.Request.Header.Set("Content-Type", "text/plain")
			c.Params = gin.Params{tender, pkg}
			h.issue(c)
			return w
		}(), "UNSUPPORTED_MEDIA_TYPE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.code, code(tt.w), tt.w.Body.String())
		})
	}
}

func TestSubmissionNamesItsContentRouteOnlyOnTheSingleRead(t *testing.T) {
	tender, id := uuid.New(), uuid.New()
	assert.Equal(t, "/api/v1/tenders/"+tender.String()+"/submissions/"+id.String()+"/content", submissionContentPath(tender, id))
	assert.Nil(t, submissionJSON(sealing.Submission{ID: id, TenderID: tender})["sealed_download_url"], "a list item names no download")
}

func TestSubmissionList_RefusedQuery_AnswersTheFieldsOrTheCursor(t *testing.T) {
	h := &submissionHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	cases := []struct {
		name   string
		query  string
		code   string
		fields []string
		msgs   []string
	}{
		{"a bad cursor beside bad filters", "?cursor=!!&limit=0", "INVALID_CURSOR", nil, nil},
		{"several bad filters", "?limit=0&kind=bogus&package_id=x&include_corrected=x", "VALIDATION_FAILED",
			[]string{"limit", "package_id", "kind", "include_corrected"},
			[]string{"is not between 1 and 100", "is not a UUID", "is not a Submission kind", "is not a boolean"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := call(h.list, http.MethodGet, tc.query, "", false, tender)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				ErrorCode string `json:"errorCode"`
				Errors    []struct {
					Field   string `json:"field"`
					Message string `json:"message"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, tc.code, problem.ErrorCode)
			var fields, msgs []string
			for _, f := range problem.Errors {
				fields, msgs = append(fields, f.Field), append(msgs, f.Message)
			}
			assert.Equal(t, tc.fields, fields)
			assert.Equal(t, tc.msgs, msgs)
		})
	}
}

func TestSubmissionWithoutArtifactsListsNone(t *testing.T) {
	out := submissionJSON(sealing.Submission{ID: uuid.New()})
	assert.Equal(t, []uuid.UUID{}, out["included_artifact_ids"], "a record with no artifact answers an empty list, not null")
}
