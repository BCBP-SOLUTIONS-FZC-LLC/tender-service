//go:build integration

package postgres_test

import (
	"context"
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
	pgproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type pofEnv struct {
	docs           *svcdoc.Documents
	objects        *memObjects
	stages         *pdlStages
	id             identity.Identity
	tenant, tender uuid.UUID
}

func newPofEnv(t *testing.T) *pofEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), gomock.Any()).Return(access.SystemDepartments{TenderBD: uuid.New(), Procurement: pdlDept}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	log := pgevidence.NewLog()
	tenders := svclc.NewGate(tenderService(t))
	invitations := svccomm.NewInvitations(svccomm.InvitationDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Packages: pgproc.NewStore(pool), Documents: pgdoc.NewStore(pool),
		Tenders: tenders, SysDepts: sysDepts, Evidence: log, Writes: writes,
	})
	e := &pofEnv{
		objects: &memObjects{objects: map[string][]byte{}}, stages: &pdlStages{}, tenant: tenant, tender: tender,
		id: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}, RequestID: "pof"},
	}
	packages := svcproc.NewPackages(svcproc.PackageDeps{
		Tx: tx, Store: pgproc.NewStore(pool), Issues: pgseal.NewStore(pool), Tenders: tenders, SysDepts: sysDepts,
		Departments: mocks.NewMockDepartmentDirectory(ctrl), Profiles: mocks.NewMockProfileSource(ctrl), Stages: e.stages,
		Invitations: invitations, Evidence: log, Writes: writes,
	})
	e.docs = svcdoc.New(svcdoc.Config{DocumentMaxBytes: 1 << 20, ArchiveMaxBytes: 1 << 22}, tenders, pgdoc.NewStore(pool), e.objects,
		fixedProfile{testProfile(t)}, log, postgres.NewOutbox(), writes).WithOffers(packages)
	return e
}

func (e *pofEnv) pkg(t *testing.T, tender uuid.UUID, state string, due time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id, offer_due_at)
		VALUES ($1, $2, $3, (SELECT count(*) + 1 FROM package WHERE tender_id = $3), 'Steelwork', $4, $5)`, id, e.tenant, tender, pdlDept, due)
	require.NoError(t, err)
	for _, s := range []string{"issued", "offers_received"} {
		if state == "drafting" {
			break
		}
		_, err = admin(t).Exec(context.Background(), `UPDATE package SET state = $2::package_state WHERE id = $1`, id, s)
		require.NoError(t, err)
		if s == state {
			break
		}
	}
	return id
}

func (e *pofEnv) vendor(t *testing.T) uuid.UUID {
	t.Helper()
	vendor := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO vendor_copy (id, tenant_id, name, source_version, restore_epoch)
		VALUES ($1, $2, 'Vendor', 1, 0)`, vendor, e.tenant)
	require.NoError(t, err)
	return vendor
}

func (e *pofEnv) invitation(t *testing.T, pkg uuid.UUID, status string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	id, vendor := uuid.New(), e.vendor(t)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO invitation (id, tenant_id, package_id, vendor_id, round) VALUES ($1, $2, $3, $4, 1)`,
		id, e.tenant, pkg, vendor)
	require.NoError(t, err)
	if status != "invited" {
		_, err = admin(t).Exec(context.Background(), `UPDATE invitation SET status = $2 WHERE id = $1`, id, status)
		require.NoError(t, err)
	}
	return id, vendor
}

func (e *pofEnv) record(t *testing.T, key string, pkg, vendor *uuid.UUID) ([]documents.Version, error) {
	t.Helper()
	body := []byte("offer " + key + " " + uuid.NewString())
	ctx := asTenant(e.tenant)
	slots, err := e.docs.UploadURLs(ctx, e.id, e.tender, []documents.Upload{upload("offer.pdf", body)}, false)
	require.NoError(t, err)
	e.objects.put(documents.StagingKey(e.tenant, slots[0].UploadID), body)
	got, _, err := e.docs.Record(ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender,
		[]documents.Recording{{UploadID: slots[0].UploadID, Upload: upload("offer.pdf", body), PackageID: pkg, VendorID: vendor}})
	return got, err
}

func pofVersions(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM document_version WHERE tender_id = $1`, tender).Scan(&n))
	return n
}

func pofStage(t *testing.T, tenant, tender, pkg uuid.UUID) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO stage (id, tenant_id, tender_id, package_id, stage_type, workflow_id, workflow_version_id,
		started_by_subject_id, started_by_service) VALUES ($1, $2, $3, $4, 'vendor_bid_evaluation', $5, $6, $7, true)`,
		uuid.New(), tenant, tender, pkg, uuid.New(), uuid.New(), uuid.Nil)
	require.NoError(t, err)
}

func TestVendorOfferMovesTheInvitationToOfferReceivedOrLate(t *testing.T) {
	e := newPofEnv(t)
	now := time.Now().UTC()
	onTime := e.pkg(t, e.tender, "issued", now.Add(time.Hour))
	inv, vendor := e.invitation(t, onTime, "invited")
	afterDue := e.pkg(t, e.tender, "issued", now.Add(-time.Hour))
	lateInv, lateVendor := e.invitation(t, afterDue, "acknowledged")

	got, err := e.record(t, "on-time", &onTime, &vendor)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, &onTime, got[0].PackageID)
	assert.Equal(t, &vendor, got[0].VendorID)
	_, err = e.record(t, "late", &afterDue, &lateVendor)
	require.NoError(t, err)

	assert.Equal(t, "offer_received", pdlStatus(t, inv))
	assert.Equal(t, "late", pdlStatus(t, lateInv))
	var moves []string
	for _, en := range pdlEntries(t, e.tender) {
		require.Equal(t, "InvitationMoved", en.Type)
		assert.Equal(t, "person", en.Kind)
		moves = append(moves, en.Payload["from_state"].(string)+">"+en.Payload["to_state"].(string))
	}
	assert.Equal(t, []string{"invited>offer_received", "acknowledged>late"}, moves)
	state, _ := pdlState(t, onTime)
	assert.Equal(t, "issued", state)
	assert.Empty(t, e.stages.plannedFor(onTime, afterDue))
}

func TestVendorOfferOnAPackageWithNoOffersStartsTheEvaluation(t *testing.T) {
	e := newPofEnv(t)
	pkg := e.pkg(t, e.tender, "offers_received", time.Now().UTC().Add(-time.Hour))
	inv, vendor := e.invitation(t, pkg, "no_response")

	_, err := e.record(t, "after-close", &pkg, &vendor)
	require.NoError(t, err)

	assert.Equal(t, "late", pdlStatus(t, inv))
	state, _ := pdlState(t, pkg)
	assert.Equal(t, "under_evaluation", state)
	planned := e.stages.plannedFor(pkg)
	require.Len(t, planned, 1)
	assert.Equal(t, portlc.ServiceStart{StageType: lifecycle.StageVendorBidEvaluation, PackageID: &pkg, Cause: "offer_arrived"}, planned[0])
	assert.Len(t, e.stages.insertedFor(pkg), 1)
	var moves []string
	for _, en := range pdlEntries(t, e.tender) {
		moves = append(moves, en.Type+":"+en.Payload["from_state"].(string)+">"+en.Payload["to_state"].(string))
	}
	assert.Equal(t, []string{"InvitationMoved:no_response>late", "PackageMoved:offers_received>under_evaluation"}, moves)
}

func TestVendorOfferWithALiveEvaluationStartsNoOther(t *testing.T) {
	e := newPofEnv(t)
	pkg := e.pkg(t, e.tender, "offers_received", time.Now().UTC().Add(-time.Hour))
	pofStage(t, e.tenant, e.tender, pkg)
	inv, vendor := e.invitation(t, pkg, "no_response")

	_, err := e.record(t, "live-stage", &pkg, &vendor)
	require.NoError(t, err)

	assert.Equal(t, "late", pdlStatus(t, inv))
	state, _ := pdlState(t, pkg)
	assert.Equal(t, "offers_received", state)
	assert.Empty(t, e.stages.plannedFor(pkg))
	assert.Empty(t, e.stages.insertedFor(pkg))
}

func TestVendorOfferThatMovesNoInvitationIsRecordedAlone(t *testing.T) {
	e := newPofEnv(t)
	issued := e.pkg(t, e.tender, "issued", time.Now().UTC().Add(time.Hour))
	uninvited := e.vendor(t)
	drafting := e.pkg(t, e.tender, "drafting", time.Now().UTC().Add(time.Hour))
	draftInv, draftVendor := e.invitation(t, drafting, "invited")
	answered := e.pkg(t, e.tender, "issued", time.Now().UTC().Add(time.Hour))
	offered, offeredVendor := e.invitation(t, answered, "offer_received")

	for key, pair := range map[string][2]uuid.UUID{
		"uninvited": {issued, uninvited}, "drafting": {drafting, draftVendor}, "answered": {answered, offeredVendor},
	} {
		got, err := e.record(t, key, &pair[0], &pair[1])
		require.NoError(t, err, key)
		require.Len(t, got, 1, key)
	}

	assert.Equal(t, 3, pofVersions(t, e.tender))
	assert.Equal(t, "invited", pdlStatus(t, draftInv))
	assert.Equal(t, "offer_received", pdlStatus(t, offered))
	assert.Empty(t, pdlEntries(t, e.tender))
}

func TestVendorOfferNamingAnUnknownPackageOrVendorIsRefused(t *testing.T) {
	e := newPofEnv(t)
	_, other := acceptedTender(t)
	foreign := e.pkg(t, other, "issued", time.Now().UTC().Add(time.Hour))
	_, foreignVendor := e.invitation(t, foreign, "invited")
	pkg := e.pkg(t, e.tender, "issued", time.Now().UTC().Add(time.Hour))
	unknown := uuid.New()

	_, err := e.record(t, "foreign", &foreign, &foreignVendor)
	assert.Equal(t, "PACKAGE_NOT_FOUND", codeName(t, err))
	_, err = e.record(t, "unknown-vendor", &pkg, &unknown)
	assert.Equal(t, "VENDOR_NOT_FOUND", codeName(t, err))
	assert.Zero(t, pofVersions(t, e.tender))
}

func TestVendorOfferWhoseEvaluationCannotBePlannedIsNotRecorded(t *testing.T) {
	e := newPofEnv(t)
	e.stages.planErr = errors.New("token service down")
	pkg := e.pkg(t, e.tender, "offers_received", time.Now().UTC().Add(-time.Hour))
	inv, vendor := e.invitation(t, pkg, "no_response")

	_, err := e.record(t, "plan-down", &pkg, &vendor)
	require.Error(t, err)

	assert.Zero(t, pofVersions(t, e.tender))
	assert.Equal(t, "no_response", pdlStatus(t, inv))
	state, _ := pdlState(t, pkg)
	assert.Equal(t, "offers_received", state)
}
