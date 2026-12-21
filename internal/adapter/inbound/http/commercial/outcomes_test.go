package commercial

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	web "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

func TestOutcomeGetOfAMalformedTenderAnswers404(t *testing.T) {
	serveRefusals(t, []refusal{{name: "a malformed Tender", method: http.MethodGet, path: "/api/v1/tenders/x/outcome", status: 404, code: "TENDER_NOT_FOUND"}})
}

func TestOutcomeGetAnswersTheRecordOrTheRefusal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stored error
		status int
		code   string
	}{
		{name: "a Tender with a record", status: http.StatusOK},
		{name: "a Tender with no record", stored: commercial.ErrNotFound, status: http.StatusNotFound, code: "OUTCOME_NOT_FOUND"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			tender, tenant := uuid.New(), uuid.New()
			rec := commercial.Outcome{ID: uuid.New(), TenderID: tender, FinalState: "lost", ClosedOn: "2026-12-01", Competitors: json.RawMessage(`[]`), RecordVersion: 3}
			store := commercialmocks.NewMockOutcomeStore(ctrl)
			store.EXPECT().Outcome(gomock.Any(), tenant, tender).Return(rec, tc.stored)
			tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
			tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, gomock.Any(), gomock.Any()).Return(lifecycle.Tender{ID: tender, State: lifecycle.StateLost}, nil)
			router, err := web.NewRouter(web.Config{
				Gin:    gincommon.Config{ServiceName: "tender-service", Domain: "tender_management", Environment: "dev"},
				AppEnv: "test", DeployedPhase: builtPhase, DB: web.PingFunc(func(context.Context) error { return nil }),
				Routes: Routes(Services{Outcomes: svccomm.NewOutcomes(svccomm.OutcomeDeps{Store: store, Tenders: tenders})}),
			})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/tenders/"+tender.String()+"/outcome", nil)
			req.Header.Set("x-tenant-id", tenant.String())
			req.Header.Set("x-user-id", uuid.NewString())
			req.Header.Set("x-tenant-roles", "tender_admin")
			w := httptest.NewRecorder()

			router.ServeHTTP(w, req)

			require.Equal(t, tc.status, w.Code, w.Body.String())
			got := decodeBody(t, w)
			if tc.code != "" {
				assert.Equal(t, tc.code, got["errorCode"])
				return
			}
			assert.Equal(t, rec.ID.String(), got["id"])
			assert.Equal(t, "lost", got["final_state"])
			assert.EqualValues(t, 3, got["record_version"])
		})
	}
}

func TestOutcomeJSON(t *testing.T) {
	base := commercial.Outcome{ID: uuid.New(), TenderID: uuid.New(), FinalState: "lost", ClosedOn: "2026-12-01", Competitors: json.RawMessage(`[]`), RecordVersion: 2}
	client, sent := uuid.New(), time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	full := base
	full.ClientID, full.SubmittedAt = &client, &sent
	full.Sector, full.Region, full.ReasonCategory = new("infrastructure"), new("gcc"), new("price")
	full.EstimatedValue, full.AwardedValue, full.Currency = new("1.00"), new("2.00"), new("AED")
	full.BidCostHours, full.BidCostAmount, full.BidCostCurrency = new("40.50"), new("5000.25"), new("USD")
	full.BidCostByCategory, full.WithdrawnBy = json.RawMessage(`{"travel":"5000.25"}`), new("counterparty")
	base.BidCostByCategory = json.RawMessage(`{}`)

	tests := []struct {
		name    string
		in      commercial.Outcome
		present []string
		absent  []string
	}{
		{name: "unset optional fields are omitted", in: base,
			present: []string{"id", "tender_id", "final_state", "closed_on", "competitors", "record_version"},
			absent: []string{"client_id", "sector", "region", "reason_category", "estimated_value", "awarded_value", "currency", "bid_cost_hours",
				"bid_cost_amount", "bid_cost_currency", "bid_cost_by_category", "withdrawn_by", "submitted_at", "restricted", "chain_seq"}},
		{name: "set optional fields are sent", in: full,
			present: []string{"client_id", "sector", "region", "reason_category", "estimated_value", "awarded_value", "currency", "bid_cost_hours",
				"bid_cost_amount", "bid_cost_currency", "submitted_at"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(outcomeJSON(tc.in))
			require.NoError(t, err)
			var got map[string]any
			require.NoError(t, json.Unmarshal(raw, &got))
			for _, k := range tc.present {
				assert.Contains(t, got, k)
			}
			for _, k := range tc.absent {
				assert.NotContains(t, got, k)
			}
		})
	}
	raw, err := json.Marshal(outcomeJSON(full))
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	assert.EqualValues(t, 40.5, got["bid_cost_hours"], "hours are a JSON number, as the schema says")
	assert.Equal(t, "5000.25", got["bid_cost_amount"], "money stays a string")
	assert.Equal(t, "USD", got["bid_cost_currency"])
	assert.Equal(t, map[string]any{"travel": "5000.25"}, got["bid_cost_by_category"])
	assert.Equal(t, "counterparty", got["withdrawn_by"])
}
