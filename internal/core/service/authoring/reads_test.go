package authoring

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestDeliverable_LatestProfileVersion_IsReportedOnlyWhenNewer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		used    string
		latest  string
		wantNew *string
	}{
		{"the latest version is the one in use", "v7", "v7", nil},
		{"the latest version is older than the one in use", "v12", "v7", nil},
		{"the latest version is older by number, though later as text", "v12", "v9", nil},
		{"the latest version is newer by number, though earlier as text", "v9", "v12", new("v12")},
		{"the latest version is the next one", "v7", "v8", new("v8")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			tenders, store := lifecyclemocks.NewMockTenderAccess(ctrl), authoringmocks.NewMockReadStore(ctrl)
			profiles := mocks.NewMockProfileSource(ctrl)
			id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
			d := authoring.Deliverable{ID: uuid.New(), TenantID: id.TenantID, TenderID: uuid.New(), StageID: uuid.New(), ProfileVersion: tc.used}
			tenders.EXPECT().Load(gomock.Any(), id, d.TenderID, access.LevelView, false).Return(lifecycle.Tender{ID: d.TenderID}, nil)
			store.EXPECT().Deliverable(gomock.Any(), id.TenantID, d.TenderID, d.ID).Return(d, nil)
			store.EXPECT().SectionCounts(gomock.Any(), id.TenantID, d.TenderID, []uuid.UUID{d.ID}).Return(nil, nil)
			store.EXPECT().StageInstance(gomock.Any(), id.TenantID, d.StageID).Return(nil, nil)
			store.EXPECT().LiveRunID(gomock.Any(), id.TenantID, d.ID).Return(nil, nil)
			store.EXPECT().LiveArtifact(gomock.Any(), id.TenantID, d.ID).Return(nil, nil)
			store.EXPECT().LatestKTI(gomock.Any(), id.TenantID, d.TenderID).Return(nil, nil)
			profiles.EXPECT().Latest(gomock.Any(), id.TenantID).Return(profile.Profile{Version: tc.latest}, nil)
			r := NewReads(ReadsDeps{Store: store, Tenders: tenders, Profiles: profiles})

			got, err := r.Deliverable(context.Background(), id, d.TenderID, d.ID)

			require.NoError(t, err)
			assert.Equal(t, tc.wantNew, got.NewerProfileVersion)
		})
	}
}

func TestSection_RemovedSources_AreReadForTheCitedVersionsOfTheCurrentVersionOnly(t *testing.T) {
	t.Parallel()
	cited := []uuid.UUID{uuid.New(), uuid.New()}
	removed := []authoring.RemovedSource{{DocumentVersionID: cited[1], Cause: authoring.SourceMoved}}
	cases := []struct {
		name  string
		cited []uuid.UUID
		asked bool
	}{
		{"cited versions are asked for", cited, true},
		{"no citation asks for nothing", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			tenders, store := lifecyclemocks.NewMockTenderAccess(ctrl), authoringmocks.NewMockReadStore(ctrl)
			id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
			current := uuid.New()
			s := authoring.Section{ID: uuid.New(), TenantID: id.TenantID, DeliverableID: uuid.New(), TenderID: uuid.New(), CurrentContentVersionID: &current}
			tenders.EXPECT().Load(gomock.Any(), id, s.TenderID, access.LevelView, false).Return(lifecycle.Tender{ID: s.TenderID}, nil)
			store.EXPECT().Section(gomock.Any(), id.TenantID, s.TenderID, s.ID).Return(s, nil)
			store.EXPECT().LatestKTI(gomock.Any(), id.TenantID, s.TenderID).Return(nil, nil).AnyTimes()
			store.EXPECT().OpenCommentCounts(gomock.Any(), id.TenantID, gomock.Any()).Return(nil, nil)
			store.EXPECT().OpenGapCounts(gomock.Any(), id.TenantID, s.TenderID).Return(nil, nil)
			store.EXPECT().SectionsWithDraft(gomock.Any(), id.TenantID, gomock.Any()).Return(nil, nil)
			store.EXPECT().ContentVersionsByID(gomock.Any(), id.TenantID, gomock.Any()).
				Return(map[uuid.UUID]authoring.ContentVersion{current: {ID: current, CitedDocumentVersions: tc.cited}}, nil)
			store.EXPECT().Outcomes(gomock.Any(), id.TenantID, s.ID, 50).Return(nil, nil)
			store.EXPECT().TwoPersonRule(gomock.Any(), id.TenantID).Return(false, nil)
			if tc.asked {
				store.EXPECT().RemovedSources(gomock.Any(), id.TenantID, tc.cited).Return(removed, nil)
			}
			r := NewReads(ReadsDeps{Store: store, Tenders: tenders})

			got, err := r.Section(context.Background(), id, s.TenderID, s.ID)

			require.NoError(t, err)
			if tc.asked {
				assert.Equal(t, removed, got.RemovedSources)
			} else {
				assert.Empty(t, got.RemovedSources)
			}
		})
	}
}

func TestSection_OutcomesRead_AsksForTheMostRecentFifty(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	tenders, store := lifecyclemocks.NewMockTenderAccess(ctrl), authoringmocks.NewMockReadStore(ctrl)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
	s := authoring.Section{ID: uuid.New(), TenantID: id.TenantID, DeliverableID: uuid.New(), TenderID: uuid.New()}
	tenders.EXPECT().Load(gomock.Any(), id, s.TenderID, access.LevelView, false).Return(lifecycle.Tender{ID: s.TenderID}, nil)
	store.EXPECT().Section(gomock.Any(), id.TenantID, s.TenderID, s.ID).Return(s, nil)
	store.EXPECT().LatestKTI(gomock.Any(), id.TenantID, s.TenderID).Return(nil, nil).AnyTimes()
	store.EXPECT().OpenCommentCounts(gomock.Any(), id.TenantID, gomock.Any()).Return(nil, nil)
	store.EXPECT().OpenGapCounts(gomock.Any(), id.TenantID, s.TenderID).Return(nil, nil)
	store.EXPECT().SectionsWithDraft(gomock.Any(), id.TenantID, gomock.Any()).Return(nil, nil)
	store.EXPECT().ContentVersionsByID(gomock.Any(), id.TenantID, gomock.Any()).Return(nil, nil).AnyTimes()
	store.EXPECT().Outcomes(gomock.Any(), id.TenantID, s.ID, 50).Return(nil, nil)
	store.EXPECT().TwoPersonRule(gomock.Any(), id.TenantID).Return(false, nil)
	r := NewReads(ReadsDeps{Store: store, Tenders: tenders})

	_, err := r.Section(context.Background(), id, s.TenderID, s.ID)

	require.NoError(t, err)
}
