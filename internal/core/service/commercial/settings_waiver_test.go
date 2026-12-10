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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
)

// waiverRig is the settings service with a crypto mock, a fixed clock and a fixed waiver id.
type waiverRig struct {
	*settingsRig
	crypto   *mocks.MockEncrypter
	waiverID uuid.UUID
	at       time.Time
	// commits counts the transactions that ended without an error, which a real one commits.
	commits int
}

func newWaiverRig(t *testing.T) *waiverRig {
	t.Helper()
	r := newSettingsRig(t)
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	w := &waiverRig{settingsRig: r, crypto: mocks.NewMockEncrypter(ctrl), waiverID: uuid.New(), at: time.Date(2026, 12, 10, 9, 30, 0, 0, time.UTC)}
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error {
			err := fn(ctx)
			if err == nil {
				w.commits++
			}
			return err
		}).AnyTimes()
	r.svc = NewSettings(SettingsDeps{Tx: tx, Store: r.store, Tenders: r.tenders, Profiles: r.profiles, Evidence: r.log, Crypto: w.crypto})
	r.svc.now, r.svc.newID = func() time.Time { return w.at }, func() uuid.UUID { return w.waiverID }
	return w
}

// settingChangedFor matches the evidence entry of a setting change by the tenant's person.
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
		wire func(r *waiverRig)
	}{
		{name: "the reason cannot be sealed", wire: func(r *waiverRig) {
			r.crypto.EXPECT().Encrypt(gomock.Any(), r.admin.TenantID, "two_person_rule_waiver", r.waiverID, []byte(`{"reason":"a reason"}`)).Return("", down)
		}},
		{name: "the waiver cannot be inserted", wire: func(r *waiverRig) {
			r.crypto.EXPECT().Encrypt(gomock.Any(), r.admin.TenantID, "two_person_rule_waiver", r.waiverID, []byte(`{"reason":"a reason"}`)).
				Return("vault:v1:sealed", nil)
			r.store.EXPECT().OpenWaiver(gomock.Any(), commercial.Waiver{ID: r.waiverID, TenantID: r.admin.TenantID, SwitchedOffAt: r.at,
				SwitchedOffBy: r.admin.UserID, Protected: "vault:v1:sealed"}).Return(down)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newWaiverRig(t)
			r.store.EXPECT().Ensure(gomock.Any(), r.admin.TenantID).Return(nil)
			r.store.EXPECT().SettingsForUpdate(gomock.Any(), r.admin.TenantID).Return(commercial.Settings{RecordVersion: 2, TwoPersonRule: true}, nil)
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

func TestSettingsUpdateOfAnotherSettingRollsBackWhenTheOpenWaiverReasonCannotBeDecrypted(t *testing.T) {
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

	_, err := r.svc.Update(context.Background(), r.admin, 3, commercial.SettingsPatch{HandoverHoldDays: new(7)})

	assert.ErrorIs(t, err, down)
	assert.Equal(t, 0, r.commits, "the reason is read before the commit, so the failure ends the transaction with an error")
}
