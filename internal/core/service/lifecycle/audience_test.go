package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestHolders(t *testing.T) {
	ctx := context.Background()
	tender := lifecycle.Tender{ID: uuid.New(), TenantID: uuid.New(), Restricted: true}
	actor, a, b, c := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	fixed := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	past, future := fixed.Add(-time.Hour), fixed.Add(time.Hour)

	rig := func(t *testing.T) (*Tenders, *lifecyclemocks.MockSystemGrantList) {
		list := lifecyclemocks.NewMockSystemGrantList(gomock.NewController(t))
		s := &Tenders{now: func() time.Time { return fixed }}
		return s.WithGrantList(list), list
	}

	t.Run("a restricted Tender names every page of grant holders but the actor", func(t *testing.T) {
		s, list := rig(t)
		list.EXPECT().SystemGrants(gomock.Any(), tender.TenantID, tender.ID, holderPage, 0).Return(
			[]lifecycle.AccessGrant{{UserID: a, Level: access.LevelView}, {UserID: actor, Level: access.LevelEdit}}, true, nil)
		list.EXPECT().SystemGrants(gomock.Any(), tender.TenantID, tender.ID, holderPage, holderPage).Return(
			[]lifecycle.AccessGrant{{UserID: b, Level: access.LevelEdit, ExpiresAt: &future}}, false, nil)
		assert.Equal(t, []uuid.UUID{a, b}, s.Holders(ctx, tender, actor))
	})
	t.Run("an expired grant names no one", func(t *testing.T) {
		s, list := rig(t)
		list.EXPECT().SystemGrants(gomock.Any(), tender.TenantID, tender.ID, holderPage, 0).Return(
			[]lifecycle.AccessGrant{{UserID: a, Level: access.LevelView, ExpiresAt: &past}, {UserID: c, Level: access.LevelNone}}, false, nil)
		assert.Empty(t, s.Holders(ctx, tender, actor))
	})
	t.Run("a failed read leaves no unconfirmed user, whatever an earlier page named", func(t *testing.T) {
		s, list := rig(t)
		list.EXPECT().SystemGrants(gomock.Any(), tender.TenantID, tender.ID, holderPage, 0).Return(
			[]lifecycle.AccessGrant{{UserID: a, Level: access.LevelView}}, true, nil)
		list.EXPECT().SystemGrants(gomock.Any(), tender.TenantID, tender.ID, holderPage, holderPage).Return(nil, false, errors.New("acl down"))
		assert.Nil(t, s.Holders(ctx, tender, actor))
	})
	t.Run("an ordinary Tender reads no list", func(t *testing.T) {
		s, _ := rig(t)
		assert.Nil(t, s.Holders(ctx, lifecycle.Tender{ID: tender.ID, TenantID: tender.TenantID}, actor))
	})
	t.Run("a service with no grant list names no one", func(t *testing.T) {
		assert.Nil(t, (&Tenders{}).Holders(ctx, tender, actor))
	})
}
