package lifecycle

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestRecorderWritesTheRowThenTheEntryOnTheTenderChain(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, log := lifecyclemocks.NewMockEngineStore(ctrl), mocks.NewMockEvidenceLog(ctrl)
	tenant, tender := uuid.New(), uuid.New()
	f := portlc.TerminalFailure{TenantID: tenant, TenderID: &tender, Operation: "decision_step", ErrorCode: "STEP_FAILED", Attempts: 3}
	var stored uuid.UUID
	store.EXPECT().InsertTerminalFailure(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, got portlc.TerminalFailure) error {
		assert.NotEqual(t, uuid.Nil, got.ID, "a record without an id is given one")
		stored = got.ID
		return nil
	})
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		assert.Equal(t, tender, d.ChainKey, "the entry joins the Tender's chain")
		assert.Equal(t, lifecycle.EntryFailureRecord, d.EntryType)
		assert.Equal(t, stored, d.Payload["failure_id"])
		return evidence.Entry{Draft: d}, nil
	})
	require.NoError(t, NewRecorder(store, log, "sealing").Record(context.Background(), f))

	store.EXPECT().InsertTerminalFailure(gomock.Any(), gomock.Any()).Return(nil)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		assert.Equal(t, tenant, d.ChainKey, "with no Tender named, the tenant chain")
		return evidence.Entry{Draft: d}, nil
	})
	require.NoError(t, NewRecorder(store, log, "sealing").Record(context.Background(), portlc.TerminalFailure{TenantID: tenant, Operation: "x"}))
}

func TestRecorderWritesNoEntryForARowItCouldNotStore(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, log := lifecyclemocks.NewMockEngineStore(ctrl), mocks.NewMockEvidenceLog(ctrl)
	down := errors.New("database down")
	store.EXPECT().InsertTerminalFailure(gomock.Any(), gomock.Any()).Return(down)
	err := NewRecorder(store, log, "sealing").Record(context.Background(), portlc.TerminalFailure{TenantID: uuid.New(), Operation: "x"})
	assert.ErrorIs(t, err, down)
}
