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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

var invsProcDept = uuid.MustParse("0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a30")

type invsEnv struct {
	svc            *svccomm.Invitations
	tenant, tender uuid.UUID
	pkg, client    uuid.UUID
	ctx            context.Context
	// proc is a Procurement member with standing on the Tender; bd is a Tender/BD member.
	proc, bd identity.Identity
	// granted are the restricted Tenders the Tender ACL fake grants view on.
	granted map[uuid.UUID]bool
	keys    int
}

func newInvsEnv(t *testing.T) *invsEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	bdDept := uuid.New()
	e := &invsEnv{tenant: tenant, tender: tender, ctx: asTenant(tenant), granted: map[uuid.UUID]bool{}}
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: bdDept, Procurement: invsProcDept}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().BatchCheck(gomock.Any(), tenant, gomock.Any()).DoAndReturn(
		func(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
			out := make([]access.Grant, len(pairs))
			for i, p := range pairs {
				if e.granted[p.TenderID] {
					out[i] = access.Grant{Level: access.LevelView}
				}
			}
			return out, nil
		}).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	log := pgevidence.NewLog()
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, log, postgres.NewOutbox(), writes, openCrypto{})
	e.svc = svccomm.NewInvitations(svccomm.InvitationDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Packages: pgproc.NewStore(pool), Documents: pgdoc.NewStore(pool),
		Tenders: svclc.NewGate(tenders), SysDepts: sysDepts, Evidence: log, Writes: writes,
	})
	e.proc = identity.Identity{TenantID: tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{invsProcDept: identity.LevelPreparator}}
	e.bd = identity.Identity{TenantID: tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{bdDept: identity.LevelPreparator}}
	e.client = uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO client_copy (id, tenant_id, name, kind, source_version, restore_epoch)
		VALUES ($1, $2, 'Client', 'owner', 1, 0)`, e.client, tenant)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET client_id = $2 WHERE id = $1`, tender, e.client)
	require.NoError(t, err)
	e.giveStanding(t, tender)
	e.pkg = e.insertPackage(t, tender)
	return e
}

// giveStanding gives the Procurement department standing on a Tender through a Deliverable it owns (§7.1.0).
func (e *invsEnv) giveStanding(t *testing.T, tender uuid.UUID) {
	t.Helper()
	stage := insertStage(t, e.tenant, tender, "bid_preparation", false)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, owning_department_id) VALUES ($1, $2, $3, $4, 'vendor_quotes', 'Vendor quotes', 'v1', 'not_generatable', $5)`,
		uuid.New(), e.tenant, tender, stage, invsProcDept)
	require.NoError(t, err)
}

func (e *invsEnv) insertPackage(t *testing.T, tender uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
		VALUES ($1, $2, $3, (SELECT count(*) + 1 FROM package WHERE tender_id = $3), 'Steelwork', $4)`, id, e.tenant, tender, invsProcDept)
	require.NoError(t, err)
	return id
}

func (e *invsEnv) vendor(t *testing.T, name string, archived bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var archivedAt *time.Time
	if archived {
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		archivedAt = &at
	}
	_, err := admin(t).Exec(context.Background(), `INSERT INTO vendor_copy (id, tenant_id, name, client_approvals, archived_at, source_version, restore_epoch)
		VALUES ($1, $2, $3, jsonb_build_object($4::text, 'not_approved'), $5, 1, 0)`, id, e.tenant, name, e.client.String(), archivedAt)
	require.NoError(t, err)
	return id
}

func (e *invsEnv) key() *write.Key {
	e.keys++
	k := "inv-key-" + strconv.Itoa(e.keys)
	return &write.Key{Value: k, Fingerprint: k}
}

func (e *invsEnv) invite(t *testing.T, vendor uuid.UUID) commercial.Invitation {
	t.Helper()
	inv, _, err := e.svc.Create(e.ctx, e.proc, e.key(), e.tender, e.pkg, vendor)
	require.NoError(t, err)
	return inv
}

// issue issues the Package to the invitation through a vendor_package record, with offers due at the given time.
func (e *invsEnv) issue(t *testing.T, inv uuid.UUID, due time.Time) {
	t.Helper()
	sub := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at,
		issued_by_subject_id, package_id, sealed_object_key, sealed_hash, seal_key_version, sealed_at)
		VALUES ($1, $2, $3, 'vendor_package', 'email', '2026-11-02T09:00:00Z', $4, $5, 'k', 'h', 1, '2026-11-02T09:00:00Z')`,
		sub, e.tenant, e.tender, e.proc.UserID, e.pkg)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE package SET state = 'issued', offer_due_at = $2 WHERE id = $1`, e.pkg, due)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE invitation SET issued_submission_id = $2 WHERE id = $1`, inv, sub)
	require.NoError(t, err)
}

// offerDocument files a vendor's offer document for a Package, received at the given time.
func (e *invsEnv) offerDocument(t *testing.T, pkg, vendor uuid.UUID, received time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key,
		content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, package_id, vendor_id)
		VALUES ($1, $2, $3, $4, 1, $5, $6, 4, 'application/pdf', $7, 'vendor_offer', 'claim', 0, $8, $9)`,
		id, e.tenant, e.tender, uuid.New(), "k-"+id.String(), id.String(), received, pkg, vendor)
	require.NoError(t, err)
	return id
}

func (e *invsEnv) current(t *testing.T, inv uuid.UUID) commercial.Invitation {
	t.Helper()
	page, _, err := e.svc.List(e.ctx, e.bd, e.tender, e.pkg, portcomm.InvitationFilter{Limit: 100})
	require.NoError(t, err)
	for _, i := range page {
		if i.ID == inv {
			return i
		}
	}
	t.Fatalf("invitation %s is not on the bidder list", inv)
	return commercial.Invitation{}
}

func invsCount(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func TestInvitationsCreateAddsTheVendorToTheCurrentRound(t *testing.T) {
	e := newInvsEnv(t)
	vendor := e.vendor(t, "Acme Steel", false)
	key := e.key()

	inv, replayed, err := e.svc.Create(e.ctx, e.proc, key, e.tender, e.pkg, vendor)

	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, commercial.InvitationInvited, inv.Status)
	assert.Equal(t, 1, inv.Round)
	assert.Equal(t, "Acme Steel", inv.VendorName)
	require.NotNil(t, inv.ClientApproval, "the vendor's status with the Tender's client (§7.6.2 step 4)")
	assert.Equal(t, "not_approved", *inv.ClientApproval)
	assert.Equal(t, 1, invsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'InvitationMoved'
		AND payload->>'from_state' IS NULL AND payload->>'to_state' = 'invited' AND payload->>'vendor_id' = $2`, e.tender, vendor.String()))

	again, replayed, err := e.svc.Create(e.ctx, e.proc, key, e.tender, e.pkg, vendor)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, inv.ID, again.ID)
}

func TestInvitationsCreateRefusals(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, e *invsEnv) (identity.Identity, uuid.UUID, uuid.UUID)
		code  string
	}{
		{name: "a caller outside Procurement", code: "ROLE_INSUFFICIENT", setup: func(t *testing.T, e *invsEnv) (identity.Identity, uuid.UUID, uuid.UUID) {
			return e.bd, e.pkg, e.vendor(t, "V", false)
		}},
		{name: "a closed Tender", code: "TENDER_CLOSED", setup: func(t *testing.T, e *invsEnv) (identity.Identity, uuid.UUID, uuid.UUID) {
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'lost' WHERE id = $1`, e.tender)
			require.NoError(t, err)
			return e.proc, e.pkg, e.vendor(t, "V", false)
		}},
		{name: "a Package past issue", code: "PACKAGE_STATE_INVALID", setup: func(t *testing.T, e *invsEnv) (identity.Identity, uuid.UUID, uuid.UUID) {
			_, err := admin(t).Exec(context.Background(), `UPDATE package SET state = 'issued', offer_due_at = '2099-01-01' WHERE id = $1`, e.pkg)
			require.NoError(t, err)
			_, err = admin(t).Exec(context.Background(), `UPDATE package SET state = 'offers_received' WHERE id = $1`, e.pkg)
			require.NoError(t, err)
			return e.proc, e.pkg, e.vendor(t, "V", false)
		}},
		{name: "a Package of another Tender", code: "PACKAGE_NOT_FOUND", setup: func(t *testing.T, e *invsEnv) (identity.Identity, uuid.UUID, uuid.UUID) {
			_, other := acceptedTender(t)
			return e.proc, other, e.vendor(t, "V", false)
		}},
		{name: "a vendor missing from the copy", code: "VENDOR_NOT_FOUND", setup: func(_ *testing.T, e *invsEnv) (identity.Identity, uuid.UUID, uuid.UUID) {
			return e.proc, e.pkg, uuid.New()
		}},
		{name: "an archived vendor", code: "VENDOR_ARCHIVED", setup: func(t *testing.T, e *invsEnv) (identity.Identity, uuid.UUID, uuid.UUID) {
			return e.proc, e.pkg, e.vendor(t, "V", true)
		}},
		{name: "a vendor already on the round", code: "DUPLICATE_INVITATION", setup: func(t *testing.T, e *invsEnv) (identity.Identity, uuid.UUID, uuid.UUID) {
			v := e.vendor(t, "V", false)
			e.invite(t, v)
			return e.proc, e.pkg, v
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newInvsEnv(t)
			id, pkg, vendor := c.setup(t, e)
			before := invsCount(t, `SELECT count(*) FROM invitation WHERE package_id = $1`, pkg)

			_, _, err := e.svc.Create(e.ctx, id, e.key(), e.tender, pkg, vendor)

			assert.Equal(t, c.code, codeName(t, err))
			assert.Equal(t, before, invsCount(t, `SELECT count(*) FROM invitation WHERE package_id = $1`, pkg))
		})
	}
}

func TestInvitationsListPagesTheRound(t *testing.T) {
	e := newInvsEnv(t)
	first, second := e.invite(t, e.vendor(t, "A", false)), e.invite(t, e.vendor(t, "B", false))
	low, high := first, second
	if high.ID.String() < low.ID.String() {
		low, high = high, low
	}
	_, err := admin(t).Exec(context.Background(), `UPDATE invitation SET status = 'declined' WHERE id = $1`, high.ID)
	require.NoError(t, err)

	page, more, err := e.svc.List(e.ctx, e.bd, e.tender, e.pkg, portcomm.InvitationFilter{Limit: 1})
	require.NoError(t, err)
	assert.True(t, more)
	require.Len(t, page, 1)
	assert.Equal(t, low.ID, page[0].ID, "id order")
	page, more, err = e.svc.List(e.ctx, e.bd, e.tender, e.pkg, portcomm.InvitationFilter{Limit: 1, After: page[0].ID})
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, page, 1)
	assert.Equal(t, high.ID, page[0].ID)

	declined := commercial.InvitationDeclined
	page, _, err = e.svc.List(e.ctx, e.bd, e.tender, e.pkg, portcomm.InvitationFilter{Limit: 50, Status: &declined})
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, high.ID, page[0].ID)

	page, _, err = e.svc.List(e.ctx, e.bd, e.tender, e.pkg, portcomm.InvitationFilter{Limit: 50, Round: 2})
	require.NoError(t, err)
	assert.Empty(t, page, "another round")

	_, other := acceptedTender(t)
	_, _, err = e.svc.List(e.ctx, e.bd, e.tender, other, portcomm.InvitationFilter{Limit: 50})
	assert.Equal(t, "PACKAGE_NOT_FOUND", codeName(t, err))
}

func TestInvitationsRemove(t *testing.T) {
	e := newInvsEnv(t)
	listed := e.invite(t, e.vendor(t, "A", false))
	issued := e.invite(t, e.vendor(t, "B", false))
	e.issue(t, issued.ID, time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))

	require.NoError(t, e.svc.Remove(e.ctx, e.proc, e.tender, e.pkg, listed.ID))

	assert.Zero(t, invsCount(t, `SELECT count(*) FROM invitation WHERE id = $1`, listed.ID))
	assert.Equal(t, "INVITATION_NOT_FOUND", codeName(t, e.svc.Remove(e.ctx, e.proc, e.tender, e.pkg, listed.ID)), "a repeated delete")
	assert.Equal(t, "INVITATION_NOT_REMOVABLE", codeName(t, e.svc.Remove(e.ctx, e.proc, e.tender, e.pkg, issued.ID)))
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, e.svc.Remove(e.ctx, e.bd, e.tender, e.pkg, issued.ID)))
	assert.Equal(t, 2, invsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'InvitationMoved'`, e.tender),
		"the deletion appends no entry (§7.6.2 step 6)")
}

func TestInvitationsSetOffer(t *testing.T) {
	e := newInvsEnv(t)
	inv := e.invite(t, e.vendor(t, "A", false))

	got, err := e.svc.SetOffer(e.ctx, e.proc, e.tender, e.pkg, inv.ID, inv.RecordVersion, "1250.50", "AED")

	require.NoError(t, err)
	require.NotNil(t, got.OfferAmount)
	assert.Equal(t, "1250.50", *got.OfferAmount)
	assert.Equal(t, "AED", *got.OfferCurrency)
	assert.Equal(t, inv.RecordVersion+1, got.RecordVersion)

	_, err = e.svc.SetOffer(e.ctx, e.proc, e.tender, e.pkg, inv.ID, inv.RecordVersion, "10", "AED")
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	_, err = e.svc.SetOffer(e.ctx, e.proc, e.tender, e.pkg, inv.ID, got.RecordVersion, "0", "AED")
	assert.Equal(t, "OFFER_AMOUNT_INVALID", codeName(t, err))
}

func TestInvitationsSetOfferRefusesAClosedStatus(t *testing.T) {
	cases := []struct {
		name, set, code string
	}{
		{name: "a declined invitation", set: `status = 'declined'`, code: "INVITATION_STATE_INVALID"},
		{name: "a selected invitation", set: `status = 'offer_received', offer_amount = 10, offer_currency = 'AED', selected_at = now()`,
			code: "INVITATION_SELECTED"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newInvsEnv(t)
			inv := e.invite(t, e.vendor(t, "A", false))
			_, err := admin(t).Exec(context.Background(), `UPDATE invitation SET `+c.set+` WHERE id = $1`, inv.ID)
			require.NoError(t, err)
			cur := e.current(t, inv.ID)

			_, err = e.svc.SetOffer(e.ctx, e.proc, e.tender, e.pkg, inv.ID, cur.RecordVersion, "20", "AED")

			assert.Equal(t, c.code, codeName(t, err))
		})
	}
}

func TestInvitationsSetStatusMovesAnIssuedInvitation(t *testing.T) {
	e := newInvsEnv(t)
	inv := e.invite(t, e.vendor(t, "A", false))
	e.issue(t, inv.ID, time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))
	version := e.current(t, inv.ID).RecordVersion

	got, err := e.svc.SetStatus(e.ctx, e.proc, e.tender, e.pkg, inv.ID, version, svccomm.StatusChange{To: commercial.InvitationAcknowledged})

	require.NoError(t, err)
	assert.Equal(t, commercial.InvitationAcknowledged, got.Status)
	assert.Equal(t, 1, invsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'InvitationMoved'
		AND payload->>'from_state' = 'invited' AND payload->>'to_state' = 'acknowledged'`, e.tender))

	_, err = e.svc.SetStatus(e.ctx, e.proc, e.tender, e.pkg, inv.ID, version, svccomm.StatusChange{To: commercial.InvitationAcknowledged})
	assert.Equal(t, "INVITATION_STATE_INVALID", codeName(t, err), "a replay of the move after commit (§5.2.6.1.5)")
}

func TestInvitationsSetStatusRefusals(t *testing.T) {
	cases := []struct {
		name   string
		issued bool
		set    string
		change func(e *invsEnv, t *testing.T, inv commercial.Invitation) svccomm.StatusChange
		code   string
	}{
		{name: "an acknowledgement before the issue", code: "INVITATION_STATE_INVALID",
			change: func(*invsEnv, *testing.T, commercial.Invitation) svccomm.StatusChange {
				return svccomm.StatusChange{To: commercial.InvitationAcknowledged}
			}},
		{name: "a move out of declined", issued: true, set: `status = 'declined'`, code: "INVITATION_STATE_INVALID",
			change: func(*invsEnv, *testing.T, commercial.Invitation) svccomm.StatusChange {
				return svccomm.StatusChange{To: commercial.InvitationAcknowledged}
			}},
		{name: "a selected invitation", issued: true, set: `status = 'offer_received', offer_amount = 10, offer_currency = 'AED', selected_at = now()`,
			code: "INVITATION_SELECTED", change: func(*invsEnv, *testing.T, commercial.Invitation) svccomm.StatusChange {
				return svccomm.StatusChange{To: commercial.InvitationWithdrawn, WithdrawnReason: new(commercial.WithdrawnByVendor)}
			}},
		{name: "an offer document of another vendor", issued: true, code: "DOCUMENT_REFERENCE_INVALID",
			change: func(e *invsEnv, t *testing.T, _ commercial.Invitation) svccomm.StatusChange {
				doc := e.offerDocument(t, e.pkg, e.vendor(t, "Other", false), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
				return svccomm.StatusChange{To: commercial.InvitationOfferReceived, DocumentID: &doc}
			}},
		{name: "an offer document that does not exist", issued: true, code: "DOCUMENT_REFERENCE_INVALID",
			change: func(*invsEnv, *testing.T, commercial.Invitation) svccomm.StatusChange {
				return svccomm.StatusChange{To: commercial.InvitationOfferReceived, DocumentID: new(uuid.New())}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newInvsEnv(t)
			inv := e.invite(t, e.vendor(t, "A", false))
			if c.issued {
				e.issue(t, inv.ID, time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))
			}
			if c.set != "" {
				_, err := admin(t).Exec(context.Background(), `UPDATE invitation SET `+c.set+` WHERE id = $1`, inv.ID)
				require.NoError(t, err)
			}
			cur := e.current(t, inv.ID)

			_, err := e.svc.SetStatus(e.ctx, e.proc, e.tender, e.pkg, inv.ID, cur.RecordVersion, c.change(e, t, inv))

			assert.Equal(t, c.code, codeName(t, err))
			assert.Equal(t, cur.Status, e.current(t, inv.ID).Status)
		})
	}
}

func TestInvitationsOfferAfterTheDueDateIsLate(t *testing.T) {
	e := newInvsEnv(t)
	vendor := e.vendor(t, "A", false)
	inv := e.invite(t, vendor)
	due := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	e.issue(t, inv.ID, due)
	doc := e.offerDocument(t, e.pkg, vendor, due.Add(time.Hour))

	got, err := e.svc.SetStatus(e.ctx, e.proc, e.tender, e.pkg, inv.ID, e.current(t, inv.ID).RecordVersion,
		svccomm.StatusChange{To: commercial.InvitationOfferReceived, DocumentID: &doc})

	require.NoError(t, err)
	assert.Equal(t, commercial.InvitationLate, got.Status, "§7.6.2 step 11")
}

func TestInvitationsOfferOnTimeIsReceived(t *testing.T) {
	e := newInvsEnv(t)
	vendor := e.vendor(t, "A", false)
	inv := e.invite(t, vendor)
	due := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	e.issue(t, inv.ID, due)
	doc := e.offerDocument(t, e.pkg, vendor, due)

	got, err := e.svc.SetStatus(e.ctx, e.proc, e.tender, e.pkg, inv.ID, e.current(t, inv.ID).RecordVersion,
		svccomm.StatusChange{To: commercial.InvitationOfferReceived, DocumentID: &doc})

	require.NoError(t, err)
	assert.Equal(t, commercial.InvitationOfferReceived, got.Status)
}

func TestInvitationsWithdrawalAppendsItsReason(t *testing.T) {
	e := newInvsEnv(t)
	inv := e.invite(t, e.vendor(t, "A", false))
	e.issue(t, inv.ID, time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))

	got, err := e.svc.SetStatus(e.ctx, e.proc, e.tender, e.pkg, inv.ID, e.current(t, inv.ID).RecordVersion,
		svccomm.StatusChange{To: commercial.InvitationWithdrawn, WithdrawnReason: new(commercial.WithdrawnByCompany)})

	require.NoError(t, err)
	assert.Equal(t, commercial.InvitationWithdrawn, got.Status)
	require.NotNil(t, got.WithdrawnReason)
	assert.Equal(t, commercial.WithdrawnByCompany, *got.WithdrawnReason)
	assert.Equal(t, 1, invsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'InvitationWithdrawn'
		AND payload->>'reason' = 'company_withdrew' AND payload->>'vendor_id' = $2`, e.tender, inv.VendorID.String()))
}

func TestInvitationsHistoryHidesRestrictedTendersWithoutAGrant(t *testing.T) {
	e := newInvsEnv(t)
	vendor := e.vendor(t, "A", false)
	open := e.invite(t, vendor)
	restricted, shown := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{restricted, shown} {
		require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), id, e.tenant))
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, id)
		require.NoError(t, err)
		pkg := e.insertPackage(t, id)
		_, err = admin(t).Exec(context.Background(), `INSERT INTO invitation (id, tenant_id, package_id, vendor_id, round) VALUES ($1, $2, $3, $4, 1)`,
			uuid.New(), e.tenant, pkg, vendor)
		require.NoError(t, err)
	}
	e.granted[shown] = true

	items, next, err := e.svc.History(e.ctx, e.bd, vendor, nil, 50)

	require.NoError(t, err)
	assert.Nil(t, next)
	tenders := map[uuid.UUID]bool{}
	for _, it := range items {
		tenders[it.TenderID] = true
	}
	assert.Equal(t, map[uuid.UUID]bool{e.tender: true, shown: true}, tenders, "the restricted Tender without a grant is left out")
	assert.Contains(t, []uuid.UUID{items[0].InvitationID, items[1].InvitationID}, open.ID)

	_, next, err = e.svc.History(e.ctx, e.proc, vendor, nil, 1)
	require.NoError(t, err)
	assert.NotNil(t, next, "more invitations follow")
}

func TestInvitationsHistoryRefusals(t *testing.T) {
	e := newInvsEnv(t)
	vendor := e.vendor(t, "A", false)
	outsider := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelApprover}}

	_, _, err := e.svc.History(e.ctx, outsider, vendor, nil, 50)
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))
	_, _, err = e.svc.History(e.ctx, e.proc, uuid.New(), nil, 50)
	assert.Equal(t, "VENDOR_NOT_FOUND", codeName(t, err))
}

func TestInvitationsReadOfAnotherTendersPackageFindsNothing(t *testing.T) {
	e := newInvsEnv(t)
	inv := e.invite(t, e.vendor(t, "A", false))
	other := uuid.New()
	pool := tenantPool(t, postgres.RoleApp)
	require.NoError(t, insertTender(e.ctx, pool, other, e.tenant))

	_, err := pgcomm.NewStore(pool).GetInvitation(e.ctx, e.tenant, other, e.pkg, inv.ID)

	assert.ErrorIs(t, err, commercial.ErrNotFound, "an invitation is read only through its own Tender, so another Tender's id tells nothing")
}

func TestInvitationStoreRefusesAnOfferAmountThatIsNotANumber(t *testing.T) {
	tenant := uuid.New()

	err := stxStore(t).SetInvitationOffer(asTenant(tenant), tenant, uuid.New(), 1, stxNotANumber, "AED")

	stxAssertNotANumber(t, err)
}
