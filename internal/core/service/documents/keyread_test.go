package documents

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
)

func TestKeysLatestKeyVersion_ReadsTheRowWithoutOpeningIt(t *testing.T) {
	ctrl := gomock.NewController(t)
	tx, store := mocks.NewMockTransactor(ctrl), documentsmocks.NewMockKeyStore(ctrl)
	tx.EXPECT().RunInTenantTx(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, _ uuid.UUID, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	tenant, tender := uuid.New(), uuid.New()
	want := documents.KeyVersion{ID: uuid.New(), TenderID: tender, Protected: "ciphertext"}
	k := &Keys{tx: tx, store: store}

	store.EXPECT().LatestKey(gomock.Any(), tenant, tender).Return(want, nil)
	got, err := k.LatestKeyVersion(context.Background(), tenant, tender)
	require.NoError(t, err)
	assert.Equal(t, want, got)

	store.EXPECT().LatestKey(gomock.Any(), tenant, tender).Return(documents.KeyVersion{}, documents.ErrNotFound)
	_, err = k.LatestKeyVersion(context.Background(), tenant, tender)
	assert.ErrorIs(t, err, documents.ErrNotFound, "a Tender with no version answers not found")
}

func TestKeysPostAwardRequirements_NoFieldNamesThem_AnswersNoRequirement(t *testing.T) {
	got, err := (&Keys{}).PostAwardRequirements(context.Background(), uuid.New(), uuid.New())

	require.NoError(t, err)
	assert.Empty(t, got, "no Key Tender Information field is named for the post-award securities (LLD §7.6.6 step 1)")
}
