package commercial

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func call(fn gin.HandlerFunc, method, query, body string, key bool, params ...gin.Param) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, "/x"+query, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if key {
		c.Request.Header.Set("Idempotency-Key", "k")
	}
	c.Params = params
	fn(c)
	return w
}

func code(w *httptest.ResponseRecorder) string {
	var p map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	s, _ := p["errorCode"].(string)
	return s
}

func TestComplianceBodyRefusals(t *testing.T) {
	item := "/api/v1/tenders/" + uuid.NewString() + "/compliance-items/" + uuid.NewString()
	list := "/api/v1/tenders/" + uuid.NewString() + "/compliance-items"
	text := []string{"Content-Type", "text/plain"}
	serveRefusals(t, []refusal{
		{name: "create with a body that is not JSON", method: http.MethodPost, path: list, body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: append([]string{"Idempotency-Key", "k1"}, text...)},
		{name: "update with a body that is not JSON", method: http.MethodPatch, path: item, body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "update with an unknown field", method: http.MethodPatch, path: item, body: `{"record_version":1,"colour":"red"}`, status: 400,
			code: "VALIDATION_FAILED", field: "colour"},
		{name: "update with a malformed Package", method: http.MethodPatch, path: item, body: `{"record_version":1,"package_id":"abc"}`, status: 400,
			code: "VALIDATION_FAILED", field: "package_id"},
		{name: "update with a malformed Section", method: http.MethodPatch, path: item, body: `{"record_version":1,"section_id":"abc"}`, status: 400,
			code: "VALIDATION_FAILED", field: "section_id"},
		{name: "update with a malformed clarification item", method: http.MethodPatch, path: item, body: `{"record_version":1,"clarification_item_id":"abc"}`,
			status: 400, code: "VALIDATION_FAILED", field: "clarification_item_id"},
		{name: "create without a statement", method: http.MethodPost, path: list, body: `{"from_contract_review":false,"requirement":"r"}`,
			status: 400, code: "VALIDATION_FAILED", field: "statement", headers: []string{"Idempotency-Key", "k1"}},
		{name: "several invalid fields, the requirement", method: http.MethodPost, path: list, body: `{"statement":"maybe"}`,
			status: 400, code: "VALIDATION_FAILED", field: "requirement", headers: []string{"Idempotency-Key", "k1"}},
		{name: "several invalid fields, the kind", method: http.MethodPost, path: list, body: `{"statement":"maybe"}`,
			status: 400, code: "VALIDATION_FAILED", field: "from_contract_review", headers: []string{"Idempotency-Key", "k1"}},
		{name: "several invalid fields, the statement", method: http.MethodPost, path: list, body: `{"statement":"maybe"}`,
			status: 400, code: "VALIDATION_FAILED", field: "statement", headers: []string{"Idempotency-Key", "k1"}},
		{name: "withdraw with a body that is not JSON", method: http.MethodPost, path: item + "/withdraw", body: `x`, status: 415,
			code: "UNSUPPORTED_MEDIA_TYPE", headers: text},
		{name: "withdraw of a malformed item", method: http.MethodPost, path: "/api/v1/tenders/" + uuid.NewString() + "/compliance-items/x/withdraw",
			body: `{"record_version":1}`, status: 404, code: "COMPLIANCE_ITEM_NOT_FOUND"},
		{name: "restore of a malformed Tender", method: http.MethodPost, path: "/api/v1/tenders/x/compliance-items/" + uuid.NewString() + "/restore",
			body: `{"record_version":1}`, status: 404, code: "TENDER_NOT_FOUND"},
	})
}

func TestComplianceRouteRefusals(t *testing.T) {
	h := &complianceHandlers{}
	tender := gin.Param{Key: "tender_id", Value: uuid.NewString()}
	item := gin.Param{Key: "item_id", Value: uuid.NewString()}
	long := strings.Repeat("a", 5001)
	valid := `{"from_contract_review":false,"statement":"complies","requirement":"r"`
	tests := []struct {
		name string
		w    *httptest.ResponseRecorder
		code string
	}{
		{"create without a key", call(h.create, http.MethodPost, "", valid+`}`, false, tender), "IDEMPOTENCY_KEY_REQUIRED"},
		{"create on a malformed Tender", call(h.create, http.MethodPost, "", valid+`}`, true, gin.Param{Key: "tender_id", Value: "x"}), "TENDER_NOT_FOUND"},
		{"create without a kind", call(h.create, http.MethodPost, "", `{"statement":"complies","requirement":"r"}`, true, tender), "VALIDATION_FAILED"},
		{"create with an unknown statement", call(h.create, http.MethodPost, "", `{"from_contract_review":false,"statement":"maybe","requirement":"r"}`, true, tender), "VALIDATION_FAILED"},
		{"create without a requirement", call(h.create, http.MethodPost, "", `{"from_contract_review":false,"statement":"complies"}`, true, tender), "VALIDATION_FAILED"},
		{"create with a requirement over 5000", call(h.create, http.MethodPost, "", `{"from_contract_review":false,"statement":"complies","requirement":"`+long+`"}`, true, tender), "VALIDATION_FAILED"},
		{"create with an unknown position result", call(h.create, http.MethodPost, "", valid+`,"position_result":"over"}`, true, tender), "VALIDATION_FAILED"},
		{"create with an unknown handling", call(h.create, http.MethodPost, "", valid+`,"handling":"ignore"}`, true, tender), "VALIDATION_FAILED"},
		{"create with a field key over 200", call(h.create, http.MethodPost, "", valid+`,"field_key":"`+strings.Repeat("k", 201)+`"}`, true, tender), "VALIDATION_FAILED"},
		{"create with an unknown field", call(h.create, http.MethodPost, "", valid+`,"extra":1}`, true, tender), "VALIDATION_FAILED"},
		{"create with a malformed Section", call(h.create, http.MethodPost, "", valid+`,"section_id":"x"}`, true, tender), "VALIDATION_FAILED"},
		{"update without a version", call(h.update, http.MethodPatch, "", `{"statement":"deviates"}`, false, tender, item), "VALIDATION_FAILED"},
		{"update with an unknown statement", call(h.update, http.MethodPatch, "", `{"record_version":1,"statement":"maybe"}`, false, tender, item), "VALIDATION_FAILED"},
		{"update with an empty requirement", call(h.update, http.MethodPatch, "", `{"record_version":1,"requirement":""}`, false, tender, item), "VALIDATION_FAILED"},
		{"update with a handling no one knows", call(h.update, http.MethodPatch, "", `{"record_version":1,"handling":"ignore"}`, false, tender, item), "VALIDATION_FAILED"},
		{"update a malformed item", call(h.update, http.MethodPatch, "", `{"record_version":1}`, false, tender, gin.Param{Key: "item_id", Value: "x"}), "COMPLIANCE_ITEM_NOT_FOUND"},
		{"withdraw without a version", call(h.withdraw, http.MethodPost, "", `{}`, false, tender, item), "VALIDATION_FAILED"},
		{"restore without a version", call(h.restore, http.MethodPost, "", `{}`, false, tender, item), "VALIDATION_FAILED"},
		{"restore with a body that is not JSON", call(h.restore, http.MethodPost, "", `[`, false, tender, item), "VALIDATION_FAILED"},
		{"get a malformed item", call(h.get, http.MethodGet, "", "", false, tender, gin.Param{Key: "item_id", Value: "x"}), "COMPLIANCE_ITEM_NOT_FOUND"},
		{"list with an unknown statement", call(h.list, http.MethodGet, "?statement=maybe", "", false, tender), "VALIDATION_FAILED"},
		{"list with a flag that is no boolean", call(h.list, http.MethodGet, "?include_withdrawn=sometimes", "", false, tender), "VALIDATION_FAILED"},
		{"list with a bad limit", call(h.list, http.MethodGet, "?limit=0", "", false, tender), "VALIDATION_FAILED"},
		{"list with a bad cursor", call(h.list, http.MethodGet, "?cursor=@@", "", false, tender), "INVALID_CURSOR"},
		{"list on a malformed Tender", call(h.list, http.MethodGet, "", "", false, gin.Param{Key: "tender_id", Value: "x"}), "TENDER_NOT_FOUND"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.code, code(tt.w), tt.w.Body.String())
		})
	}
}

// updateRig is the PATCH route over the real service and mocks whose transactions run their function in place. A call a
// case does not expect fails the test, so a refusal also proves that nothing after it ran.
type updateRig struct {
	router  http.Handler
	store   *commercialmocks.MockComplianceStore
	tenders *lifecyclemocks.MockTenderAccess
	crypto  *mocks.MockEncrypter
	tender  uuid.UUID
	item    uuid.UUID
}

func newUpdateRig(t *testing.T) *updateRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &updateRig{
		store: commercialmocks.NewMockComplianceStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
		crypto: mocks.NewMockEncrypter(ctrl), tender: uuid.New(), item: uuid.New(),
	}
	svc := svccomm.NewCompliance(svccomm.ComplianceDeps{Tx: tx, Store: r.store, Tenders: r.tenders, Crypto: r.crypto})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Compliance: svc}),
	})
	require.NoError(t, err)
	r.router = router
	return r
}

// loads expects the Tender read to answer the Tender in the state, or the error.
func (r *updateRig) loads(state lifecycle.State, err error) {
	r.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), r.tender, gomock.Any(), gomock.Any()).
		Return(lifecycle.Tender{ID: r.tender, State: state}, err)
}

// holds expects the store to hold a matrix item at version 1 whose stored text the crypto opens.
func (r *updateRig) holds() {
	r.store.EXPECT().Get(gomock.Any(), gomock.Any(), r.tender, r.item).
		Return(commercial.Item{ID: r.item, TenderID: r.tender, Statement: commercial.StatementComplies, Protected: "ct", RecordVersion: 1}, nil).AnyTimes()
	r.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return([][]byte{[]byte(`{"requirement":"stored"}`)}, nil).AnyTimes()
}

func (r *updateRig) patch(body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/tenders/"+r.tender.String()+"/compliance-items/"+r.item.String(), strings.NewReader(body))
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tender_admin")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.router.ServeHTTP(w, req)
	return w
}

type problemBody struct {
	ErrorCode string `json:"errorCode"`
	Errors    []struct {
		Field   string `json:"field"`
		Message string `json:"message"`
	} `json:"validationErrors"`
}

func decodeUpdateProblem(t *testing.T, w *httptest.ResponseRecorder) problemBody {
	t.Helper()
	var p problemBody
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &p), w.Body.String())
	return p
}

func TestComplianceUpdateBodyLimits(t *testing.T) {
	limit := strings.Repeat("a", 5000)
	over := strings.Repeat("a", 5001)
	cases := []struct {
		name     string
		body     string
		status   int
		pointers []string
		message  string
	}{
		{name: "a requirement of 5000 characters", body: `{"record_version":1,"requirement":"` + limit + `"}`, status: 200},
		{name: "a requirement of 5001 characters", body: `{"record_version":1,"requirement":"` + over + `"}`, status: 400, pointers: []string{"requirement"}},
		{name: "a company statement over 5000 characters", body: `{"record_version":1,"company_statement":"` + over + `"}`, status: 400, pointers: []string{"company_statement"}},
		{name: "a qualification wording over 5000 characters", body: `{"record_version":1,"qualification_wording":"` + over + `"}`, status: 400, pointers: []string{"qualification_wording"}},
		{name: "a field key over 200 characters", body: `{"record_version":1,"field_key":"` + strings.Repeat("k", 201) + `"}`, status: 400,
			pointers: []string{"field_key"}, message: "is longer than 200 characters"},
		{name: "a position result no one knows", body: `{"record_version":1,"position_result":"over"}`, status: 400, pointers: []string{"position_result"}},
		{name: "several invalid fields at once", body: `{"record_version":1,"requirement":"","statement":"maybe","field_key":"` + strings.Repeat("k", 201) + `"}`,
			status: 400, pointers: []string{"requirement", "statement", "field_key"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newUpdateRig(t)
			if tc.status == http.StatusOK {
				r.loads(lifecycle.StateActive, nil)
				r.holds()
				r.store.EXPECT().References(gomock.Any(), gomock.Any(), r.tender, gomock.Any(), gomock.Any(), gomock.Any()).
					Return(portcomm.References{Package: true, Section: true, Clarification: true}, nil)
				r.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), commercial.TableComplianceItem, r.item, gomock.Any()).Return("ct2", nil)
				r.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}, nil)
				r.store.EXPECT().GetForUpdate(gomock.Any(), gomock.Any(), r.tender, r.item).
					Return(commercial.Item{ID: r.item, TenderID: r.tender, Statement: commercial.StatementComplies, RecordVersion: 1}, nil)
				r.store.EXPECT().Update(gomock.Any(), gomock.Any(), r.tender, r.item, int64(1), gomock.Any(), gomock.Any()).Return(nil)
			}
			w := r.patch(tc.body)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			if tc.status == http.StatusOK {
				return
			}
			p := decodeUpdateProblem(t, w)
			assert.Equal(t, "VALIDATION_FAILED", p.ErrorCode)
			var got []string
			for _, e := range p.Errors {
				got = append(got, e.Field)
				if tc.message != "" {
					assert.Equal(t, tc.message, e.Message)
				}
			}
			assert.ElementsMatch(t, tc.pointers, got)
		})
	}
}

// createRig is the POST route over the real service, with the idempotency store a mock too.
type createRig struct {
	*updateRig
	keys *mocks.MockIdempotencyStore
}

func newCreateRig(t *testing.T) *createRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &createRig{
		updateRig: &updateRig{
			store: commercialmocks.NewMockComplianceStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
			crypto: mocks.NewMockEncrypter(ctrl), tender: uuid.New(), item: uuid.New(),
		},
		keys: mocks.NewMockIdempotencyStore(ctrl),
	}
	svc := svccomm.NewCompliance(svccomm.ComplianceDeps{
		Tx: tx, Store: r.store, Tenders: r.tenders, Crypto: r.crypto, Writes: write.NewRunner(tx, r.keys),
	})
	router, err := web.NewRouter(web.Config{
		Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
		AppEnv: "test", DeployedPhase: config.DeployedPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
		Routes: Routes(Services{Compliance: svc}),
	})
	require.NoError(t, err)
	r.router = router
	return r
}

func (r *createRig) post(body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tenders/"+r.tender.String()+"/compliance-items", strings.NewReader(body))
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tender_admin")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "create-key")
	w := httptest.NewRecorder()
	r.router.ServeHTTP(w, req)
	return w
}

func TestComplianceCreateRefusesWordingThatIsTooLongOrHoldsAControlCharacter(t *testing.T) {
	over := strings.Repeat("a", 5001)
	head := `{"from_contract_review":false,"statement":"complies","requirement":"r"`
	cases := []struct {
		name     string
		body     string
		pointers []string
	}{
		{"a company statement over 5000 characters", head + `,"company_statement":"` + over + `"}`, []string{"company_statement"}},
		{"a qualification wording over 5000 characters", head + `,"qualification_wording":"` + over + `"}`, []string{"qualification_wording"}},
		{"a company statement with a control character", head + `,"company_statement":"a\u0007b"}`, []string{"company_statement"}},
		{"a qualification wording with a control character", head + `,"qualification_wording":"a\u0000b"}`, []string{"qualification_wording"}},
		{"both wordings invalid at once", head + `,"company_statement":"` + over + `","qualification_wording":"a\u0007b"}`,
			[]string{"company_statement", "qualification_wording"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newCreateRig(t)
			w := r.post(tc.body)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			p := decodeUpdateProblem(t, w)
			assert.Equal(t, "VALIDATION_FAILED", p.ErrorCode)
			var got []string
			for _, e := range p.Errors {
				got = append(got, e.Field)
			}
			assert.ElementsMatch(t, tc.pointers, got)
		})
	}
}

func TestComplianceCreateStoresEmptyWording(t *testing.T) {
	r := newCreateRig(t)
	r.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), r.tender, gomock.Any(), gomock.Any()).
		Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}, nil).AnyTimes()
	r.keys.EXPECT().Lookup(gomock.Any(), gomock.Any(), "create-key").Return(nil, nil)
	r.store.EXPECT().References(gomock.Any(), gomock.Any(), r.tender, gomock.Any(), gomock.Any(), gomock.Any()).
		Return(portcomm.References{Package: true, Section: true, Clarification: true}, nil)
	var sealed []byte
	r.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), commercial.TableComplianceItem, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, plain []byte) (string, error) {
			sealed = plain
			return "ct", nil
		})
	r.keys.EXPECT().Claim(gomock.Any(), gomock.Any(), "create-key", gomock.Any(), gomock.Nil()).Return(nil, nil)
	r.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}, nil)
	var inserted commercial.Item
	r.store.EXPECT().Insert(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, it commercial.Item) error {
		inserted = it
		return nil
	})
	r.keys.EXPECT().Complete(gomock.Any(), gomock.Any(), "create-key", gomock.Any()).Return(nil)
	r.store.EXPECT().Get(gomock.Any(), gomock.Any(), r.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _, id uuid.UUID) (commercial.Item, error) {
			return commercial.Item{ID: id, TenderID: r.tender, Statement: inserted.Statement, Protected: "ct", RecordVersion: 1}, nil
		}).AnyTimes()
	r.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, []port.Protected) ([][]byte, error) { return [][]byte{sealed}, nil }).AnyTimes()

	w := r.post(`{"from_contract_review":false,"statement":"complies","requirement":"r","company_statement":"","qualification_wording":""}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.NotNil(t, inserted.Text.CompanyStatement, "an empty company statement is kept, not dropped")
	require.NotNil(t, inserted.Text.QualificationWording)
	assert.Empty(t, *inserted.Text.CompanyStatement)
	assert.Empty(t, *inserted.Text.QualificationWording)
	assert.JSONEq(t, `{"requirement":"r","company_statement":"","qualification_wording":""}`, string(sealed))
	var got map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, "", got["company_statement"])
	assert.Equal(t, "", got["qualification_wording"])
}

func TestComplianceCreateRefusesAKeyUsedWithAnotherBody(t *testing.T) {
	r := newCreateRig(t)
	r.keys.EXPECT().Lookup(gomock.Any(), gomock.Any(), "create-key").Return(&idempotency.Record{
		Fingerprint: "fingerprint of another body", Result: &idempotency.Result{Status: 201, Type: "compliance_item", ID: r.item},
	}, nil)

	w := r.post(`{"from_contract_review":false,"statement":"complies","requirement":"r"}`)
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	assert.Equal(t, "IDEMPOTENCY_KEY_REUSED", decodeUpdateProblem(t, w).ErrorCode)
}

func TestComplianceUpdateDependencyFailures(t *testing.T) {
	down := errors.New("database down")
	allRefs := portcomm.References{Package: true, Section: true, Clarification: true}
	stated := `{"record_version":1,"statement":"deviates"}`
	cases := []struct {
		name   string
		setup  func(r *updateRig)
		status int
		code   string
	}{
		{"a caller whose grant is below edit level", func(r *updateRig) {
			r.loads(lifecycle.StateActive, errcode.New(errcode.GrantLevelInsufficient, ""))
		}, 403, "GRANT_LEVEL_INSUFFICIENT"},
		{"a caller with no grant on a restricted Tender", func(r *updateRig) {
			r.loads(lifecycle.StateActive, errcode.New(errcode.TenderNotFound, ""))
		}, 404, "TENDER_NOT_FOUND"},
		{"a Tender that does not exist or is another tenant's", func(r *updateRig) {
			r.loads(lifecycle.StateActive, errcode.New(errcode.TenderNotFound, ""))
		}, 404, "TENDER_NOT_FOUND"},
		{"the Tender access load is down", func(r *updateRig) {
			r.loads(lifecycle.StateActive, errcode.New(errcode.TenderACLUnavailable, ""))
		}, 503, "TENDER_ACL_UNAVAILABLE"},
		{"the key service cannot decrypt the stored text", func(r *updateRig) {
			r.loads(lifecycle.StateActive, nil)
			r.store.EXPECT().Get(gomock.Any(), gomock.Any(), r.tender, r.item).Return(commercial.Item{ID: r.item, Protected: "ct"}, nil)
			r.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, errcode.New(errcode.EncryptionUnavailable, ""))
		}, 503, "ENCRYPTION_UNAVAILABLE"},
		{"the item read fails", func(r *updateRig) {
			r.loads(lifecycle.StateActive, nil)
			r.store.EXPECT().Get(gomock.Any(), gomock.Any(), r.tender, r.item).Return(commercial.Item{}, down)
		}, 500, "INTERNAL_ERROR"},
		{"the reference check fails", func(r *updateRig) {
			r.loads(lifecycle.StateActive, nil)
			r.holds()
			r.store.EXPECT().References(gomock.Any(), gomock.Any(), r.tender, gomock.Any(), gomock.Any(), gomock.Any()).Return(portcomm.References{}, down)
		}, 500, "INTERNAL_ERROR"},
		{"the transactional update fails", func(r *updateRig) {
			r.loads(lifecycle.StateActive, nil)
			r.holds()
			r.store.EXPECT().References(gomock.Any(), gomock.Any(), r.tender, gomock.Any(), gomock.Any(), gomock.Any()).Return(allRefs, nil)
			r.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}, nil)
			r.store.EXPECT().GetForUpdate(gomock.Any(), gomock.Any(), r.tender, r.item).
				Return(commercial.Item{ID: r.item, Statement: commercial.StatementComplies, RecordVersion: 1}, nil)
			r.store.EXPECT().Update(gomock.Any(), gomock.Any(), r.tender, r.item, int64(1), gomock.Any(), gomock.Any()).Return(down)
		}, 500, "INTERNAL_ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newUpdateRig(t)
			tc.setup(r)
			w := r.patch(stated)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.code, decodeUpdateProblem(t, w).ErrorCode)
		})
	}
}

func complianceListGet(r *updateRig, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders/"+r.tender.String()+"/compliance-items"+query, nil)
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", "tender_admin")
	w := httptest.NewRecorder()
	r.router.ServeHTTP(w, req)
	return w
}

func TestComplianceList_BooleanSpellings_ReachTheStoreAsAFilter(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name      string
		query     string
		review    *bool
		withdrawn bool
	}{
		{name: "from_contract_review 1", query: "?from_contract_review=1", review: &yes},
		{name: "from_contract_review t", query: "?from_contract_review=t", review: &yes},
		{name: "from_contract_review T", query: "?from_contract_review=T", review: &yes},
		{name: "from_contract_review TRUE", query: "?from_contract_review=TRUE", review: &yes},
		{name: "from_contract_review True", query: "?from_contract_review=True", review: &yes},
		{name: "from_contract_review 0", query: "?from_contract_review=0", review: &no},
		{name: "include_withdrawn 0", query: "?include_withdrawn=0"},
		{name: "include_withdrawn 1", query: "?include_withdrawn=1", withdrawn: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newUpdateRig(t)
			r.loads(lifecycle.StateActive, nil)
			var got portcomm.ComplianceFilter
			r.store.EXPECT().List(gomock.Any(), gomock.Any(), r.tender, gomock.Any()).DoAndReturn(
				func(_ context.Context, _, _ uuid.UUID, f portcomm.ComplianceFilter) ([]commercial.Item, error) {
					got = f
					return nil, nil
				})
			w := complianceListGet(r, tc.query)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.Equal(t, tc.review, got.FromContractReview)
			assert.Equal(t, tc.withdrawn, got.IncludeWithdrawn)
		})
	}
}

func TestComplianceList_SeveralBadParameters_AnswerOneEntryEach(t *testing.T) {
	r := newUpdateRig(t)
	w := complianceListGet(r, "?limit=0&statement=x&from_contract_review=x")
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	p := decodeUpdateProblem(t, w)
	assert.Equal(t, "VALIDATION_FAILED", p.ErrorCode)
	var got []string
	for _, e := range p.Errors {
		got = append(got, e.Field)
	}
	assert.ElementsMatch(t, []string{"limit", "statement", "from_contract_review"}, got)
}

func TestComplianceList_PageOfExactlyTheLimit_AnswersNoNextCursor(t *testing.T) {
	r := newUpdateRig(t)
	r.loads(lifecycle.StateActive, nil)
	items := []commercial.Item{{ID: uuid.New(), TenderID: r.tender, Protected: "a"}, {ID: uuid.New(), TenderID: r.tender, Protected: "b"}}
	var got portcomm.ComplianceFilter
	r.store.EXPECT().List(gomock.Any(), gomock.Any(), r.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, f portcomm.ComplianceFilter) ([]commercial.Item, error) {
			got = f
			return items, nil
		})
	r.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return([][]byte{[]byte(`{"requirement":"one"}`), []byte(`{"requirement":"two"}`)}, nil)

	w := complianceListGet(r, "?limit=2")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 3, got.Limit, "the service reads one row past the page to learn whether more follow")
	var body struct {
		Items      []json.RawMessage `json:"items"`
		NextCursor *string           `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Len(t, body.Items, 2)
	assert.Nil(t, body.NextCursor)
	assert.Contains(t, w.Body.String(), `"next_cursor":null`)
}

// getTestItem sends GET for the rig's item as a caller holding the given tenant roles.
func getTestItem(r *updateRig, roles string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders/"+r.tender.String()+"/compliance-items/"+r.item.String(), nil)
	req.Header.Set("x-tenant-id", uuid.NewString())
	req.Header.Set("x-user-id", uuid.NewString())
	req.Header.Set("x-tenant-roles", roles)
	w := httptest.NewRecorder()
	r.router.ServeHTTP(w, req)
	return w
}

func TestComplianceGet_ReadOutcomes(t *testing.T) {
	down := errors.New("database down")
	remover := uuid.New()
	removedAt := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	readable := func(r *updateRig, it commercial.Item) {
		it.ID, it.TenderID, it.Protected = r.item, r.tender, "ct"
		r.store.EXPECT().Get(gomock.Any(), gomock.Any(), r.tender, r.item).Return(it, nil)
	}
	opens := func(r *updateRig, plain string) {
		r.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return([][]byte{[]byte(plain)}, nil)
	}
	cases := []struct {
		name   string
		roles  string
		setup  func(r *updateRig)
		status int
		code   string
		check  func(t *testing.T, body map[string]any)
	}{
		{"a withdrawn item answers its withdrawal and its text", "tender_admin", func(r *updateRig) {
			r.loads(lifecycle.StateActive, nil)
			readable(r, commercial.Item{WithdrawnAt: &removedAt, WithdrawnBy: &remover, RecordVersion: 3})
			opens(r, `{"requirement":"stored"}`)
		}, 200, "", func(t *testing.T, body map[string]any) {
			assert.Equal(t, "stored", body["requirement"])
			assert.Equal(t, remover.String(), body["withdrawn_by_user_id"])
			assert.Equal(t, "2026-03-04T05:06:07Z", body["withdrawn_at"])
		}},
		{"an item of a closed Tender is read as on an open one", "tender_admin", func(r *updateRig) {
			r.loads(lifecycle.StateLost, nil)
			readable(r, commercial.Item{RecordVersion: 1})
			opens(r, `{"requirement":"stored"}`)
		}, 200, "", func(t *testing.T, body map[string]any) {
			assert.Equal(t, "stored", body["requirement"])
			assert.Nil(t, body["withdrawn_at"])
		}},
		{"an item of an on-hold Tender is read as on an open one", "tender_admin", func(r *updateRig) {
			r.loads(lifecycle.StateOnHold, nil)
			readable(r, commercial.Item{RecordVersion: 1})
			opens(r, `{"requirement":"stored"}`)
		}, 200, "", func(t *testing.T, body map[string]any) {
			assert.Equal(t, "stored", body["requirement"])
		}},
		{"a contract-review item needs no Contracts or Tender role", "viewer", func(r *updateRig) {
			r.loads(lifecycle.StateActive, nil)
			readable(r, commercial.Item{FromContractReview: true, RecordVersion: 1})
			opens(r, `{"requirement":"stored"}`)
		}, 200, "", func(t *testing.T, body map[string]any) {
			assert.Equal(t, true, body["from_contract_review"])
		}},
		{"a restricted Tender the caller holds no grant on", "tender_admin", func(r *updateRig) {
			r.loads(lifecycle.StateActive, errcode.New(errcode.TenderNotFound, ""))
		}, 404, "TENDER_NOT_FOUND", nil},
		{"an item of another Tender or tenant", "tender_admin", func(r *updateRig) {
			r.loads(lifecycle.StateActive, nil)
			r.store.EXPECT().Get(gomock.Any(), gomock.Any(), r.tender, r.item).Return(commercial.Item{}, commercial.ErrNotFound)
		}, 404, "COMPLIANCE_ITEM_NOT_FOUND", nil},
		{"the item query fails", "tender_admin", func(r *updateRig) {
			r.loads(lifecycle.StateActive, nil)
			r.store.EXPECT().Get(gomock.Any(), gomock.Any(), r.tender, r.item).Return(commercial.Item{}, down)
		}, 500, "INTERNAL_ERROR", nil},
		{"the Tender load fails", "tender_admin", func(r *updateRig) {
			r.loads(lifecycle.StateActive, down)
		}, 500, "INTERNAL_ERROR", nil},
		{"the decrypted text is not JSON", "tender_admin", func(r *updateRig) {
			r.loads(lifecycle.StateActive, nil)
			readable(r, commercial.Item{RecordVersion: 1})
			opens(r, `not json`)
		}, 500, "INTERNAL_ERROR", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newUpdateRig(t)
			tc.setup(r)
			w := getTestItem(r, tc.roles)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			if tc.code != "" {
				assert.Equal(t, tc.code, decodeUpdateProblem(t, w).ErrorCode)
			}
			if tc.check != nil {
				var body map[string]any
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
				tc.check(t, body)
			}
		})
	}
}

func TestComplianceList_NilUUIDCursor_AnswersTheFirstPage(t *testing.T) {
	r := newUpdateRig(t)
	r.loads(lifecycle.StateActive, nil)
	var got portcomm.ComplianceFilter
	r.store.EXPECT().List(gomock.Any(), gomock.Any(), r.tender, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, f portcomm.ComplianceFilter) ([]commercial.Item, error) {
			got = f
			return nil, nil
		})

	w := complianceListGet(r, "?cursor="+web.EncodeID(uuid.Nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, uuid.Nil, got.After, "a cursor before every id is the read of the first page")
}

func TestComplianceUpdate_NullRequirementAndStatement_AreAbsentAndChangeNothing(t *testing.T) {
	r := newUpdateRig(t)
	r.loads(lifecycle.StateActive, nil)
	r.holds()

	w := r.patch(`{"record_version":1,"requirement":null,"statement":null}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "stored", body["requirement"])
	assert.Equal(t, string(commercial.StatementComplies), body["statement"])
	assert.EqualValues(t, 1, body["record_version"], "no write moved the version")
}

func TestComplianceUpdate_SameIdempotencyKeyRepeated_AnswersTheVersionConflictNotAReplay(t *testing.T) {
	r := newUpdateRig(t)
	version := int64(1)
	r.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), r.tender, gomock.Any(), gomock.Any()).
		Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}, nil).Times(2)
	r.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), r.tender).Return(lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}, nil)
	stored := func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (commercial.Item, error) {
		return commercial.Item{ID: r.item, TenderID: r.tender, Statement: commercial.StatementComplies, Protected: "ct", RecordVersion: version}, nil
	}
	r.store.EXPECT().Get(gomock.Any(), gomock.Any(), r.tender, r.item).DoAndReturn(stored).Times(3)
	r.store.EXPECT().GetForUpdate(gomock.Any(), gomock.Any(), r.tender, r.item).DoAndReturn(stored)
	r.store.EXPECT().References(gomock.Any(), gomock.Any(), r.tender, gomock.Any(), gomock.Any(), gomock.Any()).Return(portcomm.References{Package: true, Section: true, Clarification: true}, nil)
	r.store.EXPECT().Update(gomock.Any(), gomock.Any(), r.tender, r.item, int64(1), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, int64, commercial.ItemPatch, *string) error {
			version++
			return nil
		})
	r.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return([][]byte{[]byte(`{"requirement":"stored"}`)}, nil).AnyTimes()
	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/tenders/"+r.tender.String()+"/compliance-items/"+r.item.String(),
			strings.NewReader(`{"record_version":1,"statement":"deviates"}`))
		req.Header.Set("x-tenant-id", uuid.NewString())
		req.Header.Set("x-user-id", uuid.NewString())
		req.Header.Set("x-tenant-roles", "tender_admin")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "same-key")
		w := httptest.NewRecorder()
		r.router.ServeHTTP(w, req)
		return w
	}

	first := send()
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	second := send()
	require.Equal(t, http.StatusConflict, second.Code, second.Body.String())
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", decodeUpdateProblem(t, second).ErrorCode)
}
