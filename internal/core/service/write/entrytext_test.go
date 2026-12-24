package write

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func TestEntryTextSealsTheFieldsAndRecordsTheHashOfThePlainText(t *testing.T) {
	ctx, entry := context.Background(), uuid.New()
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	crypto := mocks.NewMockEncrypter(gomock.NewController(t))
	plain := []byte(`{"note":"why","reason":"late"}`)
	crypto.EXPECT().Encrypt(gomock.Any(), id.TenantID, "evidence_entry_text", entry, plain).Return("vault:v1:x", nil)

	got, err := EntryText(ctx, crypto, id, entry, map[string]string{"reason": "late", "note": "why"})
	require.NoError(t, err)
	assert.Equal(t, &evidence.Text{AuthorSubjectID: id.UserID, SHA256: evidence.HashText(string(plain)), Protected: "vault:v1:x"}, got)

	none, err := EntryText(ctx, crypto, id, entry, nil)
	require.NoError(t, err)
	assert.Nil(t, none, "no fields means no text")

	down := errors.New("key service down")
	crypto.EXPECT().Encrypt(gomock.Any(), id.TenantID, gomock.Any(), entry, gomock.Any()).Return("", down)
	_, err = EntryText(ctx, crypto, id, entry, map[string]string{"note": "why"})
	require.ErrorIs(t, err, down)
}
