//go:build integration

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

func strp(s string) *string { return &s }

func TestLifecycleStoreTenderRecord(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	store := pglc.NewStore(pool)
	tenant := uuid.New()
	ctx := asTenant(tenant)
	id := uuid.New()
	pct := 40
	in := lifecycle.NewTender{Title: "Bridge works", ClientReference: strp("RFQ-1"), EstimatedValue: strp("1250000.50"),
		EstimatedValueCurrency: strp("AED"), WinProbabilityPct: &pct, ExpectedIssueDate: strp("2026-12-20"), Sector: strp("roads")}

	var created lifecycle.Tender
	require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error {
		var err error
		created, err = store.Insert(ctx, id, tenant, in, time.Now())
		return err
	}))
	assert.Equal(t, lifecycle.StateReceived, created.State)
	assert.Equal(t, "1250000.50", *created.EstimatedValue, "money keeps its decimal places")
	assert.Equal(t, "2026-12-20", *created.ExpectedIssueDate)
	assert.Equal(t, int64(1), created.RecordVersion)

	got, err := store.Get(ctx, tenant, id)
	require.NoError(t, err)
	assert.Equal(t, created.Title, got.Title)
	_, err = store.Get(asTenant(uuid.New()), uuid.New(), id)
	assert.ErrorIs(t, err, lifecycle.ErrNotFound)

	edited, err := store.UpdateMetadata(ctx, tenant, id, lifecycle.Patch{RecordVersion: 1, Title: strp("Bridge works II"),
		Sector: lifecycle.Field[string]{Set: true}})
	require.NoError(t, err)
	assert.Equal(t, "Bridge works II", edited.Title)
	assert.Nil(t, edited.Sector, "a field set to null is cleared")
	assert.Equal(t, int64(2), edited.RecordVersion)

	_, err = store.UpdateMetadata(ctx, tenant, id, lifecycle.Patch{RecordVersion: 1, Title: strp("stale")})
	assert.ErrorIs(t, err, lifecycle.ErrVersionConflict)

	require.NoError(t, store.SetBidCostItems(ctx, tenant, id, map[lifecycle.BidCostCategory]*string{lifecycle.BidCostStaffTime: strp("300")}))
	costed, err := store.UpdateBidCost(ctx, tenant, id, lifecycle.BidCost{RecordVersion: 2, Hours: strp("12.5"), Currency: strp("AED")})
	require.NoError(t, err)
	assert.Equal(t, "12.50", *costed.BidCostHours)
	assert.Equal(t, "300.00", *costed.BidCostAmount, "the amount is the sum of the category rows")

	require.NoError(t, tx.RunInTx(ctx, func(ctx context.Context) error {
		if _, err := store.GetForUpdate(ctx, tenant, id); err != nil {
			return err
		}
		moved, err := store.Move(ctx, tenant, id, lifecycle.StateReceived, lifecycle.StateAssessing)
		assert.Equal(t, lifecycle.StateAssessing, moved.State)
		return err
	}))
	_, err = store.Move(ctx, tenant, id, lifecycle.StateReceived, lifecycle.StateAssessing)
	assert.ErrorIs(t, err, lifecycle.ErrStateChanged, "a move from a state the row has left")
}

func TestLifecycleStoreListAppliesStanding(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	tenant := uuid.New()
	ctx := asTenant(tenant)
	shared := uuid.New()
	ordinary, restricted, sharedTender := uuid.New(), uuid.New(), uuid.New()
	base := time.Now().Add(-time.Hour)
	for i, tid := range []uuid.UUID{ordinary, restricted, sharedTender} {
		_, err := store.Insert(ctx, tid, tenant, lifecycle.NewTender{Title: "T"}, base.Add(time.Duration(i)*time.Minute))
		require.NoError(t, err)
	}
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, restricted)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = ARRAY[$2::uuid] WHERE id = $1`, sharedTender, shared)
	require.NoError(t, err)

	ids := func(f portlc.ListFilter) []uuid.UUID {
		f.TenantID = tenant
		if f.Limit == 0 {
			f.Limit = 10
		}
		rows, err := store.List(ctx, f)
		require.NoError(t, err)
		var out []uuid.UUID
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	assert.Equal(t, []uuid.UUID{sharedTender, restricted, ordinary}, ids(portlc.ListFilter{BroadStanding: true}), "newest received first")
	assert.Equal(t, []uuid.UUID{sharedTender, restricted}, ids(portlc.ListFilter{CallerDepartment: []uuid.UUID{shared}}),
		"a member sees shared Tenders; restricted ones come back for the grant check")
	assert.Equal(t, []uuid.UUID{restricted}, ids(portlc.ListFilter{}))

	page := ids(portlc.ListFilter{BroadStanding: true, Limit: 1})
	first, err := store.Get(ctx, tenant, page[0])
	require.NoError(t, err)
	next := ids(portlc.ListFilter{BroadStanding: true, Limit: 5, AfterReceivedAt: &first.ReceivedAt, AfterID: &first.ID})
	assert.Equal(t, []uuid.UUID{restricted, ordinary}, next, "keyset paging resumes after the cursor")
	assert.Len(t, ids(portlc.ListFilter{BroadStanding: true, States: []lifecycle.State{lifecycle.StateReceived}, TitleContains: strp("t")}), 3)
	assert.Empty(t, ids(portlc.ListFilter{BroadStanding: true, States: []lifecycle.State{lifecycle.StateAssessing, lifecycle.StateActive}}))
	assert.Empty(t, ids(portlc.ListFilter{BroadStanding: true, TitleContains: strp("zzz")}))

	_, err = store.Client(ctx, tenant, uuid.New())
	assert.ErrorIs(t, err, lifecycle.ErrNotFound)
	deps, err := store.WorkingDepartments(ctx, tenant, ordinary)
	require.NoError(t, err)
	assert.Empty(t, deps)
	live, err := store.LiveStages(ctx, tenant, []uuid.UUID{ordinary})
	require.NoError(t, err)
	assert.Empty(t, live[ordinary])
}

func TestLifecycleStoreList_TitleSearchWithLikeWildcards_MatchesThemLiterally(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	tenant := uuid.New()
	ctx := asTenant(tenant)
	titles := []string{"100% sure", "1000 sure", "a_b", "axb", `c:\dir`, `c:xdir`, "Plain Title"}
	base := time.Now().Add(-time.Hour)
	for i, title := range titles {
		_, err := store.Insert(ctx, uuid.New(), tenant, lifecycle.NewTender{Title: title}, base.Add(time.Duration(i)*time.Minute))
		require.NoError(t, err)
	}

	cases := []struct {
		name string
		q    string
		want []string
	}{
		{name: "a percent sign is not a wildcard", q: "100%", want: []string{"100% sure"}},
		{name: "an underscore is not a single-character wildcard", q: "a_b", want: []string{"a_b"}},
		{name: "a backslash is not an escape", q: `c:\d`, want: []string{`c:\dir`}},
		{name: "two percent signs match nothing", q: "%%", want: nil},
		{name: "a lone percent sign matches only the title holding one", q: "%", want: []string{"100% sure"}},
		{name: "the search ignores case", q: "A_B", want: []string{"a_b"}},
		{name: "the search matches a substring", q: "ain tit", want: []string{"Plain Title"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := store.List(ctx, portlc.ListFilter{TenantID: tenant, BroadStanding: true, Limit: 20, TitleContains: &tc.q})
			require.NoError(t, err)
			var got []string
			for _, r := range rows {
				got = append(got, r.Title)
			}
			assert.ElementsMatch(t, tc.want, got)
		})
	}
}

func TestTenderExistsAndRepublishReads(t *testing.T) {
	tenant, tender := acceptedTender(t)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	ctx := asTenant(tenant)

	exists, live, err := store.Exists(ctx, tenant, tender)
	require.NoError(t, err)
	assert.True(t, exists)
	assert.True(t, live)
	exists, _, err = store.Exists(asTenant(uuid.New()), uuid.New(), tender)
	require.NoError(t, err)
	assert.False(t, exists, "a Tender of another tenant does not exist")

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO chain_head (tenant_id, chain_key, last_seq, last_hash)
		VALUES ($1, $2, 3, 'x') ON CONFLICT (chain_key) DO UPDATE SET last_seq = 3`, tenant, tender)
	require.NoError(t, err)
	got, err := store.RestrictedForRepublish(ctx, tenant, uuid.Nil, 10)
	require.NoError(t, err)
	assert.Equal(t, map[uuid.UUID]int64{tender: 3}, got)
	got, err = store.RestrictedForRepublish(ctx, tenant, tender, 10)
	require.NoError(t, err)
	assert.Empty(t, got, "a page starts after the given Tender id")
}

func TestLifecycleStoreReadsTendersByIDAndDepartmentStanding(t *testing.T) {
	tenant, db := uuid.New(), admin(t)
	held := seedTender(t, db, tenant, "on_hold", nil)
	shared := seedTender(t, db, tenant, "assessing", nil)
	elsewhere := seedTender(t, db, uuid.New(), "assessing", nil)
	department := uuid.New()
	_, err := db.Exec(context.Background(), `UPDATE tender SET shared_department_ids = ARRAY[$2::uuid] WHERE id = $1`, shared, department)
	require.NoError(t, err)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	ctx := asTenant(tenant)

	got, err := store.TendersByIDs(ctx, tenant, []uuid.UUID{held, shared, elsewhere})
	require.NoError(t, err)
	byID := map[uuid.UUID]lifecycle.Tender{}
	for _, tn := range got {
		byID[tn.ID] = tn
	}
	require.Len(t, byID, 2, "a Tender of another tenant is not returned")
	assert.Equal(t, lifecycle.StateOnHold, byID[held].State)
	require.NotNil(t, byID[held].HeldFromState)
	assert.Equal(t, lifecycle.StateActive, *byID[held].HeldFromState, "a held Tender names the state it resumes to")
	assert.Equal(t, []uuid.UUID{department}, byID[shared].SharedDepartmentIDs)
	assert.Nil(t, byID[shared].HeldFromState)
	assert.Equal(t, tenant, byID[shared].TenantID)

	standing, err := store.WithDepartmentStanding(ctx, tenant, []uuid.UUID{held, shared, elsewhere}, []uuid.UUID{department})
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{shared}, standing, "only the Tender the department holds a share of")
	none, err := store.WithDepartmentStanding(ctx, tenant, []uuid.UUID{shared}, nil)
	require.NoError(t, err)
	assert.Empty(t, none, "a caller with no departments has no standing")
	none, err = store.WithDepartmentStanding(ctx, tenant, nil, []uuid.UUID{department})
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestLifecycleStoreReadsAClientAndTheLiveDocumentVersion(t *testing.T) {
	tenant, tender := acceptedTender(t)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	ctx := asTenant(tenant)
	client, archived := uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `
		INSERT INTO client_copy (id, tenant_id, name, kind, archived_at, source_version, restore_epoch)
		VALUES ($1, $3, 'Ministry of Works', 'owner', NULL, 1, 0), ($2, $3, 'Old client', 'consultant', now(), 1, 0)`, client, archived, tenant)
	require.NoError(t, err)

	got, err := store.Client(ctx, tenant, client)
	require.NoError(t, err)
	assert.Equal(t, portlc.Client{ID: client, Name: "Ministry of Works"}, got)
	got, err = store.Client(ctx, tenant, archived)
	require.NoError(t, err)
	assert.True(t, got.Archived, "an archived client says so")

	live, err := store.IsLiveDocumentVersion(ctx, tenant, tender, uuid.New())
	require.NoError(t, err)
	assert.False(t, live, "a version that does not exist is not live")
}

func TestLifecycleStoreRefusesInvalidInput(t *testing.T) {
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	tenant, id := uuid.New(), uuid.New()
	ctx := asTenant(tenant)
	bad := "not a value"

	_, err := store.Insert(ctx, id, tenant, lifecycle.NewTender{Title: "T", EstimatedValue: &bad}, time.Now())
	assert.ErrorContains(t, err, "estimated value")
	_, err = store.Insert(ctx, id, tenant, lifecycle.NewTender{Title: "T", ExpectedIssueDate: &bad}, time.Now())
	assert.ErrorContains(t, err, "expected issue date")
	_, err = store.UpdateMetadata(ctx, tenant, id, lifecycle.Patch{EstimatedValue: lifecycle.Field[string]{Set: true, Value: &bad}})
	assert.ErrorContains(t, err, "estimated value")
	_, err = store.UpdateMetadata(ctx, tenant, id, lifecycle.Patch{ExpectedIssueDate: lifecycle.Field[string]{Set: true, Value: &bad}})
	assert.ErrorContains(t, err, "expected issue date")
	_, err = store.UpdateBidCost(ctx, tenant, id, lifecycle.BidCost{Hours: &bad})
	assert.ErrorContains(t, err, "hours")
	err = store.SetBidCostItems(ctx, tenant, id, map[lifecycle.BidCostCategory]*string{lifecycle.BidCostBonds: &bad})
	assert.ErrorContains(t, err, "category bonds")
	_, err = store.MoveToContracted(ctx, tenant, id, lifecycle.StateWon, bad)
	assert.Error(t, err, "a contract date that is not a date")
}

func TestLifecycleStoreSetsStagesWantedAndRefusesCancellation(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", true)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	ctx := asTenant(tenant)
	wanted := func() string {
		var w string
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT engine_wanted::text FROM stage WHERE id = $1`, stage).Scan(&w))
		return w
	}

	require.NoError(t, store.SetStagesWanted(ctx, tenant, tender, lifecycle.PosturePaused))
	assert.Equal(t, "paused", wanted())
	require.NoError(t, store.SetStagesWanted(ctx, tenant, tender, lifecycle.PostureRunning))
	assert.Equal(t, "running", wanted())
	assert.Error(t, store.SetStagesWanted(ctx, tenant, tender, lifecycle.PostureCancelled), "a cancel goes through the Stage move")
	assert.Equal(t, "running", wanted(), "the refused cancel changes nothing")

	assert.ErrorIs(t, store.MoveStage(ctx, tenant, stage, "cancelled", "cancelled"), lifecycle.ErrStateChanged,
		"a Stage move from a state the Stage is not in")
	none, err := store.LiveStages(ctx, tenant, nil)
	require.NoError(t, err)
	assert.Empty(t, none, "no Tenders asked for, no Stages read")
}

func TestLifecycleStoreAnswersADeadConnection(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	ctx, cancel := context.WithCancel(asTenant(uuid.New()))
	cancel()
	id, other := uuid.New(), uuid.New()
	ids := []uuid.UUID{id}
	checks := map[string]func() error{
		"Exists":                 func() error { _, _, err := store.Exists(ctx, id, other); return err },
		"RestrictedForRepublish": func() error { _, err := store.RestrictedForRepublish(ctx, id, other, 10); return err },
		"TendersByIDs":           func() error { _, err := store.TendersByIDs(ctx, id, ids); return err },
		"WithDepartmentStanding": func() error { _, err := store.WithDepartmentStanding(ctx, id, ids, ids); return err },
		"Insert": func() error {
			_, err := store.Insert(ctx, id, id, lifecycle.NewTender{Title: "T"}, time.Now())
			return err
		},
		"List":                  func() error { _, err := store.List(ctx, portlc.ListFilter{TenantID: id, Limit: 1}); return err },
		"Client":                func() error { _, err := store.Client(ctx, id, other); return err },
		"WorkingDepartments":    func() error { _, err := store.WorkingDepartments(ctx, id, other); return err },
		"LiveStages":            func() error { _, err := store.LiveStages(ctx, id, ids); return err },
		"LockLiveStages":        func() error { _, err := store.LockLiveStages(ctx, id, other); return err },
		"IsLiveDocumentVersion": func() error { _, err := store.IsLiveDocumentVersion(ctx, id, other, other); return err },
		"UpdateMetadata":        func() error { _, err := store.UpdateMetadata(ctx, id, other, lifecycle.Patch{}); return err },
		"Move": func() error {
			_, err := store.Move(ctx, id, other, lifecycle.StateReceived, lifecycle.StateAssessing)
			return err
		},
		"MoveStage":               func() error { return store.MoveStage(ctx, id, other, "running", "cancelled") },
		"RaiseDepartmentsVersion": func() error { _, err := store.RaiseDepartmentsVersion(ctx, id, other); return err },
		"ShareDepartment":         func() error { _, _, err := store.ShareDepartment(ctx, id, other, id); return err },
		"Restrict":                func() error { _, _, err := store.Restrict(ctx, id, other); return err },
		"Stages":                  func() error { _, err := store.Stages(ctx, id, other, false, nil, 1); return err },
		"Stage":                   func() error { _, err := store.Stage(ctx, id, other, id); return err },
		"LockStage":               func() error { _, err := store.LockStage(ctx, id, other, id); return err },
		"StagesOfInstances":       func() error { _, err := store.StagesOfInstances(ctx, id, ids); return err },
		"EngineStage":             func() error { _, err := store.EngineStage(ctx, id, other); return err },
		"ClaimEngineCalls":        func() error { _, err := store.ClaimEngineCalls(ctx, 1, time.Minute); return err },
		"Failure":                 func() error { _, err := store.Failure(ctx, id, other); return err },
		"Failures":                func() error { _, err := store.Failures(ctx, id, lifecycle.FailureFilter{Limit: 1}); return err },
		"PurgeStillDue":           func() error { _, err := store.PurgeStillDue(ctx, id, other); return err },
		"Purge":                   func() error { _, _, err := store.Purge(ctx, id, other); return err },
		"ObjectsOf":               func() error { _, err := store.ObjectsOf(ctx, id, other); return err },
	}
	for name, run := range checks {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, run(), context.Canceled, "a call on a dead connection fails, never reads as an empty answer")
		})
	}
}

func TestTenderExistsIsLiveUntilTheTenderCloses(t *testing.T) {
	tenant, db := uuid.New(), admin(t)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	read := func(t *testing.T, id uuid.UUID) bool {
		exists, live, err := store.Exists(asTenant(tenant), tenant, id)
		require.NoError(t, err)
		assert.True(t, exists)
		return live
	}
	for _, state := range []string{"received", "assessing", "active", "submitted", "won", "on_hold"} {
		t.Run(state, func(t *testing.T) {
			assert.True(t, read(t, seedTender(t, db, tenant, state, nil)))
		})
	}
	// The moves from received into each closed state.
	closed := map[string][]string{
		"rejected": {"rejected"}, "declined": {"assessing", "declined"}, "lapsed": {"assessing", "lapsed"}, "withdrawn": {"withdrawn"},
		"lost": {"assessing", "active", "submitted", "lost"}, "contracted": {"assessing", "active", "submitted", "won", "contracted"},
	}
	for state, path := range closed {
		t.Run(state, func(t *testing.T) {
			id := seedTender(t, db, tenant, "received", nil)
			for _, step := range path {
				_, err := db.Exec(context.Background(), `UPDATE tender SET state = $2::text::tender_state,
					terminal_at = CASE WHEN $2::text IN ('rejected','declined','contracted','lost','lapsed','withdrawn') THEN now() END,
					contract_executed_on = CASE WHEN $2::text = 'contracted' THEN now()::date END WHERE id = $1`, id, step)
				require.NoError(t, err)
			}
			assert.False(t, read(t, id))
		})
	}
}
