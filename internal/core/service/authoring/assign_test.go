package authoring

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// assignEnv wires Assign over strict fakes: a call a case does not expect fails the test. The caller is a Tender Admin.
type assignEnv struct {
	svc         *Authoring
	store       *authoringmocks.MockStore
	reads       *authoringmocks.MockReadStore
	tenders     *lifecyclemocks.MockTenderAccess
	grants      *mocks.MockGrants
	members     *mocks.MockMemberships
	evidence    *mocks.MockEvidenceLog
	outbox      *mocks.MockOutbox
	tender      lifecycle.Tender
	deliverable authoring.Deliverable
	caller      identity.Identity
	owner       uuid.UUID
	due         time.Time
	now         time.Time
}

func newAssignEnv(t *testing.T) *assignEnv {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	tenant := uuid.New()
	e := &assignEnv{
		store: authoringmocks.NewMockStore(ctrl), reads: authoringmocks.NewMockReadStore(ctrl),
		tenders: lifecyclemocks.NewMockTenderAccess(ctrl), grants: mocks.NewMockGrants(ctrl), members: mocks.NewMockMemberships(ctrl),
		evidence: mocks.NewMockEvidenceLog(ctrl), outbox: mocks.NewMockOutbox(ctrl),
		tender: lifecycle.Tender{ID: uuid.New(), TenantID: tenant, State: lifecycle.StateActive},
		caller: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}, RequestID: "req-assign"},
		owner:  uuid.New(),
		due:    time.Date(2026, 7, 1, 14, 0, 0, 0, time.UTC),
		now:    time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
	}
	e.deliverable = authoring.Deliverable{
		ID: uuid.New(), TenantID: tenant, TenderID: e.tender.ID, StageID: uuid.New(), OwningDepartmentID: uuid.New(),
		State: authoring.DeliverableInPreparation, RecordVersion: 3,
	}
	e.svc = New(Deps{
		Tx: tx, Store: e.store, Reads: e.reads, Tenders: e.tenders, Grants: e.grants, Memberships: e.members,
		Evidence: e.evidence, Outbox: e.outbox, Writes: write.NewRunner(tx, mocks.NewMockIdempotencyStore(ctrl)),
	})
	e.svc.now = func() time.Time { return e.now }
	return e
}

func (e *assignEnv) loads() {
	e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender.ID, access.LevelEdit, true).Return(e.tender, nil)
	e.reads.EXPECT().Deliverable(gomock.Any(), e.tender.TenantID, e.tender.ID, e.deliverable.ID).Return(e.deliverable, nil)
}

// works answers the Tender's working departments and whether the owner is in one of them.
func (e *assignEnv) works(member bool) {
	other := uuid.New()
	e.tenders.EXPECT().WorkingDepartments(gomock.Any(), e.tender.TenantID, e.tender.ID).Return([]uuid.UUID{other, e.deliverable.OwningDepartmentID}, nil)
	e.members.EXPECT().InAny(gomock.Any(), e.tender.TenantID, e.owner, []uuid.UUID{e.deliverable.OwningDepartmentID, other}).Return(member, nil)
}

func (e *assignEnv) locks(d authoring.Deliverable) {
	e.tenders.EXPECT().Lock(gomock.Any(), e.tender.TenantID, e.tender.ID).Return(e.tender, nil)
	e.store.EXPECT().LockDeliverable(gomock.Any(), e.tender.TenantID, e.tender.ID, d.ID).Return(d, nil)
}

// writes answers the row write, the evidence entry and the event, and keeps the last two.
func (e *assignEnv) writes(entry *evidence.Draft, event *port.Event) {
	e.store.EXPECT().Assign(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d authoring.Deliverable) (authoring.Deliverable, error) {
		d.RecordVersion++
		return d, nil
	})
	e.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		*entry = d
		return evidence.Entry{Seq: 9}, nil
	})
	e.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, ev port.Event) error {
		*event = ev
		return nil
	})
}

func (e *assignEnv) edit() authoring.Assignment {
	return authoring.Assignment{
		Owner: authoring.OptionalID{Set: true, Value: &e.owner}, Due: authoring.OptionalTime{Set: true, Value: &e.due}, RecordVersion: 3,
	}
}

func (e *assignEnv) assign(a authoring.Assignment) (authoring.Deliverable, error) {
	return e.svc.Assign(context.Background(), e.caller, e.tender.ID, e.deliverable.ID, a)
}

func codeOf(t *testing.T, err error) errcode.Code {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	return e.Code
}

func TestAssignRecordsTheOwnerAndDueDateWithOneEntryAndOneEvent(t *testing.T) {
	e := newAssignEnv(t)
	e.loads()
	e.works(true)
	e.locks(e.deliverable)
	var entry evidence.Draft
	var event port.Event
	e.writes(&entry, &event)

	d, err := e.assign(e.edit())

	require.NoError(t, err)
	assert.Equal(t, &e.owner, d.OwnerUserID)
	assert.Equal(t, &e.due, d.DueAt)
	assert.Equal(t, authoring.EntryAssigned, entry.EntryType)
	assert.Equal(t, evidence.ActorPerson, entry.Actor.Kind)
	assert.Equal(t, map[string]any{
		"deliverable_id": e.deliverable.ID, "from_owner_user_id": nil, "to_owner_user_id": e.owner.String(),
		"due_at": "2026-07-01T14:00:00Z", "cause": authoring.CauseEdited,
	}, entry.Payload)
	assert.Equal(t, authoring.EventDeliverableChanged, event.Type)
	payload := event.Payload.(map[string]any)
	assert.Equal(t, e.owner.String(), payload["owner_user_id"])
	assert.Equal(t, "2026-07-01T14:00:00Z", payload["due_at"])
	assert.Equal(t, int64(9), payload["chain_seq"])
}

func TestAssignKeepsTheFieldTheEditDoesNotName(t *testing.T) {
	e := newAssignEnv(t)
	e.deliverable.OwnerUserID = &e.owner
	e.loads()
	e.locks(e.deliverable)
	var entry evidence.Draft
	var event port.Event
	e.writes(&entry, &event)

	d, err := e.assign(authoring.Assignment{Due: authoring.OptionalTime{Set: true, Value: &e.due}, RecordVersion: 3})

	require.NoError(t, err, "an owner that stays is not checked again")
	assert.Equal(t, &e.owner, d.OwnerUserID)
	assert.Equal(t, &e.due, d.DueAt)
}

func TestAssignClearsTheOwnerWithoutAMembershipCheck(t *testing.T) {
	e := newAssignEnv(t)
	e.deliverable.OwnerUserID = &e.owner
	e.loads()
	e.locks(e.deliverable)
	var entry evidence.Draft
	var event port.Event
	e.writes(&entry, &event)

	d, err := e.assign(authoring.Assignment{Owner: authoring.OptionalID{Set: true}, RecordVersion: 3})

	require.NoError(t, err)
	assert.Nil(t, d.OwnerUserID)
	assert.Equal(t, e.owner.String(), entry.Payload["from_owner_user_id"])
	assert.Nil(t, event.Payload.(map[string]any)["owner_user_id"])
}

func TestAssignWithNothingToChangeWritesNothing(t *testing.T) {
	e := newAssignEnv(t)
	due := e.due.In(time.FixedZone("GST", 4*60*60))
	e.deliverable.OwnerUserID, e.deliverable.DueAt = new(e.owner), &due
	e.loads()
	e.locks(e.deliverable)

	d, err := e.assign(e.edit())

	require.NoError(t, err)
	assert.Equal(t, int64(3), d.RecordVersion)
}

func TestAssignIsForTenderAdminsAndTheOwningDepartmentsReviewers(t *testing.T) {
	cases := []struct {
		name    string
		level   identity.Level
		elsew   bool
		allowed bool
	}{
		{name: "a reviewer of the owning department", level: identity.LevelReviewer, allowed: true},
		{name: "an approver of the owning department", level: identity.LevelApprover, allowed: true},
		{name: "a preparator of the owning department", level: identity.LevelPreparator},
		{name: "an approver of another department", level: identity.LevelApprover, elsew: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAssignEnv(t)
			department := e.deliverable.OwningDepartmentID
			if tc.elsew {
				department = uuid.New()
			}
			e.caller.Roles = nil
			e.caller.Departments = map[uuid.UUID]identity.Level{department: tc.level}
			e.loads()
			if !tc.allowed {
				_, err := e.assign(e.edit())
				assert.Equal(t, errcode.RoleInsufficient, codeOf(t, err))
				return
			}
			e.works(true)
			e.locks(e.deliverable)
			var entry evidence.Draft
			var event port.Event
			e.writes(&entry, &event)
			_, err := e.assign(e.edit())
			assert.NoError(t, err)
		})
	}
}

func TestAssignRefusesAnOwnerOutsideTheWorkingDepartments(t *testing.T) {
	e := newAssignEnv(t)
	e.loads()
	e.works(false)

	_, err := e.assign(e.edit())

	assert.Equal(t, errcode.DeliverableOwnerIneligible, codeOf(t, err))
}

func TestAssignOnARestrictedTenderNeedsAGrantOfTheOwner(t *testing.T) {
	t.Run("an owner with no grant is refused", func(t *testing.T) {
		e := newAssignEnv(t)
		e.tender.Restricted = true
		e.loads()
		e.works(true)
		e.grants.EXPECT().Check(gomock.Any(), e.tender.TenantID, e.tender.ID, e.owner, true).Return(access.Grant{}, nil)

		_, err := e.assign(e.edit())

		assert.Equal(t, errcode.DeliverableOwnerIneligible, codeOf(t, err))
	})
	t.Run("a failed grant check answers its own error", func(t *testing.T) {
		e := newAssignEnv(t)
		e.tender.Restricted = true
		e.loads()
		e.works(true)
		e.grants.EXPECT().Check(gomock.Any(), e.tender.TenantID, e.tender.ID, e.owner, true).Return(access.Grant{}, errcode.New(errcode.TenderACLUnavailable, ""))

		_, err := e.assign(e.edit())

		assert.Equal(t, errcode.TenderACLUnavailable, codeOf(t, err))
	})
}

func TestAssignAnswersTheRefusalOfTheTenderAndAMissingDeliverable(t *testing.T) {
	for _, code := range []errcode.Code{errcode.TenderNotFound, errcode.GrantLevelInsufficient} {
		t.Run("a caller refused with "+code.Name(), func(t *testing.T) {
			e := newAssignEnv(t)
			e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender.ID, access.LevelEdit, true).Return(lifecycle.Tender{}, errcode.New(code, ""))

			_, err := e.assign(e.edit())

			assert.Equal(t, code, codeOf(t, err))
		})
	}
	t.Run("a Deliverable that is not on the Tender", func(t *testing.T) {
		e := newAssignEnv(t)
		e.tenders.EXPECT().Load(gomock.Any(), e.caller, e.tender.ID, access.LevelEdit, true).Return(e.tender, nil)
		e.reads.EXPECT().Deliverable(gomock.Any(), e.tender.TenantID, e.tender.ID, e.deliverable.ID).Return(authoring.Deliverable{}, authoring.ErrNotFound)

		_, err := e.assign(e.edit())

		assert.Equal(t, errcode.DeliverableNotFound, codeOf(t, err))
	})
}

func TestAssignTakesATenderOnHoldAndAnApprovedDeliverable(t *testing.T) {
	cases := map[string]func(e *assignEnv){
		"a Tender on hold":        func(e *assignEnv) { e.tender.State = lifecycle.StateOnHold },
		"an approved Deliverable": func(e *assignEnv) { e.deliverable.State = authoring.DeliverableApproved },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			e := newAssignEnv(t)
			change(e)
			e.loads()
			e.works(true)
			e.locks(e.deliverable)
			e.writes(&evidence.Draft{}, &port.Event{})

			d, err := e.assign(e.edit())

			require.NoError(t, err)
			assert.Equal(t, &e.owner, d.OwnerUserID)
		})
	}
}

func TestAssignRefusesAClosedTenderAnAbandonedDeliverableAndAStaleVersion(t *testing.T) {
	closed := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		change func(e *assignEnv)
		want   errcode.Code
	}{
		{name: "a closed Tender", want: errcode.TenderClosed, change: func(e *assignEnv) { e.tender.TerminalAt = &closed }},
		{name: "an abandoned Deliverable", want: errcode.DeliverableAbandoned, change: func(e *assignEnv) { e.deliverable.State = authoring.DeliverableAbandoned }},
		{name: "a stale version", want: errcode.OptimisticLockConflict, change: func(e *assignEnv) { e.deliverable.RecordVersion = 4 }},
	}
	for _, tc := range cases {
		t.Run(tc.name+" before the owner is checked", func(t *testing.T) {
			e := newAssignEnv(t)
			tc.change(e)
			e.loads()
			_, err := e.assign(e.edit())
			assert.Equal(t, tc.want, codeOf(t, err))
		})
		t.Run(tc.name+" found under the lock", func(t *testing.T) {
			e := newAssignEnv(t)
			e.loads()
			e.works(true)
			tc.change(e)
			e.tenders.EXPECT().Lock(gomock.Any(), e.tender.TenantID, e.tender.ID).Return(e.tender, nil)
			e.store.EXPECT().LockDeliverable(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.deliverable, nil).AnyTimes()
			_, err := e.assign(e.edit())
			assert.Equal(t, tc.want, codeOf(t, err))
		})
	}
}

func TestAssignAnswersAFailedReadOrWrite(t *testing.T) {
	down := errors.New("database down")
	cases := []struct {
		name  string
		setup func(e *assignEnv)
	}{
		{"the Tender read", func(e *assignEnv) {
			e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, down)
		}},
		{"the Deliverable read", func(e *assignEnv) {
			e.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(e.tender, nil)
			e.reads.EXPECT().Deliverable(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(authoring.Deliverable{}, down)
		}},
		{"the working departments", func(e *assignEnv) {
			e.loads()
			e.tenders.EXPECT().WorkingDepartments(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, down)
		}},
		{"the membership check", func(e *assignEnv) {
			e.loads()
			e.tenders.EXPECT().WorkingDepartments(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
			e.members.EXPECT().InAny(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(false, down)
		}},
		{"the Tender lock", func(e *assignEnv) {
			e.loads()
			e.works(true)
			e.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, down)
		}},
		{"the Deliverable lock", func(e *assignEnv) {
			e.loads()
			e.works(true)
			e.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), gomock.Any()).Return(e.tender, nil)
			e.store.EXPECT().LockDeliverable(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(authoring.Deliverable{}, down)
		}},
		{"the row write", func(e *assignEnv) {
			e.loads()
			e.works(true)
			e.locks(e.deliverable)
			e.store.EXPECT().Assign(gomock.Any(), gomock.Any()).Return(authoring.Deliverable{}, down)
		}},
		{"the evidence entry", func(e *assignEnv) {
			e.loads()
			e.works(true)
			e.locks(e.deliverable)
			e.store.EXPECT().Assign(gomock.Any(), gomock.Any()).Return(e.deliverable, nil)
			e.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, down)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAssignEnv(t)
			tc.setup(e)
			_, err := e.assign(e.edit())
			assert.ErrorIs(t, err, down)
		})
	}
}

func TestClearOwnerTakesARemovedMemberOffTheDeliverablesOfOpenTenders(t *testing.T) {
	e := newAssignEnv(t)
	closedTender, at := uuid.New(), e.now
	e.store.EXPECT().OpenTendersOwnedIn(gomock.Any(), e.tender.TenantID, e.owner).Return([]uuid.UUID{closedTender, e.tender.ID}, nil)
	e.tenders.EXPECT().Lock(gomock.Any(), e.tender.TenantID, closedTender).Return(lifecycle.Tender{ID: closedTender, TerminalAt: &at}, nil)
	e.tenders.EXPECT().Lock(gomock.Any(), e.tender.TenantID, e.tender.ID).Return(e.tender, nil)
	e.store.EXPECT().ClearOwner(gomock.Any(), e.tender.TenantID, e.tender.ID, e.owner).Return([]authoring.Deliverable{e.deliverable}, nil)
	var entry evidence.Draft
	e.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		entry = d
		return evidence.Entry{Seq: 4}, nil
	})
	var event port.Event
	e.outbox.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, ev port.Event) error {
		event = ev
		return nil
	})

	require.NoError(t, e.svc.clearOwner(context.Background(), e.tender.TenantID, e.owner), "a Tender that closed meanwhile keeps its record")

	assert.Equal(t, e.tender.ID, entry.ChainKey)
	assert.NotEqual(t, evidence.ActorPerson, entry.Actor.Kind, "the service clears it, no person does")
	assert.Equal(t, authoring.CauseMembershipRevoked, entry.Payload["cause"])
	assert.Equal(t, e.owner.String(), entry.Payload["from_owner_user_id"])
	assert.Nil(t, entry.Payload["to_owner_user_id"])
	assert.Equal(t, authoring.EventDeliverableChanged, event.Type)
}

func TestClearOwnerAnswersAFailure(t *testing.T) {
	down := errors.New("database down")
	cases := []struct {
		name  string
		setup func(e *assignEnv)
	}{
		{"the read of the Tenders", func(e *assignEnv) {
			e.store.EXPECT().OpenTendersOwnedIn(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, down)
		}},
		{"the Tender lock", func(e *assignEnv) {
			e.store.EXPECT().OpenTendersOwnedIn(gomock.Any(), gomock.Any(), gomock.Any()).Return([]uuid.UUID{e.tender.ID}, nil)
			e.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, down)
		}},
		{"the write", func(e *assignEnv) {
			e.store.EXPECT().OpenTendersOwnedIn(gomock.Any(), gomock.Any(), gomock.Any()).Return([]uuid.UUID{e.tender.ID}, nil)
			e.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), gomock.Any()).Return(e.tender, nil)
			e.store.EXPECT().ClearOwner(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, down)
		}},
		{"the evidence entry", func(e *assignEnv) {
			e.store.EXPECT().OpenTendersOwnedIn(gomock.Any(), gomock.Any(), gomock.Any()).Return([]uuid.UUID{e.tender.ID}, nil)
			e.tenders.EXPECT().Lock(gomock.Any(), gomock.Any(), gomock.Any()).Return(e.tender, nil)
			e.store.EXPECT().ClearOwner(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]authoring.Deliverable{e.deliverable}, nil)
			e.evidence.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{}, down)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAssignEnv(t)
			tc.setup(e)
			assert.ErrorIs(t, e.svc.clearOwner(context.Background(), e.tender.TenantID, e.owner), down)
		})
	}
}
