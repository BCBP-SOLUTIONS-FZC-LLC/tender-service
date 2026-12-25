package consumer

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	docmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

// §6.2.2.16.
func TestScanCompletedHandler(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, tx, log := docmocks.NewMockScanStore(ctrl), mocks.NewMockTransactor(ctrl), mocks.NewMockLogger(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	log.EXPECT().Warn(gomock.Any(), gomock.Any()).AnyTimes()
	h := ScanHandlers(svcdoc.NewScanVerdicts(tx, store, nil, nil, nil, port.NopMetrics{}, log, 3))["DocumentScanCompleted"][0]
	tenant, ctx := uuid.New(), context.Background()
	event := func(tenantID uuid.UUID, payload map[string]any) Event {
		data, err := json.Marshal(payload)
		require.NoError(t, err)
		return Event{ID: uuid.NewString(), Type: "DocumentScanCompleted", TenantID: tenantID, Data: data}
	}

	t.Run("an answer is applied", func(t *testing.T) {
		request := uuid.New()
		store.EXPECT().ScanRequest(gomock.Any(), tenant, request).Return(documents.ScanRequestRecord{}, documents.ErrNotFound)
		ev := event(tenant, map[string]any{"request_id": request, "verdict": "clean"})

		prepared, err := h.Prepare(ctx, ev)
		require.NoError(t, err)
		_, err = h.Apply(ctx, ev, prepared)

		assert.NoError(t, err)
	})
	for name, ev := range map[string]Event{
		"an unknown verdict": event(tenant, map[string]any{"request_id": uuid.New(), "verdict": "maybe"}),
		"no request id":      event(tenant, map[string]any{"verdict": "clean"}),
		"no tenant":          event(uuid.Nil, map[string]any{"request_id": uuid.New(), "verdict": "clean"}),
		"unreadable data":    {Type: "DocumentScanCompleted", TenantID: tenant, Data: []byte("{")},
	} {
		t.Run(name+" is poison", func(t *testing.T) {
			_, err := h.Prepare(ctx, ev)
			assert.ErrorIs(t, err, ErrPoison)
		})
	}
	t.Run("an Apply without its prepared answer is poison", func(t *testing.T) {
		_, err := h.Apply(ctx, event(tenant, nil), nil)
		assert.ErrorIs(t, err, ErrPoison)
	})
}
