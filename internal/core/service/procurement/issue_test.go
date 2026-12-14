package procurement

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

func TestIssueRoles(t *testing.T) {
	tests := []struct {
		name string
		body string
		err  error
		want []string
		code string
	}{
		{name: "named by the profile", body: `{"taxonomy": {"vendor_issue_roles": ["addendum", "clarification"]}}`,
			want: []string{"addendum", "clarification"}},
		{name: "absent, the addendum alone", body: `{"taxonomy": {}}`, want: []string{"addendum"}},
		{name: "an unreadable profile", err: errors.New("down"), code: "PROFILE_UNRESOLVABLE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			profiles := mocks.NewMockProfileSource(ctrl)
			tenant := uuid.New()
			var p profile.Profile
			if tt.body != "" {
				var err error
				p, err = profile.Parse([]byte(tt.body))
				require.NoError(t, err)
			}
			profiles.EXPECT().Latest(gomock.Any(), tenant).Return(p, tt.err)
			svc := NewPackages(PackageDeps{Profiles: profiles})

			got, err := svc.IssueRoles(context.Background(), tenant)

			if tt.code != "" {
				var e *errcode.Error
				require.ErrorAs(t, err, &e)
				assert.Equal(t, tt.code, e.Code.Name(), "§7.5.6 step 1")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got, "§7.5.6 step 1")
		})
	}
}
