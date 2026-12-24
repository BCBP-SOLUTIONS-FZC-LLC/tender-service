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
	pgproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
)

var pwlBase = time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)

type pwlEnv struct {
	store          *pgproc.Store
	ctx            context.Context
	tenant, tender uuid.UUID
}

func newPwlEnv(t *testing.T) *pwlEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	return &pwlEnv{store: pgproc.NewStore(tenantPool(t, postgres.RoleApp)), ctx: asTenant(tenant), tenant: tenant, tender: tender}
}

func pwlExec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

func (e *pwlEnv) otherTender(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	pwlExec(t, `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Second works', now())`, id, e.tenant)
	return id
}

// pkg inserts a Package of the Tender, walked to the state, due at the offset from pwlBase.
func (e *pwlEnv) pkg(t *testing.T, tender uuid.UUID, state string, dueIn time.Duration) uuid.UUID {
	t.Helper()
	id := uuid.New()
	pwlExec(t, `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id, offer_due_at)
		VALUES ($1, $2, $3, (SELECT count(*) + 1 FROM package WHERE tender_id = $3), 'Steelwork', $4, $5)`, id, e.tenant, tender, mvsProcDept, pwlBase.Add(dueIn))
	for _, s := range mvsWalk[state] {
		pwlExec(t, `UPDATE package SET state = $2 WHERE id = $1`, id, s)
	}
	if state == "abandoned" {
		pwlExec(t, `UPDATE package SET state = 'abandoned', abandon_reason = 'by_user' WHERE id = $1`, id)
	}
	return id
}

// doc inserts a client document version of the role, received at the offset from pwlBase.
func (e *pwlEnv) doc(t *testing.T, tender uuid.UUID, role string, at time.Duration) uuid.UUID {
	t.Helper()
	id := uuid.New()
	pwlExec(t, `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key, content_hash, size_bytes,
		media_type, received_at, document_role, role_source, role_confidence, name)
		VALUES ($1, $2, $3, $4, 1, 'k', $7, 4, 'application/pdf', $5, $6, 'claim', 0, 'Addendum 1')`, id, e.tenant, tender, uuid.New(), pwlBase.Add(at), role, id.String())
	return id
}

func (e *pwlEnv) named(t *testing.T, pkg, about uuid.UUID) {
	t.Helper()
	pwlExec(t, `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at, issued_by_subject_id, package_id,
		about_document_version_id, sealed_object_key, sealed_hash, seal_key_version, sealed_at)
		SELECT $1, $2, tender_id, 'vendor_package', 'email', now(), $3, id, $5, 'k', 'h', 1, now() FROM package WHERE id = $4`,
		uuid.New(), e.tenant, uuid.New(), pkg, about)
}

func (e *pwlEnv) invitation(t *testing.T, pkg uuid.UUID, status string) {
	t.Helper()
	vendor, id := uuid.New(), uuid.New()
	pwlExec(t, `INSERT INTO vendor_copy (id, tenant_id, name, source_version, restore_epoch) VALUES ($1, $2, 'Vendor', 1, 0)`, vendor, e.tenant)
	pwlExec(t, `INSERT INTO invitation (id, tenant_id, package_id, vendor_id, round) VALUES ($1, $2, $3, $4, 1)`, id, e.tenant, pkg, vendor)
	if status != "invited" {
		pwlExec(t, `UPDATE invitation SET status = $2 WHERE id = $1`, id, status)
	}
}

type pwlPair struct{ doc, pkg uuid.UUID }

func pwlPairs(items []procurement.WorkItem) []pwlPair {
	out := make([]pwlPair, len(items))
	for i, it := range items {
		out[i] = pwlPair{it.DocumentVersionID, it.PackageID}
	}
	return out
}

func TestLockingAPackageUnderAnotherTenderFindsNothing(t *testing.T) {
	e := newPwlEnv(t)
	other := e.otherTender(t)
	pkg := e.pkg(t, e.tender, "draft", time.Hour)

	got, err := e.store.GetForUpdate(e.ctx, e.tenant, e.tender, pkg)
	require.NoError(t, err)
	assert.Equal(t, pkg, got.ID)

	_, err = e.store.GetForUpdate(e.ctx, e.tenant, other, pkg)
	assert.ErrorIs(t, err, procurement.ErrNotFound)
}

func TestWorkListsProposedIssuesPairOpenPackagesWithUnnamedClientDocuments(t *testing.T) {
	e := newPwlEnv(t)
	d1, d2 := e.doc(t, e.tender, "addendum", time.Hour), e.doc(t, e.tender, "addendum", 2*time.Hour)
	e.doc(t, e.tender, "itt", 3*time.Hour)
	gone := e.doc(t, e.tender, "addendum", 4*time.Hour)
	pwlExec(t, `UPDATE document_version SET deleted_at = now(), deleted_reason = 'person', purge_due_at = now() + interval '1 day' WHERE id = $1`, gone)
	p1, p2 := e.pkg(t, e.tender, "drafting", 24*time.Hour), e.pkg(t, e.tender, "issued", 48*time.Hour)
	e.pkg(t, e.tender, "selected", 48*time.Hour)
	e.pkg(t, e.tender, "abandoned", 48*time.Hour)
	e.named(t, p1, d1)

	items, err := e.store.ProposedIssues(e.ctx, e.tenant, &e.tender, []string{"addendum"}, nil, 10)

	require.NoError(t, err)
	assert.ElementsMatch(t, []pwlPair{{d1, p2}, {d2, p1}, {d2, p2}}, pwlPairs(items), "the named pair, other roles, a deleted document and closed Packages are left out")
	first := items[0]
	assert.Equal(t, procurement.KindProposedIssue, first.Kind)
	assert.Equal(t, e.tender, first.TenderID)
	assert.Equal(t, "Bridge works", first.TenderTitle)
	assert.Equal(t, "Addendum 1", first.DocumentName)
	assert.Equal(t, 1, first.Round)
	require.NotNil(t, first.OfferDueAt)
}

func TestWorkListsProposedIssuesOrderByReceiptDocumentAndPackageAndPageByCursor(t *testing.T) {
	e := newPwlEnv(t)
	d1, d2 := e.doc(t, e.tender, "addendum", time.Hour), e.doc(t, e.tender, "addendum", 2*time.Hour)
	p1, p2 := e.pkg(t, e.tender, "drafting", 24*time.Hour), e.pkg(t, e.tender, "drafting", 24*time.Hour)
	lo, hi := min(p1.String(), p2.String()), max(p1.String(), p2.String())
	want := []pwlPair{{d1, uuid.MustParse(lo)}, {d1, uuid.MustParse(hi)}, {d2, uuid.MustParse(lo)}, {d2, uuid.MustParse(hi)}}

	var got []pwlPair
	var after *procurement.Cursor
	for range 3 {
		page, err := e.store.ProposedIssues(e.ctx, e.tenant, &e.tender, []string{"addendum"}, after, 2)
		require.NoError(t, err)
		got = append(got, pwlPairs(page)...)
		if len(page) > 0 {
			c := page[len(page)-1].CursorOf()
			after = &c
		}
	}

	assert.Equal(t, want, got)
}

func TestWorkListsProposedIssuesOfTheTenantSkipClosedTendersAndOneTenderFilters(t *testing.T) {
	e := newPwlEnv(t)
	other := e.otherTender(t)
	closed := e.otherTender(t)
	pwlExec(t, `UPDATE tender SET state = 'withdrawn' WHERE id = $1`, closed)
	pwlExec(t, `UPDATE tender SET restricted = true WHERE id = $1`, other)
	dMine, dOther, dClosed := e.doc(t, e.tender, "addendum", time.Hour), e.doc(t, other, "addendum", 2*time.Hour), e.doc(t, closed, "addendum", 3*time.Hour)
	pMine, pOther, pClosed := e.pkg(t, e.tender, "drafting", time.Hour), e.pkg(t, other, "drafting", time.Hour), e.pkg(t, closed, "drafting", time.Hour)

	all, err := e.store.ProposedIssues(e.ctx, e.tenant, nil, []string{"addendum"}, nil, 10)
	require.NoError(t, err)
	one, err := e.store.ProposedIssues(e.ctx, e.tenant, &other, []string{"addendum"}, nil, 10)
	require.NoError(t, err)

	assert.Equal(t, []pwlPair{{dMine, pMine}, {dOther, pOther}}, pwlPairs(all), "a closed Tender is left out of the tenant list (dClosed %s, pClosed %s)", dClosed, pClosed)
	assert.True(t, all[1].Restricted)
	assert.False(t, all[0].Restricted)
	assert.Equal(t, []pwlPair{{dOther, pOther}}, pwlPairs(one))
}

func TestWorkListsClosingPackagesAreIssuedWithOutstandingInvitationsInsideTheHorizon(t *testing.T) {
	e := newPwlEnv(t)
	soon, sooner := e.pkg(t, e.tender, "issued", 10*time.Hour), e.pkg(t, e.tender, "issued", 5*time.Hour)
	far := e.pkg(t, e.tender, "issued", 100*time.Hour)
	answered := e.pkg(t, e.tender, "issued", 6*time.Hour)
	drafting := e.pkg(t, e.tender, "drafting", 6*time.Hour)
	for _, p := range []uuid.UUID{soon, far, drafting} {
		e.invitation(t, p, "invited")
	}
	e.invitation(t, sooner, "invited")
	e.invitation(t, sooner, "acknowledged")
	e.invitation(t, sooner, "offer_received")
	e.invitation(t, answered, "offer_received")

	items, err := e.store.ClosingPackages(e.ctx, e.tenant, pwlBase.Add(36*time.Hour), nil, 10)

	require.NoError(t, err)
	require.Len(t, items, 2, "a Package beyond the horizon, a drafting one and one with no outstanding invitation are left out")
	assert.Equal(t, []uuid.UUID{sooner, soon}, []uuid.UUID{items[0].PackageID, items[1].PackageID}, "soonest due first")
	assert.Equal(t, procurement.KindClosingPackage, items[0].Kind)
	assert.Equal(t, 2, items[0].Outstanding, "only the invited and acknowledged invitations are outstanding")
	assert.Equal(t, 1, items[1].Outstanding)
	assert.Equal(t, "Bridge works", items[0].TenderTitle)
	assert.False(t, items[0].Restricted)
	require.NotNil(t, items[0].OfferDueAt)
	assert.True(t, items[0].OfferDueAt.Equal(pwlBase.Add(5*time.Hour)))
}

func TestWorkListsClosingPackagesPageByCursor(t *testing.T) {
	e := newPwlEnv(t)
	var want []uuid.UUID
	for _, h := range []time.Duration{3, 1, 2} {
		p := e.pkg(t, e.tender, "issued", h*time.Hour)
		e.invitation(t, p, "invited")
		want = append(want, p)
	}
	want = []uuid.UUID{want[1], want[2], want[0]}

	var got []uuid.UUID
	var after *procurement.Cursor
	for range 3 {
		page, err := e.store.ClosingPackages(e.ctx, e.tenant, pwlBase.Add(36*time.Hour), after, 2)
		require.NoError(t, err)
		for _, it := range page {
			got = append(got, it.PackageID)
		}
		if len(page) > 0 {
			c := page[len(page)-1].CursorOf()
			after = &c
		}
	}

	assert.Equal(t, want, got)
}
