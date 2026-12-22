package procurement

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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	procmocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/procurement"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
)

var wlNow = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

type wlFixture struct {
	svc      *WorkLists
	store    *procmocks.MockWorkListStore
	tenders  *lifecyclemocks.MockTenderAccess
	profiles *mocks.MockProfileSource
	grants   *mocks.MockGrants
	proc     identity.Identity
	outsider identity.Identity
	tenant   uuid.UUID
}

func newWlFixture(t *testing.T) *wlFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	dept := uuid.New()
	f := &wlFixture{
		store: procmocks.NewMockWorkListStore(ctrl), tenders: lifecyclemocks.NewMockTenderAccess(ctrl),
		profiles: mocks.NewMockProfileSource(ctrl), grants: mocks.NewMockGrants(ctrl), tenant: uuid.New(),
	}
	f.proc = identity.Identity{TenantID: f.tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{dept: identity.LevelPreparator}}
	f.outsider = identity.Identity{TenantID: f.tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelApprover}}
	sys := mocks.NewMockSystemDepartments(ctrl)
	sys.EXPECT().Resolve(gomock.Any(), f.tenant).Return(access.SystemDepartments{Procurement: dept}, nil).AnyTimes()
	f.svc = NewWorkLists(WorkListDeps{Store: f.store, Tenders: f.tenders, SysDepts: sys, Profiles: f.profiles, Grants: f.grants, FlagHours: 72, Horizon: 36 * time.Hour})
	f.svc.now = func() time.Time { return wlNow }
	return f
}

func (f *wlFixture) profile(t *testing.T, body string) {
	t.Helper()
	p, err := profile.Parse([]byte(body))
	require.NoError(t, err)
	f.profiles.EXPECT().Latest(gomock.Any(), f.tenant).Return(p, nil)
}

func wlIssue(tender uuid.UUID, restricted bool, received time.Duration, due *time.Time) procurement.WorkItem {
	return procurement.WorkItem{
		Kind: procurement.KindProposedIssue, TenderID: tender, Restricted: restricted, PackageID: uuid.New(),
		DocumentVersionID: uuid.New(), ReceivedAt: wlNow.Add(received), OfferDueAt: due,
	}
}

func wlClosing(tender uuid.UUID, dueIn time.Duration) procurement.WorkItem {
	due := wlNow.Add(dueIn)
	return procurement.WorkItem{Kind: procurement.KindClosingPackage, TenderID: tender, PackageID: uuid.New(), OfferDueAt: &due, Outstanding: 1}
}

func wlIDs(items []procurement.WorkItem) []uuid.UUID {
	out := make([]uuid.UUID, len(items))
	for i, it := range items {
		out[i] = it.PackageID
	}
	return out
}

func wlCode(t *testing.T, err error) string {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	return e.Code.Name()
}

func TestProposedIssuesRefuseACallerOutsideProcurementBeforeAnyRead(t *testing.T) {
	f := newWlFixture(t)

	_, _, err := f.svc.ProposedIssues(context.Background(), f.outsider, uuid.New(), nil, 10)

	assert.Equal(t, "ROLE_INSUFFICIENT", wlCode(t, err))
}

func TestProposedIssuesPassTheTenderRefusalAndSkipTheRead(t *testing.T) {
	f := newWlFixture(t)
	tender := uuid.New()
	f.tenders.EXPECT().Load(gomock.Any(), f.proc, tender, access.LevelView, false).Return(lifecycle.Tender{}, errcode.New(errcode.GrantLevelInsufficient, ""))

	_, _, err := f.svc.ProposedIssues(context.Background(), f.proc, tender, nil, 10)

	assert.Equal(t, "GRANT_LEVEL_INSUFFICIENT", wlCode(t, err))
}

func TestProposedIssuesAnswerProfileUnresolvableWhenTheProfileCannotBeRead(t *testing.T) {
	f := newWlFixture(t)
	f.tenders.EXPECT().Load(gomock.Any(), f.proc, gomock.Any(), access.LevelView, false).Return(lifecycle.Tender{}, nil)
	f.profiles.EXPECT().Latest(gomock.Any(), f.tenant).Return(profile.Profile{}, errors.New("down"))

	_, _, err := f.svc.ProposedIssues(context.Background(), f.proc, uuid.New(), nil, 10)

	assert.Equal(t, "PROFILE_UNRESOLVABLE", wlCode(t, err))
}

func TestProposedIssuesReadTheProfileRolesFlagTheNearDueAndCutThePage(t *testing.T) {
	f := newWlFixture(t)
	tender := uuid.New()
	near, edge, past, none := wlNow.Add(10*time.Hour), wlNow.Add(72*time.Hour), wlNow.Add(72*time.Hour+time.Second), (*time.Time)(nil)
	rows := []procurement.WorkItem{wlIssue(tender, false, 1, &near), wlIssue(tender, false, 2, &edge), wlIssue(tender, false, 3, &past), wlIssue(tender, false, 4, none)}
	f.tenders.EXPECT().Load(gomock.Any(), f.proc, tender, access.LevelView, false).Return(lifecycle.Tender{}, nil)
	f.profile(t, `{"taxonomy": {"vendor_issue_roles": ["addendum", "clarification"]}}`)
	f.store.EXPECT().ProposedIssues(gomock.Any(), f.tenant, &tender, []string{"addendum", "clarification"}, nil, 4).Return(rows, nil)

	items, next, err := f.svc.ProposedIssues(context.Background(), f.proc, tender, nil, 3)

	require.NoError(t, err)
	assert.Equal(t, wlIDs(rows[:3]), wlIDs(items))
	assert.Equal(t, []bool{true, true, false}, []bool{items[0].Flagged, items[1].Flagged, items[2].Flagged}, "due within 72 hours, the edge included")
	require.NotNil(t, next)
	assert.Equal(t, rows[2].CursorOf(), *next)
}

func TestProposedIssuesTakeTheAddendumRoleWhenTheProfileNamesNone(t *testing.T) {
	f := newWlFixture(t)
	f.tenders.EXPECT().Load(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(lifecycle.Tender{}, nil)
	f.profile(t, `{"taxonomy": {}}`)
	f.store.EXPECT().ProposedIssues(gomock.Any(), f.tenant, gomock.Any(), []string{"addendum"}, nil, 51).Return(nil, nil)

	items, next, err := f.svc.ProposedIssues(context.Background(), f.proc, uuid.New(), nil, 50)

	require.NoError(t, err)
	assert.Empty(t, items)
	assert.Nil(t, next)
}

func TestWorkListRefusesACallerOutsideProcurement(t *testing.T) {
	f := newWlFixture(t)

	_, _, err := f.svc.WorkList(context.Background(), f.outsider, procurement.WorkQuery{Issues: true, Closing: true, Limit: 10})

	assert.Equal(t, "ROLE_INSUFFICIENT", wlCode(t, err))
}

func TestWorkListDropsRestrictedTendersWithoutAViewGrant(t *testing.T) {
	f := newWlFixture(t)
	open, seen, hidden := uuid.New(), uuid.New(), uuid.New()
	rows := []procurement.WorkItem{wlIssue(open, false, 1, nil), wlIssue(seen, true, 2, nil), wlIssue(hidden, true, 3, nil), wlIssue(seen, true, 4, nil)}
	f.profile(t, `{}`)
	f.store.EXPECT().ProposedIssues(gomock.Any(), f.tenant, (*uuid.UUID)(nil), []string{"addendum"}, nil, 11).Return(rows, nil)
	f.grants.EXPECT().BatchCheck(gomock.Any(), f.tenant, []port.GrantPair{{TenderID: seen, UserID: f.proc.UserID}, {TenderID: hidden, UserID: f.proc.UserID}}).
		Return([]access.Grant{{Level: access.LevelView}, {}}, nil)
	f.store.EXPECT().ClosingPackages(gomock.Any(), f.tenant, wlNow.Add(36*time.Hour), nil, gomock.Any()).Return(nil, nil)

	items, next, err := f.svc.WorkList(context.Background(), f.proc, procurement.WorkQuery{Issues: true, Closing: true, Limit: 10})

	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{rows[0].PackageID, rows[1].PackageID, rows[3].PackageID}, wlIDs(items), "one batch check per page covers each restricted Tender once")
	assert.Nil(t, next)
}

func TestWorkListSkipsTheGrantCheckWhenNoRowIsRestricted(t *testing.T) {
	f := newWlFixture(t)
	tender := uuid.New()
	rows := []procurement.WorkItem{wlClosing(tender, time.Hour)}
	f.store.EXPECT().ClosingPackages(gomock.Any(), f.tenant, wlNow.Add(36*time.Hour), nil, 11).Return(rows, nil)

	items, _, err := f.svc.WorkList(context.Background(), f.proc, procurement.WorkQuery{Closing: true, Limit: 10})

	require.NoError(t, err)
	assert.Equal(t, wlIDs(rows), wlIDs(items), "a closing-only list reads no profile and needs no grant check")
	assert.True(t, items[0].Flagged, "a Package inside the horizon is inside the 72 hour window")
}

func TestWorkListFailsWhenTheGrantCheckFails(t *testing.T) {
	f := newWlFixture(t)
	rows := []procurement.WorkItem{wlClosing(uuid.New(), time.Hour)}
	rows[0].Restricted = true
	f.store.EXPECT().ClosingPackages(gomock.Any(), f.tenant, gomock.Any(), nil, 11).Return(rows, nil)
	f.grants.EXPECT().BatchCheck(gomock.Any(), f.tenant, gomock.Len(1)).Return(nil, errcode.New(errcode.TenderACLUnavailable, ""))

	_, _, err := f.svc.WorkList(context.Background(), f.proc, procurement.WorkQuery{Closing: true, Limit: 10})

	assert.Equal(t, "TENDER_ACL_UNAVAILABLE", wlCode(t, err))
}

func TestWorkListTakesTheHorizonOfTheRequestOverTheDefault(t *testing.T) {
	f := newWlFixture(t)
	f.store.EXPECT().ClosingPackages(gomock.Any(), f.tenant, wlNow.Add(168*time.Hour), nil, 11).Return(nil, nil)

	_, _, err := f.svc.WorkList(context.Background(), f.proc, procurement.WorkQuery{Closing: true, Horizon: 168 * time.Hour, Limit: 10})

	require.NoError(t, err)
}

func TestWorkListFillsTheRestOfThePageWithClosingPackagesAfterTheIssues(t *testing.T) {
	f := newWlFixture(t)
	tender := uuid.New()
	issues := []procurement.WorkItem{wlIssue(tender, false, 1, nil)}
	closing := []procurement.WorkItem{wlClosing(tender, time.Hour), wlClosing(tender, 2*time.Hour), wlClosing(tender, 3*time.Hour)}
	f.profile(t, `{}`)
	f.store.EXPECT().ProposedIssues(gomock.Any(), f.tenant, (*uuid.UUID)(nil), gomock.Any(), nil, 4).Return(issues, nil)
	f.store.EXPECT().ClosingPackages(gomock.Any(), f.tenant, gomock.Any(), nil, 3).Return(closing, nil)

	items, next, err := f.svc.WorkList(context.Background(), f.proc, procurement.WorkQuery{Issues: true, Closing: true, Limit: 3})

	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{issues[0].PackageID, closing[0].PackageID, closing[1].PackageID}, wlIDs(items))
	require.NotNil(t, next)
	assert.Equal(t, closing[1].CursorOf(), *next)
}

func TestWorkListStopsAtAFullPageOfIssuesAndPointsAtThem(t *testing.T) {
	f := newWlFixture(t)
	tender := uuid.New()
	issues := []procurement.WorkItem{wlIssue(tender, false, 1, nil), wlIssue(tender, false, 2, nil)}
	f.profile(t, `{}`)
	f.store.EXPECT().ProposedIssues(gomock.Any(), f.tenant, (*uuid.UUID)(nil), gomock.Any(), nil, 2).Return(issues, nil)

	items, next, err := f.svc.WorkList(context.Background(), f.proc, procurement.WorkQuery{Issues: true, Closing: true, Limit: 1})

	require.NoError(t, err)
	assert.Equal(t, wlIDs(issues[:1]), wlIDs(items))
	require.NotNil(t, next)
	assert.Equal(t, issues[0].CursorOf(), *next)
}

func TestWorkListRefusesACursorOfAKindTheQueryLeavesOut(t *testing.T) {
	f := newWlFixture(t)
	closing := wlClosing(uuid.New(), time.Hour).CursorOf()
	issue := wlIssue(uuid.New(), false, 1, nil).CursorOf()

	_, _, err := f.svc.WorkList(context.Background(), f.proc, procurement.WorkQuery{Issues: true, After: &closing, Limit: 10})
	assert.Equal(t, "INVALID_CURSOR", wlCode(t, err))
	_, _, err = f.svc.WorkList(context.Background(), f.proc, procurement.WorkQuery{Closing: true, After: &issue, Limit: 10})
	assert.Equal(t, "INVALID_CURSOR", wlCode(t, err))
}

func TestWorkListPointsAtTheClosingPackagesWhenTheIssuesFillThePageExactly(t *testing.T) {
	f := newWlFixture(t)
	issues := []procurement.WorkItem{wlIssue(uuid.New(), false, 1, nil)}
	f.profile(t, `{}`)
	f.store.EXPECT().ProposedIssues(gomock.Any(), f.tenant, (*uuid.UUID)(nil), gomock.Any(), nil, 2).Return(issues, nil)

	items, next, err := f.svc.WorkList(context.Background(), f.proc, procurement.WorkQuery{Issues: true, Closing: true, Limit: 1})

	require.NoError(t, err)
	assert.Equal(t, wlIDs(issues), wlIDs(items))
	require.NotNil(t, next, "the Packages that close are still to come")
	assert.Equal(t, issues[0].CursorOf(), *next)
}

func TestWorkListResumesAClosingCursorWithoutReadingIssues(t *testing.T) {
	f := newWlFixture(t)
	after := wlClosing(uuid.New(), time.Hour).CursorOf()
	f.store.EXPECT().ClosingPackages(gomock.Any(), f.tenant, gomock.Any(), &after, 11).Return(nil, nil)

	_, _, err := f.svc.WorkList(context.Background(), f.proc, procurement.WorkQuery{Issues: true, Closing: true, After: &after, Limit: 10})

	require.NoError(t, err)
}

func TestWorkListReadsOnWhenAWholeBatchIsHiddenRestricted(t *testing.T) {
	f := newWlFixture(t)
	hidden, open := uuid.New(), uuid.New()
	first := []procurement.WorkItem{wlClosing(hidden, time.Hour), wlClosing(hidden, 2*time.Hour)}
	first[0].Restricted, first[1].Restricted = true, true
	second := []procurement.WorkItem{wlClosing(open, 3*time.Hour)}
	f.store.EXPECT().ClosingPackages(gomock.Any(), f.tenant, gomock.Any(), nil, 2).Return(first, nil)
	f.grants.EXPECT().BatchCheck(gomock.Any(), f.tenant, gomock.Len(1)).Return([]access.Grant{{}}, nil)
	after := first[1].CursorOf()
	f.store.EXPECT().ClosingPackages(gomock.Any(), f.tenant, gomock.Any(), &after, 4).Return(second, nil)

	items, next, err := f.svc.WorkList(context.Background(), f.proc, procurement.WorkQuery{Closing: true, Limit: 1})

	require.NoError(t, err)
	assert.Equal(t, wlIDs(second), wlIDs(items), "the next batch is read from the last row examined")
	assert.Nil(t, next)
}

// wlfStore is the work list store over the shared failure-injection rig.
type wlfStore struct {
	portproc.WorkListStore
	r       *pkRig
	issues  []procurement.WorkItem
	closing []procurement.WorkItem
}

func (s *wlfStore) ProposedIssues(context.Context, uuid.UUID, *uuid.UUID, []string, *procurement.Cursor, int) ([]procurement.WorkItem, error) {
	return append([]procurement.WorkItem(nil), s.issues...), s.r.step()
}
func (s *wlfStore) ClosingPackages(context.Context, uuid.UUID, time.Time, *procurement.Cursor, int) ([]procurement.WorkItem, error) {
	rows := append([]procurement.WorkItem(nil), s.closing...)
	s.closing = nil // the next page of the keyset read is empty
	return rows, s.r.step()
}

type wlfProfiles struct {
	port.ProfileSource
	r *pkRig
}

func (p *wlfProfiles) Latest(context.Context, uuid.UUID) (profile.Profile, error) {
	return profile.Profile{}, p.r.step()
}

type wlfGrants struct {
	port.Grants
	r *pkRig
}

func (g *wlfGrants) BatchCheck(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
	if err := g.r.step(); err != nil {
		return nil, err
	}
	return make([]access.Grant, len(pairs)), nil
}

type wlfRig struct {
	*pkRig
	svc   *WorkLists
	store *wlfStore
}

func newWlfRig(t *testing.T) *wlfRig {
	t.Helper()
	r := newPkRig(t)
	w := &wlfRig{pkRig: r, store: &wlfStore{r: r}}
	w.svc = NewWorkLists(WorkListDeps{
		Store: w.store, Tenders: &pkTenders{r: r}, SysDepts: &pkSys{r: r}, Profiles: &wlfProfiles{r: r}, Grants: &wlfGrants{r: r},
		FlagHours: 72, Horizon: 36 * time.Hour,
	})
	w.svc.now = func() time.Time { return r.now }
	return w
}

func wlfSweep(t *testing.T, build func(t *testing.T) *wlfRig, run func(w *wlfRig) error) {
	t.Helper()
	var cur *wlfRig
	pkSweep(t, func(t *testing.T) *pkRig {
		cur = build(t)
		return cur.pkRig
	}, func(*pkRig) error { return run(cur) })
}

func TestWorkListsPassOnADependencyFailure(t *testing.T) {
	restricted := func(t *testing.T) *wlfRig {
		w := newWlfRig(t)
		it := wlClosing(w.tender.ID, time.Hour)
		it.Restricted = true
		w.store.issues = []procurement.WorkItem{wlIssue(w.tender.ID, true, -time.Hour, nil)}
		w.store.closing = []procurement.WorkItem{it}
		return w
	}
	t.Run("the proposed issues of one Tender", func(t *testing.T) {
		wlfSweep(t, restricted, func(w *wlfRig) error {
			_, _, err := w.svc.ProposedIssues(context.Background(), w.id, w.tender.ID, nil, 5)
			return err
		})
	})
	t.Run("the issues then the closing Packages of the work list", func(t *testing.T) {
		wlfSweep(t, restricted, func(w *wlfRig) error {
			_, _, err := w.svc.WorkList(context.Background(), w.id, procurement.WorkQuery{Issues: true, Closing: true, Limit: 5})
			return err
		})
	})
	t.Run("the closing Packages alone", func(t *testing.T) {
		wlfSweep(t, restricted, func(w *wlfRig) error {
			_, _, err := w.svc.WorkList(context.Background(), w.id, procurement.WorkQuery{Closing: true, Limit: 5})
			return err
		})
	})
}

func TestWorkListsPageThroughRowsTheCallerCannotView(t *testing.T) {
	w := newWlfRig(t)
	hidden := wlClosing(w.tender.ID, time.Hour)
	hidden.Restricted = true
	w.store.closing = []procurement.WorkItem{hidden, hidden}

	items, next, err := w.svc.WorkList(context.Background(), w.id, procurement.WorkQuery{Closing: true, Limit: 1})

	require.NoError(t, err)
	assert.Empty(t, items, "§7.5.6 step 6 a restricted Tender without a view grant is left out")
	assert.Nil(t, next)
}

func TestWorkListDoublesTheReadAfterAPassOfHiddenRows(t *testing.T) {
	f := newWlFixture(t)
	hidden := func(n int) []procurement.WorkItem {
		rows := make([]procurement.WorkItem, n)
		for i := range rows {
			rows[i] = wlClosing(uuid.New(), time.Hour)
			rows[i].Restricted = true
		}
		return rows
	}
	var sizes []int
	f.store.EXPECT().ClosingPackages(gomock.Any(), f.tenant, gomock.Any(), gomock.Any(), gomock.Any()).Times(10).
		DoAndReturn(func(_ context.Context, _ uuid.UUID, _ time.Time, _ *procurement.Cursor, n int) ([]procurement.WorkItem, error) {
			sizes = append(sizes, n)
			if len(sizes) < 10 {
				return hidden(n), nil
			}
			return hidden(3), nil
		})
	f.grants.EXPECT().BatchCheck(gomock.Any(), f.tenant, gomock.Any()).AnyTimes().
		DoAndReturn(func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
			assert.LessOrEqual(t, len(pairs), 50, "§16.3 the most pairs one batch check takes")
			return make([]access.Grant, len(pairs)), nil
		})

	items, next, err := f.svc.WorkList(context.Background(), f.proc, procurement.WorkQuery{Closing: true, Limit: 1})

	require.NoError(t, err)
	assert.Empty(t, items)
	assert.Nil(t, next)
	assert.Equal(t, []int{2, 4, 8, 16, 32, 64, 128, 256, 400, 400}, sizes,
		"a pass whose rows are all hidden doubles the next read, up to 400 rows")
}

func TestWorkListFlagsAPassedDueDateAndNotAnAbsentOne(t *testing.T) {
	f := newWlFixture(t)
	passed := wlNow.Add(-time.Hour)
	tender := uuid.New()
	f.profile(t, `{"taxonomy": {}}`)
	f.store.EXPECT().ProposedIssues(gomock.Any(), f.tenant, nil, gomock.Any(), nil, 3).
		Return([]procurement.WorkItem{wlIssue(tender, false, 1, &passed), wlIssue(tender, false, 2, nil)}, nil)

	items, _, err := f.svc.WorkList(context.Background(), f.proc, procurement.WorkQuery{Issues: true, Limit: 2})

	require.NoError(t, err)
	assert.Equal(t, []bool{true, false}, []bool{items[0].Flagged, items[1].Flagged}, "§7.5.6 step 4")
}
