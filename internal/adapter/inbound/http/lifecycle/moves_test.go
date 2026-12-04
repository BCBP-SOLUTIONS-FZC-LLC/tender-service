package lifecycle

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newTenderAPI(t).do(http.MethodPost, "/api/v1/tenders/"+tid+"/"+tt.path, tt.body, tt.extra)
			assert.Equal(t, tt.code, errorCode(w), w.Body.String())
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
