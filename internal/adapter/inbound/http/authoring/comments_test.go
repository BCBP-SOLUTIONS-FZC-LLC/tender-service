package authoring

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestCommentRouteRefusals(t *testing.T) {
	list := "/tenders/{tender_id}/sections/{section_id}/comments"
	serveRefusals(t, slices.Concat(
		family(http.MethodGet, list, false, false),
		family(http.MethodPost, list, true, true),
		family(http.MethodPatch, list+"/{comment_id}", true, false),
		[]refusal{
			invalid("a list of a version that is no id", http.MethodGet, list, "?content_version_id=x", "", "content_version_id"),
			invalid("a list with a resolved flag that is no boolean", http.MethodGet, list, "?resolved=maybe", "", "resolved"),
			invalid("a list with a limit out of range", http.MethodGet, list, "?limit=0", "", "limit"),
			badCursor(list),
			invalid("a comment with no body", http.MethodPost, list, "", `{}`, "body", jsonKey...),
			invalid("a comment quoting too long a passage", http.MethodPost, list, "", `{"body":"x","quoted_passage":"`+strings.Repeat("q", 2001)+`"}`, "quoted_passage", jsonKey...),
			invalid("a resolution with no flag", http.MethodPatch, list+"/{comment_id}", "", `{"record_version":1}`, "resolved"),
			invalid("a resolution with no record version", http.MethodPatch, list+"/{comment_id}", "", `{"resolved":true}`, "record_version"),
			{name: "a resolution body over the JSON size limit", method: http.MethodPatch, path: at(list+"/{comment_id}", ""),
				body:   `{"resolved":true,"record_version":1,"note":"` + strings.Repeat("n", 1<<20) + `"}`,
				status: http.StatusRequestEntityTooLarge, code: "PAYLOAD_TOO_LARGE"},
		},
	))
}

func TestCommentList_BadCursorAndBadLimit_AnswersInvalidCursorWithNoFieldErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		query string
	}{
		{name: "a cursor that is no id and a limit of zero", query: "?cursor=abc&limit=0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			router, err := web.NewRouter(web.Config{
				Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
				AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
				Routes: Routes(Services{}),
			})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, at("/tenders/{tender_id}/sections/{section_id}/comments", "")+tc.query, nil)
			req.Header.Set("x-tenant-id", uuid.NewString())
			req.Header.Set("x-user-id", uuid.NewString())
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "INVALID_CURSOR", problem["errorCode"])
			assert.NotContains(t, problem, "validationErrors", "the cursor is reported alone, not with the limit")
		})
	}
}

func TestCommentPatch_MissingFields_NameEachMissingField(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		body   string
		fields []string
	}{
		{name: "no record version", body: `{"resolved":true}`, fields: []string{"record_version"}},
		{name: "no flag", body: `{"record_version":1}`, fields: []string{"resolved"}},
		{name: "neither", body: `{}`, fields: []string{"resolved", "record_version"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			router, err := web.NewRouter(web.Config{
				Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
				AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
				Routes: Routes(Services{}),
			})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPatch, at("/tenders/{tender_id}/sections/{section_id}/comments/{comment_id}", ""), strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-tenant-id", uuid.NewString())
			req.Header.Set("x-user-id", uuid.NewString())
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				Errors []struct {
					Field string `json:"field"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			var got []string
			for _, e := range problem.Errors {
				got = append(got, e.Field)
			}
			assert.Equal(t, tc.fields, got)
		})
	}
}

func TestCommentPatch_StoredPassagePosition_AnswersTheStoredValueOrNull(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		payload      string
		wantPosition any
	}{
		{name: "a comment with a stored position", payload: `{"body":"b","passage_position":{"start":4,"end":9}}`,
			wantPosition: map[string]any{"start": float64(4), "end": float64(9)}},
		{name: "a comment without one", payload: `{"body":"b"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			tenant, tender, author := uuid.New(), uuid.New(), uuid.New()
			deliverable := authoring.Deliverable{ID: uuid.New(), TenantID: tenant, TenderID: tender, StageID: uuid.New()}
			section := authoring.Section{ID: uuid.New(), TenantID: tenant, TenderID: tender, DeliverableID: deliverable.ID}
			comment := authoring.Comment{ID: uuid.New(), TenantID: tenant, SectionID: section.ID, ContentVersionID: uuid.New(), AuthorID: author,
				Protected: "sealed", RecordVersion: 3}
			resolvedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			resolved := comment
			resolved.ResolvedAt, resolved.ResolvedBy, resolved.RecordVersion = &resolvedAt, &author, 4

			tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
			reads := authoringmocks.NewMockReadStore(ctrl)
			store := authoringmocks.NewMockStore(ctrl)
			crypto := mocks.NewMockEncrypter(ctrl)
			log := mocks.NewMockEvidenceLog(ctrl)
			tx := mocks.NewMockTransactor(ctrl)
			tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) })
			tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelEdit, true).Return(lifecycle.Tender{ID: tender, State: lifecycle.StateActive}, nil)
			reads.EXPECT().Section(gomock.Any(), tenant, tender, section.ID).Return(section, nil)
			reads.EXPECT().Deliverable(gomock.Any(), tenant, tender, deliverable.ID).Return(deliverable, nil)
			tenders.EXPECT().Lock(gomock.Any(), tenant, tender).Return(lifecycle.Tender{ID: tender, State: lifecycle.StateActive}, nil)
			store.EXPECT().Comment(gomock.Any(), tenant, section.ID, comment.ID).Return(comment, nil)
			crypto.EXPECT().Decrypt(gomock.Any(), tenant, gomock.Any()).Return([][]byte{[]byte(tc.payload)}, nil)
			store.EXPECT().ResolveComment(gomock.Any(), gomock.Any(), author).Return(resolved, nil)
			log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)
			svc := svcauth.New(svcauth.Deps{Tx: tx, Store: store, Reads: reads, Tenders: tenders, Crypto: crypto, Evidence: log})
			router, err := web.NewRouter(web.Config{
				Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
				AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
				Routes: Routes(Services{Authoring: svc}),
			})
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPatch, "/api/v1/tenders/"+tender.String()+"/sections/"+section.ID.String()+"/comments/"+comment.ID.String(),
				strings.NewReader(`{"resolved":true,"record_version":3}`))
			req.Header.Set("x-tenant-id", tenant.String())
			req.Header.Set("x-user-id", author.String())
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var got map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			position, present := got["passage_position"]
			assert.True(t, present, "the key is always sent")
			assert.Equal(t, tc.wantPosition, position)
		})
	}
}

// authoringPostComment sends a keyed comment POST through the real router over the service, as a caller with no role.
func authoringPostComment(t *testing.T, svc *svcauth.Authoring, tender, section uuid.UUID, body string) *httptest.ResponseRecorder {
	t.Helper()
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Authoring: svc}),
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tenders/"+tender.String()+"/sections/"+section.String()+"/comments", strings.NewReader(body))
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "add-comment-key")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

type authoringProblem struct {
	ErrorCode        string `json:"errorCode"`
	ValidationErrors []struct {
		Field   string `json:"field"`
		Message string `json:"message"`
	} `json:"validationErrors"`
}

func authoringDecodeProblem(t *testing.T, w *httptest.ResponseRecorder) authoringProblem {
	t.Helper()
	var p authoringProblem
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &p), w.Body.String())
	return p
}

func TestCommentAdd_BadBodyOrId_AnswersValidationFailedNamingTheField(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		body      string
		wantField string
		wantText  string
	}{
		{name: "a body holding the bell character", body: `{"body":"a\u0007b"}`, wantField: "body", wantText: "holds a control character"},
		{name: "a quoted passage holding a null character", body: `{"body":"b","quoted_passage":"a\u0000b"}`, wantField: "quoted_passage", wantText: "holds a control character"},
		{name: "a passage position that is a string", body: `{"body":"b","passage_position":"start"}`, wantField: "passage_position", wantText: "is a JSON object"},
		{name: "a passage position that is a number", body: `{"body":"b","passage_position":4}`, wantField: "passage_position", wantText: "is a JSON object"},
		{name: "a passage position that is an array", body: `{"body":"b","passage_position":[4,9]}`, wantField: "passage_position", wantText: "is a JSON object"},
		{name: "a content version that is no id", body: `{"body":"b","content_version_id":"abc"}`, wantField: "content_version_id", wantText: "the body is not a valid request"},
		{name: "a parent comment that is no id", body: `{"body":"b","parent_comment_id":"abc"}`, wantField: "parent_comment_id", wantText: "the body is not a valid request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := authoringPostComment(t, nil, uuid.New(), uuid.New(), tc.body)

			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			p := authoringDecodeProblem(t, w)
			assert.Equal(t, "VALIDATION_FAILED", p.ErrorCode)
			require.Len(t, p.ValidationErrors, 1)
			assert.Equal(t, tc.wantField, p.ValidationErrors[0].Field, "a malformed id names its field")
			assert.Equal(t, tc.wantText, p.ValidationErrors[0].Message)
		})
	}
}

func TestCommentAdd_ServiceRefusal_AnswersTheStatusAndCode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		body       string
		tender     error
		sectionErr error
		status     int
		code       string
	}{
		{name: "a tab, line feed and carriage return in the body pass validation", body: `{"body":"a\tb\nc\rd"}`,
			tender: errcode.New(errcode.TenderNotFound, ""), status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "less than edit access on a restricted Tender", body: `{"body":"b"}`,
			tender: errcode.New(errcode.GrantLevelInsufficient, ""), status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "a Tender that is missing, foreign or restricted without a grant", body: `{"body":"b"}`,
			tender: errcode.New(errcode.TenderNotFound, ""), status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "a Section that is not in the Tender", body: `{"body":"b"}`,
			sectionErr: authoring.ErrNotFound, status: http.StatusNotFound, code: "SECTION_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			tender, section := uuid.New(), uuid.New()
			tx := mocks.NewMockTransactor(ctrl)
			tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
				func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
			keys := mocks.NewMockIdempotencyStore(ctrl)
			keys.EXPECT().Lookup(gomock.Any(), gomock.Any(), "add-comment-key").Return(nil, nil)
			tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
			reads := authoringmocks.NewMockReadStore(ctrl)
			if tc.sectionErr != nil {
				tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelEdit, true).Return(lifecycle.Tender{ID: tender, State: lifecycle.StateActive}, nil)
				reads.EXPECT().Section(gomock.Any(), gomock.Any(), tender, section).Return(authoring.Section{}, tc.sectionErr)
			} else {
				tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelEdit, true).Return(lifecycle.Tender{}, tc.tender)
			}
			svc := svcauth.New(svcauth.Deps{Tx: tx, Reads: reads, Tenders: tenders, Writes: write.NewRunner(tx, keys)})

			w := authoringPostComment(t, svc, tender, section, tc.body)

			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.code, authoringDecodeProblem(t, w).ErrorCode)
		})
	}
}
