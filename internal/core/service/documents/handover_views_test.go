package documents

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
)

func (f *handoverFixture) person() identity.Identity {
	return identity.Identity{TenantID: f.tenant, UserID: uuid.New(), RequestID: "req"}
}

func (f *handoverFixture) admits() {
	f.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
}

// heldHandover is a held handover whose content the fixture's key service opens.
func (f *handoverFixture) heldHandover(t *testing.T, content lifecycle.HandoverContent) lifecycle.Handover {
	t.Helper()
	plain, err := content.Encode()
	require.NoError(t, err)
	sealed := "sealed:" + string(plain)
	return lifecycle.Handover{
		ID: uuid.New(), TenantID: f.tenant, State: lifecycle.HandoverHeld, Protected: &sealed,
		ReceivedAt: time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC),
	}
}

func codeFrom(t *testing.T, err error) errcode.Code {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	return e.Code
}

func TestHandoverList(t *testing.T) {
	ctx := context.Background()

	t.Run("the held page carries the content, links, file count and the matched Tender", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.admits()
		first := f.heldHandover(t, lifecycle.HandoverContent{Subject: "one"})
		matched := uuid.New()
		first.MatchedTenderID = &matched
		second := f.heldHandover(t, lifecycle.HandoverContent{Subject: "two"})
		second.Protected = nil
		f.store.EXPECT().Held(gomock.Any(), f.tenant, nil, 2).Return([]lifecycle.Handover{first, second}, nil)
		links := []lifecycle.FileLink{{HandoverID: first.ID, LinkNo: 1, State: lifecycle.LinkNeedsDownload}}
		f.store.EXPECT().Links(gomock.Any(), f.tenant, []uuid.UUID{first.ID}).Return(map[uuid.UUID][]lifecycle.FileLink{first.ID: links}, nil)
		f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, first.ID).Return([]documents.Version{{}, {}}, nil)
		f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), matched, access.LevelView, false).Return(lifecycle.Tender{ID: matched, Title: "Bridge"}, nil)

		page, err := f.svc.List(ctx, f.person(), HandoverListHeld, nil, 1)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		assert.Equal(t, "one", page.Items[0].Content.Subject)
		assert.Equal(t, 2, page.Items[0].AttachmentCount)
		assert.Equal(t, links, page.Items[0].Links)
		assert.Equal(t, "Bridge", page.Items[0].Matched.Title)
		assert.Equal(t, &HandoverCursor{At: first.ReceivedAt, ID: first.ID}, page.Next)
	})

	t.Run("the expired page runs by decision time and hides a matched Tender without standing", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.admits()
		h := f.heldHandover(t, lifecycle.HandoverContent{})
		matched, at := uuid.New(), time.Date(2027, 4, 1, 0, 0, 0, 0, time.UTC)
		h.MatchedTenderID, h.DecidedAt, h.State, h.Protected = &matched, &at, lifecycle.HandoverRejected, nil
		f.store.EXPECT().Reopenable(gomock.Any(), f.tenant, nil, 2).Return([]lifecycle.Handover{h, h}, nil)
		f.store.EXPECT().Links(gomock.Any(), f.tenant, []uuid.UUID{h.ID}).Return(nil, nil)
		f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return(nil, nil)
		f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), matched, access.LevelView, false).
			Return(lifecycle.Tender{}, errcode.New(errcode.TenderNotFound, ""))

		page, err := f.svc.List(ctx, f.person(), HandoverListExpired, nil, 1)
		require.NoError(t, err)
		assert.Nil(t, page.Items[0].Matched)
		assert.Nil(t, page.Items[0].Content)
		assert.Equal(t, at, page.Next.At)
	})

	t.Run("a caller who is neither Tender/BD nor Tender Admin reads nothing", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).Return(errcode.New(errcode.RoleInsufficient, ""))
		_, err := f.svc.List(ctx, f.person(), HandoverListHeld, nil, 1)
		assert.Equal(t, errcode.RoleInsufficient, codeFrom(t, err))
	})
}

func TestHandoverDetail(t *testing.T) {
	ctx := context.Background()

	t.Run("a held handover with its files", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.admits()
		h := f.heldHandover(t, lifecycle.HandoverContent{Text: "body"})
		f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, h.ID).Return(h, nil)
		f.store.EXPECT().Links(gomock.Any(), f.tenant, []uuid.UUID{h.ID}).Return(nil, nil)
		f.versions.EXPECT().HandoverVersions(gomock.Any(), f.tenant, h.ID).Return([]documents.Version{{ID: uuid.New()}}, nil)

		got, err := f.svc.Detail(ctx, f.person(), h.ID)
		require.NoError(t, err)
		assert.Equal(t, "body", got.Content.Text)
		assert.Len(t, got.Attachments, 1)
		assert.Equal(t, 1, got.AttachmentCount)
	})

	t.Run("an unknown handover, and a filed one without standing, are not found", func(t *testing.T) {
		f := newHandoverFixture(t)
		f.admits()
		missing := uuid.New()
		f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, missing).Return(lifecycle.Handover{}, lifecycle.ErrNotFound)
		_, err := f.svc.Detail(ctx, f.person(), missing)
		assert.Equal(t, errcode.HandoverNotFound, codeFrom(t, err))

		filed := f.heldHandover(t, lifecycle.HandoverContent{})
		tender := uuid.New()
		filed.State, filed.TenderID = lifecycle.HandoverAttached, &tender
		f.store.EXPECT().GetHandover(gomock.Any(), f.tenant, filed.ID).Return(filed, nil)
		f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), tender, access.LevelView, false).
			Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))
		_, err = f.svc.Detail(ctx, f.person(), filed.ID)
		assert.Equal(t, errcode.HandoverNotFound, codeFrom(t, err))
	})
}
