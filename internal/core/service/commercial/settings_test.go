package commercial

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	commercialmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/commercial"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
)

type settingsRig struct {
	svc      *Settings
	store    *commercialmocks.MockSettingsStore
	tenders  *lifecyclemocks.MockTenderAccess
	profiles *mocks.MockProfileSource
	log      *mocks.MockEvidenceLog
	admin    identity.Identity
}

func newSettingsRig(t *testing.T) *settingsRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &settingsRig{
		store: commercialmocks.NewMockSettingsStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
		profiles: mocks.NewMockProfileSource(ctrl), log: mocks.NewMockEvidenceLog(ctrl),
		admin: identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}},
	}
	r.svc = NewSettings(SettingsDeps{Tx: tx, Store: r.store, Tenders: r.tenders, Profiles: r.profiles, Evidence: r.log})
	return r
}

func TestSettingsReadFailures(t *testing.T) {
	down := errors.New("database down")

	t.Run("the contracts level of a reader cannot be read", func(t *testing.T) {
		r := newSettingsRig(t)
		member := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
		r.tenders.EXPECT().ContractsLevel(gomock.Any(), member).Return(identity.LevelNone, down)
		_, err := r.svc.Get(context.Background(), member)
		assert.ErrorIs(t, err, down)
	})
	t.Run("a member outside the Contracts department is refused", func(t *testing.T) {
		r := newSettingsRig(t)
		member := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
		r.tenders.EXPECT().ContractsLevel(gomock.Any(), member).Return(identity.LevelNone, nil)
		_, err := r.svc.Positions(context.Background(), member)
		assertCode(t, err, errcode.RoleInsufficient)
	})
	t.Run("the row cannot be created on the first read", func(t *testing.T) {
		r := newSettingsRig(t)
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(down)
		_, err := r.svc.Get(context.Background(), r.admin)
		assert.ErrorIs(t, err, down, "the row is not read when it could not be ensured")
	})
}

func TestSettingsGet_TenderAdminIsNotAskedForAContractsLevel(t *testing.T) {
	cases := []struct {
		name  string
		roles []string
	}{
		{name: "a Tender Admin who is not a Tenant Admin", roles: []string{identity.RoleTenderAdmin}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSettingsRig(t)
			reader := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: tc.roles}
			want := commercial.Settings{RecordVersion: 1}
			r.store.EXPECT().Ensure(gomock.Any(), reader.TenantID).Return(nil)
			r.store.EXPECT().Settings(gomock.Any(), reader.TenantID).Return(want, nil)
			// The rig's tenders mock has no ContractsLevel expectation, so a lookup fails the test.
			got, err := r.svc.Get(context.Background(), reader)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestSettingsPositions_ReadsTheCallersOwnRow(t *testing.T) {
	stored := []commercial.ContractPosition{{FieldKey: "payment_terms_days", Direction: commercial.DirectionAtMost, AcceptedBound: 60}}
	cases := []struct {
		name  string
		roles []string
		want  commercial.Settings
	}{
		{name: "a Tender Admin who is not a Tenant Admin", roles: []string{identity.RoleTenderAdmin},
			want: commercial.Settings{RecordVersion: 4, ContractPositions: stored}},
		{name: "tenant B whose own positions differ from tenant A's", roles: []string{identity.RoleTenantAdmin},
			want: commercial.Settings{RecordVersion: 2, ContractPositions: []commercial.ContractPosition{
				{FieldKey: "liability_cap_percent", Direction: commercial.DirectionAtMost, AcceptedBound: 10}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSettingsRig(t)
			reader := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: tc.roles}
			// Only this tenant's row has expectations: a read of any other tenant's row fails the test.
			r.store.EXPECT().Ensure(gomock.Any(), reader.TenantID).Return(nil)
			r.store.EXPECT().Settings(gomock.Any(), reader.TenantID).Return(tc.want, nil)
			got, err := r.svc.Positions(context.Background(), reader)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSettingsPositions_ReadTwiceKeepsTheRecordVersion(t *testing.T) {
	r := newSettingsRig(t)
	row := commercial.Settings{RecordVersion: 5}
	r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil).Times(2)
	r.store.EXPECT().Settings(gomock.Any(), r.admin.TenantID).Return(row, nil).Times(2)
	// No write or evidence expectation: a read changes nothing.
	first, err := r.svc.Positions(context.Background(), r.admin)
	require.NoError(t, err)
	second, err := r.svc.Positions(context.Background(), r.admin)
	require.NoError(t, err)
	assert.Equal(t, int64(5), first.RecordVersion)
	assert.Equal(t, first.RecordVersion, second.RecordVersion)
}

func TestSettingsChangeStopsAtTheFirstFailure(t *testing.T) {
	down := errors.New("database down")
	hours := 30
	patch := commercial.SettingsPatch{HandoverHoldDays: &hours}
	changes := func(r *settingsRig) error {
		_, err := r.svc.Update(context.Background(), r.admin, 3, patch)
		return err
	}

	t.Run("the row cannot be ensured", func(t *testing.T) {
		r := newSettingsRig(t)
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(down)
		assert.ErrorIs(t, changes(r), down)
	})
	t.Run("the row cannot be locked", func(t *testing.T) {
		r := newSettingsRig(t)
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{}, down)
		assert.ErrorIs(t, changes(r), down)
	})
	t.Run("the write matches no row", func(t *testing.T) {
		r := newSettingsRig(t)
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 3}, nil)
		r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(3), patch).Return(commercial.Settings{}, commercial.ErrNotFound)
		assertCode(t, changes(r), errcode.OptimisticLockConflict)
	})
	t.Run("the write fails", func(t *testing.T) {
		r := newSettingsRig(t)
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 3}, nil)
		r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(3), patch).Return(commercial.Settings{}, down)
		assert.ErrorIs(t, changes(r), down, "no evidence entry is appended for a write that failed")
	})
	t.Run("the evidence entry cannot be appended", func(t *testing.T) {
		r := newSettingsRig(t)
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 3}, nil)
		r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(3), patch).Return(commercial.Settings{HandoverHoldDays: 30, RecordVersion: 4}, nil)
		r.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, down)
		assert.ErrorIs(t, changes(r), down, "the transaction rolls back with the entry it could not write")
	})
}

func TestSettingsPositionsFailures(t *testing.T) {
	down := errors.New("profile service down")
	positions := []commercial.ContractPosition{{FieldKey: "payment_terms_days", Direction: commercial.DirectionAtMost, AcceptedBound: 60}}

	t.Run("the contracts approver check fails", func(t *testing.T) {
		r := newSettingsRig(t)
		member := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
		r.tenders.EXPECT().RequireContractsApprover(gomock.Any(), member).Return(errcode.New(errcode.RoleInsufficient, ""))
		_, err := r.svc.PutPositions(context.Background(), member, 1, positions)
		assertCode(t, err, errcode.RoleInsufficient)
	})
	t.Run("the profile cannot be read", func(t *testing.T) {
		r := newSettingsRig(t)
		r.profiles.EXPECT().Latest(gomock.Any(), r.admin.TenantID).Return(profile.Profile{}, down)
		_, err := r.svc.PutPositions(context.Background(), r.admin, 1, positions)
		assert.ErrorIs(t, err, down, "the positions are neither judged nor written without the profile")
	})
	t.Run("a caller who is no approver sends a list that is also invalid", func(t *testing.T) {
		r := newSettingsRig(t)
		member := identity.Identity{TenantID: uuid.New(), UserID: uuid.New()}
		invalid := []commercial.ContractPosition{{FieldKey: "payment_terms_days", Direction: "around", AcceptedBound: 60}}
		r.tenders.EXPECT().RequireContractsApprover(gomock.Any(), member).Return(errcode.New(errcode.RoleInsufficient, ""))
		// The rig has no profile, store or evidence expectation: the refusal comes before the list is judged.
		_, err := r.svc.PutPositions(context.Background(), member, 1, invalid)
		assertCode(t, err, errcode.RoleInsufficient)
	})
}

// settingsPutPositionsProfile is a profile whose risk rules name the fields the positions below use.
func settingsPutPositionsProfile(t *testing.T) profile.Profile {
	t.Helper()
	prof, err := profile.Parse([]byte(`{"version":"7","compliance":{"risk_rules":{"rule_version":"r1","factors":[
		{"key":"liability","field_keys":["liability_cap","indirect_loss"],"weight":2}]}}}`))
	require.NoError(t, err)
	return prof
}

func TestSettingsPutPositions_TenantAdminIsNotAskedForAContractsLevel(t *testing.T) {
	cases := []struct {
		name  string
		roles []string
	}{
		{name: "a Tenant Admin", roles: []string{identity.RoleTenantAdmin}},
		{name: "a Tenant Owner", roles: []string{identity.RoleTenantOwner}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSettingsRig(t)
			caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: tc.roles}
			put := []commercial.ContractPosition{{FieldKey: "liability_cap", Direction: commercial.DirectionAtMost, AcceptedBound: 100}}
			r.profiles.EXPECT().Latest(gomock.Any(), caller.TenantID).Return(settingsPutPositionsProfile(t), nil)
			r.store.EXPECT().Ensure(gomock.Any(), caller.TenantID).Return(nil)
			r.store.EXPECT().SettingsForUpdate(gomock.Any(), caller.TenantID).Return(commercial.Settings{RecordVersion: 1}, nil)
			r.store.EXPECT().ReplacePositions(gomock.Any(), caller.TenantID, int64(1), put).Return(commercial.Settings{RecordVersion: 2, ContractPositions: put}, nil)
			r.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)
			// The rig's tenders mock has no RequireContractsApprover expectation, so a department lookup fails the test.
			got, err := r.svc.PutPositions(context.Background(), caller, 1, put)
			require.NoError(t, err)
			assert.EqualValues(t, 2, got.RecordVersion)
		})
	}
}

func TestSettingsPutPositions_ListAgainstTheStoredList(t *testing.T) {
	first := commercial.ContractPosition{FieldKey: "liability_cap", Direction: commercial.DirectionAtMost, AcceptedBound: 100}
	second := commercial.ContractPosition{FieldKey: "indirect_loss", Direction: commercial.DirectionAtMost, AcceptedBound: 0}
	cases := []struct {
		name      string
		stored    []commercial.ContractPosition
		put       []commercial.ContractPosition
		wantWrite bool
	}{
		{name: "a list equal to the stored one", stored: []commercial.ContractPosition{first, second}, put: []commercial.ContractPosition{first, second}},
		{name: "the same entries in another order", stored: []commercial.ContractPosition{first, second}, put: []commercial.ContractPosition{second, first}, wantWrite: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSettingsRig(t)
			r.profiles.EXPECT().Latest(gomock.Any(), r.admin.TenantID).Return(settingsPutPositionsProfile(t), nil)
			r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
			r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 2, ContractPositions: tc.stored}, nil)
			wantVersion := int64(2)
			if tc.wantWrite {
				wantVersion = 3
				r.store.EXPECT().ReplacePositions(gomock.Any(), r.admin.TenantID, int64(2), tc.put).
					Return(commercial.Settings{RecordVersion: 3, ContractPositions: tc.put}, nil)
				r.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
					assert.Equal(t, commercial.SettingContractPositions, d.Payload["setting"])
					assert.EqualValues(t, 3, d.Payload["record_version"])
					return evidence.Entry{}, nil
				})
			}
			// Without the write expectations a store write or an evidence entry fails the test as an unexpected call.
			got, err := r.svc.PutPositions(context.Background(), r.admin, 2, tc.put)
			require.NoError(t, err)
			assert.Equal(t, wantVersion, got.RecordVersion)
		})
	}
}

type putLimitsRig struct {
	*settingsRig
	depts *mocks.MockDepartmentDirectory
}

func newPutLimitsRig(t *testing.T) *putLimitsRig {
	t.Helper()
	r := newSettingsRig(t)
	depts := mocks.NewMockDepartmentDirectory(gomock.NewController(t))
	r.svc.d.Departments = depts
	return &putLimitsRig{settingsRig: r, depts: depts}
}

func TestSettingsPutLimits_ListAgainstTheStoredList(t *testing.T) {
	first := commercial.ApprovalLimit{DecisionKind: "bid", MinValue: new("1000"), ApproverRole: new("cfo")}
	second := commercial.ApprovalLimit{DecisionKind: "price", MinRiskScore: new(70.0), ApproverRole: new("board")}
	cases := []struct {
		name      string
		stored    []commercial.ApprovalLimit
		put       []commercial.ApprovalLimit
		wantWrite bool
	}{
		{name: "a list equal to the stored one", stored: []commercial.ApprovalLimit{first, second}, put: []commercial.ApprovalLimit{first, second}},
		{name: "the same entries in another order", stored: []commercial.ApprovalLimit{first, second}, put: []commercial.ApprovalLimit{second, first}, wantWrite: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newPutLimitsRig(t)
			r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
			r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 2, ApprovalLimits: tc.stored}, nil)
			wantVersion := int64(2)
			if tc.wantWrite {
				wantVersion = 3
				r.store.EXPECT().ReplaceLimits(gomock.Any(), r.admin.TenantID, int64(2), tc.put).
					Return(commercial.Settings{RecordVersion: 3, ApprovalLimits: tc.put}, nil)
				r.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
					assert.Equal(t, commercial.SettingApprovalLimits, d.Payload["setting"])
					assert.EqualValues(t, 3, d.Payload["record_version"])
					return evidence.Entry{}, nil
				})
			}
			// Without the write expectations a store write or an evidence entry fails the test as an unexpected call.
			got, err := r.svc.PutLimits(context.Background(), r.admin, 2, tc.put)
			require.NoError(t, err)
			assert.Equal(t, wantVersion, got.RecordVersion)
		})
	}
}

func TestSettingsPutLimits_DepartmentChecks(t *testing.T) {
	known, unknown := uuid.New(), uuid.New()
	roleLimit := commercial.ApprovalLimit{DecisionKind: "bid", MinValue: new("1000"), ApproverRole: new("cfo")}
	cases := []struct {
		name       string
		limits     []commercial.ApprovalLimit
		readsDepts bool
		wantFields []string
	}{
		{
			name: "a department that is not active",
			limits: []commercial.ApprovalLimit{roleLimit,
				{DecisionKind: "price", MinValue: new("1"), ApproverDepartmentID: &unknown, ApproverRoleLevel: new("approver")}},
			readsDepts: true,
			wantFields: []string{"limits[1].approver_department_id"},
		},
		{
			name: "a shape error and a department that is not active",
			limits: []commercial.ApprovalLimit{{DecisionKind: "reject", MinValue: new("1"), ApproverRole: new("cfo")},
				{DecisionKind: "price", MinValue: new("1"), ApproverDepartmentID: &unknown, ApproverRoleLevel: new("approver")}},
			wantFields: []string{"limits[0].decision_kind"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newPutLimitsRig(t)
			if tc.readsDepts {
				r.depts.EXPECT().Active(gomock.Any(), r.admin.TenantID).Return(map[uuid.UUID]string{known: "Finance"}, nil)
			}
			// Neither the store nor the evidence log has an expectation: a refused list is not written.
			_, err := r.svc.PutLimits(context.Background(), r.admin, 2, tc.limits)
			assertCode(t, err, errcode.ApprovalLimitInvalid)
			e, _ := errcode.As(err)
			var fields []string
			for _, f := range e.Fields {
				fields = append(fields, f.Field)
			}
			assert.Equal(t, tc.wantFields, fields)
		})
	}
}

func TestSettingsConflictsCarryTheCurrentVersion(t *testing.T) {
	hours := 30
	patch := commercial.SettingsPatch{HandoverHoldDays: &hours}
	t.Run("a stale version", func(t *testing.T) {
		r := newSettingsRig(t)
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 7}, nil)

		_, err := r.svc.Update(context.Background(), r.admin, 3, patch)

		assertCode(t, err, errcode.OptimisticLockConflict)
		e, _ := errcode.As(err)
		assert.Equal(t, int64(7), e.Extensions["current_record_version"])
	})
	t.Run("the write matches no row", func(t *testing.T) {
		r := newSettingsRig(t)
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 3}, nil)
		r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(3), patch).Return(commercial.Settings{}, commercial.ErrNotFound)

		_, err := r.svc.Update(context.Background(), r.admin, 3, patch)

		assertCode(t, err, errcode.OptimisticLockConflict)
		e, _ := errcode.As(err)
		assert.Equal(t, int64(3), e.Extensions["current_record_version"])
	})
}

func TestSettingsGetHidesTheApprovalLimitsFromAContractsMember(t *testing.T) {
	limits := []commercial.ApprovalLimit{{DecisionKind: "bid"}}
	stored := commercial.Settings{RecordVersion: 2, ApprovalLimits: limits, ContractPositions: []commercial.ContractPosition{{FieldKey: "payment_terms_days"}}}
	cases := []struct {
		name  string
		roles []string
		level identity.Level
		want  []commercial.ApprovalLimit
	}{
		{"a Contracts member", nil, identity.LevelReviewer, nil},
		{"a Tender Admin", []string{identity.RoleTenderAdmin}, identity.LevelNone, limits},
		{"a Tenant Admin", []string{identity.RoleTenantAdmin}, identity.LevelNone, limits},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSettingsRig(t)
			reader := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: tc.roles}
			if tc.roles == nil {
				r.tenders.EXPECT().ContractsLevel(gomock.Any(), reader).Return(tc.level, nil)
			}
			r.store.EXPECT().Ensure(gomock.Any(), reader.TenantID).Return(nil)
			r.store.EXPECT().Settings(gomock.Any(), reader.TenantID).Return(stored, nil)

			got, err := r.svc.Get(context.Background(), reader)

			require.NoError(t, err)
			assert.Equal(t, tc.want, got.ApprovalLimits)
			assert.Equal(t, stored.ContractPositions, got.ContractPositions, "the rest of the row is the same")
			assert.Equal(t, int64(2), got.RecordVersion)
		})
	}
}
