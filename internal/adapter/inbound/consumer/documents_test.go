package consumer

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	domdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
)

func TestIngestHandlersRefuseWhatTheyCannotRead(t *testing.T) {
	// The service is nil: every case below is refused before the service is called.
	handlers := IngestHandlers(nil)
	tenant := uuid.New()
	ctx := context.Background()
	for _, eventType := range []string{"DocumentReceived", "DocumentClassificationProposed", "DocumentIndexed", "DocumentQuarantined", "DocumentPurged"} {
		h := handlers[eventType][0]
		_, err := h.Apply(ctx, testEvent(eventType, tenant, `{`), nil)
		assert.ErrorIs(t, err, ErrPoison, "%s with an undecodable payload", eventType)
		_, err = h.Apply(ctx, testEvent(eventType, tenant, `{"document_role":"boq"}`), nil)
		assert.ErrorIs(t, err, ErrPoison, "%s naming no document version", eventType)
	}
	version := `{"document_version_id":"` + uuid.NewString() + `"`

	keys, err := handlers["DocumentReceived"][0].Apply(ctx, testEvent("DocumentReceived", tenant, version+`}`), nil)
	require.NoError(t, err, "a document received into no collection changes nothing")
	assert.Empty(t, keys)

	_, err = handlers["DocumentClassificationProposed"][0].Apply(ctx, testEvent("DocumentClassificationProposed", tenant, version+`}`), nil)
	assert.ErrorIs(t, err, ErrPoison, "a proposal that names no role")

	keys, err = handlers["DocumentSuperseded"][0].Apply(ctx, testEvent("DocumentSuperseded", tenant, `{`), nil)
	require.NoError(t, err, "a superseded version is recorded and not read")
	assert.Empty(t, keys)
}

func completionsOver(ctrl *gomock.Controller) (*svcdoc.Completions, *documentsmocks.MockExtractionReader, *mocks.MockProfileSource) {
	reader, profiles := documentsmocks.NewMockExtractionReader(ctrl), mocks.NewMockProfileSource(ctrl)
	return svcdoc.NewCompletions(svcdoc.CompletionDeps{Reader: reader, Profiles: profiles}), reader, profiles
}

func TestCompletionHandlerRefusesWhatItCannotRead(t *testing.T) {
	ctrl := gomock.NewController(t)
	s, _, _ := completionsOver(ctrl)
	h := CompletionHandlers(s)["ExtractionCompleted"][0]
	tenant := uuid.New()
	ctx := context.Background()

	_, err := h.Prepare(ctx, testEvent("ExtractionCompleted", tenant, `{`))
	assert.ErrorIs(t, err, ErrPoison)
	for name, data := range map[string]string{
		"no artefact":         `{"artefact_version_id":"v","schema_version":"1"}`,
		"no artefact version": `{"artefact_id":"a","schema_version":"1"}`,
		"no schema version":   `{"artefact_id":"a","artefact_version_id":"v"}`,
	} {
		_, err = h.Prepare(ctx, testEvent("ExtractionCompleted", tenant, data))
		assert.ErrorIs(t, err, ErrPoison, name)
	}
}

func TestCompletionOfAnUnreadableProfileIsDeadLettered(t *testing.T) {
	ctrl := gomock.NewController(t)
	s, reader, profiles := completionsOver(ctrl)
	h := CompletionHandlers(s)["ExtractionCompleted"][0]
	tenant, tender := uuid.New(), uuid.New()
	data := `{"tender_id":"` + tender.String() + `","artefact_id":"a","artefact_version_id":"v","schema_version":"7"}`
	reader.EXPECT().ReadExtraction(gomock.Any(), tenant, "a", "v").Return(domdoc.KeyInformation{}, nil).Times(2)

	profiles.EXPECT().Pinned(gomock.Any(), tenant, "7").Return(profile.Profile{}, errcode.New(errcode.ProfileVersionNotFound, ""))
	_, err := h.Prepare(context.Background(), testEvent("ExtractionCompleted", tenant, data))
	assert.ErrorIs(t, err, ErrPoison, "a pinned profile version that no longer exists cannot be read by any redelivery")
	assert.ErrorIs(t, err, svcdoc.ErrUnreadableResult)

	down := errors.New("profile service down")
	profiles.EXPECT().Pinned(gomock.Any(), tenant, "7").Return(profile.Profile{}, down)
	_, err = h.Prepare(context.Background(), testEvent("ExtractionCompleted", tenant, data))
	assert.ErrorIs(t, err, down)
	assert.NotErrorIs(t, err, ErrPoison, "an unreachable peer is retried, not dead-lettered")
}
