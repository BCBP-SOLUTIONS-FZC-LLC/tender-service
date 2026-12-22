//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-pgcommon/v2/pkg/pgcommon"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	lifecyclehttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func codeName(t *testing.T, err error) string {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	return e.Code.Name()
}

func TestStageListAndCancel(t *testing.T) {
	svc := tenderService(t)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	ctx := asTenant(id.TenantID)
	d, _, err := svc.Create(ctx, id, &write.Key{Value: "create", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	tid := d.ID
	_, _, err = svc.Accept(ctx, id, &write.Key{Value: "accept", Fingerprint: "a"}, tid, nil)
	require.NoError(t, err)
	first := insertStage(t, id.TenantID, tid, "bid_preparation", true)
	second := insertStage(t, id.TenantID, tid, "expression_of_interest", false)

	page, err := svc.Stages(ctx, id, tid, false, nil, 1)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.NotNil(t, page.Next)
	rest, err := svc.Stages(ctx, id, tid, false, page.Next, 1)
	require.NoError(t, err)
	require.Len(t, rest.Items, 1)
	assert.Nil(t, rest.Next)
	assert.ElementsMatch(t, []uuid.UUID{first, second}, []uuid.UUID{page.Items[0].ID, rest.Items[0].ID})

	st, _, err := svc.CancelStage(ctx, id, &write.Key{Value: "cancel", Fingerprint: "x"}, tid, first, "assigned in error")
	require.NoError(t, err)
	assert.Equal(t, "cancelled", st.State)
	assert.Equal(t, lifecycle.PostureCancelled, st.Wanted, "the trigger sets the wanted posture")
	assert.NotNil(t, st.EndedAt)

	_, replayed, err := svc.CancelStage(ctx, id, &write.Key{Value: "cancel", Fingerprint: "x"}, tid, first, "assigned in error")
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Len(t, lifecycleEntries(t, tid.String(), "StageCancelled"), 1, "a replay records nothing")
	assert.Empty(t, lifecycleEvents(t, tid.String(), "TenderDepartmentsChanged"), "no Deliverable was abandoned, so no department changed")

	_, _, err = svc.CancelStage(ctx, id, &write.Key{Value: "again", Fingerprint: "y"}, tid, first, "again")
	assert.Equal(t, "STAGE_ENDED", codeName(t, err))
	_, _, err = svc.CancelStage(ctx, id, &write.Key{Value: "other", Fingerprint: "z"}, uuid.New(), first, "x")
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))
	_, _, err = svc.CancelStage(ctx, id, &write.Key{Value: "missing", Fingerprint: "m"}, tid, uuid.New(), "x")
	assert.Equal(t, "STAGE_NOT_FOUND", codeName(t, err))

	live, err := svc.Stages(ctx, id, tid, true, nil, 10)
	require.NoError(t, err)
	require.Len(t, live.Items, 1, "live only leaves out the cancelled Stage")
	assert.Equal(t, second, live.Items[0].ID)

	_, _, err = svc.Hold(ctx, id, &write.Key{Value: "hold", Fingerprint: "h"}, tid, svclc.Hold{Reason: "client asked"})
	require.NoError(t, err)
	_, _, err = svc.CancelStage(ctx, id, &write.Key{Value: "held", Fingerprint: "hh"}, tid, second, "x")
	assert.Equal(t, "TENDER_ON_HOLD", codeName(t, err))

	var entryType string
	var text bool
	require.NoError(t, admin(t).QueryRow(context.Background(), `
		SELECT l.entry_type, EXISTS (SELECT 1 FROM evidence_entry_text x WHERE x.entry_id = l.id)
		FROM evidence_log l WHERE l.chain_key = $1 AND l.entry_type = 'StageCancelled'`, tid).Scan(&entryType, &text))
	assert.True(t, text, "the reason is kept in the entry-text row")
}

func TestStageStoreScopesLocksToTheirTender(t *testing.T) {
	tenant, tender := acceptedTender(t)
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	ctx := asTenant(tenant)

	got, err := store.LockStage(ctx, tenant, tender, stage)
	require.NoError(t, err)
	assert.Equal(t, stage, got.ID)
	_, err = store.LockStage(ctx, tenant, uuid.New(), stage)
	assert.ErrorIs(t, err, lifecycle.ErrNotFound, "a Stage is not locked through another Tender's id")
	_, err = store.Stage(ctx, tenant, tender, uuid.New())
	assert.ErrorIs(t, err, lifecycle.ErrNotFound)

	refusal, err := store.StartRefusal(ctx, tenant, stage)
	require.NoError(t, err)
	assert.Empty(t, refusal.Code, "a Stage whose start was never refused has no refusal code")
	empty, err := store.StagesOfInstances(ctx, tenant, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)
}

func TestStageStoreInsertsAStageWithNoOverrides(t *testing.T) {
	tenant, tender := acceptedTender(t)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	ctx := asTenant(tenant)
	n := lifecycle.NewStage{ID: uuid.New(), TenantID: tenant, TenderID: tender, Type: "bid_preparation", WorkflowID: uuid.New(),
		WorkflowVersionID: uuid.New(), StartedBy: uuid.New()}

	got, err := store.InsertStage(ctx, n)
	require.NoError(t, err)
	assert.Equal(t, n.ID, got.ID)
	assert.Equal(t, "bid_preparation", got.Type)
	var overrides string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT assignee_overrides::text FROM stage WHERE id = $1`, n.ID).Scan(&overrides))
	assert.JSONEq(t, `{}`, overrides, "a Stage with no overrides stores an empty map, never null")

	_, err = store.InsertStage(ctx, n)
	assert.Error(t, err, "a Stage id is used once")

	byService := n
	byService.ID, byService.StartedByService = uuid.New(), true
	_, err = store.InsertStage(ctx, byService)
	require.NoError(t, err)
	loop := pglc.NewStore(tenantPool(t, postgres.RoleLoop))
	for id, want := range map[uuid.UUID]bool{n.ID: false, byService.ID: true} {
		st, err := loop.EngineStage(asTenant(tenant), tenant, id)
		require.NoError(t, err)
		assert.Equal(t, want, st.StartedByService, "the marker is stored as inserted and read back")
	}
}

func TestStageCancellationReturnsEveryStoreAndPeerFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		svc, id := tenderServiceWith(t, f), tenderAdmin()
		tender := movedTender(t, svc, id, "assessing")
		stage := insertStage(t, id.TenantID, tender, "bid_preparation", true)
		return failureScenario{writes: tenderWrites(t, tender), run: func() error {
			ctx := asTenant(id.TenantID)
			if _, err := svc.Stage(ctx, id, tender, stage); err != nil {
				return err
			}
			_, _, err := svc.CancelStage(ctx, id, &write.Key{Value: "cancel", Fingerprint: "x"}, tender, stage, "assigned in error")
			return err
		}}
	}, nil, nil)
}

func TestStageCancellationOfAClosedTenderIsRefused(t *testing.T) {
	svc, id := tenderService(t), tenderAdmin()
	ctx := asTenant(id.TenantID)
	tender := movedTender(t, svc, id, "assessing")
	stage := insertStage(t, id.TenantID, tender, "bid_preparation", true)
	closeTender(t, tender)
	_, _, err := svc.CancelStage(ctx, id, &write.Key{Value: "closed", Fingerprint: "c"}, tender, stage, "x")
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed Tender's Stages are not cancelled")
}

func lifecycleStageState(t *testing.T, stage uuid.UUID) string {
	t.Helper()
	var state string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM stage WHERE id = $1`, stage).Scan(&state))
	return state
}

func lifecycleCancelEntries(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'StageCancelled'`, tender).Scan(&n))
	return n
}

func lifecycleCancelPath(tender, stage any) string {
	return "/api/v1/tenders/" + fmt.Sprint(tender) + "/workflows/" + fmt.Sprint(stage) + "/cancel"
}

func TestStageCancellationRefusesACallerWithoutTheTenderAdminRole(t *testing.T) {
	e := newLCHTTP(t)
	tender, stage := e.staged(t, "Bridge works")
	id := stage["id"].(string)

	other := e.person(identity.RoleTenantAdmin)
	e.api.keyed(other, http.MethodPost, lifecycleCancelPath(tender, id), map[string]any{"reason": "wrong workflow"}).
		refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	assert.Equal(t, "in_progress", lifecycleStageState(t, uuid.MustParse(id)), "a refused caller changes nothing")
}

func TestStageCancellationReasonLimitCountsCharacters(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		status int
		code   string
	}{
		{"2000 characters, more than 2000 bytes", strings.Repeat("\u00e9", 2000), http.StatusOK, ""},
		{"2001 characters", strings.Repeat("a", 2001), http.StatusBadRequest, "VALIDATION_FAILED"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLCHTTP(t)
			tender, stage := e.staged(t, "Bridge works")
			id := stage["id"].(string)
			got := e.api.keyed(e.admin, http.MethodPost, lifecycleCancelPath(tender, id), map[string]any{"reason": tc.reason})
			if tc.code == "" {
				got.ok(t, tc.status)
				assert.Equal(t, "cancelled", lifecycleStageState(t, uuid.MustParse(id)))
				return
			}
			got.refused(t, tc.status, tc.code)
			assert.Contains(t, string(got.Body), "reason")
			assert.Equal(t, "in_progress", lifecycleStageState(t, uuid.MustParse(id)))
		})
	}
}

func TestStageCancellationReplayWithAnotherReasonIsRefused(t *testing.T) {
	e := newLCHTTP(t)
	tender, stage := e.staged(t, "Bridge works")
	path, key := lifecycleCancelPath(tender, stage["id"].(string)), uuid.NewString()

	e.api.do(e.admin, http.MethodPost, path, map[string]any{"reason": "wrong workflow"}, "Idempotency-Key", key).ok(t, http.StatusOK)
	e.api.do(e.admin, http.MethodPost, path, map[string]any{"reason": "another reason"}, "Idempotency-Key", key).
		refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
	assert.Equal(t, 1, lifecycleCancelEntries(t, uuid.MustParse(tender)))
}

func TestStageCancellationWithAKeyStillInFlightIsRefused(t *testing.T) {
	e := newLCHTTP(t)
	tender, stage := e.staged(t, "Bridge works")
	path, key := lifecycleCancelPath(tender, stage["id"].(string)), uuid.NewString()
	body := map[string]any{"reason": "wrong workflow"}

	e.api.do(e.admin, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusOK)
	// The key row is made to look like a request that claimed it and has not finished, with a lease that has a day to run.
	_, err := admin(t).Exec(context.Background(), `WITH old AS (DELETE FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2 RETURNING *)
		INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, expires_at)
		SELECT tenant_id, idempotency_key, fingerprint, now() + interval '1 day', expires_at FROM old`, e.admin.TenantID, key)
	require.NoError(t, err)

	e.api.do(e.admin, http.MethodPost, path, body, "Idempotency-Key", key).refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")
	assert.Equal(t, 1, lifecycleCancelEntries(t, uuid.MustParse(tender)), "the request in flight is not run a second time")
}

func TestStageCancellationOnARestrictedTenderNeedsAnEditGrant(t *testing.T) {
	e := newLCHTTP(t)
	tender, stage := e.staged(t, "Bridge works")
	id := stage["id"].(string)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	holder := e.person(identity.RoleTenderAdmin)
	e.acl.grants[holder.UserID] = lifecycle.AccessGrant{UserID: holder.UserID, Level: access.LevelView}
	path := lifecycleCancelPath(tender, id)

	e.api.keyed(holder, http.MethodPost, path, map[string]any{"reason": "wrong workflow"}).refused(t, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT")
	assert.Equal(t, "in_progress", lifecycleStageState(t, uuid.MustParse(id)))

	e.acl.grants[holder.UserID] = lifecycle.AccessGrant{UserID: holder.UserID, Level: access.LevelEdit}
	e.api.keyed(holder, http.MethodPost, path, map[string]any{"reason": "wrong workflow"}).ok(t, http.StatusOK)
	assert.Equal(t, "cancelled", lifecycleStageState(t, uuid.MustParse(id)), "an edit grant is enough")
}

func TestStageCancellationAnswersAStageOfAnotherTenderOrTenantAsNotFound(t *testing.T) {
	e := newLCHTTP(t)
	tender, stage := e.staged(t, "Bridge works")
	sameTenant := insertStage(t, e.admin.TenantID, uuid.MustParse(e.accepted(t, "Tunnel")), "bid_preparation", true)
	otherTenant, otherTender := acceptedTender(t)
	foreign := insertStage(t, otherTenant, otherTender, "bid_preparation", true)

	for name, id := range map[string]uuid.UUID{"another Tender of the tenant": sameTenant, "another tenant": foreign} {
		t.Run(name, func(t *testing.T) {
			e.api.keyed(e.admin, http.MethodPost, lifecycleCancelPath(tender, id), map[string]any{"reason": "wrong workflow"}).
				refused(t, http.StatusNotFound, "STAGE_NOT_FOUND")
			assert.Equal(t, "in_progress", lifecycleStageState(t, id), "the Stage is left as it was")
		})
	}
	assert.Equal(t, "in_progress", lifecycleStageState(t, uuid.MustParse(stage["id"].(string))))
}

func TestStageCancellationRefusesAStageWithNoMoveToCancelled(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Bridge works")
	stage := insertStage(t, e.admin.TenantID, uuid.MustParse(tender), "bid_preparation", true)
	// Every live state of the seeded machines can be cancelled, so the Stage is made one that ended and was then
	// reopened by hand: its state has no move to cancelled.
	for _, q := range []string{`UPDATE stage SET state = 'withdrawn' WHERE id = $1`, `UPDATE stage SET ended_at = NULL WHERE id = $1`} {
		_, err := admin(t).Exec(context.Background(), q, stage)
		require.NoError(t, err)
	}

	e.api.keyed(e.admin, http.MethodPost, lifecycleCancelPath(tender, stage), map[string]any{"reason": "wrong workflow"}).
		refused(t, http.StatusConflict, "STAGE_CANCEL_NOT_ALLOWED")
	assert.Equal(t, "withdrawn", lifecycleStageState(t, stage))
}

func TestStageCancellationShowsTheEnginePostureTheStageStored(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Bridge works")
	stage := insertStage(t, e.admin.TenantID, uuid.MustParse(tender), "bid_preparation", true)

	got := e.api.keyed(e.admin, http.MethodPost, lifecycleCancelPath(tender, stage), map[string]any{"reason": "wrong workflow"}).ok(t, http.StatusOK).JSON(t)

	var wanted, applied string
	var attempts int
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT engine_wanted::text, engine_applied::text, engine_attempts, workflow_instance_id
		FROM stage WHERE id = $1`, stage).Scan(&wanted, &applied, &attempts, &instance))
	assert.Equal(t, "running", got["engine_applied"], "the posture the engine last applied is shown, not null")
	assert.Equal(t, applied, got["engine_applied"])
	assert.Equal(t, "cancelled", got["engine_wanted"])
	assert.Equal(t, wanted, got["engine_wanted"])
	assert.EqualValues(t, attempts, got["engine_attempts"])
	assert.Equal(t, instance.String(), got["workflow_instance_id"])
}

// lifecycleCancelEnv is the Tender service over the real stores behind the real Lifecycle routes, with a switch on the
// encryption call and a hook around the Tender row lock and the Stage re-read.
type lifecycleCancelEnv struct {
	api    *httpAPI
	svc    *svclc.Tenders
	store  *lifecycleStageStore
	crypto *lifecycleCrypto
	admin  identity.Identity
	tender uuid.UUID
}

type lifecycleCrypto struct {
	openCrypto
	down atomic.Bool
}

func (c *lifecycleCrypto) Encrypt(ctx context.Context, tenantID uuid.UUID, table string, id uuid.UUID, plain []byte) (string, error) {
	if c.down.Load() {
		return "", errcode.New(errcode.EncryptionUnavailable, "")
	}
	return c.openCrypto.Encrypt(ctx, tenantID, table, id, plain)
}

// lifecycleStageStore passes every call to the real store. before and after run around the Tender row lock; hideStage
// answers the Stage read as absent.
type lifecycleStageStore struct {
	portlc.Store
	before, after func()
	hideStage     atomic.Bool
}

func (s *lifecycleStageStore) GetForUpdate(ctx context.Context, tenantID, id uuid.UUID) (lifecycle.Tender, error) {
	if s.before != nil {
		s.before()
	}
	t, err := s.Store.GetForUpdate(ctx, tenantID, id)
	if err == nil && s.after != nil {
		s.after()
	}
	return t, err
}

func (s *lifecycleStageStore) Stage(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (lifecycle.Stage, error) {
	if s.hideStage.Load() {
		return lifecycle.Stage{}, lifecycle.ErrNotFound
	}
	return s.Store.Stage(ctx, tenantID, tenderID, stageID)
}

func newLifecycleCancelEnv(t *testing.T, pool *pgcommon.Pool) *lifecycleCancelEnv {
	t.Helper()
	if pool == nil {
		pool = tenantPool(t, postgres.RoleApp)
	}
	ctrl := gomock.NewController(t)
	store := &lifecycleStageStore{Store: pglc.NewStore(pool)}
	crypto := &lifecycleCrypto{}
	standing := svclc.NewAccess(systemDepartments(ctrl), mocks.NewMockGrants(ctrl), store)
	writes := write.NewRunner(postgres.NewTransactor(pool), pgidem.NewStore())
	svc := svclc.NewTenders(standing, store, pgevidence.NewLog(), postgres.NewOutbox(), writes, crypto)
	e := &lifecycleCancelEnv{svc: svc, store: store, crypto: crypto, admin: tenderAdmin(),
		api: newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Tenders: svc}))}
	ctx := asTenant(e.admin.TenantID)
	d, _, err := svc.Create(ctx, e.admin, &write.Key{Value: "create", Fingerprint: "c"}, lifecycle.NewTender{Title: "Bridge works"})
	require.NoError(t, err)
	_, _, err = svc.Accept(ctx, e.admin, &write.Key{Value: "accept", Fingerprint: "a"}, d.ID, nil)
	require.NoError(t, err)
	e.tender = d.ID
	return e
}

func (e *lifecycleCancelEnv) cancel(stage uuid.UUID, key string) *apiResponse {
	return e.api.do(e.admin, http.MethodPost, lifecycleCancelPath(e.tender, stage), map[string]any{"reason": "wrong workflow"}, "Idempotency-Key", key)
}

func TestStageCancellationReplayAfterTheTenderLeftTheStateAnswersTheFirstResult(t *testing.T) {
	cases := []struct {
		name string
		move func(t *testing.T, e *lifecycleCancelEnv)
	}{
		{"on hold", func(t *testing.T, e *lifecycleCancelEnv) {
			_, _, err := e.svc.Hold(asTenant(e.admin.TenantID), e.admin, &write.Key{Value: "hold", Fingerprint: "h"}, e.tender, svclc.Hold{Reason: "client asked"})
			require.NoError(t, err)
		}},
		{"closed", func(t *testing.T, e *lifecycleCancelEnv) { closeTender(t, e.tender) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleCancelEnv(t, nil)
			stage, key := insertStage(t, e.admin.TenantID, e.tender, "bid_preparation", true), uuid.NewString()
			first := e.cancel(stage, key).ok(t, http.StatusOK).JSON(t)

			tc.move(t, e)
			other := e.cancel(stage, uuid.NewString())
			require.GreaterOrEqual(t, other.Status, http.StatusBadRequest, "a new key is refused in this state")

			replay := e.cancel(stage, key).ok(t, http.StatusOK).JSON(t)
			assert.Equal(t, first["id"], replay["id"])
			assert.Equal(t, "cancelled", replay["state"], "the Stage is read back, not re-run")
			assert.Equal(t, 1, lifecycleCancelEntries(t, e.tender))
		})
	}
}

func TestStageCancellationAnswersAnEncryptionOutage(t *testing.T) {
	e := newLifecycleCancelEnv(t, nil)
	stage := insertStage(t, e.admin.TenantID, e.tender, "bid_preparation", true)
	e.crypto.down.Store(true)

	e.cancel(stage, uuid.NewString()).refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")
	assert.Equal(t, "in_progress", lifecycleStageState(t, stage), "nothing is written when the reason cannot be encrypted")
	assert.Zero(t, lifecycleCancelEntries(t, e.tender))
}

func TestStageCancellationAnswersAStageThatIsGoneAfterTheCommit(t *testing.T) {
	e := newLifecycleCancelEnv(t, nil)
	stage := insertStage(t, e.admin.TenantID, e.tender, "bid_preparation", true)
	e.store.hideStage.Store(true)

	e.cancel(stage, uuid.NewString()).refused(t, http.StatusNotFound, "STAGE_NOT_FOUND")
	assert.Equal(t, "cancelled", lifecycleStageState(t, stage), "the cancellation itself was committed")
}

func TestStageCancellationsOnOneStageEndOneAndRefuseTheOther(t *testing.T) {
	e := newLifecycleCancelEnv(t, nil)
	stage := insertStage(t, e.admin.TenantID, e.tender, "bid_preparation", true)
	entered, release, secondArrived := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var arrivals, holders atomic.Int32
	// The caller that takes the Tender row lock first holds it until the other has arrived and is waiting on the lock,
	// so the two requests overlap whichever goroutine wins.
	e.store.before = func() {
		if arrivals.Add(1) == 2 {
			close(secondArrived)
		}
	}
	e.store.after = func() {
		if holders.Add(1) == 1 {
			close(entered)
			<-release
		}
	}

	type outcome struct {
		stage lifecycle.Stage
		err   error
	}
	results := make(chan outcome, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, _, err := e.svc.CancelStage(asTenant(e.admin.TenantID), e.admin, &write.Key{Value: uuid.NewString(), Fingerprint: "x"}, e.tender, stage, "assigned in error")
			results <- outcome{st, err}
		}()
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			close(release)
		}
	}
	defer func() { releaseOnce(); wg.Wait() }()

	for name, ch := range map[string]chan struct{}{"the first request took the Tender lock": entered, "the second request reached the lock": secondArrived} {
		select {
		case <-ch:
		case <-time.After(30 * time.Second):
			t.Fatal(name + ": timed out")
		}
	}
	watcher := admin(t)
	require.Eventually(t, func() bool {
		var waiting int
		err := watcher.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()
			AND wait_event_type = 'Lock' AND query LIKE '%FOR UPDATE%'`).Scan(&waiting)
		return err == nil && waiting >= 1
	}, 30*time.Second, 5*time.Millisecond, "the second request waits on the Tender row the first one holds")
	releaseOnce()

	var done, refused []outcome
	for range 2 {
		select {
		case o := <-results:
			if o.err == nil {
				done = append(done, o)
			} else {
				refused = append(refused, o)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("a cancellation did not finish")
		}
	}
	require.Len(t, done, 1)
	require.Len(t, refused, 1)
	assert.Equal(t, "cancelled", done[0].stage.State)
	ec, ok := errcode.As(refused[0].err)
	require.True(t, ok, "%v", refused[0].err)
	assert.Equal(t, "STAGE_ENDED", ec.Code.Name())
	assert.Equal(t, http.StatusConflict, ec.Code.Status())
	assert.Equal(t, 1, lifecycleCancelEntries(t, e.tender), "only the winner writes the entry")
}

func TestStageCancellationAnswersATenderLockTimeoutAsUnavailable(t *testing.T) {
	pool, err := pgcommon.NewPool(context.Background(), pgcommon.Config{
		DSN: roleDSN(postgres.RoleApp, "tender"), PoolName: "test", MaxConns: 2, GUCProvider: pgcommon.GUCSetFromContext,
		PGBouncerMode: true, LockTimeout: 200 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	e := newLifecycleCancelEnv(t, pool)
	stage := insertStage(t, e.admin.TenantID, e.tender, "bid_preparation", true)

	holder, err := pgx.Connect(context.Background(), suite.adminDSN)
	require.NoError(t, err)
	defer func() { _ = holder.Close(context.Background()) }()
	hold, err := holder.Begin(context.Background())
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(context.Background()) }()
	_, err = hold.Exec(context.Background(), `SELECT 1 FROM tender WHERE id = $1 FOR UPDATE`, e.tender)
	require.NoError(t, err)

	e.cancel(stage, uuid.NewString()).refused(t, http.StatusServiceUnavailable, "TENDER_UNAVAILABLE")
	assert.Equal(t, "in_progress", lifecycleStageState(t, stage))
}

func lifecycleStageListPath(tender string, query string) string {
	if query == "" {
		return "/api/v1/tenders/" + tender + "/workflows"
	}
	return "/api/v1/tenders/" + tender + "/workflows?" + query
}

func lifecycleStageIDs(page []map[string]any) []string {
	out := make([]string, len(page))
	for i, it := range page {
		out[i], _ = it["id"].(string)
	}
	return out
}

func TestStageListOfATenderWithNoStagesIsAnEmptyPage(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Bridge works")

	got := e.api.do(e.admin, http.MethodGet, lifecycleStageListPath(tender, ""), nil).ok(t, http.StatusOK)

	assert.Equal(t, []any{}, got.JSON(t)["items"], "an empty page lists [], not null")
	got.lastPage(t)
}

func TestStageListPageHoldsAtMostTheLimit(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Bridge works")
	for _, kind := range []string{"bid_preparation", "prequalification", "tender_strategy"} {
		insertStage(t, e.admin.TenantID, uuid.MustParse(tender), kind, false)
	}

	one := e.api.do(e.admin, http.MethodGet, lifecycleStageListPath(tender, "limit=1"), nil).ok(t, http.StatusOK)
	assert.Len(t, one.Items(t), 1)
	assert.NotEmpty(t, one.Next(t), "a Stage beyond the page leaves a cursor")

	most := e.api.do(e.admin, http.MethodGet, lifecycleStageListPath(tender, "limit=100"), nil).ok(t, http.StatusOK)
	assert.Len(t, most.Items(t), 3, "a limit above the count lists every Stage")
	most.lastPage(t)
}

func TestStageListOnARestrictedTenderNeedsAGrantToSeeIt(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Bridge works")
	stage := insertStage(t, e.admin.TenantID, uuid.MustParse(tender), "bid_preparation", true)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	holder := e.person(identity.RoleTenderAdmin)
	path := lifecycleStageListPath(tender, "")

	e.api.do(holder, http.MethodGet, path, nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	e.acl.grants[holder.UserID] = lifecycle.AccessGrant{UserID: holder.UserID, Level: access.LevelView}
	got := e.api.do(holder, http.MethodGet, path, nil).ok(t, http.StatusOK)
	assert.Equal(t, []string{stage.String()}, lifecycleStageIDs(got.Items(t)), "a view grant is enough to list")
}

func TestStageListShowsTheEnginePostureOrNull(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Bridge works")
	started := insertStage(t, e.admin.TenantID, uuid.MustParse(tender), "bid_preparation", true)
	waiting := insertStage(t, e.admin.TenantID, uuid.MustParse(tender), "prequalification", false)

	got := e.api.do(e.admin, http.MethodGet, lifecycleStageListPath(tender, ""), nil).ok(t, http.StatusOK)

	applied := map[string]any{}
	for _, it := range got.Items(t) {
		require.Contains(t, it, "engine_applied", "the field is always present")
		applied[it["id"].(string)] = it["engine_applied"]
	}
	assert.Equal(t, map[string]any{started.String(): "running", waiting.String(): nil}, applied)
	got.lastPage(t)
}

func TestStageListOrdersNewestFirstWithTiesByIDDescending(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Bridge works")
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	stage := func(kind string, created time.Time, ended bool) string {
		id := insertStage(t, e.admin.TenantID, uuid.MustParse(tender), kind, false)
		q := `UPDATE stage SET created_at = $2 WHERE id = $1`
		if ended {
			q = `UPDATE stage SET created_at = $2, state = 'cancelled', ended_at = $2 WHERE id = $1`
		}
		_, err := admin(t).Exec(context.Background(), q, id, created)
		require.NoError(t, err)
		return id.String()
	}
	liveA, liveB := stage("bid_preparation", base, false), stage("prequalification", base, false)
	newest, oldest := stage("tender_strategy", base.Add(time.Hour), true), stage("bid_no_bid", base.Add(-time.Hour), true)
	tieHigh, tieLow := liveA, liveB
	if strings.Compare(liveA, liveB) < 0 {
		tieHigh, tieLow = liveB, liveA
	}
	want := []string{newest, tieHigh, tieLow, oldest}

	got := e.api.do(e.admin, http.MethodGet, lifecycleStageListPath(tender, ""), nil).ok(t, http.StatusOK)
	assert.Equal(t, want, lifecycleStageIDs(got.Items(t)), "live and ended Stages are ordered together, newest first")

	var walked []string
	query := "limit=1"
	for range want {
		page := e.api.do(e.admin, http.MethodGet, lifecycleStageListPath(tender, query), nil).ok(t, http.StatusOK)
		walked = append(walked, lifecycleStageIDs(page.Items(t))...)
		query = "limit=1&cursor=" + page.Next(t)
	}
	assert.Equal(t, want, walked, "following the cursor across the tie loses no Stage and repeats none")
}

func TestStageListNeverShowsAnotherTendersOrTenantsStage(t *testing.T) {
	e := newLCHTTP(t)
	tender, sibling := e.accepted(t, "Bridge works"), e.accepted(t, "Tunnel")
	own := insertStage(t, e.admin.TenantID, uuid.MustParse(tender), "bid_preparation", true)
	insertStage(t, e.admin.TenantID, uuid.MustParse(sibling), "bid_preparation", true)
	otherTenant, otherTender := acceptedTender(t)
	insertStage(t, otherTenant, otherTender, "bid_preparation", true)

	got := e.api.do(e.admin, http.MethodGet, lifecycleStageListPath(tender, ""), nil).ok(t, http.StatusOK)
	assert.Equal(t, []string{own.String()}, lifecycleStageIDs(got.Items(t)))

	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	mine, err := store.Stages(asTenant(e.admin.TenantID), e.admin.TenantID, uuid.MustParse(tender), false, nil, 10)
	require.NoError(t, err)
	assert.Len(t, mine, 1)
	foreign, err := store.Stages(asTenant(e.admin.TenantID), otherTenant, otherTender, false, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, foreign, "another tenant's Tender lists nothing under this tenant's session")
	crossed, err := store.Stages(asTenant(otherTenant), otherTenant, uuid.MustParse(tender), false, nil, 10)
	require.NoError(t, err)
	assert.Empty(t, crossed, "this tenant's Tender lists nothing under another tenant's session")
}

func lifecycleStageReadPath(tender, stage any) string {
	return fmt.Sprintf("/api/v1/tenders/%v/workflows/%v", tender, stage)
}

func TestStageReadRoute_StageWithNoAppliedPosture_AnswersEngineAppliedAsNull(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Bridge works")
	waiting := insertStage(t, e.admin.TenantID, uuid.MustParse(tender), "prequalification", false)
	started := insertStage(t, e.admin.TenantID, uuid.MustParse(tender), "bid_preparation", true)

	got := e.api.do(e.admin, http.MethodGet, lifecycleStageReadPath(tender, waiting), nil).ok(t, http.StatusOK).JSON(t)
	require.Contains(t, got, "engine_applied", "the field is present, not omitted")
	assert.Nil(t, got["engine_applied"])

	got = e.api.do(e.admin, http.MethodGet, lifecycleStageReadPath(tender, started), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "running", got["engine_applied"], "a Stage the engine applied a posture to shows it")
}

func TestStageReadRoute_EndedStage_AnswersEndStateTimesAndLastAppliedPosture(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Bridge works")
	stage := insertStage(t, e.admin.TenantID, uuid.MustParse(tender), "bid_preparation", true)
	engineEnded := time.Date(2026, 3, 4, 5, 6, 7, 123456000, time.UTC)
	// The move to an ended state stamps ended_at in the database, so the expected value is read back from the row.
	var ended time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `UPDATE stage SET state = 'cancelled', engine_wanted = 'cancelled',
		engine_ended_at = $2 WHERE id = $1 RETURNING ended_at`, stage, engineEnded).Scan(&ended))

	got := e.api.do(e.admin, http.MethodGet, lifecycleStageReadPath(tender, stage), nil).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "cancelled", got["state"])
	assert.Equal(t, ended.UTC().Format(time.RFC3339Nano), got["ended_at"])
	assert.Equal(t, engineEnded.Format(time.RFC3339Nano), got["engine_ended_at"])
	assert.Equal(t, "running", got["engine_applied"], "the posture last applied, not the one wanted")
	assert.Equal(t, "cancelled", got["engine_wanted"])
}

func TestStageReadRoute_EngineStartPending_AnswersNullEngineFieldsAndTheStoredAttempts(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Tunnel")
	e.classified(t, tender)
	down := error(&portlc.EngineError{Kind: portlc.EngineUnavailable, Code: "UNAVAILABLE"})
	e.engine.every = &down
	pending := e.api.keyed(e.admin, http.MethodPost, "/api/v1/tenders/"+tender+"/workflows", map[string]any{"workflow_id": e.workflow}).
		ok(t, http.StatusAccepted).JSON(t)
	stage := pending["stage"].(map[string]any)["id"].(string)
	_, err := admin(t).Exec(context.Background(), `UPDATE stage SET engine_attempts = 3 WHERE id = $1`, stage)
	require.NoError(t, err)

	got := e.api.do(e.admin, http.MethodGet, lifecycleStageReadPath(tender, stage), nil).ok(t, http.StatusOK).JSON(t)

	for _, field := range []string{"workflow_instance_id", "engine_applied", "engine_ended_at"} {
		require.Contains(t, got, field, "the field is present, not omitted")
		assert.Nil(t, got[field], field)
	}
	assert.Equal(t, "running", got["engine_wanted"])
	assert.EqualValues(t, 3, got["engine_attempts"])
	assert.Equal(t, "in_progress", got["state"])
}

func TestStageReadRoute_TenderAndStageOfAnotherTenant_AnswersTenderNotFound(t *testing.T) {
	e := newLCHTTP(t)
	own := e.accepted(t, "Bridge works")
	otherTenant, otherTender := acceptedTender(t)
	foreign := insertStage(t, otherTenant, otherTender, "bid_preparation", true)

	e.api.do(e.admin, http.MethodGet, lifecycleStageReadPath(otherTender, foreign), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	e.api.do(e.admin, http.MethodGet, lifecycleStageReadPath(own, foreign), nil).refused(t, http.StatusNotFound, "STAGE_NOT_FOUND")

	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	mine := asTenant(e.admin.TenantID)
	_, err := store.Stage(mine, e.admin.TenantID, otherTender, foreign)
	assert.ErrorIs(t, err, lifecycle.ErrNotFound, "the Stage is not found under this tenant's id")
	_, err = store.Stage(mine, otherTenant, otherTender, foreign)
	assert.ErrorIs(t, err, lifecycle.ErrNotFound, "naming the owner does not lift row-level security off this tenant's session")
	found, err := store.Stage(asTenant(otherTenant), otherTenant, otherTender, foreign)
	require.NoError(t, err, "the owner's own session reads it")
	assert.Equal(t, foreign, found.ID)
}

func TestStageReadRoute_StageOfAnotherTenderOfTheTenant_AnswersStageNotFound(t *testing.T) {
	e := newLCHTTP(t)
	tender, sibling := e.accepted(t, "Bridge works"), e.accepted(t, "Tunnel")
	siblingStage := insertStage(t, e.admin.TenantID, uuid.MustParse(sibling), "bid_preparation", true)

	e.api.do(e.admin, http.MethodGet, lifecycleStageReadPath(tender, siblingStage), nil).refused(t, http.StatusNotFound, "STAGE_NOT_FOUND")

	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	_, err := store.Stage(asTenant(e.admin.TenantID), e.admin.TenantID, uuid.MustParse(tender), siblingStage)
	assert.ErrorIs(t, err, lifecycle.ErrNotFound, "the Tender in the key scopes the read")
	got := e.api.do(e.admin, http.MethodGet, lifecycleStageReadPath(sibling, siblingStage), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, siblingStage.String(), got["id"], "under its own Tender the Stage reads")
}

func TestStageReadRoute_RestrictedTenderWithoutAViewGrant_AnswersTenderNotFound(t *testing.T) {
	e := newLCHTTP(t)
	tender := e.accepted(t, "Bridge works")
	stage := insertStage(t, e.admin.TenantID, uuid.MustParse(tender), "bid_preparation", true)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, tender)
	require.NoError(t, err)
	holder := e.person(identity.RoleTenderAdmin)
	path := lifecycleStageReadPath(tender, stage)

	e.api.do(holder, http.MethodGet, path, nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	e.acl.grants[holder.UserID] = lifecycle.AccessGrant{UserID: holder.UserID, Level: access.LevelNone}
	e.api.do(holder, http.MethodGet, path, nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	e.acl.grants[holder.UserID] = lifecycle.AccessGrant{UserID: holder.UserID, Level: access.LevelView}
	got := e.api.do(holder, http.MethodGet, path, nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, stage.String(), got["id"], "a view grant is enough to read")
	e.api.do(holder, http.MethodGet, path+"/steps", nil).ok(t, http.StatusOK)

	longAgo := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	e.acl.grants[holder.UserID] = lifecycle.AccessGrant{UserID: holder.UserID, Level: access.LevelEdit, ExpiresAt: &longAgo}
	e.api.do(holder, http.MethodGet, path, nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	e.api.do(holder, http.MethodGet, path+"/steps", nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

	e.api.do(e.admin, http.MethodGet, lifecycleStageReadPath(uuid.NewString(), stage), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	e.api.do(e.person(), http.MethodGet, lifecycleStageReadPath(e.create(t, "Other"), stage)+"/steps", nil).
		refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

// lifecycleStageReadFails answers the Stage read from a store whose pool is closed, so the failure is the driver's, and
// every other call from the real store.
type lifecycleStageReadFails struct {
	portlc.Store
	broken portlc.Store
}

func (s *lifecycleStageReadFails) Stage(ctx context.Context, tenantID, tenderID, stageID uuid.UUID) (lifecycle.Stage, error) {
	return s.broken.Stage(ctx, tenantID, tenderID, stageID)
}

func TestStageReadRoute_DatabaseDown_Answers503WithoutDetail(t *testing.T) {
	e := newLifecycleCancelEnv(t, nil)
	stage := insertStage(t, e.admin.TenantID, e.tender, "bid_preparation", true)
	closed := tenantPool(t, postgres.RoleApp)
	closed.Close()
	e.store.Store = &lifecycleStageReadFails{Store: e.store.Store, broken: pglc.NewStore(closed)}

	got := e.api.do(e.admin, http.MethodGet, lifecycleStageReadPath(e.tender, stage), nil)

	got.refused(t, http.StatusServiceUnavailable, "TENDER_UNAVAILABLE")
	assert.Empty(t, got.JSON(t)["detail"], "the driver's message is not shown")
}

func TestStageListRoute_RestrictedTenderGrantBelowView_Answers404(t *testing.T) {
	for _, tc := range sealingBelowViewCases() {
		t.Run(tc.name, func(t *testing.T) {
			e := newLifecycleCancelEnv(t, nil)
			stage := insertStage(t, e.admin.TenantID, e.tender, "bid_preparation", true)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			standing := svclc.NewAccess(nil, &sealingRejectGrants{grant: tc.grant}, e.store)
			api := newHTTPAPI(t, lifecyclehttp.Routes(lifecyclehttp.Services{Tenders: svclc.NewTenders(standing, e.store, nil, nil, nil, nil)}))
			writes := tenderWrites(t, e.tender)
			before := writes()

			res := api.do(e.admin, http.MethodGet, lifecycleStageListPath(e.tender.String(), ""), nil)

			res.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			assert.NotContains(t, string(res.Body), stage.String(), "a refused list names no Stage")
			assert.Equal(t, before, writes(), "the refusal wrote no evidence entry or event")
		})
	}
}

var _ port.Encrypter = (*lifecycleCrypto)(nil)
