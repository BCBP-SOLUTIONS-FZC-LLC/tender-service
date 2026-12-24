package authoring

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestRegisterItemsLeavesOutAConfidentialItemTheCallerMayNotRead(t *testing.T) {
	tenant, tender, dept := uuid.New(), uuid.New(), uuid.New()
	open, hidden, second := uuid.New(), uuid.New(), uuid.New()
	items := []uuid.UUID{open, hidden, second}
	cases := map[string]struct {
		id   identity.Identity
		want []uuid.UUID
	}{
		"no working department and no Tender Admin": {identity.Identity{TenantID: tenant, UserID: uuid.New()}, []uuid.UUID{open}},
		"a member of a working department": {identity.Identity{TenantID: tenant, UserID: uuid.New(),
			Departments: map[uuid.UUID]identity.Level{dept: identity.LevelPreparator}}, items},
		"a Tender Admin": {identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}, items},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			store := authoringmocks.NewMockStore(ctrl)
			for _, itemID := range items {
				store.EXPECT().Clarification(gomock.Any(), tenant, tender, itemID).
					Return(authoring.Clarification{ID: itemID, Confidential: itemID != open}, nil)
			}
			tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
			// Membership is read once for the whole list.
			tenders.EXPECT().WorkingDepartments(gomock.Any(), tenant, tender).Return([]uuid.UUID{dept}, nil).MaxTimes(1)

			got, err := New(Deps{Store: store, Tenders: tenders}).RegisterItems(context.Background(), c.id, tender, items)

			require.NoError(t, err)
			ids := make([]uuid.UUID, 0, len(got))
			for _, it := range got {
				ids = append(ids, it.ID)
			}
			assert.Equal(t, c.want, ids)
		})
	}
}
