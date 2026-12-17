package sealing

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

func TestRecipientsIsAListWithTheIssuerOnEveryTender(t *testing.T) {
	issuer, owner, dept := uuid.New(), uuid.New(), uuid.New()
	cases := []struct {
		name    string
		tender  lifecycle.Tender
		working []uuid.UUID
		want    []map[string]any
	}{
		{
			name: "an ordinary Tender with no working department", tender: lifecycle.Tender{},
			want: []map[string]any{{"kind": "user", "id": issuer}},
		},
		{
			name: "an ordinary Tender", tender: lifecycle.Tender{}, working: []uuid.UUID{dept},
			want: []map[string]any{{"kind": "department", "id": dept}, {"kind": "user", "id": issuer}},
		},
		{
			name: "a restricted Tender whose owner issues", tender: lifecycle.Tender{Restricted: true, BDOwnerUserID: &issuer},
			want: []map[string]any{{"kind": "user", "id": issuer}},
		},
		{
			name: "a restricted Tender", tender: lifecycle.Tender{Restricted: true, BDOwnerUserID: &owner},
			want: []map[string]any{{"kind": "user", "id": issuer}, {"kind": "user", "id": owner}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tenders := lifecyclemocks.NewMockTenderAccess(gomock.NewController(t))
			tenders.EXPECT().WorkingDepartments(gomock.Any(), gomock.Any(), gomock.Any()).Return(tc.working, nil).AnyTimes()

			got, err := recipients(context.Background(), tenders, tc.tender, issuer)

			require.NoError(t, err)
			assert.Equal(t, tc.want, got, "§6.2.4.3 recipients is a list that always holds the issuer, never null")
		})
	}
}

func TestRecipientsAnswersTheDepartmentReadFailure(t *testing.T) {
	boom := errors.New("read failed")
	tenders := lifecyclemocks.NewMockTenderAccess(gomock.NewController(t))
	tenders.EXPECT().WorkingDepartments(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, boom)

	got, err := recipients(context.Background(), tenders, lifecycle.Tender{}, uuid.New())

	require.ErrorIs(t, err, boom)
	assert.Nil(t, got, "§6.2.4.3 a failed read enqueues no event")
}
