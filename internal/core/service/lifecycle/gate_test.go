package lifecycle

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestGateWithGrantList(t *testing.T) {
	tender := lifecycle.Tender{ID: uuid.New(), TenantID: uuid.New(), Restricted: true}
	holder := uuid.New()

	t.Run("a job's gate names the grant holders of a restricted Tender", func(t *testing.T) {
		list := lifecyclemocks.NewMockSystemGrantList(gomock.NewController(t))
		list.EXPECT().SystemGrants(gomock.Any(), tender.TenantID, tender.ID, holderPage, 0).Return(
			[]lifecycle.AccessGrant{{UserID: holder, Level: access.LevelView}}, false, nil)
		assert.Equal(t, []uuid.UUID{holder}, NewLockGate(nil).WithGrantList(list).Holders(context.Background(), tender, uuid.Nil))
	})
	t.Run("a job's gate with no grant list names no one", func(t *testing.T) {
		assert.Nil(t, NewLockGate(nil).Holders(context.Background(), tender, uuid.Nil))
	})
}
