package authoring

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegisterCreate_InvalidFields_AnswersValidationFailedNamingEachField(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name   string
		body   string
		fields []string
	}{
		{"a question of 20,001 characters", `{"kind":"company_question","question":"` + strings.Repeat("q", 20001) + `"}`, []string{"question"}},
		{"a kind, a question and a round that are all invalid", `{"kind":"vendor","question":"","round":0}`, []string{"kind", "question", "round"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			ctx.Request.Header.Set("Idempotency-Key", "k")
			ctx.Request.Header.Set("Content-Type", "application/json")
			ctx.Params = gin.Params{{Key: "tender_id", Value: uuid.NewString()}}

			(&registerHandlers{}).create(ctx)

			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				ErrorCode        string `json:"errorCode"`
				ValidationErrors []struct {
					Field string `json:"field"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "VALIDATION_FAILED", problem.ErrorCode)
			var got []string
			for _, e := range problem.ValidationErrors {
				got = append(got, e.Field)
			}
			assert.ElementsMatch(t, tc.fields, got)
		})
	}
}

func TestRegisterRequestValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &registerHandlers{}
	cases := []struct {
		name    string
		handler gin.HandlerFunc
		method  string
		target  string
		body    string
	}{
		{"a resolution names its action", h.resolve, http.MethodPost, "/", `{"record_version":1}`},
		{"a resolution action is one of five", h.resolve, http.MethodPost, "/", `{"action":"ignore","record_version":1}`},
		{"an assumption is at most 4,000 characters", h.resolve, http.MethodPost, "/",
			`{"action":"accepted","record_version":1,"assumption":"` + strings.Repeat("a", 4001) + `"}`},
		{"a gap list state is a gap state", h.gaps, http.MethodGet, "/?state=pending", ""},
		{"a gap list source is a gap source", h.gaps, http.MethodGet, "/?source=rumour", ""},
		{"an item names its kind", h.create, http.MethodPost, "/", `{"question":"Q?"}`},
		{"an item kind is company or counterparty", h.create, http.MethodPost, "/", `{"kind":"vendor","question":"Q?"}`},
		{"an item names its question", h.create, http.MethodPost, "/", `{"kind":"company_question"}`},
		{"a round is at most 2147483647", h.create, http.MethodPost, "/", `{"kind":"company_question","question":"Q?","round":4294967298}`},
		{"a round is positive", h.create, http.MethodPost, "/", `{"kind":"company_question","question":"Q?","round":0}`},
		{"a patch names the record version", h.patch, http.MethodPatch, "/", `{"question":"Q?"}`},
		{"an impact is one of four", h.patch, http.MethodPatch, "/", `{"record_version":1,"impact":"cost"}`},
		{"a discard names the record version", h.discard, http.MethodDelete, "/", ""},
		{"an issue names its Submission record", h.issue, http.MethodPost, "/", `{"record_version":1}`},
		{"a response names its text", h.respond, http.MethodPost, "/", `{"record_version":1}`},
		{"a follow-up names its department", h.followUp, http.MethodPost, "/", `{"question":"Q?","record_version":1}`},
		{"an acceptance names the record version", h.accept, http.MethodPost, "/", `{"note":"ok"}`},
		{"an item list round is positive", h.items, http.MethodGet, "/?round=0", ""},
		{"an item list round is at most 2147483647", h.items, http.MethodGet, "/?round=2147483648", ""},
		{"an item list round does not wrap to a smaller one", h.items, http.MethodGet, "/?round=4294967298", ""},
		{"an item list flag is a boolean", h.items, http.MethodGet, "/?from_counterparty=maybe", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
			ctx.Request.Header.Set("Idempotency-Key", "k")
			ctx.Request.Header.Set("Content-Type", "application/json")
			ctx.Params = gin.Params{
				{Key: "tender_id", Value: uuid.NewString()}, {Key: "gap_id", Value: uuid.NewString()},
				{Key: "clarification_id", Value: uuid.NewString()},
			}
			c.handler(ctx)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		})
	}
}

func TestRegisterRound_AboveInt32_AnswersValidationFailedNamingRound(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &registerHandlers{}
	cases := []struct {
		name    string
		handler gin.HandlerFunc
		method  string
		target  string
		body    string
	}{
		{"an item list round of 4294967297", h.items, http.MethodGet, "/?round=4294967297", ""},
		{"an item list round of 2147483648", h.items, http.MethodGet, "/?round=2147483648", ""},
		{"an item round of 4294967297", h.create, http.MethodPost, "/", `{"kind":"company_question","question":"Q?","round":4294967297}`},
		{"an item round of 2147483648", h.create, http.MethodPost, "/", `{"kind":"company_question","question":"Q?","round":2147483648}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(w)
			ctx.Request = httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
			ctx.Request.Header.Set("Idempotency-Key", "k")
			ctx.Request.Header.Set("Content-Type", "application/json")
			ctx.Params = gin.Params{{Key: "tender_id", Value: uuid.NewString()}}

			tc.handler(ctx)

			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				ErrorCode        string `json:"errorCode"`
				ValidationErrors []struct {
					Field string `json:"field"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "VALIDATION_FAILED", problem.ErrorCode)
			require.Len(t, problem.ValidationErrors, 1)
			assert.Equal(t, "round", problem.ValidationErrors[0].Field)
		})
	}
}

func TestRegisterRouteRefusals(t *testing.T) {
	gaps := "/tenders/{tender_id}/gaps"
	list := "/tenders/{tender_id}/clarifications"
	item := list + "/{clarification_id}"
	serveRefusals(t, slices.Concat(
		family(http.MethodGet, gaps, false, false),
		family(http.MethodPost, gaps+"/{gap_id}/resolution", true, false),
		family(http.MethodGet, list, false, false),
		family(http.MethodPost, list, true, true),
		family(http.MethodGet, item, false, false),
		family(http.MethodPatch, item, true, false),
		family(http.MethodDelete, item, false, false),
		family(http.MethodPost, item+"/acceptance", true, false),
		family(http.MethodPost, item+"/follow-up", true, true),
		family(http.MethodPost, item+"/issue", true, true),
		family(http.MethodPost, item+"/response", true, false),
		[]refusal{
			// The Idempotency-Key is optional on these three (LLD §5.2.3.5.2, §5.2.3.6.7, §5.2.3.6.8): a request without
			// one reaches the body checks.
			invalid("a gap resolution without a key or a record version", http.MethodPost, gaps+"/{gap_id}/resolution", "", `{"action":"reopen"}`, "record_version"),
			invalid("an acceptance without a key or a record version", http.MethodPost, item+"/acceptance", "", `{}`, "record_version"),
			invalid("a response record without a key or a record version", http.MethodPost, item+"/response", "", `{"response":"R"}`, "record_version"),
			invalid("an acceptance with a note of 4,001 characters", http.MethodPost, item+"/acceptance", "", `{"note":"`+strings.Repeat("n", 4001)+`","record_version":1}`, `"field":"note"`),
			badCursor(gaps),
			invalid("a gap list for a Section that is no id", http.MethodGet, gaps, "?section_id=x", "", "section_id"),
			invalid("a gap list with an open flag that is no boolean", http.MethodGet, gaps, "?open_only=maybe", "", "open_only"),
			badCursor(list),
			invalid("an item list in no state", http.MethodGet, list, "?state=lost", "", "state"),
			invalid("an item list for a Package that is no id", http.MethodGet, list, "?package_id=x", "", "package_id"),
			invalid("an item list with a limit out of range", http.MethodGet, list, "?limit=0", "", "limit"),
			invalid("an item with a reference that is too long", http.MethodPost, list, "", `{"kind":"company_question","question":"Q?","reference":"`+strings.Repeat("r", 201)+`"}`, "reference", jsonKey...),
			invalid("an item with a reference that is present and empty", http.MethodPost, list, "", `{"kind":"company_question","question":"Q?","reference":""}`, "reference", jsonKey...),
			invalid("a patch with a question that is too long", http.MethodPatch, item, "", `{"record_version":1,"question":"`+strings.Repeat("q", 20001)+`"}`, "question"),
			invalid("a follow-up with no question", http.MethodPost, item+"/follow-up", "", `{"raised_by_department_id":"`+uuid.NewString()+`","record_version":1}`, "question", jsonKey...),
			invalid("a response with an impact that is none of the four", http.MethodPost, item+"/response", "", `{"response":"x","impact":"cost","record_version":1}`, "impact", jsonKey...),
			invalid("a discard with a record version that is no number", http.MethodDelete, item, "?record_version=x", "", "record_version"),
		},
	))
}
