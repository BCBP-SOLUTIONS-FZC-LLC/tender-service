package authoring

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	authoringmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/authoring"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// closedUnderLock is a Register write whose unlocked read answers the Tender open and whose locked row is closed, unless
// the test asks for an open one. The stores are strict, so any write the test does not expect fails it.
type closedUnderLock struct {
	svc          *Authoring
	store        *authoringmocks.MockStore
	caller       identity.Identity
	tender, dept uuid.UUID
	key          *write.Key
}

func newClosedUnderLock(t *testing.T) *closedUnderLock {
	t.Helper()
	return newRegisterWrite(t, true)
}

func newRegisterWrite(t *testing.T, closedAtTheLock bool) *closedUnderLock {
	t.Helper()
	ctrl := gomock.NewController(t)
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	keys := mocks.NewMockIdempotencyStore(ctrl)
	keys.EXPECT().Lookup(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	keys.EXPECT().Claim(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	crypto := mocks.NewMockEncrypter(ctrl)
	crypto.EXPECT().Encrypt(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return("sealed", nil).AnyTimes()
	crypto.EXPECT().Decrypt(gomock.Any(), gomock.Any(), gomock.Any()).Return([][]byte{[]byte(`{}`)}, nil).AnyTimes()
	r := &closedUnderLock{store: authoringmocks.NewMockStore(ctrl), tender: uuid.New(), dept: uuid.New(),
		key: &write.Key{Value: "k", Fingerprint: "f"}}
	r.caller = identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin},
		Departments: map[uuid.UUID]identity.Level{r.dept: identity.LevelApprover}}
	tenders := lifecyclemocks.NewMockTenderAccess(ctrl)
	open := lifecycle.Tender{ID: r.tender, State: lifecycle.StateActive}
	closed := open
	closed.TerminalAt = &time.Time{}
	if !closedAtTheLock {
		closed = open
	}
	tenders.EXPECT().Load(gomock.Any(), gomock.Any(), r.tender, gomock.Any(), gomock.Any()).Return(open, nil).AnyTimes()
	tenders.EXPECT().Lock(gomock.Any(), r.caller.TenantID, r.tender).Return(closed, nil)
	tenders.EXPECT().RequireTenderBDOrAdmin(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	tenders.EXPECT().WorkingDepartments(gomock.Any(), gomock.Any(), r.tender).Return([]uuid.UUID{r.dept}, nil).AnyTimes()
	tenders.EXPECT().Holders(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	r.svc = New(Deps{Tx: tx, Store: r.store, Tenders: tenders, Crypto: crypto, Writes: write.NewRunner(tx, keys)})
	return r
}

func (r *closedUnderLock) holds(state authoring.ClarificationState) uuid.UUID {
	item := authoring.Clarification{ID: uuid.New(), TenantID: r.caller.TenantID, TenderID: r.tender, State: state,
		RaisedByDepartmentID: &r.dept}
	r.store.EXPECT().Clarification(gomock.Any(), r.caller.TenantID, r.tender, item.ID).Return(item, nil)
	return item.ID
}

func TestRegisterWritesRefuseATenderClosedUnderTheLock(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(r *closedUnderLock) error{
		"create": func(r *closedUnderLock) error {
			round := 1
			_, err := r.svc.CreateClarification(ctx, r.caller, r.key, r.tender, NewClarification{DepartmentID: &r.dept, Round: &round})
			return err
		},
		"patch": func(r *closedUnderLock) error {
			_, err := r.svc.PatchClarification(ctx, r.caller, r.tender, r.holds(authoring.ClarificationDrafted), ClarificationPatch{})
			return err
		},
		"discard": func(r *closedUnderLock) error {
			return r.svc.DiscardClarification(ctx, r.caller, r.tender, r.holds(authoring.ClarificationDrafted), 1)
		},
		"issue": func(r *closedUnderLock) error {
			submission := uuid.New()
			r.store.EXPECT().SubmissionRecord(gomock.Any(), r.caller.TenantID, submission).Return(
				authoring.SubmissionRecord{ID: submission, TenderID: r.tender, Kind: authoring.SubmissionClarification}, nil)
			_, err := r.svc.IssueClarification(ctx, r.caller, r.key, r.tender, r.holds(authoring.ClarificationDrafted), submission, 1)
			return err
		},
		"respond": func(r *closedUnderLock) error {
			_, err := r.svc.RespondClarification(ctx, r.caller, r.key, r.tender, r.holds(authoring.ClarificationIssued), ClarificationResponse{})
			return err
		},
		"accept": func(r *closedUnderLock) error {
			_, err := r.svc.AcceptClarification(ctx, r.caller, r.key, r.tender, r.holds(authoring.ClarificationResponded), nil, 1)
			return err
		},
		"follow up": func(r *closedUnderLock) error {
			r.store.EXPECT().MaxClarificationRound(gomock.Any(), r.caller.TenantID, r.tender, gomock.Any()).Return(1, nil)
			_, _, err := r.svc.FollowUpClarification(ctx, r.caller, r.key, r.tender, r.holds(authoring.ClarificationResponded), FollowUp{DepartmentID: r.dept})
			return err
		},
		"resolve a gap": func(r *closedUnderLock) error {
			gap := authoring.Gap{ID: uuid.New(), TenantID: r.caller.TenantID, TenderID: r.tender, State: authoring.GapOpen}
			r.store.EXPECT().Gap(gomock.Any(), r.caller.TenantID, r.tender, gap.ID).Return(gap, nil)
			_, err := r.svc.ResolveGap(ctx, r.caller, r.key, r.tender, gap.ID, GapResolution{Action: ActionNotInScope, RecordVersion: 1})
			return err
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			err := call(newClosedUnderLock(t))

			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			require.Equal(t, errcode.TenderClosed, got.Code)
		})
	}
}

// The item is read, another request discards it, and the write then matches no row.
func TestAWriteOnAnItemDiscardedAfterItWasReadAnswersNotFound(t *testing.T) {
	ctx := context.Background()
	gone := func(r *closedUnderLock, item uuid.UUID) {
		r.store.EXPECT().Clarification(gomock.Any(), r.caller.TenantID, r.tender, item).Return(authoring.Clarification{}, authoring.ErrNotFound)
	}
	cases := map[string]func(r *closedUnderLock) error{
		"patch": func(r *closedUnderLock) error {
			item := r.holds(authoring.ClarificationDrafted)
			r.store.EXPECT().EditClarification(gomock.Any(), gomock.Any()).Return(authoring.Clarification{}, authoring.ErrNotFound)
			gone(r, item)
			_, err := r.svc.PatchClarification(ctx, r.caller, r.tender, item, ClarificationPatch{})
			return err
		},
		"discard": func(r *closedUnderLock) error {
			item := r.holds(authoring.ClarificationDrafted)
			r.store.EXPECT().AwaitingGapsOfItem(gomock.Any(), r.caller.TenantID, item).Return(nil, nil)
			r.store.EXPECT().ClearGapLinks(gomock.Any(), r.caller.TenantID, item).Return(nil, nil)
			r.store.EXPECT().DeleteClarification(gomock.Any(), gomock.Any()).Return(false, nil)
			gone(r, item)
			return r.svc.DiscardClarification(ctx, r.caller, r.tender, item, 1)
		},
		"issue": func(r *closedUnderLock) error {
			submission := uuid.New()
			r.store.EXPECT().SubmissionRecord(gomock.Any(), r.caller.TenantID, submission).Return(
				authoring.SubmissionRecord{ID: submission, TenderID: r.tender, Kind: authoring.SubmissionClarification}, nil)
			item := r.holds(authoring.ClarificationDrafted)
			r.store.EXPECT().IssueClarification(gomock.Any(), gomock.Any(), submission, gomock.Any(), false).Return(
				authoring.Clarification{}, authoring.ErrNotFound)
			gone(r, item)
			_, err := r.svc.IssueClarification(ctx, r.caller, r.key, r.tender, item, submission, 1)
			return err
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			err := call(newRegisterWrite(t, false))

			got, ok := errcode.As(err)
			require.True(t, ok, "%v", err)
			require.Equal(t, errcode.ClarificationNotFound, got.Code)
		})
	}
}

func TestClarificationReplayReadsTheItemAsTheCallerStandsNow(t *testing.T) {
	ctx := context.Background()
	tenant, tender, earlier, stored := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	id := identity.Identity{TenantID: tenant, UserID: uuid.New()}
	key := &write.Key{Value: "k", Fingerprint: "f"}
	routes := map[string]func(a *Authoring) error{
		"create": func(a *Authoring) error {
			_, err := a.CreateClarification(ctx, id, key, tender, NewClarification{})
			return err
		},
		"follow up": func(a *Authoring) error {
			_, _, err := a.FollowUpClarification(ctx, id, key, tender, earlier, FollowUp{})
			return err
		},
		"respond": func(a *Authoring) error {
			_, err := a.RespondClarification(ctx, id, key, tender, stored, ClarificationResponse{})
			return err
		},
		"accept": func(a *Authoring) error {
			_, err := a.AcceptClarification(ctx, id, key, tender, stored, nil, 1)
			return err
		},
	}
	items := map[string]struct {
		item authoring.Clarification
		err  error
	}{
		"a confidential item and a caller who is no insider now": {item: authoring.Clarification{ID: stored, Confidential: true}},
		"a discarded item": {err: authoring.ErrNotFound},
	}
	for route, call := range routes {
		for name, c := range items {
			t.Run(route+", "+name, func(t *testing.T) {
				a, tenders, store := completedKeyService(t, tenant, stored)
				tenders.EXPECT().Load(gomock.Any(), id, tender, access.LevelView, false).Return(lifecycle.Tender{ID: tender}, nil)
				tenders.EXPECT().WorkingDepartments(gomock.Any(), tenant, tender).Return([]uuid.UUID{uuid.New()}, nil).AnyTimes()
				// The follow-up reads the item it followed first.
				store.EXPECT().Clarification(gomock.Any(), tenant, tender, earlier).Return(authoring.Clarification{ID: earlier}, nil).AnyTimes()
				store.EXPECT().Clarification(gomock.Any(), tenant, tender, stored).Return(c.item, c.err)

				err := call(a)

				got, ok := errcode.As(err)
				require.True(t, ok, "%v", err)
				require.Equal(t, errcode.ClarificationNotFound, got.Code)
			})
		}
	}
}
