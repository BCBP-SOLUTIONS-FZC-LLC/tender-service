package sealing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	sealingmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/sealing"
)

// repeatApproval is a decision with three slots: the caller filled the first, the second is open to the board and the
// third to legal.
type repeatApproval struct {
	svc      *Decisions
	store    *sealingmocks.MockDecisionStore
	caller   identity.Identity
	decision sealing.Decision
	filled   uuid.UUID
	board    uuid.UUID
	legal    uuid.UUID
}

func newRepeatApproval(t *testing.T) *repeatApproval {
	t.Helper()
	store := sealingmocks.NewMockDecisionStore(gomock.NewController(t))
	role := func(r string) *string { return &r }
	caller := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{"board"}}
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := &repeatApproval{
		svc: NewDecisions(DecisionDeps{Store: store}), store: store, caller: caller,
		filled: uuid.MustParse("00000000-0000-7000-8000-000000000001"),
		board:  uuid.MustParse("00000000-0000-7000-8000-000000000002"),
		legal:  uuid.MustParse("00000000-0000-7000-8000-000000000003"),
	}
	a.decision = sealing.Decision{ID: uuid.New(), TenantID: caller.TenantID, TenderID: uuid.New(), State: sealing.DecisionAwaiting,
		RecordVersion: 1, AccountableID: uuid.New(), Slots: []sealing.Slot{
			{ID: a.filled, ApproverRole: role("board"), ApprovedBy: &caller.UserID, ApprovedAt: &at, AuthTime: &at},
			{ID: a.board, ApproverRole: role("board")},
			{ID: a.legal, ApproverRole: role("legal")},
		}}
	return a
}

func (a *repeatApproval) prepare(slot *uuid.UUID) (approval, error) {
	a.store.EXPECT().Decision(gomock.Any(), a.caller.TenantID, a.decision.ID).Return(a.decision, nil)
	return a.svc.prepareApproval(context.Background(), a.caller, a.decision.TenderID, a.decision.ID, slot, 1, time.Date(2026, 12, 1, 9, 5, 0, 0, time.UTC))
}

func TestApprovalsPrepare_RepeatApproverWithSettingOff_RefusesWithApproverAlreadyActed(t *testing.T) {
	t.Parallel()
	for name, named := range map[string]bool{"no slot named": false, "an open slot named": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newRepeatApproval(t)
			a.store.EXPECT().LimitSettings(gomock.Any(), a.caller.TenantID).Return(sealing.LimitSettings{SingleSeniorApprover: false}, nil)
			var slot *uuid.UUID
			if named {
				slot = &a.board
			}

			_, err := a.prepare(slot)

			assert.ErrorIs(t, err, errcode.New(errcode.ApproverAlreadyActed, ""))
		})
	}
}

func TestApprovalsPrepare_RepeatApproverWithSettingOn_FillsTheSlotAndWarns(t *testing.T) {
	t.Parallel()
	a := newRepeatApproval(t)
	a.store.EXPECT().LimitSettings(gomock.Any(), a.caller.TenantID).Return(sealing.LimitSettings{SingleSeniorApprover: true}, nil)

	got, err := a.prepare(nil)

	require.NoError(t, err)
	assert.Equal(t, a.board, got.slot.ID, "the open slot with the lowest id the caller matches")
	assert.Equal(t, []string{sealing.WarnSamePersonMultipleSlots}, got.slot.Warnings)
	assert.Equal(t, []string{sealing.WarnSamePersonMultipleSlots}, got.d.Slots[1].Warnings, "the decision the seal covers carries the warning")
}

func TestApprovalsPrepare_SettingReadFails_AnswersTheFailureAndFillsNothing(t *testing.T) {
	t.Parallel()
	a := newRepeatApproval(t)
	down := errors.New("database timeout")
	a.store.EXPECT().LimitSettings(gomock.Any(), a.caller.TenantID).Return(sealing.LimitSettings{}, down)

	_, err := a.prepare(nil)

	assert.ErrorIs(t, err, down)
}

func TestApprovalsPrepare_CallerWhoFilledNoSlot_ReadsNoSetting(t *testing.T) {
	t.Parallel()
	a := newRepeatApproval(t)
	other := uuid.New()
	a.decision.Slots[0].ApprovedBy = &other

	got, err := a.prepare(nil)

	require.NoError(t, err, "a strict store fails the test when the setting is read")
	assert.Empty(t, got.slot.Warnings)
}

func TestApprovalsPrepare_RepeatApproverWhoCannotFillTheSlot_GetsTheSlotRefusalFirst(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		slot func(a *repeatApproval) *uuid.UUID
		want errcode.Code
	}{
		{"a named slot the caller does not match", func(a *repeatApproval) *uuid.UUID { return &a.legal }, errcode.NotAnApprover},
		{"a named slot that is filled", func(a *repeatApproval) *uuid.UUID { return &a.filled }, errcode.ApprovalSlotFilled},
		{"no slot named and none the caller matches", func(a *repeatApproval) *uuid.UUID {
			legal := "legal"
			a.decision.Slots[1].ApproverRole = &legal
			return nil
		}, errcode.NotAnApprover},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newRepeatApproval(t)
			slot := tc.slot(a)

			_, err := a.prepare(slot)

			assert.ErrorIs(t, err, errcode.New(tc.want, ""), "a strict store fails the test when the setting is read")
		})
	}
}
