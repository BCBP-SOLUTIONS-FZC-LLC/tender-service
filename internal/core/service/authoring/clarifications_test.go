package authoring

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func TestClarificationReplayReadsTheItemAsTheCallerStandsNow(t *testing.T) {
	ctx := context.Background()
	tenant, tender, earlier, stored := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	id := identity.Identity{TenantID: tenant, UserID: uuid.New()}
	key := &write.Key{Value: "k", Fingerprint: "f"}
	routes := map[string]func(a *Authoring) error{
		"create": func(a *Authoring) error {
			_, err := a.CreateClarification(ctx, id, key, tender, NewClarification{})
			return err
		},
		"follow up": func(a *Authoring) error {
			_, _, err := a.FollowUpClarification(ctx, id, key, tender, earlier, FollowUp{})
			return err
		},
	}
	items := map[string]struct {
		item authoring.Clarification
		err  error
	}{
		"a confidential item and a caller who is no insider now": {item: authoring.Clarification{ID: stored, Confidential: true}},
		"a discarded item": {err: authoring.ErrNotFound},
	}
	for route, call := range routes {
		for name, c := range items {
			t.Run(route+", "+name, func(t *testing.T) {
				a, tenders, store := completedKeyService(t, tenant, stored)
				tenders.EXPECT().Load(gomock.Any(), id, tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender}, nil)
				tenders.EXPECT().WorkingDepartments(gomock.Any(), tenant, tender).Return([]uuid.UUID{uuid.New()}, nil).AnyTimes()
				// The follow-up reads the item it followed first.
				store.EXPECT().Clarification(gomock.Any(), tenant, tender, earlier).Return(authoring.Clarification{ID: earlier}, nil).AnyTimes()
				store.EXPECT().Clarification(gomock.Any(), tenant, tender, stored).Return(c.item, c.err)

				err := call(a)

				got, ok := errcode.As(err)
				require.True(t, ok, "%v", err)
				require.Equal(t, errcode.ClarificationNotFound, got.Code)
			})
		}
	}
}
