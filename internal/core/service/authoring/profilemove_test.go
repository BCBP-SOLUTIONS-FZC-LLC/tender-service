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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
)

func TestProfileTarget_MoreSectionsThanOnePage_PlansFromEverySection(t *testing.T) {
	ctrl := gomock.NewController(t)
	reads, profiles := authoringmocks.NewMockReadStore(ctrl), mocks.NewMockProfileSource(ctrl)
	a := New(Deps{Reads: reads, Profiles: profiles})
	tenant := uuid.New()
	skeleton := "offer"
	d := authoring.Deliverable{ID: uuid.New(), SkeletonKey: &skeleton}
	prof, err := profile.Parse([]byte(`{"version":"2","outline_skeletons":{"offer":{"entries":[]}}}`))
	require.NoError(t, err)
	late := authoring.Section{ID: uuid.New(), Position: sectionReadLimit + 1, RecordVersion: 4}

	profiles.EXPECT().Pinned(gomock.Any(), tenant, "2").Return(prof, nil)
	gomock.InOrder(
		reads.EXPECT().Sections(gomock.Any(), tenant, d.ID, 0, sectionReadLimit).Return(numberedSections(1, sectionReadLimit), nil),
		reads.EXPECT().Sections(gomock.Any(), tenant, d.ID, sectionReadLimit, sectionReadLimit).Return([]authoring.Section{late}, nil),
	)
	reads.EXPECT().SectionsWithDraft(gomock.Any(), tenant, gomock.Len(sectionReadLimit+1)).Return(map[uuid.UUID]bool{}, nil)

	pt, err := a.profileTarget(context.Background(), identity.Identity{TenantID: tenant}, d, "2")

	require.NoError(t, err)
	assert.Len(t, pt.seen, sectionReadLimit+1)
	assert.Equal(t, int64(4), pt.seen[late.ID], "the Section past the first page is part of the plan, so the locked Sections match it")
}
