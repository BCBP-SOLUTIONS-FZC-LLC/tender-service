package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeRisk struct {
	tenants, tenders []uuid.UUID
	err              error
}

func (f *fakeRisk) RiskRecompute(_ context.Context, tenantID, tenderID uuid.UUID) (bool, error) {
	f.tenants, f.tenders = append(f.tenants, tenantID), append(f.tenders, tenderID)
	return true, f.err
}

func TestRiskCompletionHandlers(t *testing.T) {
	r := &fakeRisk{}
	handlers := RiskCompletionHandlers(r)["ExtractionCompleted"]
	require.Len(t, handlers, 1)
	after := handlers[0].After
	assert.Nil(t, handlers[0].Apply, "the computation runs after the extraction's own commit (§7.4.20 step 12)")
	tenant, tender := uuid.New(), uuid.New()
	event := func(data string, tenant uuid.UUID) Event {
		return Event{Type: "ExtractionCompleted", TenantID: tenant, Data: json.RawMessage(data)}
	}

	require.NoError(t, after(context.Background(), event(`{"tender_id":"`+tender.String()+`"}`, tenant), nil))
	assert.Equal(t, []uuid.UUID{tender}, r.tenders)
	assert.Equal(t, []uuid.UUID{tenant}, r.tenants)

	require.NoError(t, after(context.Background(), event(`{}`, tenant), nil), "an extraction that names no Tender computes nothing")
	require.NoError(t, after(context.Background(), event(`{"tender_id":"`+tender.String()+`"}`, uuid.Nil), nil), "nor one for every tenant")
	assert.Len(t, r.tenders, 1)

	assert.ErrorIs(t, after(context.Background(), event(`{`, tenant), nil), ErrPoison)
	r.err = errors.New("key service down")
	assert.Error(t, after(context.Background(), event(`{"tender_id":"`+tender.String()+`"}`, tenant), nil), "the dispatcher logs it")
}
