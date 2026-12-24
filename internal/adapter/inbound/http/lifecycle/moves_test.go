package lifecycle

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

func TestHoldRoute(t *testing.T) {
	a := newTenderAPI(t)
	tenant := uuid.MustParse(adminHeaders["x-tenant-id"])
	tid := uuid.New()
	cur := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateActive}
	a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(cur, nil).Times(2)
	a.crypto.EXPECT().Encrypt(gomock.Any(), tenant, "evidence_entry_text", gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
	a.keys.EXPECT().Claim(gomock.Any(), tenant, "k1", gomock.Any(), nil).Return(nil, nil)
	a.store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(cur, nil)
	a.store.EXPECT().Move(gomock.Any(), tenant, tid, lifecycle.StateActive, lifecycle.StateOnHold).Return(lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateOnHold}, nil)
	a.store.EXPECT().SetStagesWanted(gomock.Any(), tenant, tid, lifecycle.PosturePaused).Return(nil)
	a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 3}, nil)
	a.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
	a.keys.EXPECT().Complete(gomock.Any(), tenant, "k1", gomock.Any()).Return(nil)
	a.store.EXPECT().PendingEngineCalls(gomock.Any(), tenant, tid).Return(1, nil)

	w := a.do(http.MethodPost, "/api/v1/tenders/"+tid.String()+"/hold", `{"reason":"client asked","at_counterparty_request":true}`, map[string]string{"Idempotency-Key": "k1"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, float64(1), body["engine_calls_pending"])
	assert.Contains(t, body, "tender")
}

func TestHoldRoute_RepeatOfACompletedKeyWhileEncryptionIsDown_Answers503EncryptionUnavailable(t *testing.T) {
	a := newTenderAPI(t)
	tenant, tid := uuid.MustParse(adminHeaders["x-tenant-id"]), uuid.New()
	cur := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateActive}
	held := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateOnHold}
	a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(cur, nil).Times(3)
	gomock.InOrder(
		a.crypto.EXPECT().Encrypt(gomock.Any(), tenant, "evidence_entry_text", gomock.Any(), gomock.Any()).Return("vault:v1:x", nil),
		a.crypto.EXPECT().Encrypt(gomock.Any(), tenant, "evidence_entry_text", gomock.Any(), gomock.Any()).Return("", errcode.New(errcode.EncryptionUnavailable, "")),
	)
	a.keys.EXPECT().Claim(gomock.Any(), tenant, "k1", gomock.Any(), nil).Return(nil, nil).Times(1)
	a.store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(cur, nil)
	a.store.EXPECT().Move(gomock.Any(), tenant, tid, lifecycle.StateActive, lifecycle.StateOnHold).Return(held, nil)
	a.store.EXPECT().SetStagesWanted(gomock.Any(), tenant, tid, lifecycle.PosturePaused).Return(nil)
	a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 3}, nil)
	a.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
	a.keys.EXPECT().Complete(gomock.Any(), tenant, "k1", gomock.Any()).Return(nil)
	a.store.EXPECT().PendingEngineCalls(gomock.Any(), tenant, tid).Return(0, nil)
	body := `{"reason":"client asked"}`
	require.Equal(t, http.StatusOK, holdPost(a, tid, body).Code)

	w := holdPost(a, tid, body)

	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	assert.Equal(t, "ENCRYPTION_UNAVAILABLE", errorCode(w))
}

func TestAcceptRoute_ANoteWhileEncryptionIsDown_Answers503BeforeTheKeyIsRead(t *testing.T) {
	a := newTenderAPI(t)
	tenant, tid := uuid.MustParse(adminHeaders["x-tenant-id"]), uuid.New()
	a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateAssessing}, nil)
	a.crypto.EXPECT().Encrypt(gomock.Any(), tenant, "evidence_entry_text", gomock.Any(), gomock.Any()).
		Return("", errcode.New(errcode.EncryptionUnavailable, ""))

	w := a.do(http.MethodPost, "/api/v1/tenders/"+tid.String()+"/acceptance", `{"note":"reviewed"}`, map[string]string{"Idempotency-Key": "answered"})

	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	assert.Equal(t, "ENCRYPTION_UNAVAILABLE", errorCode(w))
}

func TestMoveRouteRefusals(t *testing.T) {
	tid := uuid.NewString()
	key := map[string]string{"Idempotency-Key": "k"}
	tests := []struct {
		name, path, body string
		extra            map[string]string
		code             string
	}{
		{name: "hold without a key", path: "hold", body: `{"reason":"x"}`, code: "IDEMPOTENCY_KEY_REQUIRED"},
		{name: "hold without a reason", path: "hold", body: `{}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "resume with a reason over 2000", path: "resume", body: `{"reason":"` + strings.Repeat("a", 2001) + `"}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "withdrawal without a party", path: "counterparty-withdrawal", body: `{"reason":"x"}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "lapse with an empty reason", path: "lapse", body: `{"reason":""}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "contract execution without a date", path: "contract-execution", body: `{}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "contract execution with a bad date", path: "contract-execution", body: `{"executed_on":"1/12/2026"}`, extra: key, code: "VALIDATION_FAILED"},
		{name: "contract execution by a Tenant Admin without the Tender Admin role", path: "contract-execution", body: `{"executed_on":"2026-12-01"}`,
			extra: map[string]string{"Idempotency-Key": "k", "x-tenant-roles": identity.RoleTenantAdmin}, code: "ROLE_INSUFFICIENT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newTenderAPI(t).do(http.MethodPost, "/api/v1/tenders/"+tid+"/"+tt.path, tt.body, tt.extra)
			assert.Equal(t, tt.code, errorCode(w), w.Body.String())
		})
	}
}

// withdrawalRouteSucceeds expects a whole withdrawal of a Tender in cur's state and answers the Tender's id.
func withdrawalRouteSucceeds(a *tenderAPI, cur lifecycle.Tender) uuid.UUID {
	tenant := uuid.MustParse(adminHeaders["x-tenant-id"])
	tid := uuid.New()
	cur.ID, cur.TenantID = tid, tenant
	a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(cur, nil).Times(2)
	a.crypto.EXPECT().Encrypt(gomock.Any(), tenant, "evidence_entry_text", gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
	a.keys.EXPECT().Claim(gomock.Any(), tenant, "k1", gomock.Any(), nil).Return(nil, nil)
	a.store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(cur, nil)
	a.store.EXPECT().Move(gomock.Any(), tenant, tid, cur.State, lifecycle.StateWithdrawn).Return(lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateWithdrawn}, nil)
	a.store.EXPECT().LockLiveStages(gomock.Any(), tenant, tid).Return(nil, nil)
	a.store.EXPECT().CancelInstancesOfEndedStages(gomock.Any(), tenant, tid).Return(nil)
	a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 3}, nil)
	a.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
	a.keys.EXPECT().Complete(gomock.Any(), tenant, "k1", gomock.Any()).Return(nil)
	a.store.EXPECT().PendingEngineCalls(gomock.Any(), tenant, tid).Return(2, nil)
	return tid
}

func withdrawalPost(a *tenderAPI, tid uuid.UUID, body string) *httptest.ResponseRecorder {
	return a.do(http.MethodPost, "/api/v1/tenders/"+tid.String()+"/counterparty-withdrawal", body, map[string]string{"Idempotency-Key": "k1"})
}

func TestWithdrawalRoute_InvalidBody_Returns400WithTheField(t *testing.T) {
	tests := []struct {
		name, body, field string
	}{
		{name: "reason missing", body: `{"party":"Client"}`, field: "reason"},
		{name: "reason null", body: `{"party":"Client","reason":null}`, field: "reason"},
		{name: "reason empty", body: `{"party":"Client","reason":""}`, field: "reason"},
		{name: "party of spaces", body: `{"party":"   ","reason":"x"}`, field: "party"},
		{name: "party empty", body: `{"party":"","reason":"x"}`, field: "party"},
		{name: "party of 201 characters, counted in runes not bytes", body: `{"party":"` + strings.Repeat("é", 201) + `","reason":"x"}`, field: "party"},
		{name: "reason of 2001 characters", body: `{"party":"Client","reason":"` + strings.Repeat("é", 2001) + `"}`, field: "reason"},
		{name: "a field of the hold body", body: `{"party":"Client","reason":"x","at_counterparty_request":true}`, field: "at_counterparty_request"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := withdrawalPost(newTenderAPI(t), uuid.New(), tt.body)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				ErrorCode        string `json:"errorCode"`
				ValidationErrors []struct {
					Field string `json:"field"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "VALIDATION_FAILED", problem.ErrorCode)
			require.NotEmpty(t, problem.ValidationErrors, w.Body.String())
			assert.Equal(t, tt.field, problem.ValidationErrors[0].Field)
		})
	}
}

func TestWithdrawalRoute_FieldsAtTheirLimit_Returns200(t *testing.T) {
	a := newTenderAPI(t)
	tid := withdrawalRouteSucceeds(a, lifecycle.Tender{State: lifecycle.StateActive})
	w := withdrawalPost(a, tid, `{"party":"`+strings.Repeat("é", 200)+`","reason":"`+strings.Repeat("é", 2000)+`"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, float64(2), body["engine_calls_pending"])
	assert.Contains(t, body, "tender")
}

func TestWithdrawalRoute_ClientNotFound_Returns200WithNullClientName(t *testing.T) {
	a := newTenderAPI(t)
	client := uuid.New()
	tid := withdrawalRouteSucceeds(a, lifecycle.Tender{State: lifecycle.StateActive, ClientID: &client})
	a.store.EXPECT().Client(gomock.Any(), gomock.Any(), client).Return(portlc.Client{}, lifecycle.ErrNotFound).AnyTimes()
	w := withdrawalPost(a, tid, `{"party":"Client","reason":"budget"}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Tender map[string]any `json:"tender"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Contains(t, body.Tender, "client_name")
	assert.Nil(t, body.Tender["client_name"])
}

func TestWithdrawalRoute_ClosingStepFails_Returns500(t *testing.T) {
	a := newTenderAPI(t)
	tenant := uuid.MustParse(adminHeaders["x-tenant-id"])
	tid := uuid.New()
	cur := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateActive}
	stage := lifecycle.LiveStage{ID: uuid.New(), TenderID: tid, Type: "bid_preparation", State: "in_progress"}
	a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(cur, nil)
	a.crypto.EXPECT().Encrypt(gomock.Any(), tenant, "evidence_entry_text", gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
	a.keys.EXPECT().Claim(gomock.Any(), tenant, "k1", gomock.Any(), nil).Return(nil, nil)
	a.store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(cur, nil)
	a.store.EXPECT().Move(gomock.Any(), tenant, tid, lifecycle.StateActive, lifecycle.StateWithdrawn).Return(lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateWithdrawn}, nil)
	a.store.EXPECT().LockLiveStages(gomock.Any(), tenant, tid).Return([]lifecycle.LiveStage{stage}, nil)
	a.store.EXPECT().MoveStage(gomock.Any(), tenant, stage.ID, stage.State, "cancelled").Return(assert.AnError)
	w := withdrawalPost(a, tid, `{"party":"Client","reason":"budget"}`)
	require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	assert.Equal(t, "INTERNAL_ERROR", errorCode(w))
}

type resumeStep struct {
	name   string
	expect func(err error)
}

// resumeRouteUntil expects a resume of a held Tender up to the call named failAt, which answers fail. With through set,
// the calls after it are expected too. A Tender with client has its Client read after the commit.
func resumeRouteUntil(a *tenderAPI, failAt string, fail error, through bool, client *uuid.UUID) uuid.UUID {
	tenant := uuid.MustParse(adminHeaders["x-tenant-id"])
	tid := uuid.New()
	held := lifecycle.StateAssessing
	cur := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateOnHold, HeldFromState: &held}
	resumed := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateAssessing, ClientID: client}
	a.crypto.EXPECT().Encrypt(gomock.Any(), tenant, "evidence_entry_text", gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
	a.keys.EXPECT().Claim(gomock.Any(), tenant, "k1", gomock.Any(), nil).Return(nil, nil)
	a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(cur, nil)
	a.store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(cur, nil)
	steps := []resumeStep{
		{"move", func(err error) {
			a.store.EXPECT().Move(gomock.Any(), tenant, tid, lifecycle.StateOnHold, lifecycle.StateAssessing).Return(resumed, err)
		}},
		{"posture", func(err error) {
			a.store.EXPECT().SetStagesWanted(gomock.Any(), tenant, tid, lifecycle.PostureRunning).Return(err)
		}},
		{"append", func(err error) { a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 3}, err) }},
		{"enqueue", func(err error) { a.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(err) }},
		{"complete", func(err error) { a.keys.EXPECT().Complete(gomock.Any(), tenant, "k1", gomock.Any()).Return(err) }},
		{"reload", func(err error) { a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(resumed, err) }},
	}
	if client != nil {
		steps = append(steps, resumeStep{"client", func(err error) {
			a.store.EXPECT().Client(gomock.Any(), tenant, *client).Return(portlc.Client{ID: *client, Name: "Ministry of Works"}, err)
		}})
	}
	steps = append(steps, resumeStep{"pending", func(err error) { a.store.EXPECT().PendingEngineCalls(gomock.Any(), tenant, tid).Return(0, err) }})
	for _, s := range steps {
		var err error
		if s.name == failAt {
			err = fail
		}
		s.expect(err)
		if s.name == failAt && !through {
			break
		}
	}
	return tid
}

func TestResumeRoute_StoreFailure_Answers500(t *testing.T) {
	client := uuid.New()
	tests := []struct {
		name   string
		failAt string
		client *uuid.UUID
		fail   error
	}{
		{name: "the guarded update finds the Tender no longer held", failAt: "move", fail: lifecycle.ErrStateChanged},
		{name: "the stage posture update fails", failAt: "posture", fail: assert.AnError},
		{name: "the evidence append fails", failAt: "append", fail: assert.AnError},
		{name: "the event enqueue fails", failAt: "enqueue", fail: assert.AnError},
		{name: "the detail read after the commit fails", failAt: "reload", fail: assert.AnError},
		{name: "the client read after the commit fails", failAt: "client", client: &client, fail: assert.AnError},
		{name: "the pending call count after the commit fails", failAt: "pending", fail: assert.AnError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTenderAPI(t)
			tid := resumeRouteUntil(a, tt.failAt, tt.fail, false, tt.client)
			w := a.do(http.MethodPost, "/api/v1/tenders/"+tid.String()+"/resume", `{"reason":"client is back"}`, map[string]string{"Idempotency-Key": "k1"})
			assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
			assert.Equal(t, "INTERNAL_ERROR", errorCode(w))
		})
	}
}

func TestResumeRoute_ClientRecordMissing_AnswersANullClientName(t *testing.T) {
	client := uuid.New()
	a := newTenderAPI(t)
	tid := resumeRouteUntil(a, "client", lifecycle.ErrNotFound, true, &client)
	w := a.do(http.MethodPost, "/api/v1/tenders/"+tid.String()+"/resume", `{"reason":"client is back"}`, map[string]string{"Idempotency-Key": "k1"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Tender map[string]any `json:"tender"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Contains(t, body.Tender, "client_name")
	assert.Nil(t, body.Tender["client_name"])
	assert.Equal(t, client.String(), body.Tender["client_id"])
}

type lapseStep struct {
	name   string
	expect func(err error)
}

// lapseRouteUntil expects a lapse of an assessing Tender with one live Expression of Interest Stage up to the call named
// failAt, which answers fail. The dates are fixed in the past so the lapse is due at any time the test runs.
func lapseRouteUntil(a *tenderAPI, failAt string, fail error) uuid.UUID {
	tenant := uuid.MustParse(adminHeaders["x-tenant-id"])
	tid := uuid.New()
	changed := time.Date(2019, 11, 1, 0, 0, 0, 0, time.UTC)
	proposed := time.Date(2019, 12, 1, 0, 0, 0, 0, time.UTC)
	deadline := time.Date(2019, 12, 15, 0, 0, 0, 0, time.UTC)
	cur := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateAssessing, StateChangedAt: changed, LapseProposedAt: &proposed, SubmissionDeadline: &deadline}
	lapsed := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateLapsed}
	stage := lifecycle.LiveStage{ID: uuid.New(), TenderID: tid, Type: "expression_of_interest", State: "in_progress"}
	a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(cur, nil)
	a.keys.EXPECT().Claim(gomock.Any(), tenant, "k1", gomock.Any(), nil).Return(nil, nil)
	a.store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(cur, nil)
	steps := []lapseStep{
		{"move", func(err error) {
			a.store.EXPECT().Move(gomock.Any(), tenant, tid, lifecycle.StateAssessing, lifecycle.StateLapsed).Return(lapsed, err)
		}},
		{"lock", func(err error) {
			a.store.EXPECT().LockLiveStages(gomock.Any(), tenant, tid).Return([]lifecycle.LiveStage{stage}, err)
		}},
		{"stage move", func(err error) {
			a.store.EXPECT().MoveStage(gomock.Any(), tenant, stage.ID, stage.State, "lapsed").Return(err)
		}},
		{"stage entry", func(err error) { a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 3}, err) }},
		{"instances", func(err error) { a.store.EXPECT().CancelInstancesOfEndedStages(gomock.Any(), tenant, tid).Return(err) }},
		{"entry", func(err error) { a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 4}, err) }},
		{"enqueue", func(err error) { a.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(err) }},
	}
	for _, s := range steps {
		var err error
		if s.name == failAt {
			err = fail
		}
		s.expect(err)
		if s.name == failAt {
			break
		}
	}
	return tid
}

func TestLapseRoute_WriteFails_Returns500(t *testing.T) {
	tests := []struct {
		name, failAt string
	}{
		{name: "the live Stage lock fails", failAt: "lock"},
		{name: "the Stage move fails", failAt: "stage move"},
		{name: "the StageMoved entry fails", failAt: "stage entry"},
		{name: "the instance cancel fails", failAt: "instances"},
		{name: "the TenderMoved entry fails", failAt: "entry"},
		{name: "the event enqueue fails", failAt: "enqueue"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTenderAPI(t)
			tid := lapseRouteUntil(a, tt.failAt, assert.AnError)
			w := a.do(http.MethodPost, "/api/v1/tenders/"+tid.String()+"/lapse", `{}`, map[string]string{"Idempotency-Key": "k1"})
			assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
			assert.Equal(t, "INTERNAL_ERROR", errorCode(w))
		})
	}
}

func TestLapseRoute_Refusals_AnswerTheCatalogueCode(t *testing.T) {
	tenant := uuid.MustParse(adminHeaders["x-tenant-id"])
	tests := []struct {
		name   string
		body   string
		setup  func(a *tenderAPI, tid uuid.UUID)
		status int
		code   string
	}{
		{name: "no Tender has the id", body: `{}`, status: http.StatusNotFound, code: "TENDER_NOT_FOUND",
			setup: func(a *tenderAPI, tid uuid.UUID) {
				a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(lifecycle.Tender{}, lifecycle.ErrNotFound)
			}},
		{name: "the Tender is received", body: `{}`, status: http.StatusConflict, code: "TENDER_STATE_CONFLICT",
			setup: func(a *tenderAPI, tid uuid.UUID) {
				cur := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateReceived}
				a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(cur, nil)
				a.keys.EXPECT().Claim(gomock.Any(), tenant, "k1", gomock.Any(), nil).Return(nil, nil)
				a.store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(cur, nil)
			}},
		{name: "the Tender is closed", body: `{}`, status: http.StatusConflict, code: "TENDER_CLOSED",
			setup: func(a *tenderAPI, tid uuid.UUID) {
				cur := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateLapsed}
				a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(cur, nil)
				a.keys.EXPECT().Claim(gomock.Any(), tenant, "k1", gomock.Any(), nil).Return(nil, nil)
				a.store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(cur, nil)
			}},
		{name: "the reason category is 65 characters", body: `{"reason_category":"a` + strings.Repeat("b", 64) + `"}`,
			status: http.StatusUnprocessableEntity, code: "REASON_CATEGORY_INVALID"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTenderAPI(t)
			tid := uuid.New()
			if tt.setup != nil {
				tt.setup(a, tid)
			}
			w := a.do(http.MethodPost, "/api/v1/tenders/"+tid.String()+"/lapse", tt.body, map[string]string{"Idempotency-Key": "k1"})
			assert.Equal(t, tt.status, w.Code, w.Body.String())
			assert.Equal(t, tt.code, errorCode(w))
		})
	}
}

func TestMovePathAndBodyRefusals(t *testing.T) {
	var rows []refusal
	for _, move := range []string{"hold", "resume", "counterparty-withdrawal", "lapse", "contract-execution"} {
		rows = append(rows, pathRefusals("a "+move, http.MethodPost, "/api/v1/tenders/%s/"+move, true, `{}`)...)
		rows = append(rows, refusal{name: "a " + move + " without a key", method: http.MethodPost, path: "/api/v1/tenders/" + uuid.NewString() + "/" + move,
			body: `{}`, status: 400, code: "IDEMPOTENCY_KEY_REQUIRED"})
	}
	serveRefusals(t, rows)
}

func TestContractExecutionRoute_NoteAndDateChecks(t *testing.T) {
	tenant := uuid.MustParse(adminHeaders["x-tenant-id"])
	tests := []struct {
		name   string
		body   string
		status int
		fields []string
	}{
		{name: "a note of exactly 2000 characters", body: `{"executed_on":"2026-12-01","note":"` + strings.Repeat("a", 2000) + `"}`, status: http.StatusOK},
		{name: "a note of 2001 characters", body: `{"executed_on":"2026-12-01","note":"` + strings.Repeat("a", 2001) + `"}`,
			status: http.StatusBadRequest, fields: []string{"note"}},
		{name: "a bad date and a note over 2000", body: `{"executed_on":"1/12/2026","note":"` + strings.Repeat("a", 2001) + `"}`,
			status: http.StatusBadRequest, fields: []string{"executed_on", "note"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTenderAPI(t)
			tid := uuid.New()
			if tt.status == http.StatusOK {
				cur := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateWon}
				a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(cur, nil).Times(2)
				a.crypto.EXPECT().Encrypt(gomock.Any(), tenant, "evidence_entry_text", gomock.Any(), gomock.Any()).Return("vault:v1:x", nil)
				a.keys.EXPECT().Claim(gomock.Any(), tenant, "k1", gomock.Any(), nil).Return(nil, nil)
				a.store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(cur, nil)
				a.store.EXPECT().MoveToContracted(gomock.Any(), tenant, tid, lifecycle.StateWon, "2026-12-01").
					Return(lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateContracted}, nil)
				a.store.EXPECT().LockLiveStages(gomock.Any(), tenant, tid).Return(nil, nil)
				a.store.EXPECT().CancelInstancesOfEndedStages(gomock.Any(), tenant, tid).Return(nil)
				a.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 3}, nil)
				a.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
				a.keys.EXPECT().Complete(gomock.Any(), tenant, "k1", gomock.Any()).Return(nil)
				a.store.EXPECT().PendingEngineCalls(gomock.Any(), tenant, tid).Return(0, nil)
			}
			w := a.do(http.MethodPost, "/api/v1/tenders/"+tid.String()+"/contract-execution", tt.body, map[string]string{"Idempotency-Key": "k1"})
			require.Equal(t, tt.status, w.Code, w.Body.String())
			if tt.status == http.StatusOK {
				return
			}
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
			assert.ElementsMatch(t, tt.fields, got)
		})
	}
}

// holdRouteOnActive expects a whole hold of an active Tender, captures the Encrypt input, the TenderMoved entry and the
// event, and answers the Tender's id.
func holdRouteOnActive(a *tenderAPI, plain *[]byte, entry *evidence.Draft, event *port.Event) uuid.UUID {
	tenant := uuid.MustParse(adminHeaders["x-tenant-id"])
	tid := uuid.New()
	cur := lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateActive}
	a.store.EXPECT().Get(gomock.Any(), tenant, tid).Return(cur, nil).Times(2)
	a.crypto.EXPECT().Encrypt(gomock.Any(), tenant, "evidence_entry_text", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, _ uuid.UUID, p []byte) (string, error) {
			*plain = p
			return "vault:v1:x", nil
		})
	a.keys.EXPECT().Claim(gomock.Any(), tenant, "k1", gomock.Any(), nil).Return(nil, nil)
	a.store.EXPECT().GetForUpdate(gomock.Any(), tenant, tid).Return(cur, nil)
	a.store.EXPECT().Move(gomock.Any(), tenant, tid, lifecycle.StateActive, lifecycle.StateOnHold).Return(lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateOnHold}, nil)
	a.store.EXPECT().SetStagesWanted(gomock.Any(), tenant, tid, lifecycle.PosturePaused).Return(nil)
	a.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		*entry = d
		return evidence.Entry{Draft: d, Seq: 3}, nil
	})
	a.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
		*event = evs[0]
		return nil
	})
	a.keys.EXPECT().Complete(gomock.Any(), tenant, "k1", gomock.Any()).Return(nil)
	a.store.EXPECT().PendingEngineCalls(gomock.Any(), tenant, tid).Return(0, nil)
	return tid
}

func holdPost(a *tenderAPI, tid uuid.UUID, body string) *httptest.ResponseRecorder {
	return a.do(http.MethodPost, "/api/v1/tenders/"+tid.String()+"/hold", body, map[string]string{"Idempotency-Key": "k1"})
}

func TestHoldRoute_WithoutAtCounterpartyRequest_Returns200AndRecordsFalseInEntryAndEvent(t *testing.T) {
	a := newTenderAPI(t)
	var plain []byte
	var entry evidence.Draft
	var event port.Event
	tid := holdRouteOnActive(a, &plain, &entry, &event)

	w := holdPost(a, tid, `{"reason":"client asked"}`)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, entry.Payload, "at_counterparty_request", "the flag is recorded, not left out")
	assert.Equal(t, false, entry.Payload["at_counterparty_request"])
	payload := event.Payload.(map[string]any)
	assert.Contains(t, payload, "at_counterparty_request")
	assert.Equal(t, false, payload["at_counterparty_request"])
	assert.Equal(t, "active", payload["held_from_state"])
}

func TestHoldRoute_InvalidReason_Returns400WithTheField(t *testing.T) {
	cases := []struct {
		name, body, field, message string
	}{
		{name: "reason empty", body: `{"reason":""}`, field: "reason", message: "is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := holdPost(newTenderAPI(t), uuid.New(), tc.body)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var problem struct {
				ErrorCode        string `json:"errorCode"`
				ValidationErrors []struct {
					Field   string `json:"field"`
					Message string `json:"message"`
				} `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &problem))
			assert.Equal(t, "VALIDATION_FAILED", problem.ErrorCode)
			require.NotEmpty(t, problem.ValidationErrors, w.Body.String())
			assert.Equal(t, tc.field, problem.ValidationErrors[0].Field)
			assert.Equal(t, tc.message, problem.ValidationErrors[0].Message)
		})
	}
}
