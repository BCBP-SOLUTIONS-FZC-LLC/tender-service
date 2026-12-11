package consumer

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
)

type appliedEvent struct {
	tenant    uuid.UUID
	eventType string
	data      string
}

type fakeApplier struct {
	got []appliedEvent
	err error
}

func (f *fakeApplier) ApplyEvent(_ context.Context, tenantID uuid.UUID, eventType string, data []byte) error {
	f.got = append(f.got, appliedEvent{tenantID, eventType, string(data)})
	return f.err
}

const (
	vendorChanged = "CompanyVendorChanged"
	vendorPayload = `{"vendor_id":"0197a3c2-0000-7000-8000-000000000002","restore_epoch":3}`
)

func TestCompanyRecordsHandlersApplyEachType(t *testing.T) {
	f := &fakeApplier{}
	handlers := CompanyRecordsHandlers(f)
	tenant := uuid.New()
	types := []string{"CompanyClientChanged", vendorChanged, "CompanyLibraryItemVersioned"}
	require.Len(t, handlers, len(types), "one handler per consumed type (§6.3.1)")

	for _, eventType := range types {
		require.Len(t, handlers[eventType], 1, eventType)
		keys, err := applyOf(t, handlers[eventType][0], testEvent(eventType, tenant, vendorPayload))
		require.NoError(t, err, eventType)
		assert.Empty(t, keys, "no cache entry reads the copy tables")
	}

	require.Len(t, f.got, len(types))
	for i, a := range f.got {
		assert.Equal(t, appliedEvent{tenant, types[i], vendorPayload}, a, "the event reaches the service unchanged")
	}
}

func TestCompanyRecordsHandlersMakeAnUnreadableEventPoison(t *testing.T) {
	h := CompanyRecordsHandlers(&fakeApplier{err: fmt.Errorf("%w: no tenant", svccomm.ErrInvalidCopy)})[vendorChanged][0]

	_, err := applyOf(t, h, testEvent(vendorChanged, uuid.Nil, vendorPayload))

	assert.ErrorIs(t, err, ErrPoison, "no redelivery can apply it")
}

func TestCompanyRecordsHandlersReturnTheApplyError(t *testing.T) {
	boom := errors.New("lock timeout")
	h := CompanyRecordsHandlers(&fakeApplier{err: boom})[vendorChanged][0]

	_, err := applyOf(t, h, testEvent(vendorChanged, uuid.New(), vendorPayload))

	assert.ErrorIs(t, err, boom, "the message stays on the queue for redelivery")
	assert.NotErrorIs(t, err, ErrPoison)
}
