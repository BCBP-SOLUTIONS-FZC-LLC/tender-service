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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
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
	ended    []mvsEnded
	planned  []portlc.ServiceStart
	inserted int
	// planErr, insertErr and endErr fail the Stage plan, insert and end.
	planErr, insertErr, endErr error
}

func (s *mvsStages) PlanService(_ context.Context, _ identity.Identity, _ lifecycle.Tender, start portlc.ServiceStart) (portlc.ServicePlan, error) {
	s.planned = append(s.planned, start)
	return portlc.ServicePlan{Start: start}, s.planErr
}

func (s *mvsStages) InsertService(context.Context, identity.Identity, uuid.UUID, uuid.UUID, portlc.ServicePlan) error {
	s.inserted++
	return s.insertErr
}

func (s *mvsStages) EndPackageStages(_ context.Context, _ identity.Identity, _, packageID uuid.UUID, to map[string]string, cause string) error {
	s.ended = append(s.ended, mvsEnded{pkg: packageID, to: to, cause: cause})
	return s.endErr
}

type mvsEnv struct {
	list           *pkgsListHook
	svc            *svcproc.Packages
	stages         *mvsStages
	tx             port.Transactor
	tenant, tender uuid.UUID
	ctx            context.Context
	// admin is a Tender Admin; proc is a Procurement member with standing on the Tender.
	admin, proc identity.Identity
	keys        int
	deps        svcproc.PackageDeps
	// grant is the caller's own grant on a restricted Tender.
	grant access.Grant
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
	var e *mvsEnv
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
			return e.grant, nil
		}).AnyTimes()
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, log, postgres.NewOutbox(), writes, openCrypto{})
	invitations := svccomm.NewInvitations(svccomm.InvitationDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Packages: pgproc.NewStore(pool), Documents: pgdoc.NewStore(pool),
		Tenders: svclc.NewGate(tenders), SysDepts: sysDepts, Evidence: log, Writes: writes,
	})
	prof, err := profile.Parse([]byte(pkgsProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Pinned(gomock.Any(), tenant, "vpl").Return(prof, nil).AnyTimes()
	e = &mvsEnv{stages: &mvsStages{}, tx: tx, tenant: tenant, tender: tender, ctx: asTenant(tenant),
		list: &pkgsListHook{PackageStore: pgproc.NewStore(pool)}}
	e.deps = svcproc.PackageDeps{
		Tx: tx, Store: e.list, Issues: pgseal.NewStore(pool), Tenders: svclc.NewGate(tenders), SysDepts: sysDepts,
		Departments: mocks.NewMockDepartmentDirectory(ctrl), Profiles: profiles, Stages: e.stages,
		Invitations: invitations, Evidence: log, Writes: writes,
	}
	e.svc = svcproc.NewPackages(e.deps)
	e.admin = identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	e.proc = identity.Identity{TenantID: tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{mvsProcDept: identity.LevelPreparator}}
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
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

// approvePackageList gives the Tender an approved package list Deliverable, so a re-tender starts a package workflow.
func (e *mvsEnv) approvePackageList(t *testing.T) {
	t.Helper()
	stage := insertStage(t, e.tenant, e.tender, "subcontractor_procurement", false)
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, owning_department_id) VALUES ($1, $2, $3, $4, 'pkg_list', 'Package list', 'vpl', 'not_generatable', $5)`,
		id, e.tenant, e.tender, stage, mvsProcDept)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE deliverable SET state = 'approved' WHERE id = $1`, id)
	require.NoError(t, err)
}

// selected marks a round 1 invitation of the Package as the selection.
func (e *mvsEnv) selected(t *testing.T, pkg uuid.UUID) uuid.UUID {
	t.Helper()
	id := e.invitation(t, pkg, "offer_received")
	_, err := admin(t).Exec(context.Background(), `UPDATE invitation SET offer_amount = 1000, offer_currency = 'AED', selected_at = now()
		WHERE id = $1`, id)
	require.NoError(t, err)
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

var mvsPast = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// mvsField is the one field a VALIDATION_FAILED error names.
func mvsField(t *testing.T, err error) string {
	t.Helper()
	e, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	require.Len(t, e.Fields, 1)
	return e.Fields[0].Field
}

func TestPackagesRetenderFromUnderEvaluationEndsTheEvaluationAndStartsANewRound(t *testing.T) {
	e := newMvsEnv(t)
	e.approvePackageList(t)
	pkg := e.pkg(t, e.tender, "under_evaluation", mvsPast)
	offered := e.invitation(t, pkg, "offer_received")
	key := e.key()

	got, replayed, err := e.svc.Retender(e.ctx, e.proc, key, e.tender, pkg, procurement.Retender{RecordVersion: e.version(t, pkg), OfferDueAt: &mvsDue})

	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, "drafting", string(got.State))
	assert.Equal(t, 2, got.Round)
	require.NotNil(t, got.OfferDueAt)
	assert.True(t, mvsDue.Equal(*got.OfferDueAt))
	assert.Equal(t, "offer_received 1", mvsText(t, `SELECT status::text || ' ' || round FROM invitation WHERE id = $1`, offered),
		"the earlier round's invitations stay (§7.5.4 step 7)")
	assert.Equal(t, 1, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PackageRetendered'
		AND payload->>'package_id' = $2 AND payload->>'from_state' = 'under_evaluation' AND payload->>'from_round' = '1'
		AND payload->>'round' = '2' AND payload->'fall_away_reason' = 'null'::jsonb`, e.tender, pkg.String()))
	assert.Equal(t, []mvsEnded{{pkg: pkg, cause: "package_retendered", to: map[string]string{"vendor_bid_evaluation": "re_tendered"}}}, e.stages.ended)
	require.Len(t, e.stages.planned, 1)
	assert.Equal(t, lifecycle.StageSubcontractorProcurement, e.stages.planned[0].StageType)
	assert.Equal(t, pkg, *e.stages.planned[0].PackageID)
	assert.Equal(t, "package_retendered", e.stages.planned[0].Cause)
	assert.Equal(t, 1, e.stages.inserted)

	again, replayed, err := e.svc.Retender(e.ctx, e.proc, key, e.tender, pkg, procurement.Retender{})
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, 2, again.Round, "the replay raises no second round")
}

func TestPackagesRetenderDuringThePackageListApprovalStartsTheNewRoundsWorkflow(t *testing.T) {
	e := newMvsEnv(t)
	pkg := e.pkg(t, e.tender, "offers_received", mvsPast)
	approved := false
	e.list.after = func() {
		e.approvePackageList(t)
		approved = true
	}

	got, _, err := e.svc.Retender(e.ctx, e.proc, e.key(), e.tender, pkg,
		procurement.Retender{RecordVersion: e.version(t, pkg), OfferDueAt: &mvsDue})

	require.NoError(t, err)
	require.True(t, approved, "the approval commits between the read and the re-tender transaction")
	assert.Equal(t, 2, got.Round)
	require.Len(t, e.stages.planned, 1, "the re-tender plans again (§7.5.4 step 8)")
	assert.Equal(t, "package_retendered", e.stages.planned[0].Cause)
	assert.Equal(t, 1, e.stages.inserted)
	assert.Equal(t, 1, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PackageRetendered'`, e.tender))
}

func TestPackagesRetenderFromSelectedWithdrawsTheSelection(t *testing.T) {
	e := newMvsEnv(t)
	pkg := e.pkg(t, e.tender, "selected", mvsDue)
	chosen := e.selected(t, pkg)
	reason := "vendor_withdrew"

	got, _, err := e.svc.Retender(e.ctx, e.admin, e.key(), e.tender, pkg, procurement.Retender{RecordVersion: e.version(t, pkg), FallAwayReason: &reason})

	require.NoError(t, err)
	assert.Equal(t, "drafting", string(got.State))
	assert.Equal(t, "withdrawn vendor_withdrew true", mvsText(t,
		`SELECT status::text || ' ' || withdrawn_reason || ' ' || (selected_at IS NOT NULL)::text FROM invitation WHERE id = $1`, chosen),
		"the selection falls away and keeps its selection time (§7.5.4 step 6)")
	assert.Equal(t, 1, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'InvitationWithdrawn'
		AND payload->>'invitation_id' = $2 AND payload->>'reason' = 'vendor_withdrew' AND payload->>'round' = '1'`, e.tender, chosen.String()))
	assert.Equal(t, 1, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PackageRetendered'
		AND payload->>'from_state' = 'selected' AND payload->>'fall_away_reason' = 'vendor_withdrew'`, e.tender))
	assert.Empty(t, e.stages.ended, "only an under-evaluation Package ends its evaluation Stage (§7.5.4 step 8)")
	assert.Empty(t, e.stages.planned, "no package workflow before the package list approval (§7.5.1 step 12)")
}

func TestPackagesRetenderRefusals(t *testing.T) {
	reason, early := "company_withdrew", mvsPast
	cases := []struct {
		name  string
		state string
		due   time.Time
		in    func(e *mvsEnv, version int64) (identity.Identity, procurement.Retender)
		other bool
		close bool
		code  string
		field string
	}{
		{name: "a drafting Package, the state checked before the role", state: "drafting", due: mvsDue, code: "PACKAGE_STATE_INVALID",
			in: func(e *mvsEnv, v int64) (identity.Identity, procurement.Retender) {
				return e.admin, procurement.Retender{RecordVersion: v}
			}},
		{name: "a Procurement user on a selected Package", state: "selected", due: mvsDue, code: "ROLE_INSUFFICIENT",
			in: func(e *mvsEnv, v int64) (identity.Identity, procurement.Retender) {
				return e.proc, procurement.Retender{RecordVersion: v, FallAwayReason: &reason}
			}},
		{name: "a Tender Admin on an evaluated Package", state: "under_evaluation", due: mvsDue, code: "ROLE_INSUFFICIENT",
			in: func(e *mvsEnv, v int64) (identity.Identity, procurement.Retender) {
				return e.admin, procurement.Retender{RecordVersion: v}
			}},
		{name: "a stale version", state: "offers_received", due: mvsDue, code: "OPTIMISTIC_LOCK_CONFLICT",
			in: func(e *mvsEnv, v int64) (identity.Identity, procurement.Retender) {
				return e.proc, procurement.Retender{RecordVersion: v + 1}
			}},
		{name: "a passed due date and no new one", state: "offers_received", due: mvsPast, code: "OFFER_DUE_DATE_REQUIRED",
			in: func(e *mvsEnv, v int64) (identity.Identity, procurement.Retender) {
				return e.proc, procurement.Retender{RecordVersion: v}
			}},
		{name: "a new due date that has passed", state: "offers_received", due: mvsPast, code: "VALIDATION_FAILED", field: "offer_due_at",
			in: func(e *mvsEnv, v int64) (identity.Identity, procurement.Retender) {
				return e.proc, procurement.Retender{RecordVersion: v, OfferDueAt: &early}
			}},
		{name: "a selected Package without a fall-away reason", state: "selected", due: mvsDue, code: "VALIDATION_FAILED", field: "fall_away_reason",
			in: func(e *mvsEnv, v int64) (identity.Identity, procurement.Retender) {
				return e.admin, procurement.Retender{RecordVersion: v}
			}},
		{name: "a fall-away reason on a Package that is not selected", state: "offers_received", due: mvsDue, code: "VALIDATION_FAILED",
			field: "fall_away_reason",
			in: func(e *mvsEnv, v int64) (identity.Identity, procurement.Retender) {
				return e.proc, procurement.Retender{RecordVersion: v, FallAwayReason: &reason}
			}},
		{name: "a closed Tender", state: "offers_received", due: mvsDue, close: true, code: "TENDER_CLOSED",
			in: func(e *mvsEnv, v int64) (identity.Identity, procurement.Retender) {
				return e.proc, procurement.Retender{RecordVersion: v}
			}},
		{name: "a Package of another Tender", state: "offers_received", due: mvsDue, other: true, code: "PACKAGE_NOT_FOUND",
			in: func(e *mvsEnv, v int64) (identity.Identity, procurement.Retender) {
				return e.proc, procurement.Retender{RecordVersion: v}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newMvsEnv(t)
			e.approvePackageList(t)
			pkg := e.pkg(t, e.tender, c.state, c.due)
			target := pkg
			if c.other {
				other := uuid.New()
				require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), other, e.tenant))
				target = e.pkg(t, other, c.state, c.due)
			}
			if c.close {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'lost' WHERE id = $1`, e.tender)
				require.NoError(t, err)
			}
			id, in := c.in(e, e.version(t, target))

			_, _, err := e.svc.Retender(e.ctx, id, e.key(), e.tender, target, in)

			assert.Equal(t, c.code, codeName(t, err))
			if c.field != "" {
				assert.Equal(t, c.field, mvsField(t, err))
			}
			assert.Equal(t, c.state+" 1", mvsText(t, `SELECT state::text || ' ' || round FROM package WHERE id = $1`, target))
			assert.Empty(t, e.stages.ended)
			assert.Zero(t, e.stages.inserted)
		})
	}
}

func TestPackagesMovesNeedStandingAndTheGrantTheyAct(t *testing.T) {
	e := newMvsEnv(t)
	issued, selected := e.pkg(t, e.tender, "offers_received", mvsDue), e.pkg(t, e.tender, "selected", mvsDue)
	reason := "vendor_withdrew"
	calls := []struct {
		name string
		call func() error
	}{
		{name: "abandon", call: func() error {
			_, _, err := e.svc.Abandon(e.ctx, e.admin, e.key(), e.tender, issued, e.version(t, issued))
			return err
		}},
		{name: "re-tender before the selection", call: func() error {
			_, _, err := e.svc.Retender(e.ctx, e.proc, e.key(), e.tender, issued, procurement.Retender{RecordVersion: e.version(t, issued)})
			return err
		}},
		{name: "re-tender after the selection", call: func() error {
			_, _, err := e.svc.Retender(e.ctx, e.admin, e.key(), e.tender, selected,
				procurement.Retender{RecordVersion: e.version(t, selected), FallAwayReason: &reason})
			return err
		}},
	}
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)

	for _, c := range calls {
		e.grant = access.Grant{}
		assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, c.call()), "%s with no grant", c.name)
		e.grant = access.Grant{Level: access.LevelView}
		assert.Equal(t, "GRANT_LEVEL_INSUFFICIENT", codeName(t, c.call()), "%s with a view grant", c.name)
	}
	e.grant = access.Grant{Level: access.LevelEdit}
	for _, c := range []int{0, 2} {
		assert.Equal(t, "GRANT_LEVEL_INSUFFICIENT", codeName(t, calls[c].call()), "%s needs approve standing", calls[c].name)
	}
	assert.Equal(t, 2, mvsCount(t, `SELECT count(*) FROM package WHERE tender_id = $1 AND round = 1 AND state <> 'abandoned'`, e.tender))
}

func TestPackagesMovesCommitNothingWhenAWriteFails(t *testing.T) {
	cases := []struct {
		name string
		fail func(e *mvsEnv) *svcproc.Packages
		move func(e *mvsEnv, s *svcproc.Packages, pkg uuid.UUID, version int64) error
	}{}
	failEntry := func(e *mvsEnv) *svcproc.Packages {
		deps := e.deps
		deps.Evidence = lifecycleFailingEvidence{}
		return svcproc.NewPackages(deps)
	}
	abandon := func(e *mvsEnv, s *svcproc.Packages, pkg uuid.UUID, version int64) error {
		_, _, err := s.Abandon(e.ctx, e.admin, e.key(), e.tender, pkg, version)
		return err
	}
	retender := func(e *mvsEnv, s *svcproc.Packages, pkg uuid.UUID, version int64) error {
		_, _, err := s.Retender(e.ctx, e.proc, e.key(), e.tender, pkg, procurement.Retender{RecordVersion: version, OfferDueAt: &mvsDue})
		return err
	}
	cases = append(cases, []struct {
		name string
		fail func(e *mvsEnv) *svcproc.Packages
		move func(e *mvsEnv, s *svcproc.Packages, pkg uuid.UUID, version int64) error
	}{
		{name: "abandon, the evidence entry", fail: failEntry, move: abandon},
		{name: "abandon, the Stage end", move: abandon, fail: func(e *mvsEnv) *svcproc.Packages {
			e.stages.endErr = errInjected
			return e.svc
		}},
		{name: "re-tender, the evidence entry", fail: failEntry, move: retender},
		{name: "re-tender, the Stage insert", move: retender, fail: func(e *mvsEnv) *svcproc.Packages {
			e.stages.insertErr = errInjected
			return e.svc
		}},
		{name: "re-tender, the automation principal at the Stage plan", move: retender, fail: func(e *mvsEnv) *svcproc.Packages {
			e.stages.planErr = errcode.New(errcode.AutomationPrincipalRevoked, "")
			return e.svc
		}},
	}...)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newMvsEnv(t)
			e.approvePackageList(t)
			pkg := e.pkg(t, e.tender, "under_evaluation", mvsPast)
			invited := e.invitation(t, pkg, "invited")
			version := e.version(t, pkg)

			require.Error(t, c.move(e, c.fail(e), pkg, version))

			assert.Equal(t, "under_evaluation 1", mvsText(t, `SELECT state::text || ' ' || round FROM package WHERE id = $1`, pkg))
			assert.Equal(t, version, e.version(t, pkg))
			assert.Equal(t, "invited", mvsText(t, `SELECT status::text FROM invitation WHERE id = $1`, invited))
			assert.Zero(t, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1`, e.tender))
			assert.Zero(t, mvsCount(t, `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1`, e.tenant))
		})
	}
}

func TestPackagesMovesRecheckThePackageUnderTheLock(t *testing.T) {
	const lockPackage = `SELECT 1 FROM package WHERE id = $1 FOR UPDATE`
	cases := []struct {
		name, state, change string
		move                func(e *mvsEnv, pkg uuid.UUID, version int64) error
	}{
		{name: "abandon", state: "under_evaluation", change: `UPDATE package SET state = 'selected' WHERE id = $1`,
			move: func(e *mvsEnv, pkg uuid.UUID, version int64) error {
				_, _, err := e.svc.Abandon(e.ctx, e.admin, e.key(), e.tender, pkg, version)
				return err
			}},
		{name: "re-tender", state: "offers_received", change: `UPDATE package SET state = 'abandoned', abandon_reason = 'by_user' WHERE id = $1`,
			move: func(e *mvsEnv, pkg uuid.UUID, version int64) error {
				_, _, err := e.svc.Retender(e.ctx, e.proc, e.key(), e.tender, pkg, procurement.Retender{RecordVersion: version})
				return err
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newMvsEnv(t)
			pkg := e.pkg(t, e.tender, c.state, mvsDue)
			version := e.version(t, pkg)

			errs := holdRow(t, lockPackage, pkg, c.change, func() error { return c.move(e, pkg, version) })

			assert.Equal(t, "PACKAGE_STATE_INVALID", codeName(t, errs[0]))
			assert.Zero(t, mvsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1`, e.tender))
		})
	}
}

func TestPackagesRetenderFromSelectedKeepsAFutureDueDateAndStartsTheWorkflow(t *testing.T) {
	e := newMvsEnv(t)
	e.approvePackageList(t)
	pkg := e.pkg(t, e.tender, "selected", mvsDue)
	e.selected(t, pkg)
	reason := "company_withdrew"

	got, _, err := e.svc.Retender(e.ctx, e.admin, e.key(), e.tender, pkg, procurement.Retender{RecordVersion: e.version(t, pkg), FallAwayReason: &reason})

	require.NoError(t, err)
	require.NotNil(t, got.OfferDueAt)
	assert.True(t, mvsDue.Equal(*got.OfferDueAt), "a future due date stays (§7.5.4 step 3)")
	require.Len(t, e.stages.planned, 1, "every re-tender after the approval starts the workflow (§7.5.4 step 8)")
	assert.Equal(t, "package_retendered", e.stages.planned[0].Cause)
	assert.Equal(t, 1, e.stages.inserted)
}
