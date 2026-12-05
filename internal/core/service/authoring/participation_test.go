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
)

func TestAddendumQueueKeepsEveryGrantedRestrictedItemOfAFullPage(t *testing.T) {
	const limit = 100
	tenders := ids(limit + 1)
	rows := make([]authoring.AddendumItem, len(tenders))
	for i, tender := range tenders {
		rows[i] = authoring.AddendumItem{VersionID: uuid.New(), TenderID: tender, Restricted: true}
	}
	store := authoringmocks.NewMockStore(gomock.NewController(t))
	store.EXPECT().AddendumQueue(gomock.Any(), gomock.Any(), nil, gomock.Any(), gomock.Any(), limit+1).Return(rows, nil)
	g := newPeerGrants(tenders)
	a := New(Deps{Store: store, Grants: g})
	admin := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}

	items, next, err := a.AddendumQueue(context.Background(), admin, nil, AddendumCursor{}, limit)
	require.NoError(t, err)
	assert.Len(t, items, limit, "every restricted item the caller holds a grant on is listed")
	assert.NotNil(t, next)
	assert.Equal(t, []int{50, 50}, g.sizes)
}
