package lifecycle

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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type fixture struct {
	// bidCost is what the store answers for the Tender's bid cost categories.
	bidCost []lifecycle.BidCostItem
	// tenantCategories is what the store answers for the tenant's own bid cost categories.
	tenantCategories []lifecycle.TenantBidCostCategory
	// shareErr fails the locking read of the tenant's categories.
	shareErr error
	svc      *Tenders
	store    *lifecyclemocks.MockStore
	grants   *mocks.MockGrants
	log      *mocks.MockEvidenceLog
	out      *mocks.MockOutbox
	keys     *mocks.MockIdempotencyStore
	crypto   *mocks.MockEncrypter
	bd       uuid.UUID
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	f := &fixture{
		store: lifecyclemocks.NewMockStore(ctrl), grants: mocks.NewMockGrants(ctrl), log: mocks.NewMockEvidenceLog(ctrl),
		out: mocks.NewMockOutbox(ctrl), keys: mocks.NewMockIdempotencyStore(ctrl), crypto: mocks.NewMockEncrypter(ctrl), bd: uuid.New(),
	}
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{TenderBD: f.bd}, nil).AnyTimes()
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	f.store.EXPECT().LiveStages(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[uuid.UUID][]lifecycle.LiveStage{}, nil).AnyTimes()
	f.store.EXPECT().BidCostItems(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID) ([]lifecycle.BidCostItem, error) { return f.bidCost, nil }).AnyTimes()
	tenantCategories := func(context.Context, uuid.UUID) ([]lifecycle.TenantBidCostCategory, error) {
		return f.tenantCategories, nil
	}
	f.store.EXPECT().TenantBidCostCategories(gomock.Any(), gomock.Any()).DoAndReturn(tenantCategories).AnyTimes()
	f.store.EXPECT().ShareTenantBidCostCategories(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, tenant uuid.UUID) ([]lifecycle.TenantBidCostCategory, error) {
			if f.shareErr != nil {
				return nil, f.shareErr
			}
			return tenantCategories(ctx, tenant)
		}).AnyTimes()
	a := NewAccess(depts, f.grants, f.store)
	f.svc = NewTenders(a, f.store, f.log, f.out, write.NewRunner(tx, f.keys), f.crypto)
	return f
}

func admin() identity.Identity {
	return identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
}

func codeOf(t *testing.T, err error) errcode.Code {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	return e.Code
}

func (f *fixture) appends(entryType string, seq int64) {
	f.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
		if d.EntryType != entryType {
			return evidence.Entry{}, assert.AnError
		}
		return evidence.Entry{Draft: d, Seq: seq}, nil
	})
}

func (f *fixture) enqueues(t *testing.T, eventType string) {
	f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
		require.Len(t, evs, 1)
		assert.Equal(t, eventType, evs[0].Type)
		assert.Equal(t, evs[0].OrderingKey.String(), evs[0].Subject, "ordered by the Tender (§3.9)")
		return nil
	})
}

func TestCreate(t *testing.T) {
	ctx := context.Background()
	key := &write.Key{Value: "k", Fingerprint: "fp"}

	t.Run("records the Tender, its chain, TenderRecorded and TenderReceived", func(t *testing.T) {
		f := newFixture(t)
		id := admin()
		var created lifecycle.Tender
		f.keys.EXPECT().Lookup(gomock.Any(), id.TenantID, "k").Return(nil, nil)
		f.keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(nil, nil)
		f.store.EXPECT().Insert(gomock.Any(), gomock.Any(), id.TenantID, gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, tid, tenant uuid.UUID, in lifecycle.NewTender, at time.Time) (lifecycle.Tender, error) {
				created = lifecycle.Tender{ID: tid, TenantID: tenant, Title: in.Title, State: lifecycle.StateReceived, ReceivedAt: at, StateChangedAt: at}
				return created, nil
			})
		f.log.EXPECT().CreateTenderChain(gomock.Any(), id.TenantID, gomock.Any()).Return(nil)
		f.appends(lifecycle.EntryTenderRecorded, 1)
		f.enqueues(t, "TenderReceived")
		f.keys.EXPECT().Complete(gomock.Any(), id.TenantID, "k", gomock.Any()).Return(nil)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, gomock.Any()).DoAndReturn(
			func(context.Context, uuid.UUID, uuid.UUID) (lifecycle.Tender, error) { return created, nil })

		d, replayed, err := f.svc.Create(ctx, id, key, lifecycle.NewTender{Title: " Bridge "})
		require.NoError(t, err)
		assert.False(t, replayed)
		assert.Equal(t, "Bridge", d.Title)
		assert.Equal(t, "Received", d.Headline())
	})

	t.Run("a Tender takes the sector and region of the client it names", func(t *testing.T) {
		f := newFixture(t)
		id := admin()
		client := uuid.New()
		var inserted lifecycle.NewTender
		f.keys.EXPECT().Lookup(gomock.Any(), id.TenantID, "k").Return(nil, nil)
		f.keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(nil, nil)
		f.store.EXPECT().Client(gomock.Any(), id.TenantID, client).Return(portlc.Client{ID: client, Sector: ptr("marine"), Region: ptr("AE-DU")}, nil)
		f.store.EXPECT().Insert(gomock.Any(), gomock.Any(), id.TenantID, gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, tid, tenant uuid.UUID, in lifecycle.NewTender, at time.Time) (lifecycle.Tender, error) {
				inserted = in
				return lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateReceived, ReceivedAt: at, StateChangedAt: at}, nil
			})
		f.log.EXPECT().CreateTenderChain(gomock.Any(), id.TenantID, gomock.Any()).Return(nil)
		f.appends(lifecycle.EntryTenderRecorded, 1)
		f.enqueues(t, "TenderReceived")
		f.keys.EXPECT().Complete(gomock.Any(), id.TenantID, "k", gomock.Any()).Return(nil)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, gomock.Any()).Return(lifecycle.Tender{TenantID: id.TenantID, State: lifecycle.StateReceived}, nil)

		_, _, err := f.svc.Create(ctx, id, key, lifecycle.NewTender{Title: "Quay", ClientID: &client, Region: ptr("AE-AZ")})
		require.NoError(t, err)
		assert.Equal(t, ptr("marine"), inserted.Sector)
		assert.Equal(t, ptr("AE-AZ"), inserted.Region, "the request's own region stays")
	})

	receivedRecipients := func(t *testing.T, f *fixture, id identity.Identity) any {
		t.Helper()
		var payload map[string]any
		f.keys.EXPECT().Lookup(gomock.Any(), id.TenantID, "k").Return(nil, nil)
		f.keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(nil, nil)
		f.store.EXPECT().Insert(gomock.Any(), gomock.Any(), id.TenantID, gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, tid, tenant uuid.UUID, in lifecycle.NewTender, at time.Time) (lifecycle.Tender, error) {
				return lifecycle.Tender{ID: tid, TenantID: tenant, State: lifecycle.StateReceived, ReceivedAt: at, StateChangedAt: at}, nil
			})
		f.log.EXPECT().CreateTenderChain(gomock.Any(), id.TenantID, gomock.Any()).Return(nil)
		f.appends(lifecycle.EntryTenderRecorded, 1)
		f.out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, evs ...port.Event) error {
			payload = evs[0].Payload.(map[string]any)
			return nil
		})
		f.keys.EXPECT().Complete(gomock.Any(), id.TenantID, "k", gomock.Any()).Return(nil)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, gomock.Any()).Return(lifecycle.Tender{State: lifecycle.StateReceived}, nil)
		_, _, err := f.svc.Create(ctx, id, key, lifecycle.NewTender{Title: "Bridge"})
		require.NoError(t, err)
		return payload["recipients"]
	}

	t.Run("TenderReceived names the Tender/BD department", func(t *testing.T) {
		f := newFixture(t)
		got := receivedRecipients(t, f, admin())
		assert.Equal(t, []map[string]any{{"kind": "department", "id": f.bd.String()}}, got)
	})

	t.Run("TenderReceived names no one when the department catalogue cannot be read, and the Tender is still recorded", func(t *testing.T) {
		f := newFixture(t)
		depts := mocks.NewMockSystemDepartments(gomock.NewController(t))
		depts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{}, assert.AnError)
		f.svc.access = NewAccess(depts, f.grants, f.store)
		got := receivedRecipients(t, f, admin())
		assert.Equal(t, []map[string]any{}, got, "an empty list, never null")
	})

	t.Run("a replay re-reads the Tender", func(t *testing.T) {
		f := newFixture(t)
		id := admin()
		tid := uuid.New()
		f.keys.EXPECT().Lookup(gomock.Any(), id.TenantID, "k").Return(&idempotency.Record{
			Fingerprint: "fp", Result: &idempotency.Result{Status: 201, Type: resultTender, ID: tid}}, nil)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateReceived}, nil)
		d, replayed, err := f.svc.Create(ctx, id, key, lifecycle.NewTender{Title: "Bridge"})
		require.NoError(t, err)
		assert.True(t, replayed)
		assert.Equal(t, tid, d.ID)
	})

	t.Run("a replay answers before the client and the reissued Tender are checked", func(t *testing.T) {
		f := newFixture(t)
		id := admin()
		tid := uuid.New()
		f.keys.EXPECT().Lookup(gomock.Any(), id.TenantID, "k").Return(&idempotency.Record{
			Fingerprint: "fp", Result: &idempotency.Result{Status: 201, Type: resultTender, ID: tid}}, nil)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateReceived}, nil)
		in := lifecycle.NewTender{Title: "Bridge", ClientID: ptr(uuid.New()), ReissuesTenderID: ptr(uuid.New())}
		d, replayed, err := f.svc.Create(ctx, id, key, in)
		require.NoError(t, err, "the client was archived and the reissued Tender removed after the first answer")
		assert.True(t, replayed)
		assert.Equal(t, tid, d.ID)
	})

	refusals := []struct {
		name  string
		id    func(*fixture) identity.Identity
		in    lifecycle.NewTender
		setup func(*fixture, identity.Identity)
		want  errcode.Code
	}{
		{name: "a member outside Tender/BD", id: func(*fixture) identity.Identity { return identity.Identity{TenantID: uuid.New(), UserID: uuid.New()} },
			in: lifecycle.NewTender{Title: "x"}, want: errcode.RoleInsufficient},
		{name: "a Tender/BD user at any level passes the role check", id: func(f *fixture) identity.Identity {
			return identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{f.bd: identity.LevelPreparator}}
		}, in: lifecycle.NewTender{Title: " "}, want: errcode.ValidationFailed},
		{name: "a missing client", id: func(*fixture) identity.Identity { return admin() }, in: lifecycle.NewTender{Title: "x", ClientID: ptr(uuid.New())},
			setup: func(f *fixture, _ identity.Identity) {
				f.store.EXPECT().Client(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Client{}, lifecycle.ErrNotFound)
			}, want: errcode.ClientReferenceInvalid},
		{name: "an archived client", id: func(*fixture) identity.Identity { return admin() }, in: lifecycle.NewTender{Title: "x", ClientID: ptr(uuid.New())},
			setup: func(f *fixture, _ identity.Identity) {
				f.store.EXPECT().Client(gomock.Any(), gomock.Any(), gomock.Any()).Return(portlc.Client{Archived: true}, nil)
			}, want: errcode.ClientArchived},
		{name: "a reissued Tender the caller cannot see", id: func(*fixture) identity.Identity { return admin() }, in: lifecycle.NewTender{Title: "x", ReissuesTenderID: ptr(uuid.New())},
			setup: func(f *fixture, _ identity.Identity) {
				f.store.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, lifecycle.ErrNotFound)
			}, want: errcode.ReissuedTenderNotFound},
	}
	for _, tt := range refusals {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			id := tt.id(f)
			f.keys.EXPECT().Lookup(gomock.Any(), gomock.Any(), "k").Return(nil, nil).MaxTimes(1)
			if tt.setup != nil {
				tt.setup(f, id)
			}
			_, _, err := f.svc.Create(ctx, id, key, tt.in)
			assert.Equal(t, tt.want, codeOf(t, err))
		})
	}
}

func TestStanding(t *testing.T) {
	ctx := context.Background()
	dep := uuid.New()
	member := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{dep: identity.LevelReviewer}}
	future := time.Now().Add(time.Hour)
	tests := []struct {
		name   string
		id     identity.Identity
		tender lifecycle.Tender
		setup  func(*fixture)
		need   access.Level
		want   *errcode.Code
	}{
		{name: "Tender Admin on an ordinary Tender", id: admin(), tender: lifecycle.Tender{}, need: access.LevelEdit},
		{name: "Tenant Admin on an ordinary Tender", id: identity.Identity{Roles: []string{identity.RoleTenantOwner}}, need: access.LevelEdit},
		{name: "a department the Tender is shared with", id: member, tender: lifecycle.Tender{SharedDepartmentIDs: []uuid.UUID{dep}}, need: access.LevelView},
		{name: "a working department", id: member, setup: func(f *fixture) {
			f.store.EXPECT().WorkingDepartments(gomock.Any(), gomock.Any(), gomock.Any()).Return([]uuid.UUID{dep}, nil)
		}, need: access.LevelView},
		{name: "no department link is not found (§7.1.0 item 5)", id: member, setup: func(f *fixture) {
			f.store.EXPECT().WorkingDepartments(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
		}, need: access.LevelView, want: &errcode.TenderNotFound},
		{name: "restricted without a grant, even for a Tender Admin", id: admin(), tender: lifecycle.Tender{Restricted: true}, setup: func(f *fixture) {
			f.grants.EXPECT().Check(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), true).Return(access.Grant{}, nil)
		}, need: access.LevelEdit, want: &errcode.TenderNotFound},
		{name: "restricted with a grant below the route's level", id: member, tender: lifecycle.Tender{Restricted: true}, setup: func(f *fixture) {
			f.grants.EXPECT().Check(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), true).Return(access.Grant{Level: access.LevelView}, nil)
		}, need: access.LevelEdit, want: &errcode.GrantLevelInsufficient},
		{name: "restricted with an unexpired edit grant", id: member, tender: lifecycle.Tender{Restricted: true}, setup: func(f *fixture) {
			f.grants.EXPECT().Check(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), true).Return(access.Grant{Level: access.LevelEdit, ExpiresAt: &future}, nil)
		}, need: access.LevelEdit},
		{name: "a failed grant read fails closed", id: member, tender: lifecycle.Tender{Restricted: true}, setup: func(f *fixture) {
			f.grants.EXPECT().Check(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), true).Return(access.Grant{}, errcode.New(errcode.TenderACLUnavailable, ""))
		}, need: access.LevelEdit, want: &errcode.TenderACLUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			if tt.setup != nil {
				tt.setup(f)
			}
			err := f.svc.access.Standing(ctx, tt.id, tt.tender, tt.need, true)
			if tt.want == nil {
				assert.NoError(t, err)
				return
			}
			assert.Equal(t, *tt.want, codeOf(t, err))
		})
	}
}

func TestList(t *testing.T) {
	f := newFixture(t)
	id := admin()
	at := time.Now()
	ordinary := lifecycle.Tender{ID: uuid.New(), ReceivedAt: at}
	hidden := lifecycle.Tender{ID: uuid.New(), Restricted: true, ReceivedAt: at}
	shown := lifecycle.Tender{ID: uuid.New(), Restricted: true, ReceivedAt: at}
	later := lifecycle.Tender{ID: uuid.New(), Restricted: true, ReceivedAt: at}
	last := lifecycle.Tender{ID: uuid.New(), ReceivedAt: at}
	gomock.InOrder(
		f.store.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, lf portlc.ListFilter) ([]lifecycle.Tender, error) {
			assert.Equal(t, 3, lf.Limit, "one more row than the page tells whether a next page exists")
			assert.True(t, lf.BroadStanding)
			return []lifecycle.Tender{ordinary, hidden, later}, nil
		}),
		f.store.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, lf portlc.ListFilter) ([]lifecycle.Tender, error) {
			assert.Equal(t, later.ID, *lf.AfterID, "a page short of shown Tenders reads on")
			return []lifecycle.Tender{shown, last}, nil
		}),
	)
	f.grants.EXPECT().BatchCheck(gomock.Any(), id.TenantID, gomock.Any()).Return([]access.Grant{{}, {}}, nil)
	f.grants.EXPECT().BatchCheck(gomock.Any(), id.TenantID, gomock.Len(1)).Return([]access.Grant{{Level: access.LevelView}}, nil)
	page, err := f.svc.List(context.Background(), id, portlc.ListFilter{Limit: 2})
	require.NoError(t, err)
	var got []uuid.UUID
	for _, d := range page.Items {
		got = append(got, d.ID)
	}
	assert.Equal(t, []uuid.UUID{ordinary.ID, shown.ID}, got, "a restricted Tender shows only with a view grant")
	require.NotNil(t, page.Next)
	assert.Equal(t, shown.ID, page.Next.ID, "the cursor is built from a shown Tender, never a hidden one")
}

func TestListStopsAfterThreeRoundsAndNamesTheLastRowExamined(t *testing.T) {
	f := newFixture(t)
	id := admin()
	var lastExamined lifecycle.Tender
	round := func() ([]lifecycle.Tender, error) {
		a := lifecycle.Tender{ID: uuid.New(), Restricted: true, ReceivedAt: time.Now()}
		lastExamined = lifecycle.Tender{ID: uuid.New(), Restricted: true, ReceivedAt: time.Now()}
		return []lifecycle.Tender{a, lastExamined}, nil
	}
	f.store.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, portlc.ListFilter) ([]lifecycle.Tender, error) {
		return round()
	}).Times(3)
	f.grants.EXPECT().BatchCheck(gomock.Any(), id.TenantID, gomock.Len(2)).Return([]access.Grant{{}, {}}, nil).Times(3)
	page, err := f.svc.List(context.Background(), id, portlc.ListFilter{Limit: 1})
	require.NoError(t, err)
	assert.Empty(t, page.Items, "no row of the three rounds is visible")
	require.NotNil(t, page.Next, "a short page still names where to read on (LLD §7.1.3 step 3)")
	assert.Equal(t, lastExamined.ID, page.Next.ID, "the cursor holds the last row examined (LLD §7.1.3 step 4)")
}

func TestListEndsWithoutACursorAfterHiddenRows(t *testing.T) {
	f := newFixture(t)
	id := admin()
	shown := lifecycle.Tender{ID: uuid.New(), ReceivedAt: time.Now()}
	hidden := lifecycle.Tender{ID: uuid.New(), Restricted: true, ReceivedAt: time.Now()}
	gomock.InOrder(
		f.store.EXPECT().List(gomock.Any(), gomock.Any()).Return([]lifecycle.Tender{shown, hidden}, nil),
		f.store.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil),
	)
	f.grants.EXPECT().BatchCheck(gomock.Any(), id.TenantID, gomock.Len(1)).Return([]access.Grant{{}}, nil)
	f.grants.EXPECT().BatchCheck(gomock.Any(), id.TenantID, gomock.Len(0)).Return(nil, nil).AnyTimes()
	page, err := f.svc.List(context.Background(), id, portlc.ListFilter{Limit: 1})
	require.NoError(t, err)
	assert.Len(t, page.Items, 1)
	assert.Nil(t, page.Next, "hidden rows after the last shown Tender leave no trace")
}

func TestEdit(t *testing.T) {
	ctx := context.Background()
	id := admin()
	tid := uuid.New()
	open := lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing}

	t.Run("a reporting field enqueues TenderDetailsChanged", func(t *testing.T) {
		f := newFixture(t)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(open, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(open, nil)
		f.store.EXPECT().UpdateMetadata(gomock.Any(), id.TenantID, tid, gomock.Any()).Return(open, nil)
		f.appends(lifecycle.EntryTenderUpdated, 5)
		f.enqueues(t, "TenderDetailsChanged")
		_, err := f.svc.Edit(ctx, id, tid, lifecycle.Patch{RecordVersion: 1, Sector: lifecycle.Field[string]{Set: true, Value: ptr("roads")}})
		require.NoError(t, err)
	})

	t.Run("a title edit enqueues nothing", func(t *testing.T) {
		f := newFixture(t)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(open, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(open, nil)
		f.store.EXPECT().UpdateMetadata(gomock.Any(), id.TenantID, tid, gomock.Any()).Return(open, nil)
		f.appends(lifecycle.EntryTenderUpdated, 5)
		_, err := f.svc.Edit(ctx, id, tid, lifecycle.Patch{RecordVersion: 1, Title: ptr("New")})
		require.NoError(t, err)
	})

	tests := []struct {
		name  string
		setup func(*fixture)
		want  errcode.Code
	}{
		{name: "a closed Tender", setup: func(f *fixture) {
			f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(open, nil)
			f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, State: lifecycle.StateLost}, nil)
		}, want: errcode.TenderClosed},
		{name: "a stale record_version", setup: func(f *fixture) {
			f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(open, nil)
			f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(open, nil)
			f.store.EXPECT().UpdateMetadata(gomock.Any(), id.TenantID, tid, gomock.Any()).Return(lifecycle.Tender{}, lifecycle.ErrVersionConflict)
		}, want: errcode.OptimisticLockConflict},
		{name: "a missing Tender", setup: func(f *fixture) {
			f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{}, lifecycle.ErrNotFound)
		}, want: errcode.TenderNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			tt.setup(f)
			_, err := f.svc.Edit(ctx, id, tid, lifecycle.Patch{RecordVersion: 1, Title: ptr("New")})
			assert.Equal(t, tt.want, codeOf(t, err))
		})
	}
}

func TestEditRepeatingTheCurrentClientReadsNoClient(t *testing.T) {
	ctx := context.Background()
	id := admin()
	tid, client, name := uuid.New(), uuid.New(), "Ministry"
	current := lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing, ClientID: &client, ClientName: &name}
	f := newFixture(t)
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(current, nil)
	f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(current, nil)
	f.store.EXPECT().UpdateMetadata(gomock.Any(), id.TenantID, tid, gomock.Any()).Return(current, nil)
	f.appends(lifecycle.EntryTenderUpdated, 5)
	f.enqueues(t, "TenderDetailsChanged")
	repeated := client
	_, err := f.svc.Edit(ctx, id, tid, lifecycle.Patch{RecordVersion: 1, ClientID: lifecycle.Field[uuid.UUID]{Set: true, Value: &repeated}})
	require.NoError(t, err, "the client was archived after it was set; a repeated value is not checked again")
}

func TestEditToAnotherClientTakesTheDetailsTheTenderLacks(t *testing.T) {
	id := admin()
	tid, other := uuid.New(), uuid.New()
	current := lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing, Region: ptr("AE-AZ")}
	f := newFixture(t)
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(current, nil)
	f.store.EXPECT().Client(gomock.Any(), id.TenantID, other).Return(portlc.Client{ID: other, Sector: ptr("marine"), Region: ptr("AE-DU")}, nil)
	f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(current, nil)
	var written lifecycle.Patch
	f.store.EXPECT().UpdateMetadata(gomock.Any(), id.TenantID, tid, gomock.Any()).DoAndReturn(
		func(_ context.Context, _, _ uuid.UUID, p lifecycle.Patch) (lifecycle.Tender, error) {
			written = p
			return current, nil
		})
	f.appends(lifecycle.EntryTenderUpdated, 5)
	f.enqueues(t, "TenderDetailsChanged")

	_, err := f.svc.Edit(context.Background(), id, tid, lifecycle.Patch{RecordVersion: 1, ClientID: lifecycle.Field[uuid.UUID]{Set: true, Value: &other}})
	require.NoError(t, err)
	assert.Equal(t, []string{"client_id", "sector"}, written.Changed(), "the region the Tender already had is not touched")
	assert.Equal(t, ptr("marine"), written.Sector.Value)
}

func TestEditToAnotherArchivedClientIsRefused(t *testing.T) {
	ctx := context.Background()
	id := admin()
	tid, client, other := uuid.New(), uuid.New(), uuid.New()
	current := lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing, ClientID: &client}
	f := newFixture(t)
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(current, nil)
	f.store.EXPECT().Client(gomock.Any(), id.TenantID, other).Return(portlc.Client{Archived: true}, nil)
	_, err := f.svc.Edit(ctx, id, tid, lifecycle.Patch{RecordVersion: 1, ClientID: lifecycle.Field[uuid.UUID]{Set: true, Value: &other}})
	assert.Equal(t, errcode.ClientArchived, codeOf(t, err))
}

func TestEditConflictCarriesVersion(t *testing.T) {
	id := admin()
	tid := uuid.New()
	f := newFixture(t)
	cur := lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing, RecordVersion: 7}
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(cur, nil)
	f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(cur, nil)
	f.store.EXPECT().UpdateMetadata(gomock.Any(), id.TenantID, tid, gomock.Any()).Return(lifecycle.Tender{}, lifecycle.ErrVersionConflict)
	_, err := f.svc.Edit(context.Background(), id, tid, lifecycle.Patch{RecordVersion: 1, Title: ptr("New")})
	e, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.OptimisticLockConflict, e.Code)
	assert.Equal(t, int64(7), e.Extensions["current_record_version"], "§10.1 rule 2")
}

func TestCreate_DepartmentLookupFailsOnTheReadBack_AnswersUnavailableAfterTheCommitAndARetryReplays(t *testing.T) {
	ctrl := gomock.NewController(t)
	store, keys := lifecyclemocks.NewMockStore(ctrl), mocks.NewMockIdempotencyStore(ctrl)
	log, out, crypto := mocks.NewMockEvidenceLog(ctrl), mocks.NewMockOutbox(ctrl), mocks.NewMockEncrypter(ctrl)
	bd := uuid.New()
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{bd: identity.LevelPreparator}}
	key := &write.Key{Value: "k", Fingerprint: "fp"}
	resolves := 0
	catalogueUp := false
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), id.TenantID).DoAndReturn(func(context.Context, uuid.UUID) (access.SystemDepartments, error) {
		resolves++
		if resolves > 1 && !catalogueUp {
			return access.SystemDepartments{}, errcode.New(errcode.DepartmentsUnavailable, "")
		}
		return access.SystemDepartments{TenderBD: bd}, nil
	}).AnyTimes()
	tx := mocks.NewMockTransactor(ctrl)
	tx.EXPECT().RunInTx(gomock.Any(), gomock.Any()).DoAndReturn(
		func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).AnyTimes()
	store.EXPECT().LiveStages(gomock.Any(), gomock.Any(), gomock.Any()).Return(map[uuid.UUID][]lifecycle.LiveStage{}, nil).AnyTimes()
	store.EXPECT().BidCostItems(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	store.EXPECT().TenantBidCostCategories(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	svc := NewTenders(NewAccess(depts, mocks.NewMockGrants(ctrl), store), store, log, out, write.NewRunner(tx, keys), crypto)
	var created lifecycle.Tender
	keys.EXPECT().Lookup(gomock.Any(), id.TenantID, "k").Return(nil, nil)
	keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(nil, nil)
	store.EXPECT().Insert(gomock.Any(), gomock.Any(), id.TenantID, gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, tid, tenant uuid.UUID, in lifecycle.NewTender, at time.Time) (lifecycle.Tender, error) {
			created = lifecycle.Tender{ID: tid, TenantID: tenant, Title: in.Title, State: lifecycle.StateReceived, ReceivedAt: at, StateChangedAt: at}
			return created, nil
		})
	log.EXPECT().CreateTenderChain(gomock.Any(), id.TenantID, gomock.Any()).Return(nil)
	log.EXPECT().Append(gomock.Any(), gomock.Any()).Return(evidence.Entry{Seq: 1}, nil)
	out.EXPECT().Enqueue(gomock.Any(), gomock.Any()).Return(nil)
	var completed idempotency.Result
	keys.EXPECT().Complete(gomock.Any(), id.TenantID, "k", gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, _ string, r idempotency.Result) error {
			completed = r
			return nil
		})

	_, _, err := svc.Create(context.Background(), id, key, lifecycle.NewTender{Title: "Bridge"})
	assert.Equal(t, errcode.DepartmentsUnavailable, codeOf(t, err))
	assert.Equal(t, created.ID, completed.ID, "the Tender, its events and the key were committed before the read-back failed")

	catalogueUp = true
	keys.EXPECT().Lookup(gomock.Any(), id.TenantID, "k").Return(&idempotency.Record{Fingerprint: "fp", Result: &completed}, nil)
	store.EXPECT().Get(gomock.Any(), id.TenantID, created.ID).Return(created, nil)
	d, replayed, err := svc.Create(context.Background(), id, key, lifecycle.NewTender{Title: "Bridge"})
	require.NoError(t, err)
	assert.True(t, replayed, "the retry with the same key answers the first result")
	assert.Equal(t, created.ID, d.ID)
}

func TestDetailClientRead(t *testing.T) {
	id := admin()
	tid, cid := uuid.New(), uuid.New()
	tender := lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing, ClientID: &cid}
	f := newFixture(t)
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(tender, nil).Times(2)
	f.store.EXPECT().Client(gomock.Any(), id.TenantID, cid).Return(portlc.Client{}, lifecycle.ErrNotFound)
	d, err := f.svc.Get(context.Background(), id, tid)
	require.NoError(t, err)
	assert.Nil(t, d.ClientName, "a missing Client leaves the name empty")

	f.store.EXPECT().Client(gomock.Any(), id.TenantID, cid).Return(portlc.Client{}, assert.AnError)
	_, err = f.svc.Get(context.Background(), id, tid)
	assert.ErrorIs(t, err, assert.AnError)
}

func TestGet_UnrestrictedTenderForTenderBDMember_ReturnsDetailWithoutDepartmentLink(t *testing.T) {
	cases := []struct {
		name  string
		level identity.Level
	}{
		{name: "preparator", level: identity.LevelPreparator},
		{name: "approver", level: identity.LevelApprover},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{f.bd: tc.level}}
			tid := uuid.New()
			// No WorkingDepartments expectation: broad standing must answer before any department link is read (§7.1.0 item 1).
			f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing}, nil)
			d, err := f.svc.Get(context.Background(), id, tid)
			require.NoError(t, err)
			assert.Equal(t, tid, d.ID)
		})
	}
}

func TestSetBidCost(t *testing.T) {
	f := newFixture(t)
	id := admin()
	tid := uuid.New()
	tender := lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateActive, RecordVersion: 1}
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(tender, nil)
	f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(tender, nil)
	f.store.EXPECT().SetBidCostItems(gomock.Any(), id.TenantID, tid, gomock.Any()).Return(nil)
	f.store.EXPECT().UpdateBidCost(gomock.Any(), id.TenantID, tid, gomock.Any()).Return(tender, nil)
	f.appends(lifecycle.EntryTenderUpdated, 2)
	_, err := f.svc.SetBidCost(context.Background(), id, tid, lifecycle.BidCost{RecordVersion: 1, Hours: ptr("10")})
	require.NoError(t, err)

	_, err = newFixture(t).svc.SetBidCost(context.Background(), id, tid, lifecycle.BidCost{Hours: ptr("x")})
	assert.Equal(t, errcode.ValidationFailed, codeOf(t, err))

	f = newFixture(t)
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(tender, nil)
	f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, State: lifecycle.StateLost}, nil)
	_, err = f.svc.SetBidCost(context.Background(), id, tid, lifecycle.BidCost{RecordVersion: 1, Hours: ptr("10")})
	assert.Equal(t, errcode.TenderClosed, codeOf(t, err), "§7.1.2 step 2")
}

func TestSetBidCost_Categories(t *testing.T) {
	id := admin()
	tid := uuid.New()
	tender := lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateActive, RecordVersion: 1}
	staff := []lifecycle.BidCostItem{{Category: lifecycle.BidCostStaffTime, Amount: "100.00"}}

	t.Run("a stale version is refused before the categories are written or checked", func(t *testing.T) {
		f := newFixture(t)
		f.bidCost = staff
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(tender, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateActive, RecordVersion: 2}, nil)

		_, err := f.svc.SetBidCost(context.Background(), id, tid, lifecycle.BidCost{RecordVersion: 1})

		require.Equal(t, errcode.OptimisticLockConflict, codeOf(t, err))
		e, _ := errcode.As(err)
		assert.EqualValues(t, 2, e.Extensions["current_record_version"])
	})

	t.Run("the categories reach the store and come back in the answer", func(t *testing.T) {
		f := newFixture(t)
		f.bidCost = staff
		changes := map[lifecycle.BidCostCategory]*string{lifecycle.BidCostStaffTime: ptr("100.00"), lifecycle.BidCostBonds: nil}
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(tender, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(tender, nil)
		f.store.EXPECT().SetBidCostItems(gomock.Any(), id.TenantID, tid, changes).Return(nil)
		f.store.EXPECT().UpdateBidCost(gomock.Any(), id.TenantID, tid, gomock.Any()).Return(tender, nil)
		f.appends(lifecycle.EntryTenderUpdated, 2)

		d, err := f.svc.SetBidCost(context.Background(), id, tid, lifecycle.BidCost{RecordVersion: 1, Currency: ptr("AED"), Categories: changes})

		require.NoError(t, err)
		assert.Equal(t, staff, d.BidCostItems)
	})

	t.Run("a clear of the currency while a category stays set is refused before the Tender is written", func(t *testing.T) {
		f := newFixture(t)
		f.bidCost = staff
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(tender, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(tender, nil)
		f.store.EXPECT().SetBidCostItems(gomock.Any(), id.TenantID, tid, gomock.Any()).Return(nil)

		_, err := f.svc.SetBidCost(context.Background(), id, tid, lifecycle.BidCost{RecordVersion: 1})

		require.Equal(t, errcode.ValidationFailed, codeOf(t, err))
		e, _ := errcode.As(err)
		require.Len(t, e.Fields, 1)
		assert.Equal(t, "currency", e.Fields[0].Field)
	})

	t.Run("a failed category write is returned and the Tender is not written", func(t *testing.T) {
		f := newFixture(t)
		boom := errors.New("write failed")
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(tender, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(tender, nil)
		f.store.EXPECT().SetBidCostItems(gomock.Any(), id.TenantID, tid, gomock.Any()).Return(boom)

		_, err := f.svc.SetBidCost(context.Background(), id, tid, lifecycle.BidCost{RecordVersion: 1})

		assert.ErrorIs(t, err, boom)
	})
}

func TestSetBidCost_Keys(t *testing.T) {
	id := admin()
	tid := uuid.New()
	tender := lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateActive, RecordVersion: 1}
	tenant := []lifecycle.TenantBidCostCategory{{Key: "legal", Label: "Legal", Active: true}, {Key: "old", Label: "Old", Active: false}}
	held := []lifecycle.BidCostItem{{Category: "old", Amount: "5.00"}}
	call := func(f *fixture, c map[lifecycle.BidCostCategory]*string) (Detail, error) {
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(tender, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(tender, nil)
		return f.svc.SetBidCost(context.Background(), id, tid, lifecycle.BidCost{RecordVersion: 1, Currency: ptr("AED"), Categories: c})
	}
	refused := func(t *testing.T, f *fixture, c map[lifecycle.BidCostCategory]*string, field string) {
		t.Helper()
		// No SetBidCostItems or UpdateBidCost expectation: a write before the refusal fails the test.
		_, err := call(f, c)
		require.Equal(t, errcode.ValidationFailed, codeOf(t, err))
		e, _ := errcode.As(err)
		require.Len(t, e.Fields, 1)
		assert.Equal(t, field, e.Fields[0].Field)
	}
	accepted := func(t *testing.T, f *fixture, c map[lifecycle.BidCostCategory]*string) {
		t.Helper()
		f.store.EXPECT().SetBidCostItems(gomock.Any(), id.TenantID, tid, c).Return(nil)
		f.store.EXPECT().UpdateBidCost(gomock.Any(), id.TenantID, tid, gomock.Any()).Return(tender, nil)
		f.appends(lifecycle.EntryTenderUpdated, 2)
		_, err := call(f, c)
		require.NoError(t, err)
	}

	t.Run("an unknown key is refused", func(t *testing.T) {
		f := newFixture(t)
		f.tenantCategories = tenant
		refused(t, f, map[lifecycle.BidCostCategory]*string{"nope": ptr("1.00")}, "categories.nope")
	})
	t.Run("another tenant's key is unknown", func(t *testing.T) {
		f := newFixture(t) // this tenant has no categories of its own
		refused(t, f, map[lifecycle.BidCostCategory]*string{"legal": ptr("1.00")}, "categories.legal")
	})
	t.Run("an amount for a retired category the Tender holds nothing in is refused", func(t *testing.T) {
		f := newFixture(t)
		f.tenantCategories = tenant
		refused(t, f, map[lifecycle.BidCostCategory]*string{"old": ptr("1.00")}, "categories.old")
	})
	t.Run("a retired category the Tender holds can change and clear", func(t *testing.T) {
		f := newFixture(t)
		f.tenantCategories, f.bidCost = tenant, held
		accepted(t, f, map[lifecycle.BidCostCategory]*string{"old": ptr("9.00")})
		f = newFixture(t)
		f.tenantCategories, f.bidCost = tenant, held
		accepted(t, f, map[lifecycle.BidCostCategory]*string{"old": nil})
	})
	t.Run("a standard optional key and an active tenant key are accepted", func(t *testing.T) {
		f := newFixture(t)
		f.tenantCategories = tenant
		accepted(t, f, map[lifecycle.BidCostCategory]*string{"materials": ptr("1.00"), "legal": ptr("2.00")})
	})
	t.Run("a failed read of the tenant's list is returned and nothing is written", func(t *testing.T) {
		boom := errors.New("read failed")
		f := newFixture(t)
		f.shareErr = boom
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(tender, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(tender, nil)
		_, err := f.svc.SetBidCost(context.Background(), id, tid, lifecycle.BidCost{RecordVersion: 1})
		assert.ErrorIs(t, err, boom)
	})
}

func TestGet_ListsTheCategoriesTheTenderCanHold(t *testing.T) {
	id := admin()
	tid := uuid.New()
	f := newFixture(t)
	f.tenantCategories = []lifecycle.TenantBidCostCategory{{Key: "legal", Label: "Legal", Active: true}, {Key: "old", Label: "Old", Active: false}}
	f.bidCost = []lifecycle.BidCostItem{{Category: "old", Amount: "5.00"}}
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateActive}, nil)

	d, err := f.svc.Get(context.Background(), id, tid)

	require.NoError(t, err)
	require.Len(t, d.BidCostCategories, 9)
	assert.Equal(t, lifecycle.BidCostCategoryView{Key: "legal", Label: ptr("Legal"), Active: true}, d.BidCostCategories[7])
	assert.Equal(t, lifecycle.BidCostCategoryView{Key: "old", Label: ptr("Old")}, d.BidCostCategories[8])
}

func TestGet_ListsTheHandoversThatHaveFileLinks(t *testing.T) {
	tid, handover := uuid.New(), uuid.New()
	for name, tc := range map[string]struct {
		roles []string
		want  []lifecycle.MailLinkCount
	}{
		"a Tender Admin": {[]string{identity.RoleTenderAdmin}, []lifecycle.MailLinkCount{{HandoverID: handover, Outstanding: 0}}},
		"a Tenant Owner": {[]string{identity.RoleTenantOwner}, []lifecycle.MailLinkCount{}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			links := lifecyclemocks.NewMockMailLinks(gomock.NewController(t))
			f.svc.WithMailLinks(links)
			id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: tc.roles}
			if len(tc.want) > 0 {
				links.EXPECT().TenderMailLinks(gomock.Any(), id.TenantID, tid).Return(tc.want, nil)
			}
			f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateActive}, nil)

			d, err := f.svc.Get(context.Background(), id, tid)

			require.NoError(t, err)
			assert.Equal(t, tc.want, d.MailLinks)
		})
	}
}

func TestAccept(t *testing.T) {
	ctx := context.Background()
	id := admin()
	tid := uuid.New()
	received := lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateReceived}
	key := &write.Key{Value: "k", Fingerprint: "fp"}

	t.Run("moves Received to Assessing", func(t *testing.T) {
		f := newFixture(t)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(received, nil).Times(2)
		f.keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(nil, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(received, nil)
		f.store.EXPECT().Move(gomock.Any(), id.TenantID, tid, lifecycle.StateReceived, lifecycle.StateAssessing).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing}, nil)
		f.appends(lifecycle.EntryTenderMoved, 2)
		f.enqueues(t, "TenderAccepted")
		f.keys.EXPECT().Complete(gomock.Any(), id.TenantID, "k", gomock.Any()).Return(nil)
		_, _, err := f.svc.Accept(ctx, id, key, tid, nil)
		require.NoError(t, err)
	})

	t.Run("counts the move to Assessing once", func(t *testing.T) {
		f := newFixture(t)
		metrics := &movedMetrics{}
		f.svc.WithMetrics(metrics)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(received, nil)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing}, nil)
		f.keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(nil, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(received, nil)
		f.store.EXPECT().Move(gomock.Any(), id.TenantID, tid, lifecycle.StateReceived, lifecycle.StateAssessing).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing}, nil)
		f.appends(lifecycle.EntryTenderMoved, 2)
		f.enqueues(t, "TenderAccepted")
		f.keys.EXPECT().Complete(gomock.Any(), id.TenantID, "k", gomock.Any()).Return(nil)
		_, _, err := f.svc.Accept(ctx, id, key, tid, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{string(lifecycle.StateAssessing)}, metrics.states)
	})

	t.Run("the note is sealed into the entry text (§7.1.5 step 4)", func(t *testing.T) {
		f := newFixture(t)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(received, nil).Times(2)
		f.crypto.EXPECT().Encrypt(gomock.Any(), id.TenantID, "evidence_entry_text", gomock.Any(), []byte(`{"note":"go ahead"}`)).Return("vault:v1:x", nil)
		f.keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(nil, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(received, nil)
		f.store.EXPECT().Move(gomock.Any(), id.TenantID, tid, lifecycle.StateReceived, lifecycle.StateAssessing).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing}, nil)
		f.log.EXPECT().Append(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, d evidence.Draft) (evidence.Entry, error) {
			require.NotNil(t, d.Text)
			assert.Equal(t, "vault:v1:x", d.Text.Protected)
			assert.Equal(t, d.Text.SHA256, d.Payload["text_sha256"])
			return evidence.Entry{Draft: d, Seq: 2}, nil
		})
		f.enqueues(t, "TenderAccepted")
		f.keys.EXPECT().Complete(gomock.Any(), id.TenantID, "k", gomock.Any()).Return(nil)
		_, _, err := f.svc.Accept(ctx, id, key, tid, ptr("go ahead"))
		require.NoError(t, err)
	})

	t.Run("an entitlements outage still requests the extraction", func(t *testing.T) {
		f := newFixture(t)
		ctrl := gomock.NewController(t)
		ent, requests := mocks.NewMockEntitlementSource(ctrl), lifecyclemocks.NewMockExtractions(ctrl)
		ent.EXPECT().Get(gomock.Any(), id.TenantID).Return(port.Entitlements{}, errcode.New(errcode.EntitlementsUnavailable, ""))
		f.svc.WithExtractions(NewExtractionTrigger(requests, ent, time.Minute))
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(received, nil).Times(2)
		f.keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(nil, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(received, nil)
		f.store.EXPECT().Move(gomock.Any(), id.TenantID, tid, lifecycle.StateReceived, lifecycle.StateAssessing).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing}, nil)
		f.appends(lifecycle.EntryTenderMoved, 2)
		f.enqueues(t, "TenderAccepted")
		requests.EXPECT().Request(gomock.Any(), id.TenantID, tid, time.Minute).Return(time.Time{}, nil)
		f.keys.EXPECT().Complete(gomock.Any(), id.TenantID, "k", gomock.Any()).Return(nil)
		_, _, err := f.svc.Accept(ctx, id, key, tid, nil)
		require.NoError(t, err, "the extraction job rechecks the tenant before it calls the peer (§7.2.18 step 7)")
	})

	t.Run("a Tender past Received", func(t *testing.T) {
		f := newFixture(t)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(received, nil)
		f.keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(nil, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, State: lifecycle.StateAssessing}, nil)
		_, _, err := f.svc.Accept(ctx, id, key, tid, nil)
		assert.Equal(t, errcode.AcceptanceNotReceived, codeOf(t, err))
	})

	t.Run("only a Tender Admin", func(t *testing.T) {
		_, _, err := newFixture(t).svc.Accept(ctx, identity.Identity{TenantID: uuid.New()}, key, tid, nil)
		assert.Equal(t, errcode.RoleInsufficient, codeOf(t, err))
	})

	t.Run("the Tender is deleted between the access check and the lock", func(t *testing.T) {
		f := newFixture(t)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(received, nil)
		f.keys.EXPECT().Claim(gomock.Any(), id.TenantID, "k", "fp", nil).Return(nil, nil)
		f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{}, lifecycle.ErrNotFound)
		_, _, err := f.svc.Accept(ctx, id, key, tid, nil)
		assert.Equal(t, errcode.TenderNotFound, codeOf(t, err), "§10.2 rule 1: nothing is written for a Tender that is gone")
	})

	t.Run("a replay by a caller whose grant was removed is refused before the key is read", func(t *testing.T) {
		f := newFixture(t)
		f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateAssessing, Restricted: true}, nil)
		f.grants.EXPECT().Check(gomock.Any(), id.TenantID, tid, id.UserID, true).Return(access.Grant{}, nil)
		_, replayed, err := f.svc.Accept(ctx, id, key, tid, nil)
		assert.Equal(t, errcode.TenderNotFound, codeOf(t, err))
		assert.False(t, replayed, "the completed key is never claimed, so nothing is replayed")
	})

	t.Run("a replay by a caller whose role was removed is refused before the key is read", func(t *testing.T) {
		f := newFixture(t)
		_, replayed, err := f.svc.Accept(ctx, identity.Identity{TenantID: id.TenantID, UserID: id.UserID}, key, tid, nil)
		assert.Equal(t, errcode.RoleInsufficient, codeOf(t, err))
		assert.False(t, replayed)
	})
}

func TestSetBidCost_TenderGoneWhenTheLockIsTaken_ReturnsTenderNotFound(t *testing.T) {
	f := newFixture(t)
	id := admin()
	tid := uuid.New()
	f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{ID: tid, TenantID: id.TenantID, State: lifecycle.StateActive}, nil)
	f.store.EXPECT().GetForUpdate(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{}, lifecycle.ErrNotFound)

	_, err := f.svc.SetBidCost(context.Background(), id, tid, lifecycle.BidCost{RecordVersion: 1, Hours: ptr("10")})

	assert.Equal(t, errcode.TenderNotFound, codeOf(t, err))
}

func TestLoad_TenderReadFails_AnswersTheCatalogueRefusalOrPassesTheStoreErrorThrough(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		storeErr error
		wantCode *errcode.Code
	}{
		{"a Tender id the store does not hold for the tenant", lifecycle.ErrNotFound, &errcode.TenderNotFound},
		{"a store failure that is not a not-found", assert.AnError, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			id, tid := admin(), uuid.New()
			f.store.EXPECT().Get(gomock.Any(), id.TenantID, tid).Return(lifecycle.Tender{}, tc.storeErr)

			got, err := f.svc.load(context.Background(), id, tid, access.LevelView, false)

			assert.Equal(t, lifecycle.Tender{}, got)
			if tc.wantCode == nil {
				assert.ErrorIs(t, err, tc.storeErr, "the failure is no catalogue code, so the route renders INTERNAL_ERROR")
				_, catalogue := errcode.As(err)
				assert.False(t, catalogue)
				return
			}
			assert.Equal(t, *tc.wantCode, codeOf(t, err))
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestTheActorOfAFactIsThePersonOrTheJob(t *testing.T) {
	user := uuid.New()
	assert.Equal(t, evidence.Actor{Kind: evidence.ActorPerson, SubjectID: user}, actorOf(identity.Identity{UserID: user}))
	job := actorOf(identity.Identity{System: true, UserID: user, RequestID: "wf_workflow"})
	assert.Equal(t, evidence.JobActor("wf_workflow"), job)
	assert.Equal(t, evidence.ActorSystem, job.Kind)
}
