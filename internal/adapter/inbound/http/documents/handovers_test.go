package documents

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gincommon "github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

const mailIntake = "cluster.local/ns/tender/sa/email-intake"

var handoverTenant = uuid.MustParse("11111111-1111-7111-8111-111111111111")

type handoverAPI struct {
	http     http.Handler
	store    *lifecyclemocks.MockHandoverStore
	versions *documentsmocks.MockHandoverVersions
	docs     *documentsmocks.MockStore
	objects  *mocks.MockObjectStore
	tenders  *lifecyclemocks.MockTenderAccess
	stored   lifecycle.Handover
}

func newHandoverAPI(t *testing.T) *handoverAPI {
	t.Helper()
	ctrl := gomock.NewController(t)
	a := &handoverAPI{
		store: lifecyclemocks.NewMockHandoverStore(ctrl), versions: documentsmocks.NewMockHandoverVersions(ctrl),
		docs: documentsmocks.NewMockStore(ctrl), objects: mocks.NewMockObjectStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
	}
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), gomock.Any()).Return(profile.Profile{}, nil).AnyTimes()
	log := mocks.NewMockEvidenceLog(ctrl)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 1}, nil).AnyTimes()
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	keys.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	keys.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	keys.EXPECT().Complete(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("sealed", nil).AnyTimes()
	crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, items []port.Protected) ([][]byte, error) {
			out := make([][]byte, len(items))
			for i, it := range items {
				out[i] = []byte(it.Ciphertext)
			}
			return out, nil
		}).AnyTimes()
	a.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	docs := svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 21}, a.tenders, a.docs, a.objects, profiles, log,
		mocks.NewMockOutbox(ctrl), write.NewRunner(tx, keys))
	handovers := svcdoc.NewHandovers(docs, a.store, a.versions, lifecyclemocks.NewMockTenderIntake(ctrl),
		documentsmocks.NewMockClientMatcher(ctrl), crypto)
	r, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "dev", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Handovers: handovers, Callers: Callers{MailIntake: mailIntake}}),
	})
	require.NoError(t, err)
	a.http = r
	return a
}

func (a *handoverAPI) do(method, path, body string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-tenant-id", handoverTenant.String())
	req.Header.Set("x-user-id", "22222222-2222-7222-8222-222222222222")
	req.Header.Set("x-tenant-roles", "tender_admin")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	a.http.ServeHTTP(w, req)
	return w
}

func (a *handoverAPI) intake(path, body string) *httptest.ResponseRecorder {
	return a.do(http.MethodPost, "/api/v1/internal/tenants/"+handoverTenant.String()+path, body,
		"x-user-id", "iam-system", "x-tenant-roles", "iam-system",
		"x-forwarded-client-cert", `By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://`+mailIntake)
}

func answer(t *testing.T, w *httptest.ResponseRecorder, status int) map[string]any {
	t.Helper()
	require.Equal(t, status, w.Code, w.Body.String())
	var out map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	return out
}

func storedHandover(state lifecycle.HandoverState) lifecycle.Handover {
	content := `{"subject":"Bridge","sender":"buyer@client.example","message_text":"hello","left_out":[{"name":"a.exe","reason":"type_not_allowed"}],` +
		`"links":[{"url":"https://example.com/about","text":"us"},{"url":"https://files.example/a","text":"files"}]}`
	at := time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC)
	return lifecycle.Handover{ID: uuid.New(), TenantID: handoverTenant, State: state, ReceivedAt: at, HoldExpiresAt: at.Add(time.Hour),
		MailKind: "new_enquiry", SenderCheck: "passed", Protected: &content, RecordVersion: 1}
}

// reads answers the handover, its link 2 and one attachment.
func (a *handoverAPI) reads(h lifecycle.Handover) {
	name, no := "a.pdf", 2
	v := documents.Version{ID: uuid.New(), HandoverID: &h.ID, Name: &name, MediaType: "application/pdf", SizeBytes: 3, Role: "unknown",
		RoleSource: documents.RoleClaim, Source: documents.SourceMailLink, MailLinkNo: &no, ScanState: "clean"}
	reason := "no_access"
	a.stored = h
	a.store.EXPECT().GetHandover(gomock.Any(), handoverTenant, h.ID).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Handover, error) { return a.stored, nil }).AnyTimes()
	a.store.EXPECT().Links(gomock.Any(), handoverTenant, gomock.Any()).Return(map[uuid.UUID][]lifecycle.FileLink{
		h.ID: {{HandoverID: h.ID, LinkNo: 2, State: lifecycle.LinkNeedsDownload, Reason: &reason}},
	}, nil).AnyTimes()
	a.versions.EXPECT().HandoverVersions(gomock.Any(), handoverTenant, gomock.Any()).Return([]documents.Version{v}, nil).AnyTimes()
}

func TestHandoverReads(t *testing.T) {
	t.Run("the list shows links by position and no text", func(t *testing.T) {
		a := newHandoverAPI(t)
		h, second := storedHandover(lifecycle.HandoverHeld), storedHandover(lifecycle.HandoverHeld)
		a.reads(h)
		a.store.EXPECT().Held(gomock.Any(), handoverTenant, nil, 2).Return([]lifecycle.Handover{h, second}, nil)
		out := answer(t, a.do(http.MethodGet, "/api/v1/handovers?limit=1", ""), 200)
		items := out["items"].([]any)
		require.Len(t, items, 1)
		item := items[0].(map[string]any)
		assert.Equal(t, "Bridge", item["subject"])
		assert.Equal(t, float64(1), item["outstanding_link_count"])
		assert.Nil(t, item["hold_reasons"])
		assert.NotContains(t, item, "message_text")
		links := item["links"].([]any)
		assert.Equal(t, map[string]any{"url": "https://example.com/about", "text": "us"}, links[0])
		assert.Equal(t, map[string]any{"url": "https://files.example/a", "text": "files", "link_no": float64(2),
			"state": "needs_download", "reason": "no_access"}, links[1])

		next := out["next_cursor"].(string)
		a.store.EXPECT().Held(gomock.Any(), handoverTenant, gomock.Not(gomock.Nil()), 2).Return(nil, nil)
		out = answer(t, a.do(http.MethodGet, "/api/v1/handovers?limit=1&cursor="+next, ""), 200)
		assert.Equal(t, []any{}, out["items"])
		assert.Nil(t, out["next_cursor"])
	})

	t.Run("the detail adds the text and the files", func(t *testing.T) {
		a := newHandoverAPI(t)
		h := storedHandover(lifecycle.HandoverHeld)
		h.HoldReasons = []lifecycle.HoldReason{lifecycle.HoldSenderUnknown}
		a.reads(h)
		out := answer(t, a.do(http.MethodGet, "/api/v1/handovers/"+h.ID.String(), ""), 200)
		assert.Equal(t, "hello", out["message_text"])
		assert.Equal(t, []any{"sender_not_known"}, out["hold_reasons"])
		file := out["attachments"].([]any)[0].(map[string]any)
		assert.Equal(t, "mail_link", file["source"])
		assert.Equal(t, float64(2), file["mail_link_no"])
		assert.Equal(t, []any{}, file["mail_path"])
	})

	t.Run("a cleared mail keeps its link rows", func(t *testing.T) {
		a := newHandoverAPI(t)
		h := storedHandover(lifecycle.HandoverRejected)
		h.Protected = nil
		a.reads(h)
		out := answer(t, a.do(http.MethodGet, "/api/v1/handovers/"+h.ID.String(), ""), 200)
		assert.Nil(t, out["subject"])
		assert.Nil(t, out["message_text"])
		assert.Equal(t, map[string]any{"url": nil, "text": nil, "link_no": float64(2), "state": "needs_download", "reason": "no_access"},
			out["links"].([]any)[0])
	})

	t.Run("refusals", func(t *testing.T) {
		a := newHandoverAPI(t)
		for path, code := range map[string]string{
			"/api/v1/handovers?status=all": "VALIDATION_FAILED",
			"/api/v1/handovers?limit=0":    "VALIDATION_FAILED",
			"/api/v1/handovers?cursor=%21": "INVALID_CURSOR",
			"/api/v1/handovers/not-an-id":  "HANDOVER_NOT_FOUND",
		} {
			assert.Contains(t, a.do(http.MethodGet, path, "").Body.String(), code, path)
		}
	})
}

func TestHandoverDecisionRoutes(t *testing.T) {
	a := newHandoverAPI(t)
	id := uuid.NewString()
	key := []string{"Idempotency-Key", "k1"}
	for name, tc := range map[string]struct {
		path, body, code string
		headers          []string
	}{
		"a decision with no key":      {"/match", `{"decision":"reject"}`, "IDEMPOTENCY_KEY_REQUIRED", nil},
		"a decision that is not one":  {"/match", `{"decision":"keep"}`, "VALIDATION_FAILED", key},
		"an unknown field":            {"/match", `{"decision":"reject","x":1}`, "VALIDATION_FAILED", key},
		"an empty note":               {"/match", `{"decision":"reject","note":""}`, "VALIDATION_FAILED", key},
		"a title over 300 characters": {"/match", `{"decision":"new_tender","title":"` + strings.Repeat("t", 301) + `"}`, "VALIDATION_FAILED", key},
		"a reopening with no key":     {"/reopen", ``, "IDEMPOTENCY_KEY_REQUIRED", nil},
	} {
		w := a.do(http.MethodPost, "/api/v1/handovers/"+id+tc.path, tc.body, tc.headers...)
		assert.Contains(t, w.Body.String(), tc.code, name)
	}
	assert.Contains(t, a.do(http.MethodPost, "/api/v1/handovers/x/match", `{"decision":"reject"}`, key...).Body.String(), "HANDOVER_NOT_FOUND")
	assert.Contains(t, a.do(http.MethodPost, "/api/v1/handovers/x/reopen", "", key...).Body.String(), "HANDOVER_NOT_FOUND")

	held := storedHandover(lifecycle.HandoverHeld)
	a.reads(held)
	a.store.EXPECT().LockHandover(gomock.Any(), handoverTenant, held.ID).Return(held, nil)
	rejected := held
	rejected.State = lifecycle.HandoverRejected
	a.store.EXPECT().Reject(gomock.Any(), handoverTenant, held.ID, gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (lifecycle.Handover, error) {
			a.stored = rejected
			return rejected, nil
		})
	a.versions.EXPECT().RetentionDays(gomock.Any(), handoverTenant).Return(30, nil).AnyTimes()
	a.versions.EXPECT().SoftDeleteHandover(gomock.Any(), handoverTenant, held.ID, gomock.Any(), gomock.Any()).Return(nil, nil)
	out := answer(t, a.do(http.MethodPost, "/api/v1/handovers/"+held.ID.String()+"/match", `{"decision":"reject"}`, key...), 200)
	assert.Equal(t, float64(0), out["versions_filed"])
	assert.Equal(t, "rejected", out["handover"].(map[string]any)["state"])
}

func TestHandoverLinkRoutes(t *testing.T) {
	sha := strings.Repeat("b", 64)
	key := []string{"Idempotency-Key", "k1"}
	a := newHandoverAPI(t)
	h := storedHandover(lifecycle.HandoverHeld)
	a.reads(h)
	a.store.EXPECT().LockHandover(gomock.Any(), handoverTenant, h.ID).Return(h, nil).AnyTimes()
	link := lifecycle.FileLink{HandoverID: h.ID, LinkNo: 2, State: lifecycle.LinkNeedsDownload}
	a.store.EXPECT().LinkForUpdate(gomock.Any(), handoverTenant, h.ID, 2).Return(link, nil).AnyTimes()
	base := "/api/v1/handovers/" + h.ID.String() + "/links/2"

	t.Run("upload URLs", func(t *testing.T) {
		a.objects.EXPECT().PresignPut(gomock.Any(), gomock.Any(), gomock.Any(), int64(3), gomock.Any()).Return(port.PresignedPut{URL: "u"}, nil)
		out := answer(t, a.do(http.MethodPost, base+"/upload-urls",
			`{"files":[{"client_file_id":"1","name":"a.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"`+sha+`","kind":"file"}]}`), 200)
		assert.Len(t, out["slots"], 1)
	})

	t.Run("a mark", func(t *testing.T) {
		a.store.EXPECT().MoveLink(gomock.Any(), handoverTenant, h.ID, 2, lifecycle.LinkNotNeeded, gomock.Any()).
			Return(lifecycle.FileLink{HandoverID: h.ID, LinkNo: 2, State: lifecycle.LinkNotNeeded}, nil)
		out := answer(t, a.do(http.MethodPut, base+"/state", `{"state":"not_needed"}`), 200)
		assert.Equal(t, "not_needed", out["state"])
		assert.Equal(t, "files", out["text"])
	})

	t.Run("refusals", func(t *testing.T) {
		file := `{"client_file_id":"1","name":"a.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"` + sha + `"}`
		item := `{"upload_id":"` + uuid.NewString() + `","name":"a.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"` + sha + `"`
		long := strings.Replace(file, "a.pdf", strings.Repeat("é", 128), 1)
		for name, tc := range map[string]struct {
			method, path, body, code string
			headers                  []string
		}{
			"no file":                       {"POST", base + "/upload-urls", `{"files":[]}`, "VALIDATION_FAILED", nil},
			"21 files":                      {"POST", base + "/upload-urls", `{"files":[` + strings.Repeat(file+",", 20) + file + `]}`, "UPLOAD_BATCH_TOO_LARGE", nil},
			"a name over 255 bytes":         {"POST", base + "/upload-urls", `{"files":[` + long + `]}`, "VALIDATION_FAILED", nil},
			"a kind that is not one":        {"POST", base + "/upload-urls", `{"files":[` + strings.TrimSuffix(file, "}") + `,"kind":"x"}]}`, "VALIDATION_FAILED", nil},
			"a link number that is not one": {"POST", "/api/v1/handovers/" + h.ID.String() + "/links/x/upload-urls", `{"files":[` + file + `]}`, "HANDOVER_LINK_NOT_FOUND", nil},
			"a handover id that is not one": {"PUT", "/api/v1/handovers/x/links/2/state", `{"state":"not_needed"}`, "HANDOVER_NOT_FOUND", nil},
			"files with no key":             {"POST", base + "/files", `{"items":[` + item + `}]}`, "IDEMPOTENCY_KEY_REQUIRED", nil},
			"no item":                       {"POST", base + "/files", `{"items":[]}`, "VALIDATION_FAILED", key},
			"no upload id":                  {"POST", base + "/files", `{"items":[` + strings.Replace(file, `"client_file_id":"1",`, "", 1) + `]}`, "VALIDATION_FAILED", key},
			"21 items":                      {"POST", base + "/files", `{"items":[` + strings.Repeat(item+"},", 20) + item + `}]}`, "UPLOAD_BATCH_TOO_LARGE", key},
			"a state that is not one":       {"PUT", base + "/state", `{"state":"fetched"}`, "VALIDATION_FAILED", nil},
			"a slot with an upload id":      {"POST", base + "/upload-urls", `{"files":[` + strings.TrimSuffix(file, "}") + `,"upload_id":"` + uuid.NewString() + `"}]}`, "VALIDATION_FAILED", nil},
			"a slot with a role":            {"POST", base + "/upload-urls", `{"files":[` + strings.TrimSuffix(file, "}") + `,"document_role":"boq"}]}`, "VALIDATION_FAILED", nil},
			"a recording with a client id":  {"POST", base + "/files", `{"items":[` + item + `,"client_file_id":"1"}]}`, "VALIDATION_FAILED", key},
		} {
			w := a.do(tc.method, tc.path, tc.body, tc.headers...)
			assert.Contains(t, w.Body.String(), tc.code, name)
		}
	})

	t.Run("recorded files", func(t *testing.T) {
		up := uuid.New()
		raw, _ := hex.DecodeString(sha)
		a.objects.EXPECT().Head(gomock.Any(), documents.StagingKey(handoverTenant, up)).
			Return(port.ObjectInfo{Size: 3, SHA256: base64.StdEncoding.EncodeToString(raw)}, nil)
		no := 2
		stored := documents.Version{ID: up, HandoverID: &h.ID, MailLinkNo: &no, ContentHash: sha, Source: documents.SourceMailLink}
		a.docs.EXPECT().Get(gomock.Any(), handoverTenant, up).Return(stored, nil).Times(2)
		a.versions.EXPECT().CountLinkUploads(gomock.Any(), handoverTenant, h.ID).Return(1, nil)
		a.store.EXPECT().MoveLink(gomock.Any(), handoverTenant, h.ID, 2, lifecycle.LinkUploaded, gomock.Any()).
			Return(lifecycle.FileLink{HandoverID: h.ID, LinkNo: 2, State: lifecycle.LinkUploaded}, nil)
		out := answer(t, a.do(http.MethodPost, base+"/files", `{"items":[{"upload_id":"`+up.String()+
			`","kind":"file","name":"a.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"`+sha+`"}]}`, key...), 201)
		assert.Len(t, out["versions"], 1)
		assert.Contains(t, out, "link")
	})
}

func TestMailDeliveryRoutes(t *testing.T) {
	sha := strings.Repeat("a", 64)
	body := func(extra string) string {
		return `{"message_ref":"m1","received_at":"2027-03-01T09:00:00Z","sender_check":"failed","subject":"s","message_text":"t",` +
			`"text_truncated":false,"unreadable":false,"mail_kind":"new_enquiry","mail_kind_source":"rule","attachments":[],"left_out":[],` +
			`"left_out_more_count":0,"links":[],"links_more_count":0` + extra + `}`
	}

	t.Run("a repeat answers 200 with the stored state", func(t *testing.T) {
		a := newHandoverAPI(t)
		id, tender := uuid.New(), uuid.New()
		a.store.EXPECT().ByMessageRef(gomock.Any(), handoverTenant, "m1").
			Return(lifecycle.Handover{ID: id, State: lifecycle.HandoverAttached, TenderID: &tender}, nil)
		out := answer(t, a.intake("/document-handovers", body("")), 200)
		assert.Equal(t, map[string]any{"handover_id": id.String(), "state": "attached", "tender_id": tender.String(),
			"matched_tender_id": nil, "duplicate": true}, out)
	})

	t.Run("a new mail answers 201", func(t *testing.T) {
		a := newHandoverAPI(t)
		a.store.EXPECT().ByMessageRef(gomock.Any(), handoverTenant, "m1").Return(lifecycle.Handover{}, lifecycle.ErrNotFound)
		a.store.EXPECT().HoldDays(gomock.Any(), handoverTenant).Return(14, nil)
		a.store.EXPECT().ThreadMatches(gomock.Any(), handoverTenant, gomock.Any()).Return(nil, nil)
		a.store.EXPECT().ReferenceCandidates(gomock.Any(), handoverTenant).Return(nil, nil)
		a.store.EXPECT().InsertHandover(gomock.Any(), gomock.Any(), 14).DoAndReturn(
			func(_ context.Context, h lifecycle.Handover, _ int) (lifecycle.Handover, bool, error) {
				return h, true, nil
			})
		out := answer(t, a.intake("/document-handovers", body(`,"thread_refs":["<a@b>"],"internet_message_id":"<c@d>"`)), 201)
		assert.Equal(t, "held", out["state"])
		assert.Equal(t, false, out["duplicate"])
	})

	// The delivery schema's required fields of an attachment and a link (LLD §5.2.1.12.3); an empty link text is one.
	t.Run("a missing field of an attachment or a link", func(t *testing.T) {
		attachment := `{"upload_id":"` + uuid.NewString() + `","name":"a.pdf","media_type":"application/pdf","size_bytes":3,"sha256":"` + sha + `"`
		for field, lists := range map[string][2]string{
			"attachments[0].mail_path":     {attachment + `}`, ``},
			"attachments[0].document_role": {attachment + `,"mail_path":[],"document_role":"` + strings.Repeat("r", 65) + `"}`, ``},
			"links[0].url":                 {``, `{"text":"t"}`},
			"links[0].text":                {``, `{"url":"https://x/a"}`},
		} {
			a := newHandoverAPI(t)
			sent := strings.Replace(body(""), `"attachments":[]`, `"attachments":[`+lists[0]+`]`, 1)
			sent = strings.Replace(sent, `"links":[]`, `"links":[`+lists[1]+`]`, 1)
			out := answer(t, a.intake("/document-handovers", sent), 400)
			assert.Equal(t, "VALIDATION_FAILED", out["errorCode"], field)
			assert.Contains(t, fmt.Sprint(out), field)
		}
	})

	t.Run("an empty link text is valid", func(t *testing.T) {
		a := newHandoverAPI(t)
		a.store.EXPECT().ByMessageRef(gomock.Any(), handoverTenant, "m1").Return(lifecycle.Handover{ID: uuid.New()}, nil)
		answer(t, a.intake("/document-handovers", strings.Replace(body(""), `"links":[]`, `"links":[{"url":"https://x/a","text":""}]`, 1)), 200)
	})

	t.Run("upload slots", func(t *testing.T) {
		a := newHandoverAPI(t)
		a.objects.EXPECT().PresignPut(gomock.Any(), gomock.Any(), gomock.Any(), int64(3), gomock.Any()).Return(port.PresignedPut{URL: "u"}, nil)
		out := answer(t, a.intake("/document-upload-slots",
			`{"files":[{"client_file_id":"1","name":"a.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"`+sha+`"}]}`), 200)
		assert.Len(t, out["slots"], 1)
	})

	t.Run("refusals", func(t *testing.T) {
		a := newHandoverAPI(t)
		file := `{"client_file_id":"1","name":"a.pdf","size_bytes":3,"media_type":"application/pdf","sha256":"` + sha + `"}`
		for name, tc := range map[string]struct {
			path, body, code string
		}{
			"a missing required field": {"/document-handovers", `{"message_ref":"m1"}`, "VALIDATION_FAILED"},
			"an unknown field":         {"/document-handovers", body(`,"x":1`), "VALIDATION_FAILED"},
			"a body over 8 MB":         {"/document-handovers", body(`,"sender":"` + strings.Repeat("a", 8<<20) + `"`), "PAYLOAD_TOO_LARGE"},
			"101 slot files":           {"/document-upload-slots", `{"files":[` + strings.Repeat(file+",", 100) + file + `]}`, "UPLOAD_BATCH_TOO_LARGE"},
			"no slot file":             {"/document-upload-slots", `{"files":[]}`, "VALIDATION_FAILED"},
			"a slot with no hash":      {"/document-upload-slots", `{"files":[{"client_file_id":"1","name":"a","size_bytes":1,"media_type":"a/b"}]}`, "VALIDATION_FAILED"},
		} {
			assert.Contains(t, a.intake(tc.path, tc.body).Body.String(), tc.code, name)
		}
		other := a.do(http.MethodPost, "/api/v1/internal/tenants/"+handoverTenant.String()+"/document-handovers", body(""),
			"x-user-id", "iam-system", "x-tenant-roles", "iam-system",
			"x-forwarded-client-cert", `By=spiffe://cluster.local/ns/tender/sa/tender;URI=spiffe://cluster.local/ns/x/sa/y`)
		assert.Equal(t, http.StatusForbidden, other.Code, strconv.Itoa(other.Code)+other.Body.String())
	})
}
