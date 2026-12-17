//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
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
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

var pdlDept = uuid.MustParse("0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a41")

type pdlEnded struct {
	who   identity.Identity
	pkg   uuid.UUID
	to    map[string]string
	cause string
}

type pdlStages struct {
	planErr  error
	fault    string
	planned  []portlc.ServiceStart
	inserted []portlc.ServicePlan
	ended    []pdlEnded
}

func (s *pdlStages) PlanService(_ context.Context, _ identity.Identity, _ lifecycle.Tender, start portlc.ServiceStart) (portlc.ServicePlan, error) {
	s.planned = append(s.planned, start)
	return portlc.ServicePlan{Start: start, Fault: s.fault}, s.planErr
}

func (s *pdlStages) InsertService(_ context.Context, _ identity.Identity, _, _ uuid.UUID, p portlc.ServicePlan) error {
	s.inserted = append(s.inserted, p)
	return nil
}

func (s *pdlStages) EndPackageStages(_ context.Context, who identity.Identity, _, packageID uuid.UUID, to map[string]string, cause string) error {
	s.ended = append(s.ended, pdlEnded{who: who, pkg: packageID, to: to, cause: cause})
	return nil
}

func (s *pdlStages) plannedFor(pkgs ...uuid.UUID) []portlc.ServiceStart {
	var out []portlc.ServiceStart
	for _, p := range s.planned {
		if p.PackageID != nil && pdlHas(pkgs, *p.PackageID) {
			out = append(out, p)
		}
	}
	return out
}

func (s *pdlStages) insertedFor(pkgs ...uuid.UUID) []portlc.ServicePlan {
	var out []portlc.ServicePlan
	for _, p := range s.inserted {
		if p.Start.PackageID != nil && pdlHas(pkgs, *p.Start.PackageID) {
			out = append(out, p)
		}
	}
	return out
}

func (s *pdlStages) endedFor(pkgs ...uuid.UUID) []pdlEnded {
	var out []pdlEnded
	for _, e := range s.ended {
		if pdlHas(pkgs, e.pkg) {
			out = append(out, e)
		}
	}
	return out
}

func pdlHas(ids []uuid.UUID, id uuid.UUID) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

type pdlLog struct {
	nopLog
	failed []string
}

func (l *pdlLog) Error(_ string, f map[string]any) {
	if id, ok := f["package_id"].(string); ok {
		l.failed = append(l.failed, id)
	}
}

type pdlEnv struct {
	job            *svcproc.Deadlines
	packages       *svcproc.Packages
	tx             *postgres.Transactor
	log            *pdlLog
	stages         *pdlStages
	tenant, tender uuid.UUID
	now            time.Time
}

func newPdlEnv(t *testing.T) *pdlEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pool := tenantPool(t, postgres.RoleLoop)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{TenderBD: uuid.New(), Procurement: pdlDept}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	log := pgevidence.NewLog()
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, mocks.NewMockGrants(ctrl), store), store, log, postgres.NewOutbox(), writes, openCrypto{})
	invitations := svccomm.NewInvitations(svccomm.InvitationDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Packages: pgproc.NewStore(pool), Documents: pgdoc.NewStore(pool),
		Tenders: svclc.NewGate(tenders), SysDepts: sysDepts, Evidence: log, Writes: writes,
	})
	e := &pdlEnv{stages: &pdlStages{}, log: &pdlLog{}, tenant: tenant, tender: tender, tx: tx, now: time.Now().UTC().Truncate(time.Microsecond)}
	packages := svcproc.NewPackages(svcproc.PackageDeps{
		Tx: tx, Store: pgproc.NewStore(pool), Issues: pgseal.NewStore(pool), Tenders: svclc.NewGate(tenders), SysDepts: sysDepts,
		Departments: mocks.NewMockDepartmentDirectory(ctrl), Profiles: mocks.NewMockProfileSource(ctrl), Stages: e.stages,
		Invitations: invitations, Evidence: log, Writes: writes,
	})
	e.packages = packages
	e.job = svcproc.NewDeadlines(packages, postgres.NewOutbox(), e.log, 100, time.Minute).WithClock(func() time.Time { return e.now })
	return e
}

func (e *pdlEnv) pkg(t *testing.T, state string, due time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id, offer_due_at)
		VALUES ($1, $2, $3, (SELECT count(*) + 1 FROM package WHERE tender_id = $3), 'Steelwork', $4, $5)`, id, e.tenant, e.tender, pdlDept, due)
	require.NoError(t, err)
	if state != "drafting" {
		_, err = admin(t).Exec(context.Background(), `UPDATE package SET state = 'issued' WHERE id = $1`, id)
		require.NoError(t, err)
	}
	return id
}

func (e *pdlEnv) invitation(t *testing.T, pkg uuid.UUID, status string) uuid.UUID {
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

func pdlState(t *testing.T, pkg uuid.UUID) (string, *time.Time) {
	t.Helper()
	var state string
	var lease *time.Time
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, job_lease_until FROM package WHERE id = $1`, pkg).Scan(&state, &lease))
	return state, lease
}

func pdlStatus(t *testing.T, inv uuid.UUID) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT status::text FROM invitation WHERE id = $1`, inv).Scan(&s))
	return s
}

type pdlEntry struct {
	Type, Kind, Sub string
	Payload         map[string]any
}

func pdlEntries(t *testing.T, tender uuid.UUID) []pdlEntry {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT entry_type, actor_kind::text, coalesce(actor_sub_at_time, ''), payload
		FROM evidence_log WHERE chain_key = $1 AND entry_type IN ('PackageMoved', 'InvitationMoved') ORDER BY seq`, tender)
	require.NoError(t, err)
	defer rows.Close()
	var out []pdlEntry
	for rows.Next() {
		var en pdlEntry
		var raw []byte
		require.NoError(t, rows.Scan(&en.Type, &en.Kind, &en.Sub, &raw))
		require.NoError(t, json.Unmarshal(raw, &en.Payload))
		out = append(out, en)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestPackageCloseWithOffersStartsTheEvaluation(t *testing.T) {
	e := newPdlEnv(t)
	pkg := e.pkg(t, "issued", e.now.Add(-time.Minute))
	open, acked, offered := e.invitation(t, pkg, "invited"), e.invitation(t, pkg, "acknowledged"), e.invitation(t, pkg, "offer_received")
	declined := e.invitation(t, pkg, "declined")

	_, _ = e.job.CloseDue(context.Background())

	assert.NotContains(t, e.log.failed, pkg.String())
	state, lease := pdlState(t, pkg)
	assert.Equal(t, "under_evaluation", state)
	assert.Nil(t, lease, "the close clears the claim lease")
	assert.Equal(t, "no_response", pdlStatus(t, open))
	assert.Equal(t, "no_response", pdlStatus(t, acked))
	assert.Equal(t, "offer_received", pdlStatus(t, offered))
	assert.Equal(t, "declined", pdlStatus(t, declined))
	entries := pdlEntries(t, e.tender)
	var moves []string
	invMoves := 0
	for _, en := range entries {
		assert.Equal(t, "system", en.Kind, en.Type)
		assert.Equal(t, "tender-service/deadline", en.Sub, en.Type)
		switch en.Type {
		case "PackageMoved":
			moves = append(moves, en.Payload["from_state"].(string)+">"+en.Payload["to_state"].(string))
		case "InvitationMoved":
			invMoves++
			assert.Equal(t, "no_response", en.Payload["to_state"])
		}
	}
	assert.Equal(t, []string{"issued>offers_received", "offers_received>under_evaluation"}, moves)
	assert.Equal(t, 2, invMoves)
	ended := e.stages.endedFor(pkg)
	require.Len(t, ended, 1)
	assert.Equal(t, pdlEnded{
		who: ended[0].who, pkg: pkg, to: map[string]string{lifecycle.StageSubcontractorProcurement: "offers_received"}, cause: "package_closed",
	}, ended[0])
	assert.True(t, ended[0].who.System)
	assert.Equal(t, e.tenant, ended[0].who.TenantID)
	planned := e.stages.plannedFor(pkg)
	require.Len(t, planned, 1)
	assert.Equal(t, portlc.ServiceStart{StageType: lifecycle.StageVendorBidEvaluation, PackageID: &pkg, Cause: "package_closed"}, planned[0])
	assert.Len(t, e.stages.insertedFor(pkg), 1)
}

func TestPackageCloseWithoutOffersStaysOffersReceived(t *testing.T) {
	e := newPdlEnv(t)
	pkg := e.pkg(t, "issued", e.now.Add(-time.Minute))
	e.invitation(t, pkg, "invited")
	e.invitation(t, pkg, "late")
	quiet := e.pkg(t, "issued", e.now.Add(-time.Minute))
	e.invitation(t, quiet, "declined")

	_, _ = e.job.CloseDue(context.Background())

	state, _ := pdlState(t, pkg)
	assert.Equal(t, "under_evaluation", state, "a late offer counts as an offer")
	state, _ = pdlState(t, quiet)
	assert.Equal(t, "offers_received", state)
	assert.Len(t, e.stages.plannedFor(pkg, quiet), 1, "only the Package with an offer plans its evaluation")
}

func TestPackageCloseLeavesPackagesNotDue(t *testing.T) {
	e := newPdlEnv(t)
	later := e.pkg(t, "issued", e.now.Add(time.Hour))
	drafting := e.pkg(t, "drafting", e.now.Add(-time.Minute))

	_, _ = e.job.CloseDue(context.Background())

	state, _ := pdlState(t, later)
	assert.Equal(t, "issued", state)
	state, _ = pdlState(t, drafting)
	assert.Equal(t, "drafting", state)
	assert.Empty(t, pdlEntries(t, e.tender))
}

func TestPackageCloseWhoseEvaluationCannotBePlannedIsLeftForTheNextRun(t *testing.T) {
	e := newPdlEnv(t)
	e.stages.planErr = errors.New("token service down")
	pkg := e.pkg(t, "issued", e.now.Add(-time.Minute))
	inv := e.invitation(t, pkg, "offer_received")
	open := e.invitation(t, pkg, "invited")

	_, _ = e.job.CloseDue(context.Background())

	assert.Contains(t, e.log.failed, pkg.String(), "the run reports the Package it left")
	state, lease := pdlState(t, pkg)
	assert.Equal(t, "issued", state)
	assert.NotNil(t, lease, "the lease keeps the Package until it expires")
	assert.Equal(t, "offer_received", pdlStatus(t, inv))
	assert.Equal(t, "invited", pdlStatus(t, open))
	assert.Empty(t, pdlEntries(t, e.tender))
	assert.Empty(t, e.stages.endedFor(pkg))
}

func TestPackageCloseWithAConfigurationFaultStaysOffersReceived(t *testing.T) {
	e := newPdlEnv(t)
	e.stages.fault = "STAGE_BINDING_MISSING"
	pkg := e.pkg(t, "issued", e.now.Add(-time.Minute))
	e.invitation(t, pkg, "offer_received")

	_, _ = e.job.CloseDue(context.Background())

	state, _ := pdlState(t, pkg)
	assert.Equal(t, "offers_received", state)
	inserted := e.stages.insertedFor(pkg)
	require.Len(t, inserted, 1, "the fault's record is written in the close")
	assert.Equal(t, "STAGE_BINDING_MISSING", inserted[0].Fault)
}

func pdlReminders(t *testing.T, tender uuid.UUID) []map[string]any {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT payload::jsonb -> 'data' FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderDeadlineApproaching'`, tender.String())
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		var m map[string]any
		require.NoError(t, json.Unmarshal(raw, &m))
		out = append(out, m)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestPackageReminderGoesOutADayBeforeTheDueDate(t *testing.T) {
	e := newPdlEnv(t)
	due := e.now.Add(24*time.Hour - 5*time.Minute)
	pkg := e.pkg(t, "issued", due)
	e.invitation(t, pkg, "invited")
	e.invitation(t, pkg, "acknowledged")
	e.invitation(t, pkg, "offer_received")
	answered := e.pkg(t, "issued", due)
	e.invitation(t, answered, "declined")
	early := e.pkg(t, "issued", due.Add(time.Hour))
	e.invitation(t, early, "invited")

	_, _ = e.job.RemindDue(context.Background())

	got := pdlReminders(t, e.tender)
	require.Len(t, got, 1)
	assert.Equal(t, "package_offer_due", got[0]["deadline_kind"])
	assert.Equal(t, pkg.String(), got[0]["subject_id"])
	assert.Equal(t, e.tender.String(), got[0]["tender_id"])
	assert.EqualValues(t, 2, got[0]["outstanding_count"])
	assert.Equal(t, []any{}, got[0]["recipients"])
	gotDue, err := time.Parse(time.RFC3339Nano, got[0]["due_at"].(string))
	require.NoError(t, err)
	assert.True(t, due.Equal(gotDue))

	_, err = admin(t).Exec(context.Background(), `UPDATE package SET job_lease_until = NULL WHERE id = $1`, pkg)
	require.NoError(t, err)
	_, _ = e.job.RemindDue(context.Background())
	assert.Len(t, pdlReminders(t, e.tender), 1, "a repeated pass derives the same envelope id")
}
