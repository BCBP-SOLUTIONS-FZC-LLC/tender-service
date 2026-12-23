package authoring

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
)

func TestTwoPersonViolation_TierThreeSectionPastTheFirstPage_IsChecked(t *testing.T) {
	cases := []struct {
		name     string
		earlier  func(approver uuid.UUID) []uuid.UUID
		abandons bool
		want     bool
	}{
		{name: "the approver acted earlier on a Section of the second page", earlier: func(a uuid.UUID) []uuid.UUID { return []uuid.UUID{uuid.New(), a} }, want: true},
		{name: "another person acted earlier on a Section of the second page", earlier: func(uuid.UUID) []uuid.UUID { return []uuid.UUID{uuid.New()} }},
		{name: "the approver acted earlier on an abandoned Section of the second page", abandons: true, earlier: func(a uuid.UUID) []uuid.UUID { return []uuid.UUID{a} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reads := authoringmocks.NewMockReadStore(gomock.NewController(t))
			a := New(Deps{Reads: reads})
			tenant, approver := uuid.New(), uuid.New()
			d := authoring.Deliverable{ID: uuid.New()}
			first := make([]authoring.Section, sectionReadLimit)
			for i := range first {
				first[i] = authoring.Section{ID: uuid.New(), Position: i + 1}
			}
			late := authoring.Section{ID: uuid.New(), Position: sectionReadLimit + 1, Tiers: []authoring.Tier{authoring.TierApprove}}
			if tc.abandons {
				late.State = authoring.SectionAbandoned
			}
			reads.EXPECT().TwoPersonRule(gomock.Any(), tenant).Return(true, nil)
			gomock.InOrder(
				reads.EXPECT().Sections(gomock.Any(), tenant, d.ID, 0, sectionReadLimit).Return(first, nil),
				reads.EXPECT().Sections(gomock.Any(), tenant, d.ID, sectionReadLimit, sectionReadLimit).Return([]authoring.Section{late}, nil),
			)
			if !tc.abandons {
				reads.EXPECT().EarlierActors(gomock.Any(), tenant, late.ID, authoring.TierApprove).Return(tc.earlier(approver), nil)
			}

			got, err := a.TwoPersonViolation(context.Background(), tenant, d, approver)

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSourceVersions_AreTheCurrentVersionsOfTheSectionsARenderUses(t *testing.T) {
	reads := authoringmocks.NewMockReadStore(gomock.NewController(t))
	a := New(Deps{Reads: reads})
	tenant, current, dropped := uuid.New(), uuid.New(), uuid.New()
	d := authoring.Deliverable{ID: uuid.New()}
	reads.EXPECT().Sections(gomock.Any(), tenant, d.ID, 0, sectionReadLimit).Return([]authoring.Section{
		{ID: uuid.New()},
		{ID: uuid.New(), CurrentContentVersionID: &dropped, State: authoring.SectionAbandoned},
		{ID: uuid.New(), CurrentContentVersionID: &current},
	}, nil)
	reads.EXPECT().ContentVersionsByID(gomock.Any(), tenant, gomock.Any()).
		Return(map[uuid.UUID]authoring.ContentVersion{current: {ID: current}, dropped: {ID: dropped}}, nil)

	got, err := a.SourceVersions(context.Background(), tenant, d)

	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{current}, got)

	reads.EXPECT().Sections(gomock.Any(), tenant, d.ID, 0, sectionReadLimit).Return(nil, context.DeadlineExceeded)
	_, err = a.SourceVersions(context.Background(), tenant, d)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}
