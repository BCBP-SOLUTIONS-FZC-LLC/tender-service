//go:build integration

package postgres_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/commercial"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

var mvsProcDept = uuid.MustParse("0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a40")

// mvsEnded is one call to end a Package's Stages.
type mvsEnded struct {
	pkg   uuid.UUID
	to    map[string]string
	cause string
}

// mvsStages records the Stage ends and starts the package moves ask for.
type mvsStages struct {
	ended   []mvsEnded
	planned []portlc.ServiceStart
}

func (s *mvsStages) PlanService(_ context.Context, _ identity.Identity, _ lifecycle.Tender, start portlc.ServiceStart) (portlc.ServicePlan, error) {
	s.planned = append(s.planned, start)
	return portlc.ServicePlan{Start: start}, nil
}

func (s *mvsStages) InsertService(context.Context, identity.Identity, uuid.UUID, uuid.UUID, portlc.ServicePlan) error {
	return nil
}

func (s *mvsStages) EndPackageStages(_ context.Context, _ identity.Identity, _, packageID uuid.UUID, to map[string]string, cause string) error {
	s.ended = append(s.ended, mvsEnded{pkg: packageID, to: to, cause: cause})
	return nil
}

type mvsEnv struct {
	svc            *svcproc.Packages
	stages         *mvsStages
	tx             port.Transactor
	tenant, tender uuid.UUID
	ctx            context.Context
	// admin is a Tender Admin; proc is a Procurement member with standing on the Tender.
	admin, proc identity.Identity
	keys        int
}

func newMvsEnv(t *testing.T) *mvsEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New(), Procurement: mvsProcDept}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	log := pgevidence.NewLog()
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, mocks.NewMockGrants(ctrl), store), store, log, postgres.NewOutbox(), writes, openCrypto{})
	invitations := svccomm.NewInvitations(svccomm.InvitationDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Packages: pgproc.NewStore(pool), Documents: pgdoc.NewStore(pool),
		Tenders: svclc.NewGate(tenders), SysDepts: sysDepts, Evidence: log, Writes: writes,
	})
	e := &mvsEnv{stages: &mvsStages{}, tx: tx, tenant: tenant, tender: tender, ctx: asTenant(tenant)}
	e.svc = svcproc.NewPackages(svcproc.PackageDeps{
		Tx: tx, Store: pgproc.NewStore(pool), Issues: pgseal.NewStore(pool), Tenders: svclc.NewGate(tenders), SysDepts: sysDepts,
		Departments: mocks.NewMockDepartmentDirectory(ctrl), Profiles: mocks.NewMockProfileSource(ctrl), Stages: e.stages,
		Invitations: invitations, Evidence: log, Writes: writes,
	})
	e.admin = identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	e.proc = identity.Identity{TenantID: tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{mvsProcDept: identity.LevelPreparator}}
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, owning_department_id) VALUES ($1, $2, $3, $4, 'vendor_quotes', 'Vendor quotes', 'v1', 'not_generatable', $5)`,
		uuid.New(), tenant, tender, stage, mvsProcDept)
	require.NoError(t, err)
	return e
}

func (e *mvsEnv) key() *write.Key {
	e.keys++
	k := "mvs-key-" + strconv.Itoa(e.keys)
	return &write.Key{Value: k, Fingerprint: k}
}

// mvsWalk is the path of legal moves from drafting to each Package state.
var mvsWalk = map[string][]string{
	"drafting":         nil,
	"issued":           {"issued"},
	"offers_received":  {"issued", "offers_received"},
	"under_evaluation": {"issued", "offers_received", "under_evaluation"},
	"selected":         {"issued", "offers_received", "under_evaluation", "selected"},
}

// pkg inserts a Package of the Tender and walks it to the state, with offers due at the given time.
func (e *mvsEnv) pkg(t *testing.T, tender uuid.UUID, state string, due time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id, offer_due_at)
		VALUES ($1, $2, $3, (SELECT count(*) + 1 FROM package WHERE tender_id = $3), 'Steelwork', $4, $5)`, id, e.tenant, tender, mvsProcDept, due)
	require.NoError(t, err)
	for _, s := range mvsWalk[state] {
		_, err = admin(t).Exec(context.Background(), `UPDATE package SET state = $2 WHERE id = $1`, id, s)
		require.NoError(t, err)
	}
	return id
}

// invitation inserts an invitation of the Package's round 1 in the status.
func (e *mvsEnv) invitation(t *testing.T, pkg uuid.UUID, status string) uuid.UUID {
	t.Helper()
	id, vendor := uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO vendor_copy (id, tenant_id, name, source_version, restore_epoch)
		VALUES ($1, $2, 'Vendor', 1, 0)`, vendor, e.tenant)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO invitation (id, tenant_id, package_id, vendor_id, round) VALUES ($1, $2, $3, $4, 1)`,
		id, e.tenant, pkg, vendor)
	require.NoError(t, err)
	if status != "invited" {
		_, err = admin(t).Exec(context.Background(), `UPDATE invitation SET status = $2 WHERE id = $1`, id, status)
		require.NoError(t, err)
	}
	return id
}

func (e *mvsEnv) version(t *testing.T, pkg uuid.UUID) int64 {
	t.Helper()
	var v int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT record_version FROM package WHERE id = $1`, pkg).Scan(&v))
	return v
}

func mvsText(t *testing.T, query string, args ...any) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&s))
	return s
}

func mvsCount(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

var mvsDue = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)

func TestPackagesAbandonWithdrawsOpenInvitationsAndEndsItsStages(t *testing.T) {
	e := newMvsEnv(t)
	pkg := e.pkg(t, e.tender, "issued", mvsDue)
	invited, acknowledged := e.invitation(t, pkg, "invited"), e.invitation(t, pkg, "acknowledged")
	offered, declined := e.invitation(t, pkg, "offer_received"), e.invitation(t, pkg, "declined")
	key := e.key()

	got, replayed, err := e.svc.Abandon(e.ctx, e.admin, key, e.tender, pkg, e.version(t, pkg))

	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, "abandoned", string(got.State))
	require.NotNil(t, got.AbandonReason)
	assert.Equal(t, "by_user", *got.AbandonReason)
	for _, id := range []uuid.UUID{invited, acknowledged} {
		assert.Equal(t, "withdrawn package_abandoned", mvsText(t, `SELECT status::text || ' ' || withdrawn_reason FROM invitation WHERE id = $1`, id))
	}
	assert.Equal(t, "offer_received", mvsText(t, `SELECT status::text FROM invitation WHERE id = $1`, offered), "an offer stays (§7.5.5 step 4)")
	assert.Equal(t, "declined", mvsText(t, `SELECT status::text FROM invitation WHERE id = $1`, declined))
	assert.Equal(t, 1, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PackageAbandoned'
		AND payload->>'package_id' = $2 AND payload->>'from_state' = 'issued' AND payload->>'reason' = 'by_user'`, e.tender, pkg.String()))
	assert.Equal(t, 2, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'InvitationWithdrawn'
		AND payload->>'reason' = 'package_abandoned'`, e.tender))
	require.Len(t, e.stages.ended, 1)
	assert.Equal(t, mvsEnded{pkg: pkg, cause: "package_abandoned", to: map[string]string{
		"subcontractor_procurement": "abandoned", "vendor_bid_evaluation": "cancelled",
	}}, e.stages.ended[0])

	again, replayed, err := e.svc.Abandon(e.ctx, e.admin, key, e.tender, pkg, 0)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, got.ID, again.ID)
	assert.Equal(t, 1, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PackageAbandoned'`, e.tender))
}

func TestPackagesAbandonRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, uuid.UUID, int64)
		state string
		code  string
	}{
		{name: "a caller who is not a Tender Admin", state: "issued", code: "ROLE_INSUFFICIENT",
			setup: func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, uuid.UUID, int64) {
				return e.proc, pkg, e.version(t, pkg)
			}},
		{name: "a selected Package", state: "selected", code: "PACKAGE_STATE_INVALID",
			setup: func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, uuid.UUID, int64) {
				return e.admin, pkg, e.version(t, pkg)
			}},
		{name: "a stale version", state: "drafting", code: "OPTIMISTIC_LOCK_CONFLICT",
			setup: func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, uuid.UUID, int64) {
				return e.admin, pkg, e.version(t, pkg) + 1
			}},
		{name: "a closed Tender", state: "drafting", code: "TENDER_CLOSED",
			setup: func(t *testing.T, e *mvsEnv, pkg uuid.UUID) (identity.Identity, uuid.UUID, int64) {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'lost' WHERE id = $1`, e.tender)
				require.NoError(t, err)
				return e.admin, pkg, e.version(t, pkg)
			}},
		{name: "a Package of another Tender", state: "drafting", code: "PACKAGE_NOT_FOUND",
			setup: func(t *testing.T, e *mvsEnv, _ uuid.UUID) (identity.Identity, uuid.UUID, int64) {
				other := uuid.New()
				require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), other, e.tenant))
				return e.admin, e.pkg(t, other, "drafting", mvsDue), 1
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newMvsEnv(t)
			pkg := e.pkg(t, e.tender, c.state, mvsDue)
			id, target, version := c.setup(t, e, pkg)

			_, _, err := e.svc.Abandon(e.ctx, id, e.key(), e.tender, target, version)

			assert.Equal(t, c.code, codeName(t, err))
			assert.Equal(t, c.state, mvsText(t, `SELECT state::text FROM package WHERE id = $1`, pkg))
			assert.Empty(t, e.stages.ended)
		})
	}
}

func TestPackagesOnTenderClosedAbandonsTheOpenPackages(t *testing.T) {
	e := newMvsEnv(t)
	drafting, issued, selected := e.pkg(t, e.tender, "drafting", mvsDue), e.pkg(t, e.tender, "issued", mvsDue), e.pkg(t, e.tender, "selected", mvsDue)
	listed, offered := e.invitation(t, issued, "acknowledged"), e.invitation(t, issued, "offer_received")

	err := e.tx.RunInTenantTx(e.ctx, e.tenant, func(ctx context.Context) error {
		return e.svc.OnTenderClosed(ctx, lifecycle.Tender{ID: e.tender, TenantID: e.tenant, State: lifecycle.StateLost})
	})

	require.NoError(t, err)
	for _, p := range []uuid.UUID{drafting, issued} {
		assert.Equal(t, "abandoned tender_closed", mvsText(t, `SELECT state::text || ' ' || abandon_reason FROM package WHERE id = $1`, p))
	}
	assert.Equal(t, "selected", mvsText(t, `SELECT state::text FROM package WHERE id = $1`, selected), "a selected Package stays (§7.5.10 step 6)")
	assert.Equal(t, "withdrawn", mvsText(t, `SELECT status::text FROM invitation WHERE id = $1`, listed))
	assert.Equal(t, "offer_received", mvsText(t, `SELECT status::text FROM invitation WHERE id = $1`, offered))
	assert.Equal(t, 2, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PackageAbandoned'
		AND payload->>'reason' = 'tender_closed' AND actor_kind = 'system'`, e.tender))
	assert.Equal(t, 1, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'InvitationWithdrawn'`, e.tender))
	assert.Empty(t, e.stages.ended, "the Tender's own move ends the Stages (§7.5.10 step 5)")
}
