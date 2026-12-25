package commercial

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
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
	outbox   *mocks.MockOutbox
	admin    identity.Identity
	// events are the events the service enqueued, in order.
	events []port.Event
}

func newSettingsRig(t *testing.T) *settingsRig {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	r := &settingsRig{
		store: commercialmocks.NewMockSettingsStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
		profiles: mocks.NewMockProfileSource(ctrl), log: mocks.NewMockEvidenceLog(ctrl), outbox: mocks.NewMockOutbox(ctrl),
		admin: identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}},
	}
	r.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, events ...port.Event) error {
		r.events = append(r.events, events...)
		return nil
	}).AnyTimes()
	r.svc = NewSettings(SettingsDeps{Tx: tx, Store: r.store, Tenders: r.tenders, Profiles: r.profiles, Evidence: r.log, Outbox: r.outbox})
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
	roles *mocks.MockTenantRoles
}

func newPutLimitsRig(t *testing.T) *putLimitsRig {
	t.Helper()
	r := newSettingsRig(t)
	ctrl := gomock.NewController(t)
	depts, roles := mocks.NewMockDepartmentDirectory(ctrl), mocks.NewMockTenantRoles(ctrl)
	r.svc.d.Departments, r.svc.d.Roles = depts, roles
	return &putLimitsRig{settingsRig: r, depts: depts, roles: roles}
}

// tenantRoles has the Catalog serve the tenant's roles by these codes, each active and assignable.
func (r *putLimitsRig) tenantRoles(codes ...string) {
	m := map[string]port.TenantRole{}
	for _, c := range codes {
		m[c] = port.TenantRole{ID: uuid.New(), Active: true, Assignable: true}
	}
	r.roles.EXPECT().Roles(gomock.Any(), r.admin.TenantID).Return(m, nil)
}

func TestSettingsPutLimits_RoleChecks(t *testing.T) {
	down := errcode.New(errcode.DepartmentsUnavailable, "")
	director := commercial.ApprovalLimit{DecisionKind: "bid", MinValue: new("1000"), ApproverRole: new("director")}
	madeUp := commercial.ApprovalLimit{DecisionKind: "bid", MinRiskScore: new(50.0), ApproverRole: new("chief_wizard")}
	dept := uuid.New()
	byDepartment := commercial.ApprovalLimit{DecisionKind: "price", MinValue: new("1"), ApproverDepartmentID: &dept, ApproverRoleLevel: new("approver")}

	t.Run("a role the tenant does not hold is refused on its entry", func(t *testing.T) {
		r := newPutLimitsRig(t)
		r.tenantRoles("director", "managing_director")
		_, err := r.svc.PutLimits(context.Background(), r.admin, 2, []commercial.ApprovalLimit{director, madeUp})
		assertCode(t, err, errcode.ApprovalLimitInvalid)
		e, _ := errcode.As(err)
		require.Len(t, e.Fields, 1)
		assert.Equal(t, "limits[1].approver_role", e.Fields[0].Field, "§7.6.14 step 8")
	})
	t.Run("a retired or unassignable role is refused on its entry", func(t *testing.T) {
		r := newPutLimitsRig(t)
		r.roles.EXPECT().Roles(gomock.Any(), r.admin.TenantID).Return(map[string]port.TenantRole{
			"director":     {ID: uuid.New(), Assignable: true},
			"chief_wizard": {ID: uuid.New(), Active: true},
		}, nil)
		_, err := r.svc.PutLimits(context.Background(), r.admin, 2, []commercial.ApprovalLimit{director, madeUp})
		assertCode(t, err, errcode.ApprovalLimitInvalid)
		e, _ := errcode.As(err)
		require.Len(t, e.Fields, 2)
		assert.Equal(t, errcode.FieldError{Field: "limits[0].approver_role", Message: "is a retired role"}, e.Fields[0])
		assert.Equal(t, errcode.FieldError{Field: "limits[1].approver_role", Message: "is a role that cannot be assigned"}, e.Fields[1])
	})
	for name, failure := range map[string]error{"an outage": down, "an unmapped refusal": errcode.New(errcode.InternalError, "")} {
		t.Run(name+" of the read refuses the list", func(t *testing.T) {
			r := newPutLimitsRig(t)
			r.roles.EXPECT().Roles(gomock.Any(), r.admin.TenantID).Return(nil, failure)
			// The store mock has no expectation, so a write fails the test: no failure lets a role through (§16.7 rule 8).
			_, err := r.svc.PutLimits(context.Background(), r.admin, 2, []commercial.ApprovalLimit{director})
			assert.ErrorIs(t, err, failure)
		})
	}
	t.Run("a list that names no tenant role reads no roles", func(t *testing.T) {
		r := newPutLimitsRig(t)
		r.depts.EXPECT().Active(gomock.Any(), r.admin.TenantID).Return(map[uuid.UUID]string{dept: "Finance"}, nil)
		put := []commercial.ApprovalLimit{byDepartment}
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 2}, nil)
		r.store.EXPECT().ReplaceLimits(gomock.Any(), r.admin.TenantID, int64(2), put).Return(commercial.Settings{RecordVersion: 3, ApprovalLimits: put}, nil)
		r.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil)
		// The roles mock has no expectation, so a read fails the test.
		_, err := r.svc.PutLimits(context.Background(), r.admin, 2, put)
		require.NoError(t, err)
	})
	t.Run("an unknown department and an unknown role are both named", func(t *testing.T) {
		r := newPutLimitsRig(t)
		r.depts.EXPECT().Active(gomock.Any(), r.admin.TenantID).Return(map[uuid.UUID]string{}, nil)
		r.tenantRoles("director")
		_, err := r.svc.PutLimits(context.Background(), r.admin, 2, []commercial.ApprovalLimit{byDepartment, madeUp})
		assertCode(t, err, errcode.ApprovalLimitInvalid)
		e, _ := errcode.As(err)
		var fields []string
		for _, f := range e.Fields {
			fields = append(fields, f.Field)
		}
		assert.Equal(t, []string{"limits[0].approver_department_id", "limits[1].approver_role"}, fields)
	})
}

func TestSettingsLimitsWarnOfRolesThatNoLongerQualify(t *testing.T) {
	limit := func(role string) commercial.ApprovalLimit {
		return commercial.ApprovalLimit{DecisionKind: "bid", MinValue: new("1"), ApproverRole: &role}
	}
	dept := uuid.New()
	byDepartment := commercial.ApprovalLimit{DecisionKind: "price", MinValue: new("1"), ApproverDepartmentID: &dept, ApproverRoleLevel: new("approver")}
	rig := func(t *testing.T, limits ...commercial.ApprovalLimit) *putLimitsRig {
		r := newPutLimitsRig(t)
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil).AnyTimes()
		r.store.EXPECT().Settings(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 2, ApprovalLimits: limits}, nil)
		return r
	}

	t.Run("each role once, by its code, with the first reason that applies", func(t *testing.T) {
		r := rig(t, limit("vp"), limit("gone"), limit("director"), limit("fixed"), limit("vp"), limit("both"), byDepartment)
		r.roles.EXPECT().Roles(gomock.Any(), r.admin.TenantID).Return(map[string]port.TenantRole{
			"director": {ID: uuid.New(), Active: true, Assignable: true},
			"vp":       {ID: uuid.New(), Assignable: true},
			"fixed":    {ID: uuid.New(), Active: true},
			"both":     {ID: uuid.New()},
		}, nil)
		row, check, err := r.svc.Limits(context.Background(), r.admin)
		require.NoError(t, err)
		assert.Len(t, row.ApprovalLimits, 7, "a warning blocks nothing (§7.6.14 step 8a)")
		assert.True(t, check.Checked)
		assert.Equal(t, []commercial.RoleWarning{
			{ApproverRole: "both", Reason: commercial.RoleRetired},
			{ApproverRole: "fixed", Reason: commercial.RoleNotAssignable},
			{ApproverRole: "gone", Reason: commercial.RoleNotFound},
			{ApproverRole: "vp", Reason: commercial.RoleRetired},
		}, check.Warnings)
	})
	t.Run("a failed read answers the limits unchecked", func(t *testing.T) {
		r := rig(t, limit("vp"))
		r.roles.EXPECT().Roles(gomock.Any(), r.admin.TenantID).Return(nil, errcode.New(errcode.InternalError, ""))
		row, check, err := r.svc.Limits(context.Background(), r.admin)
		require.NoError(t, err)
		assert.Len(t, row.ApprovalLimits, 1)
		assert.False(t, check.Checked)
		assert.Empty(t, check.Warnings)
	})
	t.Run("limits that name no role are checked without a read", func(t *testing.T) {
		r := rig(t, byDepartment)
		// The roles mock has no expectation, so a read fails the test.
		_, check, err := r.svc.Limits(context.Background(), r.admin)
		require.NoError(t, err)
		assert.True(t, check.Checked)
		assert.Empty(t, check.Warnings)
	})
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
			r.tenantRoles("cfo", "board")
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

func TestSettingsRatesChangeEnqueuesTheRatesEvent(t *testing.T) {
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	usd := commercial.ExchangeRate{Currency: "USD", Rate: "3.6725", AsOf: "2026-12-19", Source: "Finance"}
	expectChange := func(r *settingsRig) {
		r.log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, nil).AnyTimes()
	}

	t.Run("a rates replacement", func(t *testing.T) {
		r := newSettingsRig(t)
		r.svc.now = func() time.Time { return at }
		expectChange(r)
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 2, BaseCurrency: new("AED")}, nil)
		r.store.EXPECT().ReplaceRates(gomock.Any(), r.admin.TenantID, int64(2), []commercial.ExchangeRate{usd}).
			Return(commercial.Settings{RecordVersion: 3, BaseCurrency: new("AED"), ExchangeRates: []commercial.ExchangeRate{usd}}, nil)
		_, err := r.svc.PutRates(context.Background(), r.admin, 2, []commercial.ExchangeRate{usd})
		require.NoError(t, err)
		require.Len(t, r.events, 1, "one event per update (§7.6.14 step 20)")
		e := r.events[0]
		assert.Equal(t, commercial.EventExchangeRatesChanged, e.Type)
		assert.Equal(t, r.admin.TenantID, e.TenantID)
		assert.Equal(t, r.admin.TenantID, e.OrderingKey, "ordered by the tenant")
		assert.Equal(t, r.admin.TenantID.String(), e.Subject, "the subject is the tenant")
		assert.Equal(t, commercial.ExchangeRatesChangedEvent(new("AED"), []commercial.ExchangeRate{usd}, 3, at), e.Payload)
	})
	t.Run("a base currency change, which empties the rates", func(t *testing.T) {
		r := newSettingsRig(t)
		r.svc.now = func() time.Time { return at }
		expectChange(r)
		patch := commercial.SettingsPatch{BaseCurrency: new("USD")}
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).
			Return(commercial.Settings{RecordVersion: 3, BaseCurrency: new("AED"), ExchangeRates: []commercial.ExchangeRate{usd}}, nil)
		r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(3), patch).Return(commercial.Settings{RecordVersion: 4, BaseCurrency: new("USD")}, nil)
		_, err := r.svc.Update(context.Background(), r.admin, 3, patch)
		require.NoError(t, err)
		require.Len(t, r.events, 1)
		assert.Equal(t, commercial.ExchangeRatesChangedEvent(new("USD"), nil, 4, at), r.events[0].Payload)
	})
	t.Run("a change of another setting", func(t *testing.T) {
		r := newSettingsRig(t)
		expectChange(r)
		patch := commercial.SettingsPatch{HandoverHoldDays: new(30)}
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 3, BaseCurrency: new("AED")}, nil)
		r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(3), patch).Return(commercial.Settings{RecordVersion: 4, HandoverHoldDays: 30}, nil)
		_, err := r.svc.Update(context.Background(), r.admin, 3, patch)
		require.NoError(t, err)
		assert.Empty(t, r.events, "a change of neither the base currency nor the rates enqueues none")
	})
	t.Run("a rates list equal to the stored one", func(t *testing.T) {
		r := newSettingsRig(t)
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).
			Return(commercial.Settings{RecordVersion: 2, BaseCurrency: new("AED"), ExchangeRates: []commercial.ExchangeRate{usd}}, nil)
		_, err := r.svc.PutRates(context.Background(), r.admin, 2, []commercial.ExchangeRate{usd})
		require.NoError(t, err)
		assert.Empty(t, r.events, "an update that changes nothing enqueues nothing")
	})
	t.Run("the enqueue fails", func(t *testing.T) {
		down := errors.New("outbox down")
		r := newSettingsRig(t)
		ctrl := gomock.NewController(t)
		failing := mocks.NewMockOutbox(ctrl)
		failing.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(down)
		r.svc.d.Outbox = failing
		expectChange(r)
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 2, BaseCurrency: new("AED")}, nil)
		r.store.EXPECT().ReplaceRates(gomock.Any(), r.admin.TenantID, int64(2), gomock.Any()).Return(commercial.Settings{RecordVersion: 3}, nil)
		_, err := r.svc.PutRates(context.Background(), r.admin, 2, []commercial.ExchangeRate{usd})
		assert.ErrorIs(t, err, down, "the change, its entry and its event commit together or not at all")
	})
}

func TestSettingsPutRates_AreJudgedAgainstTheLockedRow(t *testing.T) {
	inr := commercial.ExchangeRate{Currency: "INR", Rate: "0.044", AsOf: "2026-12-01", Source: "Finance"}
	cases := []struct {
		name  string
		row   commercial.Settings
		put   []commercial.ExchangeRate
		write bool
		field string
	}{
		{"a new rate", commercial.Settings{BaseCurrency: new("AED")}, []commercial.ExchangeRate{inr}, true, ""},
		{"a list equal to the stored one", commercial.Settings{BaseCurrency: new("AED"), ExchangeRates: []commercial.ExchangeRate{inr}},
			[]commercial.ExchangeRate{inr}, false, ""},
		{"no base currency yet", commercial.Settings{}, []commercial.ExchangeRate{inr}, false, "base_currency"},
		{"a rate of the base currency", commercial.Settings{BaseCurrency: new("INR")}, []commercial.ExchangeRate{inr}, false, "rates[0].currency"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newSettingsRig(t)
			r.svc.now = func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }
			tc.row.RecordVersion = 2
			r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
			r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(tc.row, nil)
			if tc.write {
				r.store.EXPECT().ReplaceRates(gomock.Any(), r.admin.TenantID, int64(2), tc.put).
					Return(commercial.Settings{RecordVersion: 3, ExchangeRates: tc.put}, nil)
				r.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
					assert.Equal(t, commercial.SettingExchangeRates, d.Payload["setting"])
					return evidence.Entry{}, nil
				})
			}
			_, err := r.svc.PutRates(context.Background(), r.admin, 2, tc.put)
			if tc.field == "" {
				require.NoError(t, err)
				return
			}
			assertCode(t, err, errcode.ExchangeRateInvalid)
			e, _ := errcode.As(err)
			require.Len(t, e.Fields, 1)
			assert.Equal(t, tc.field, e.Fields[0].Field)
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
				r.tenantRoles("cfo")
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
	t.Run("a stale version with a body that changes nothing", func(t *testing.T) {
		r := newSettingsRig(t)
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 7}, nil)

		_, err := r.svc.Update(context.Background(), r.admin, 3, commercial.SettingsPatch{})

		assertCode(t, err, errcode.OptimisticLockConflict)
		e, _ := errcode.As(err)
		assert.Equal(t, int64(7), e.Extensions["current_record_version"])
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

// waiverRig is the settings service with a crypto mock, a fixed clock and a fixed waiver id.
type waiverRig struct {
	*settingsRig
	crypto   *mocks.MockEncrypter
	logger   *mocks.MockLogger
	waiverID uuid.UUID
	at       time.Time
	// commits counts the transactions that ended without an error, which a real one commits.
	commits int
	// inTx is true while a transaction function runs.
	inTx bool
	// cryptoInTx names the crypto calls made while a transaction function ran.
	cryptoInTx []string
}

// watchCrypto answers the crypto calls like a key service and records the ones made inside a transaction (LLD §17.1 rule 4).
func (w *waiverRig) watchCrypto(plain string) {
	w.crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, string, uuid.UUID, []byte) (string, error) {
			if w.inTx {
				w.cryptoInTx = append(w.cryptoInTx, "Encrypt")
			}
			return "vault:v1:sealed", nil
		}).AnyTimes()
	w.crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, []port.Protected) ([][]byte, error) {
			if w.inTx {
				w.cryptoInTx = append(w.cryptoInTx, "Decrypt")
			}
			return [][]byte{[]byte(plain)}, nil
		}).AnyTimes()
}

func newWaiverRig(t *testing.T) *waiverRig {
	t.Helper()
	r := newSettingsRig(t)
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	w := &waiverRig{settingsRig: r, crypto: mocks.NewMockEncrypter(ctrl), waiverID: uuid.New(), at: time.Date(2026, 12, 10, 9, 30, 0, 0, time.UTC)}
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error {
			w.inTx = true
			err := fn(ctx)
			w.inTx = false
			if err == nil {
				w.commits++
			}
			return err
		}).AnyTimes()
	w.logger = mocks.NewMockLogger(ctrl)
	r.svc = NewSettings(SettingsDeps{Tx: tx, Store: r.store, Tenders: r.tenders, Profiles: r.profiles, Evidence: r.log, Crypto: w.crypto, Outbox: r.outbox, Log: w.logger})
	r.svc.now, r.svc.newID = func() time.Time { return w.at }, func() uuid.UUID { return w.waiverID }
	return w
}

// settingChangedFor matches the evidence entry of a setting change by the tenant's person.
func categoryList(entries ...[3]any) commercial.SettingsPatch {
	list := make([]commercial.BidCostCategoryEntry, 0, len(entries))
	for _, e := range entries {
		key, label, active := e[0].(string), e[1].(string), e[2].(bool)
		list = append(list, commercial.BidCostCategoryEntry{Key: &key, Label: &label, Active: &active})
	}
	return commercial.SettingsPatch{BidCostCategories: &list}
}

func TestSettingsUpdateBidCostCategories(t *testing.T) {
	stored := commercial.Settings{RecordVersion: 3, BidCostCategories: []commercial.BidCostCategory{{Key: "legal", Label: "Legal", Active: true}}}
	locked := func(r *settingsRig) {
		r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
		r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(stored, nil)
	}

	t.Run("a list that leaves out a stored key is refused under the lock and writes nothing", func(t *testing.T) {
		r := newSettingsRig(t)
		locked(r)
		_, err := r.svc.Update(context.Background(), r.admin, 3, categoryList([3]any{"audit", "Audit", true}))
		assertCode(t, err, errcode.SettingOutOfRange)
		e, _ := errcode.As(err)
		require.Len(t, e.Fields, 1)
		assert.Equal(t, "bid_cost_categories", e.Fields[0].Field)
	})
	t.Run("a standard key is refused", func(t *testing.T) {
		r := newSettingsRig(t)
		locked(r)
		_, err := r.svc.Update(context.Background(), r.admin, 3, categoryList([3]any{"legal", "Legal", true}, [3]any{"materials", "Materials", true}))
		assertCode(t, err, errcode.SettingOutOfRange)
		e, _ := errcode.As(err)
		require.Len(t, e.Fields, 1)
		assert.Equal(t, "bid_cost_categories[1].key", e.Fields[0].Field)
	})
	t.Run("a stale version is refused after the list is judged", func(t *testing.T) {
		r := newSettingsRig(t)
		locked(r)
		_, err := r.svc.Update(context.Background(), r.admin, 2, categoryList([3]any{"legal", "Legal", true}))
		assertCode(t, err, errcode.OptimisticLockConflict)
	})
	t.Run("a rename is one change, hashed over the new list", func(t *testing.T) {
		r := newSettingsRig(t)
		locked(r)
		patch := categoryList([3]any{"legal", "Law", true})
		after := commercial.Settings{RecordVersion: 4, BidCostCategories: []commercial.BidCostCategory{{Key: "legal", Label: "Law", Active: true}}}
		r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(3), patch).Return(after, nil)
		r.log.EXPECT().Append(gomock.Any(), gomock.Cond(func(d evidence.Draft) bool {
			hash, _ := after.ValueHash(commercial.SettingBidCostCategories)
			return d.EntryType == commercial.EntrySettingChanged && d.Payload["setting"] == commercial.SettingBidCostCategories &&
				d.Payload["record_version"] == int64(4) && d.Payload["value_sha256"] == hash
		})).Return(evidence.Entry{}, nil)

		got, err := r.svc.Update(context.Background(), r.admin, 3, patch)

		require.NoError(t, err)
		assert.Equal(t, after.BidCostCategories, got.BidCostCategories)
	})
	t.Run("an equal list changes nothing and appends nothing", func(t *testing.T) {
		r := newSettingsRig(t)
		locked(r)
		got, err := r.svc.Update(context.Background(), r.admin, 3, categoryList([3]any{"legal", " Legal ", true}))
		require.NoError(t, err)
		assert.EqualValues(t, 3, got.RecordVersion)
	})
	t.Run("a patch without the list keeps it and is not judged on it", func(t *testing.T) {
		r := newSettingsRig(t)
		locked(r)
		days := 45
		patch := commercial.SettingsPatch{HandoverHoldDays: &days}
		r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(3), patch).Return(
			commercial.Settings{RecordVersion: 4, HandoverHoldDays: 45, BidCostCategories: stored.BidCostCategories}, nil)
		r.log.EXPECT().Append(gomock.Any(), settingChangedFor(r.admin.TenantID)).Return(evidence.Entry{}, nil)

		got, err := r.svc.Update(context.Background(), r.admin, 3, patch)

		require.NoError(t, err)
		assert.Equal(t, stored.BidCostCategories, got.BidCostCategories)
	})
	t.Run("the standard keys are the bid cost module's own list", func(t *testing.T) {
		keys := make([]string, 0, len(lifecycle.StandardBidCostCategories))
		for _, c := range lifecycle.StandardBidCostCategories {
			keys = append(keys, string(c))
		}
		assert.Equal(t, keys, standardBidCostKeys())
	})
}

func settingChangedFor(tenant uuid.UUID) gomock.Matcher {
	return gomock.Cond(func(d evidence.Draft) bool {
		return d.TenantID == tenant && d.ChainKey == tenant && d.EntryType == commercial.EntrySettingChanged && d.Actor.Kind == evidence.ActorPerson
	})
}

func waiverPatch(rule bool, reason *string) commercial.SettingsPatch {
	return commercial.SettingsPatch{TwoPersonRule: &rule, TwoPersonRuleOffReason: reason}
}

func waiverFieldNames(t *testing.T, err error) []string {
	t.Helper()
	assertCode(t, err, errcode.SettingOutOfRange)
	e, _ := errcode.As(err)
	var names []string
	for _, f := range e.Fields {
		names = append(names, f.Field)
	}
	return names
}

func TestSettingsUpdateRefusesAWaiverReasonThatBreaksTheRules(t *testing.T) {
	why := "the second reviewer is on leave"
	cases := []struct {
		name   string
		ruleOn bool
		patch  commercial.SettingsPatch
		// readsRow is true when the patch sets the rule false, which only the locked row can judge.
		readsRow bool
	}{
		{name: "a switch-off without a reason", ruleOn: true, patch: waiverPatch(false, nil), readsRow: true},
		{name: "a switch-off with an empty reason", ruleOn: true, patch: waiverPatch(false, new("")), readsRow: true},
		{name: "a rule already off, set false again with a reason", ruleOn: false, patch: waiverPatch(false, &why), readsRow: true},
		{name: "a reason in a patch that sets the rule on", ruleOn: false, patch: waiverPatch(true, &why)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newWaiverRig(t)
			// A switch-off sealed before the transaction is dropped when the locked row shows the rule already off.
			r.watchCrypto("{}")
			if tc.readsRow {
				r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
				r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 9, TwoPersonRule: tc.ruleOn}, nil)
			}
			// No waiver, update or evidence expectation: a refused patch writes nothing. The version 1 sent against the stored
			// version 9 is not reached, so the answer is the range failure and not a conflict (§7.6.14 step 3).
			_, err := r.svc.Update(context.Background(), r.admin, 1, tc.patch)

			assert.Equal(t, []string{commercial.FieldTwoPersonRuleOffReason}, waiverFieldNames(t, err))
		})
	}
}

func TestSettingsUpdateRefusesAnOutOfRangeValueBeforeComparingTheVersion(t *testing.T) {
	r := newWaiverRig(t)
	// No store expectation: the range check runs before the transaction opens, so the stale version 1 sent against any
	// stored version is never compared (§7.6.14 step 3).
	_, err := r.svc.Update(context.Background(), r.admin, 1, commercial.SettingsPatch{WonReviewDays: new(0)})

	assert.Equal(t, []string{commercial.SettingWonReviewDays}, waiverFieldNames(t, err))
	assert.Zero(t, r.commits)
}

func TestSettingsUpdateNamesTheReasonBesideAnotherFailingSetting(t *testing.T) {
	r := newWaiverRig(t)
	r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
	r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 2, TwoPersonRule: true}, nil)
	patch := commercial.SettingsPatch{TwoPersonRule: new(false), HandoverHoldDays: new(0)}

	_, err := r.svc.Update(context.Background(), r.admin, 2, patch)

	assert.Equal(t, []string{commercial.SettingHandoverHoldDays, commercial.FieldTwoPersonRuleOffReason}, waiverFieldNames(t, err))
}

func TestSettingsUpdateSwitchOffOpensAWaiver(t *testing.T) {
	r := newWaiverRig(t)
	reason := "the second reviewer is on leave"
	r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
	r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 2, TwoPersonRule: true}, nil)
	r.crypto.EXPECT().Encrypt(gomock.Any(), r.admin.TenantID, "two_person_rule_waiver", r.waiverID, []byte(`{"reason":"`+reason+`"}`)).
		Return("vault:v1:sealed", nil)
	r.store.EXPECT().OpenWaiver(gomock.Any(), commercial.Waiver{ID: r.waiverID, TenantID: r.admin.TenantID, SwitchedOffAt: r.at,
		SwitchedOffBy: r.admin.UserID, Protected: "vault:v1:sealed"}).Return(nil)
	r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(2), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ int64, p commercial.SettingsPatch) (commercial.Settings, error) {
			require.NotNil(t, p.WaiverID)
			assert.Equal(t, r.waiverID, *p.WaiverID, "the settings row names the new waiver")
			assert.False(t, p.ClearWaiver)
			return commercial.Settings{RecordVersion: 3, TwoPersonRuleWaiverID: p.WaiverID}, nil
		})
	r.log.EXPECT().Append(gomock.Any(), settingChangedFor(r.admin.TenantID)).Return(evidence.Entry{}, nil)
	// No Waiver or Decrypt expectation: the answer carries the reason of the patch.

	got, err := r.svc.Update(context.Background(), r.admin, 2, waiverPatch(false, &reason))

	require.NoError(t, err)
	require.NotNil(t, got.TwoPersonRuleOffReason)
	assert.Equal(t, reason, *got.TwoPersonRuleOffReason, "the Tenant Admin's answer shows the reason")
}

func TestSettingsUpdateStopsWhenTheWaiverCannotBeOpened(t *testing.T) {
	down := errors.New("database down")
	cases := []struct {
		name string
		// opensRow is true when the transaction is reached; a reason that cannot be sealed stops before it.
		opensRow bool
		wire     func(r *waiverRig)
	}{
		{name: "the reason cannot be sealed", wire: func(r *waiverRig) {
			r.crypto.EXPECT().Encrypt(gomock.Any(), r.admin.TenantID, "two_person_rule_waiver", r.waiverID, []byte(`{"reason":"a reason"}`)).Return("", down)
		}},
		{name: "the waiver cannot be inserted", opensRow: true, wire: func(r *waiverRig) {
			r.crypto.EXPECT().Encrypt(gomock.Any(), r.admin.TenantID, "two_person_rule_waiver", r.waiverID, []byte(`{"reason":"a reason"}`)).
				Return("vault:v1:sealed", nil)
			r.store.EXPECT().OpenWaiver(gomock.Any(), commercial.Waiver{ID: r.waiverID, TenantID: r.admin.TenantID, SwitchedOffAt: r.at,
				SwitchedOffBy: r.admin.UserID, Protected: "vault:v1:sealed"}).Return(down)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newWaiverRig(t)
			if tc.opensRow {
				r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
				r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 2, TwoPersonRule: true}, nil)
			}
			tc.wire(r)
			// No UpdateScalars expectation: the row is not switched while its waiver is missing.
			_, err := r.svc.Update(context.Background(), r.admin, 2, waiverPatch(false, new("a reason")))

			assert.ErrorIs(t, err, down)
		})
	}
}

func TestSettingsUpdateSwitchOnClosesTheOpenWaiver(t *testing.T) {
	r := newWaiverRig(t)
	open := uuid.New()
	r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
	r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(
		commercial.Settings{RecordVersion: 3, TwoPersonRule: false, TwoPersonRuleWaiverID: &open}, nil)
	r.store.EXPECT().CloseWaiver(gomock.Any(), r.admin.TenantID, open, r.at).Return(nil)
	r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(3), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ int64, p commercial.SettingsPatch) (commercial.Settings, error) {
			assert.True(t, p.ClearWaiver, "the settings row drops its waiver")
			assert.Nil(t, p.WaiverID)
			return commercial.Settings{RecordVersion: 4, TwoPersonRule: true}, nil
		})
	r.log.EXPECT().Append(gomock.Any(), settingChangedFor(r.admin.TenantID)).Return(evidence.Entry{}, nil)

	got, err := r.svc.Update(context.Background(), r.admin, 3, waiverPatch(true, nil))

	require.NoError(t, err)
	assert.True(t, got.TwoPersonRule)
	assert.Nil(t, got.TwoPersonRuleOffReason, "no waiver is open, so no reason is shown")
}

func TestSettingsUpdateSwitchOnStopsWhenTheWaiverCannotBeClosed(t *testing.T) {
	r := newWaiverRig(t)
	open := uuid.New()
	r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
	r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(
		commercial.Settings{RecordVersion: 3, TwoPersonRuleWaiverID: &open}, nil)
	r.store.EXPECT().CloseWaiver(gomock.Any(), r.admin.TenantID, open, r.at).Return(commercial.ErrNotFound)

	_, err := r.svc.Update(context.Background(), r.admin, 3, waiverPatch(true, nil))

	assertCode(t, err, errcode.OptimisticLockConflict)
}

func TestSettingsGetShowsTheOpenWaiverReasonToATenantAdminOnly(t *testing.T) {
	open := uuid.New()
	stored := commercial.Settings{RecordVersion: 3, TwoPersonRuleWaiverID: &open}
	cases := []struct {
		name       string
		roles      []string
		plain      string
		wantReason *string
	}{
		{name: "a Tenant Admin", roles: []string{identity.RoleTenantAdmin}, plain: `{"reason":"on leave"}`, wantReason: new("on leave")},
		{name: "a Tenant Owner", roles: []string{identity.RoleTenantOwner}, plain: `{"reason":"on leave"}`, wantReason: new("on leave")},
		{name: "a Tenant Admin reading a waiver an erasure replaced with a tombstone", roles: []string{identity.RoleTenantAdmin},
			plain: `{"erased_at":"2026-12-10T10:00:00Z","erasure_request_id":"r1"}`},
		{name: "a Tender Admin", roles: []string{identity.RoleTenderAdmin}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newWaiverRig(t)
			reader := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: tc.roles}
			r.store.EXPECT().Ensure(gomock.Any(), reader.TenantID).Return(nil)
			r.store.EXPECT().Settings(gomock.Any(), reader.TenantID).Return(stored, nil)
			if tc.plain != "" {
				r.store.EXPECT().Waiver(gomock.Any(), reader.TenantID, open).Return(commercial.Waiver{ID: open, Protected: "vault:v1:sealed"}, nil)
				r.crypto.EXPECT().Decrypt(gomock.Any(), reader.TenantID, []port.Protected{{Table: "two_person_rule_waiver", RowID: open, Ciphertext: "vault:v1:sealed"}}).
					Return([][]byte{[]byte(tc.plain)}, nil)
			}
			// A Tender Admin has no Waiver or Decrypt expectation: the reason is not read for it.
			got, err := r.svc.Get(context.Background(), reader)

			require.NoError(t, err)
			assert.Equal(t, tc.wantReason, got.TwoPersonRuleOffReason)
		})
	}
}

func TestSettingsGetFailsWhenTheWaiverReasonCannotBeRead(t *testing.T) {
	down := errors.New("key service down")
	open := uuid.New()
	cases := []struct {
		name string
		wire func(r *waiverRig)
	}{
		{name: "the waiver cannot be read", wire: func(r *waiverRig) {
			r.store.EXPECT().Waiver(gomock.Any(), r.admin.TenantID, open).Return(commercial.Waiver{}, down)
		}},
		{name: "the reason cannot be decrypted", wire: func(r *waiverRig) {
			r.store.EXPECT().Waiver(gomock.Any(), r.admin.TenantID, open).Return(commercial.Waiver{ID: open, Protected: "vault:v1:sealed"}, nil)
			r.crypto.EXPECT().Decrypt(gomock.Any(), r.admin.TenantID, []port.Protected{
				{Table: "two_person_rule_waiver", RowID: open, Ciphertext: "vault:v1:sealed"}}).Return(nil, down)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newWaiverRig(t)
			r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
			r.store.EXPECT().Settings(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{TwoPersonRuleWaiverID: &open}, nil)
			tc.wire(r)

			_, err := r.svc.Get(context.Background(), r.admin)

			assert.ErrorIs(t, err, down)
		})
	}
}

// waiverDecryptDown makes the key service fail for the sealed reason of the open waiver, however often it is asked.
func waiverDecryptDown(r *waiverRig, open uuid.UUID, down error) {
	r.store.EXPECT().Waiver(gomock.Any(), r.admin.TenantID, open).Return(commercial.Waiver{ID: open, Protected: "vault:v1:sealed"}, nil).AnyTimes()
	r.crypto.EXPECT().Decrypt(gomock.Any(), r.admin.TenantID, []port.Protected{
		{Table: "two_person_rule_waiver", RowID: open, Ciphertext: "vault:v1:sealed"}}).Return(nil, down).AnyTimes()
}

func TestSettingsPositionsAnswersWhileTheWaiverReasonCannotBeDecrypted(t *testing.T) {
	r := newWaiverRig(t)
	open := uuid.New()
	positions := []commercial.ContractPosition{{FieldKey: "payment_terms_days", Direction: commercial.DirectionAtMost, AcceptedBound: 60}}
	r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
	r.store.EXPECT().Settings(gomock.Any(), r.admin.TenantID).Return(
		commercial.Settings{RecordVersion: 3, TwoPersonRuleWaiverID: &open, ContractPositions: positions}, nil)
	waiverDecryptDown(r, open, errors.New("key service down"))

	got, err := r.svc.Positions(context.Background(), r.admin)

	require.NoError(t, err, "the positions answer never shows the reason, so it never reads it")
	assert.Equal(t, positions, got.ContractPositions)
	assert.Nil(t, got.TwoPersonRuleOffReason)
}

func TestSettingsUpdateSwitchOffAnswersTheReasonItStoredWithoutDecrypting(t *testing.T) {
	r := newWaiverRig(t)
	reason := "the second reviewer is on leave"
	r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
	r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 2, TwoPersonRule: true}, nil)
	r.crypto.EXPECT().Encrypt(gomock.Any(), r.admin.TenantID, "two_person_rule_waiver", r.waiverID, []byte(`{"reason":"`+reason+`"}`)).
		Return("vault:v1:sealed", nil)
	r.store.EXPECT().OpenWaiver(gomock.Any(), commercial.Waiver{ID: r.waiverID, TenantID: r.admin.TenantID, SwitchedOffAt: r.at,
		SwitchedOffBy: r.admin.UserID, Protected: "vault:v1:sealed"}).Return(nil)
	r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(2), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ int64, p commercial.SettingsPatch) (commercial.Settings, error) {
			return commercial.Settings{RecordVersion: 3, TwoPersonRuleWaiverID: p.WaiverID}, nil
		})
	r.log.EXPECT().Append(gomock.Any(), settingChangedFor(r.admin.TenantID)).Return(evidence.Entry{}, nil)
	waiverDecryptDown(r, r.waiverID, errors.New("key service down"))

	got, err := r.svc.Update(context.Background(), r.admin, 2, waiverPatch(false, &reason))

	require.NoError(t, err, "a failing key service cannot fail a write that is stored")
	require.NotNil(t, got.TwoPersonRuleOffReason)
	assert.Equal(t, reason, *got.TwoPersonRuleOffReason, "the answer carries the reason of the patch")
	assert.Equal(t, 1, r.commits)
}

func TestSettingsUpdateOfAnotherSettingAnswersWithoutTheReasonWhenItCannotBeDecryptedAfterTheCommit(t *testing.T) {
	down := errors.New("key service down")
	r := newWaiverRig(t)
	open := uuid.New()
	stored := commercial.Settings{RecordVersion: 3, TwoPersonRule: false, TwoPersonRuleWaiverID: &open}
	r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
	r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(stored, nil)
	r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(3), gomock.Cond(func(p commercial.SettingsPatch) bool {
		return p.HandoverHoldDays != nil && *p.HandoverHoldDays == 7 && p.WaiverID == nil && !p.ClearWaiver
	})).Return(
		commercial.Settings{RecordVersion: 4, HandoverHoldDays: 7, TwoPersonRuleWaiverID: &open}, nil).AnyTimes()
	r.log.EXPECT().Append(gomock.Any(), settingChangedFor(r.admin.TenantID)).Return(evidence.Entry{}, nil).AnyTimes()
	waiverDecryptDown(r, open, down)

	var warned map[string]any
	r.logger.EXPECT().Warn(gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, fields map[string]any) { warned = fields })

	got, err := r.svc.Update(context.Background(), r.admin, 3, commercial.SettingsPatch{HandoverHoldDays: new(7)})

	require.NoError(t, err, "the write is stored, so the answer is not an error")
	assert.Equal(t, 7, got.HandoverHoldDays)
	assert.Nil(t, got.TwoPersonRuleOffReason, "the reason is left out")
	assert.Equal(t, map[string]any{"tenant_id": r.admin.TenantID, "error": down.Error()}, warned, "the warning names the tenant and the error, never the reason")
	assert.Equal(t, 1, r.commits, "the reason is read after the commit, so the stored write stands")
}

func TestSettingsUpdateCallsTheKeyServiceOutsideTheTransaction(t *testing.T) {
	open := uuid.New()
	withWaiver := func(r *waiverRig) {
		r.store.EXPECT().Waiver(gomock.Any(), r.admin.TenantID, open).Return(commercial.Waiver{ID: open, Protected: "vault:v1:sealed"}, nil)
	}
	cases := []struct {
		name   string
		stored commercial.Settings
		patch  commercial.SettingsPatch
		wire   func(r *waiverRig)
		reason string
	}{
		{name: "a switch-off seals its reason", stored: commercial.Settings{RecordVersion: 2, TwoPersonRule: true},
			patch: waiverPatch(false, new("on leave")), reason: "on leave", wire: func(r *waiverRig) {
				r.store.EXPECT().OpenWaiver(gomock.Any(), gomock.Any()).Return(nil)
				r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(2), gomock.Any()).Return(commercial.Settings{RecordVersion: 3, TwoPersonRuleWaiverID: &r.waiverID}, nil)
			}},
		{name: "a patch that changes nothing shows the reason", stored: commercial.Settings{RecordVersion: 2, HandoverHoldDays: 7, TwoPersonRuleWaiverID: &open},
			patch: commercial.SettingsPatch{HandoverHoldDays: new(7)}, reason: "on leave", wire: withWaiver},
		{name: "an ordinary change shows the reason", stored: commercial.Settings{RecordVersion: 2, HandoverHoldDays: 5, TwoPersonRuleWaiverID: &open},
			patch: commercial.SettingsPatch{HandoverHoldDays: new(7)}, reason: "on leave", wire: func(r *waiverRig) {
				withWaiver(r)
				r.store.EXPECT().UpdateScalars(gomock.Any(), r.admin.TenantID, int64(2), gomock.Any()).Return(
					commercial.Settings{RecordVersion: 3, HandoverHoldDays: 7, TwoPersonRuleWaiverID: &open}, nil)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newWaiverRig(t)
			r.watchCrypto(`{"reason":"on leave"}`)
			r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
			r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(tc.stored, nil)
			r.log.EXPECT().Append(gomock.Any(), settingChangedFor(r.admin.TenantID)).Return(evidence.Entry{}, nil).AnyTimes()
			tc.wire(r)

			got, err := r.svc.Update(context.Background(), r.admin, 2, tc.patch)

			require.NoError(t, err)
			require.NotNil(t, got.TwoPersonRuleOffReason)
			assert.Equal(t, tc.reason, *got.TwoPersonRuleOffReason)
			assert.Empty(t, r.cryptoInTx, "no key service call runs inside the transaction")
			assert.Equal(t, 1, r.commits)
		})
	}
}

func TestSettingsUpdateDropsTheSealedReasonWhenTheRuleIsAlreadyOff(t *testing.T) {
	r := newWaiverRig(t)
	r.watchCrypto(`{}`)
	r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
	r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 2}, nil)

	_, err := r.svc.Update(context.Background(), r.admin, 2, waiverPatch(false, new("on leave")))

	assert.Equal(t, []string{commercial.FieldTwoPersonRuleOffReason}, waiverFieldNames(t, err))
	assert.Empty(t, r.cryptoInTx)
}
