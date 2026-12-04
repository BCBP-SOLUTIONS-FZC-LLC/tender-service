package commercial

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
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
}
