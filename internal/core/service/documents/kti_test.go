package documents

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	documentsmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/documents"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestKeyInformationThatCannotBeDecryptedAnswersEncryptionUnavailable(t *testing.T) {
	ctx := context.Background()
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	tender := uuid.New()
	cases := map[string]func(k *Keys) error{
		"read": func(k *Keys) error {
			_, err := k.Get(ctx, id, tender, KeyQuery{})
			return err
		},
		"returnables": func(k *Keys) error {
			_, _, err := k.Returnables(ctx, id, tender)
			return err
		},
		"change of a field": func(k *Keys) error {
			_, err := k.Change(ctx, id, tender, "insurance", KeyChange{VersionNo: 1, Change: documents.FieldChange{Kind: documents.ChangeConfirm}})
			return err
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			tenders, store := lifecyclemocks.NewMockTenderAccess(ctrl), documentsmocks.NewMockKeyStore(ctrl)
			crypto := mocks.NewMockEncrypter(ctrl)
			tenders.EXPECT().Load(gomock.Any(), id, tender, gomock.Any(), gomock.Any()).Return(lifecycle.Tender{ID: tender}, nil)
			store.EXPECT().LatestKey(gomock.Any(), id.TenantID, tender).
				Return(documents.KeyVersion{ID: uuid.New(), TenantID: id.TenantID, VersionNo: 1, Protected: "vault:v1:x"}, nil)
			crypto.EXPECT().Decrypt(gomock.Any(), id.TenantID, gomock.Any()).Return(nil, errcode.New(errcode.EncryptionUnavailable, ""))
			// The service has no transactor and no evidence log, so nothing can be written.
			k := NewKeys(nil, tenders, nil, store, nil, crypto, nil)

			err := call(k)

			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, errcode.EncryptionUnavailable, got.Code)
		})
	}
}
