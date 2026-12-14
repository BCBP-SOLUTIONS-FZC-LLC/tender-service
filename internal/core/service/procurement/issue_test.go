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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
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

func TestPackagesCheckIssuePassesOnADependencyFailure(t *testing.T) {
	about := uuid.New()
	cases := []struct {
		name  string
		about *uuid.UUID
		state procurement.PackageState
	}{
		{name: "a first issue", state: procurement.PackageDrafting},
		{name: "an addendum", about: &about, state: procurement.PackageIssued},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkSweep(t, func(t *testing.T) *pkRig {
				r := newPkRig(t)
				r.pkg.State = tc.state
				r.id.Roles = nil // a Procurement department member, so the department is resolved
				r.vendors = []uuid.UUID{uuid.New()}
				return r
			}, func(r *pkRig) error {
				_, err := r.svc.CheckIssue(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.pkg.RecordVersion, []uuid.UUID{uuid.New()}, tc.about)
				return err
			})
		})
	}
}

func TestPackagesCheckIssueRefusals(t *testing.T) {
	about := uuid.New()
	tests := []struct {
		name   string
		setup  func(r *pkRig)
		about  *uuid.UUID
		ids    []uuid.UUID
		bump   int64
		code   errcode.Code
		reason string
	}{
		{name: "a caller outside Procurement and Tender/BD", setup: func(r *pkRig) { r.id.Roles, r.id.Departments = nil, nil }, ids: []uuid.UUID{uuid.New()},
			code: errcode.RoleInsufficient, reason: "§7.5.2 step 1"},
		{name: "a stale version", setup: func(r *pkRig) {}, ids: []uuid.UUID{uuid.New()}, bump: 1, code: errcode.OptimisticLockConflict, reason: "§7.5.2 step 2"},
		{name: "an abandoned Package", setup: func(r *pkRig) { r.pkg.State = procurement.PackageAbandoned }, ids: []uuid.UUID{uuid.New()},
			code: errcode.PackageStateInvalid, reason: "§7.5.2 step 3"},
		{name: "an addendum to a drafting Package", setup: func(r *pkRig) {}, about: &about, ids: []uuid.UUID{uuid.New()},
			code: errcode.PackageStateInvalid, reason: "§7.5.2 step 3"},
		{name: "a Package with no offer due date", setup: func(r *pkRig) { r.pkg.OfferDueAt = nil }, ids: []uuid.UUID{uuid.New()},
			code: errcode.OfferDueDateRequired, reason: "§7.5.2 step 4"},
		{name: "no invitation named", setup: func(r *pkRig) {}, code: errcode.PackageHasNoBidders, reason: "§7.5.2 step 5"},
		{name: "a document that already went to the vendors", setup: func(r *pkRig) {
			r.pkg.State = procurement.PackageIssued
			r.issues = []procurement.Issue{{SubmissionID: uuid.New(), AboutDocumentVersionID: &about}}
		}, about: &about, ids: []uuid.UUID{uuid.New()}, code: errcode.IssueNotProposed, reason: "§7.5.2 step 6"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newPkRig(t)
			r.id.Roles = nil
			tt.setup(r)

			_, err := r.svc.CheckIssue(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.pkg.RecordVersion+tt.bump, tt.ids, tt.about)

			e, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			assert.Equal(t, tt.code, e.Code, tt.reason)
		})
	}
}

func TestPackagesCheckIssueAdmitsATenderAdminWithoutResolvingDepartments(t *testing.T) {
	r := newPkRig(t)
	r.id = identity.Identity{TenantID: r.tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	r.vendors = []uuid.UUID{uuid.New()}

	got, err := r.svc.CheckIssue(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.pkg.RecordVersion, []uuid.UUID{uuid.New()}, nil)

	require.NoError(t, err)
	assert.Equal(t, r.vendors, got, "§7.5.2 step 10 the vendors of the invitations come back in order")
}

func TestPackagesApplyIssuePassesOnADependencyFailure(t *testing.T) {
	pkSweep(t, newPkRig, func(r *pkRig) error {
		return r.svc.ApplyIssue(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.pkg.RecordVersion, []uuid.UUID{uuid.New()}, nil, uuid.New())
	})
}

func TestPackagesApplyIssueOfAnIssuedPackageMovesNoState(t *testing.T) {
	r := newPkRig(t)
	r.pkg.State = procurement.PackageIssued

	err := r.svc.ApplyIssue(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.pkg.RecordVersion, []uuid.UUID{uuid.New()}, nil, uuid.New())

	require.NoError(t, err)
	assert.Empty(t, r.appended, "§7.5.2 step 8 only the first issue moves the Package to issued")
}

func TestPackagesApplyIssueRefusals(t *testing.T) {
	r := newPkRig(t)
	err := r.svc.ApplyIssue(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.pkg.RecordVersion+1, nil, nil, uuid.New())
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.OptimisticLockConflict, e.Code, "§7.5.2 step 8 a stale version is refused under the lock")

	r = newPkRig(t)
	r.pkg.State = procurement.PackageSelected
	err = r.svc.ApplyIssue(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.pkg.RecordVersion, nil, nil, uuid.New())
	e, ok = errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.PackageStateInvalid, e.Code, "§7.5.2 step 8 a selected Package takes no issue")

	r = newPkRig(t)
	r.lockErr = procurement.ErrNotFound
	err = r.svc.ApplyIssue(context.Background(), r.id, r.tender.ID, r.pkg.ID, r.pkg.RecordVersion, nil, nil, uuid.New())
	e, ok = errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.PackageNotFound, e.Code, "§7.5.2 step 8 a Package gone under the lock")
}
