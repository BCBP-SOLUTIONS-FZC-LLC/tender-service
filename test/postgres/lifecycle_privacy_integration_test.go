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
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

type prvEnv struct {
	svc    *svclc.Privacy
	id     identity.Identity
	ctx    context.Context
	tender uuid.UUID
	n      int
}

func newPrvEnv(t *testing.T) *prvEnv {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	id := identity.Identity{TenantID: uuid.New(), UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}, AuthTime: "2026-12-15T09:00:00Z"}
	e := &prvEnv{
		svc: svclc.NewPrivacy(svclc.PrivacyDeps{Tx: tx, Store: pglc.NewStore(pool), Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(),
			Writes: write.NewRunner(tx, pgidem.NewStore())}),
		id: id, ctx: asTenant(id.TenantID), tender: uuid.New(),
	}
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Bridge works', now())`, e.tender, id.TenantID)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin(t).Exec(context.Background(), `DELETE FROM privacy_request WHERE tenant_id = $1`, id.TenantID)
	})
	return e
}

func (e *prvEnv) key() *write.Key {
	e.n++
	k := "prv-" + uuid.NewString()
	return &write.Key{Value: k, Fingerprint: k}
}

func (e *prvEnv) rows(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func TestPrivacyRequestsAreFiledWithEvidenceAndEvent(t *testing.T) {
	e := newPrvEnv(t)
	version := insertDocumentVersion(t, e.id.TenantID, e.tender)
	cited := insertDocumentVersion(t, e.id.TenantID, e.tender)
	_, err := admin(t).Exec(context.Background(), `UPDATE document_version SET cited = true WHERE id = $1`, cited)
	require.NoError(t, err)

	// A subject access request makes the Tenant Admin an actor of the evidence log, so the same person is a known user.
	access, _, err := e.svc.RequestSubjectAccess(e.ctx, e.id, e.key(), lifecycle.SubjectAccessInput{UserID: uuid.New(), Reference: "SAR-1"})
	require.NoError(t, err)
	assert.Equal(t, lifecycle.PrivacyKindSubjectAccess, access.Kind)
	assert.Equal(t, lifecycle.PrivacyPending, access.State)
	assert.Equal(t, 1, e.rows(t, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND chain_key = $1 AND entry_type = 'SubjectAccessRequested'
		AND payload->>'auth_time' = '2026-12-15T09:00:00Z'`, e.id.TenantID), "x-auth-time is recorded as received")

	known := lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectUser, UserID: &e.id.UserID, Basis: lifecycle.BasisDataSubject, Reference: "E-1"}
	key := e.key()
	first, replayed, err := e.svc.RequestErasure(e.ctx, e.id, key, known)
	require.NoError(t, err)
	assert.False(t, replayed)
	again, replayed, err := e.svc.RequestErasure(e.ctx, e.id, key, known)
	require.NoError(t, err)
	assert.True(t, replayed, "the same key answers the first request")
	assert.Equal(t, first.ID, again.ID)
	assert.Equal(t, 1, e.rows(t, `SELECT count(*) FROM privacy_request WHERE tenant_id = $1 AND kind = 'erasure'`, e.id.TenantID))
	assert.Equal(t, 1, e.rows(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderErasureRequested'`, e.id.TenantID.String()))
	assert.Equal(t, 1, e.rows(t, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1 AND entry_type = 'ErasureRequested'`, e.id.TenantID))

	events := lifecycleEvents(t, e.id.TenantID.String(), "TenderErasureRequested")
	require.Len(t, events, 1)
	for field, want := range map[string]any{
		"request_id": first.ID.String(), "subject_kind": lifecycle.SubjectUser, "subject_id": e.id.UserID.String(), "reference": "E-1",
		"requested_by_subject_id": e.id.UserID.String(), "basis": lifecycle.BasisDataSubject,
	} {
		assert.Equal(t, want, events[0][field], field)
	}
	assert.NotEmpty(t, events[0]["requested_at"])

	unknown := uuid.New()
	refused := e.key()
	_, _, err = e.svc.RequestErasure(e.ctx, e.id, refused, lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectUser, UserID: &unknown, Basis: lifecycle.BasisDataSubject, Reference: "E-2"})
	code, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.ErasureSubjectUnknown, code.Code)
	assert.Zero(t, e.rows(t, `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`, e.id.TenantID, refused.Value),
		"a refused request keeps no key, so the corrected request can use it")

	versionIn := lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectDocumentVersion, TenderID: &e.tender, DocumentVersionID: &cited, LegalDeterminationRef: ptrTo("L-1"),
		Basis: lifecycle.BasisLegalInstruction, Reference: "E-3"}
	_, _, err = e.svc.RequestErasure(e.ctx, e.id, e.key(), versionIn)
	code, ok = errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.ErasureRefusedCited, code.Code, "a cited version is refused at the request")
	versionIn.DocumentVersionID = &version
	_, _, err = e.svc.RequestErasure(e.ctx, e.id, e.key(), versionIn)
	require.NoError(t, err)

	owner := lifecycle.OwnerHandoverSender
	_, _, err = e.svc.RequestErasure(e.ctx, e.id, e.key(), lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectContact, OwnerKind: &owner, OwnerID: &e.tender, EntryID: &unknown,
		Basis: lifecycle.BasisDataSubject, Reference: "E-4"})
	code, ok = errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.ErasureSubjectUnknown, code.Code, "the tenant holds no handover of that id")
	partner := lifecycle.OwnerTenderPartner
	_, _, err = e.svc.RequestErasure(e.ctx, e.id, e.key(), lifecycle.ErasureInput{SubjectKind: lifecycle.SubjectContact, OwnerKind: &partner, OwnerID: &e.tender, EntryID: &unknown,
		Basis: lifecycle.BasisDataSubject, Reference: "E-5"})
	require.NoError(t, err, "the Tender is the tenant's")
	assert.Equal(t, 3, e.rows(t, `SELECT count(*) FROM privacy_request WHERE tenant_id = $1 AND kind = 'erasure'`, e.id.TenantID), "a refused request leaves no row")

	got, err := e.svc.Get(e.ctx, e.id, lifecycle.PrivacyKindErasure, first.ID)
	require.NoError(t, err)
	assert.Equal(t, first.ID, got.ID)
	_, err = e.svc.Get(e.ctx, e.id, lifecycle.PrivacyKindSubjectAccess, first.ID)
	code, ok = errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, errcode.PrivacyRequestNotFound, code.Code)
}

type prvFailingOutbox struct{}

func (prvFailingOutbox) Enqueue(context.Context, ...port.Event) error { return errInjected }

func TestErasureRequestWhoseEntryOrEventCannotBeWrittenLeavesNothing(t *testing.T) {
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	for name, deps := range map[string]svclc.PrivacyDeps{
		"the evidence entry": {Evidence: lifecycleFailingEvidence{pgevidence.NewLog()}, Outbox: postgres.NewOutbox()},
		"the event":          {Evidence: pgevidence.NewLog(), Outbox: prvFailingOutbox{}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newPrvEnv(t)
			deps.Tx, deps.Store, deps.Writes = tx, pglc.NewStore(pool), write.NewRunner(tx, pgidem.NewStore())
			version := insertDocumentVersion(t, e.id.TenantID, e.tender)

			_, _, err := svclc.NewPrivacy(deps).RequestErasure(e.ctx, e.id, e.key(), lifecycle.ErasureInput{
				SubjectKind: lifecycle.SubjectDocumentVersion, TenderID: &e.tender, DocumentVersionID: &version,
				LegalDeterminationRef: ptrTo("L-1"), Basis: lifecycle.BasisLegalInstruction, Reference: "E-1",
			})

			require.Error(t, err)
			assert.Zero(t, e.rows(t, `SELECT count(*) FROM privacy_request WHERE tenant_id = $1`, e.id.TenantID))
			assert.Zero(t, e.rows(t, `SELECT count(*) FROM evidence_log WHERE tenant_id = $1`, e.id.TenantID))
			assert.Zero(t, e.rows(t, `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1`, e.id.TenantID))
		})
	}
}

func TestPrivacyRequestsOfAnotherTenantAreNotFound(t *testing.T) {
	a, b := newPrvEnv(t), newPrvEnv(t)
	filed, _, err := a.svc.RequestSubjectAccess(a.ctx, a.id, a.key(), lifecycle.SubjectAccessInput{UserID: uuid.New(), Reference: "SAR-1"})
	require.NoError(t, err)

	_, err = b.svc.Get(b.ctx, b.id, lifecycle.PrivacyKindSubjectAccess, filed.ID)

	code, ok := errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.PrivacyRequestNotFound, code.Code, "row-level security hides the other tenant's request")

	version := insertDocumentVersion(t, a.id.TenantID, a.tender)
	_, _, err = a.svc.RequestSubjectAccess(a.ctx, a.id, a.key(), lifecycle.SubjectAccessInput{UserID: uuid.New(), Reference: "SAR-2"})
	require.NoError(t, err)
	partner, entry := lifecycle.OwnerTenderPartner, uuid.New()
	for name, in := range map[string]lifecycle.ErasureInput{
		"a user": {SubjectKind: lifecycle.SubjectUser, UserID: &a.id.UserID, Basis: lifecycle.BasisDataSubject, Reference: "E"},
		"a contact of a Tender": {SubjectKind: lifecycle.SubjectContact, OwnerKind: &partner, OwnerID: &a.tender, EntryID: &entry,
			Basis: lifecycle.BasisDataSubject, Reference: "E"},
		"a document version": {SubjectKind: lifecycle.SubjectDocumentVersion, TenderID: &a.tender, DocumentVersionID: &version,
			LegalDeterminationRef: ptrTo("L-1"), Basis: lifecycle.BasisLegalInstruction, Reference: "E"},
	} {
		_, _, err = b.svc.RequestErasure(b.ctx, b.id, b.key(), in)
		code, ok = errcode.As(err)
		require.True(t, ok, "%s: %v", name, err)
		assert.Equal(t, errcode.ErasureSubjectUnknown, code.Code, "%s of another tenant", name)
	}

	key := b.key()
	_, _, err = b.svc.RequestSubjectAccess(b.ctx, b.id, key, lifecycle.SubjectAccessInput{UserID: uuid.New(), Reference: "SAR-3"})
	require.NoError(t, err)
	_, _, err = b.svc.RequestSubjectAccess(b.ctx, b.id, &write.Key{Value: key.Value, Fingerprint: "another body"},
		lifecycle.SubjectAccessInput{UserID: uuid.New(), Reference: "SAR-4"})
	code, ok = errcode.As(err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, errcode.IdempotencyKeyReused, code.Code)
}

func TestPrivacyRequestExportExpiryIndexLeadsWithTheExpiryColumn(t *testing.T) {
	var def string
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT indexdef FROM pg_indexes WHERE tablename = 'privacy_request' AND indexname = 'privacy_request_export_expiry_idx'`).Scan(&def))

	assert.Contains(t, def, "(export_expires_at)", "the cross-tenant expiry claim reads by expiry alone (§3.9)")
	assert.NotContains(t, def, "tenant_id")
	assert.Contains(t, def, "completed", "partial on a completed request")
	assert.Contains(t, def, "export_object_key IS NOT NULL")
}

func TestClarificationAuthorIndexEndsWithTheIdTheKeysetPageOrdersBy(t *testing.T) {
	var def string
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT indexdef FROM pg_indexes WHERE tablename = 'clarification_item' AND indexname = 'clarification_item_author_idx'`).Scan(&def))

	assert.Contains(t, def, "(tenant_id, authored_by_subject_id, id)", "the erasure and export pages read the author's items in id order (§19.4 step 3)")
}

// TestOldestPendingErasureAgeCoversAtLeastTheRequestsOfTheTestsOwnTenant reads the age through the purge role. The query scans
// every tenant, so the test asserts a floor from its own request, measured on the database's clock, and not an exact value.
func TestOldestPendingErasureAgeCoversAtLeastTheRequestsOfTheTestsOwnTenant(t *testing.T) {
	ctx := context.Background()
	db := admin(t)
	tenant, subject := uuid.New(), uuid.New()
	insert := func(kind, state, age string) {
		basis := "NULL"
		if kind == "erasure" {
			basis = "'data_subject_request'"
		}
		id := uuid.New()
		_, err := db.Exec(ctx, `INSERT INTO privacy_request (id, tenant_id, kind, subject_kind, subject_user_id, basis, reference, requested_by_subject_id, created_at)
			VALUES ($1, $2, $3::privacy_request_kind, 'user', $4, `+basis+`, 'ref', $5, now() - $6::interval)`,
			id, tenant, kind, subject, uuid.New(), age)
		require.NoError(t, err)
		if state == "completed" {
			_, err = db.Exec(ctx, `UPDATE privacy_request SET state = 'completed', completed_at = now() WHERE id = $1`, id)
			require.NoError(t, err)
		}
	}
	t.Cleanup(func() { _, _ = db.Exec(ctx, `DELETE FROM privacy_request WHERE tenant_id = $1`, tenant) })
	insert("erasure", "pending", "30 hours")
	insert("erasure", "pending", "2 hours")
	insert("erasure", "completed", "90 hours")
	insert("subject_access", "pending", "120 hours")

	var floor float64
	require.NoError(t, db.QueryRow(ctx, `SELECT max(extract(epoch FROM clock_timestamp() - created_at)) FROM privacy_request
		WHERE tenant_id = $1 AND kind = 'erasure' AND state = 'pending'`, tenant).Scan(&floor))
	require.Positive(t, floor)

	age, err := pglc.NewStore(tenantPool(t, postgres.RolePurge)).OldestPendingErasureAge(ctx)

	require.NoError(t, err)
	assert.GreaterOrEqual(t, age.Seconds(), floor, "the oldest pending erasure request of every tenant is at least as old as this tenant's")
}

func TestErasureQueriesTouchOnlyTheRowsOfThePerson(t *testing.T) {
	e := newAuthHTTP(t)
	ctx, db := context.Background(), admin(t)
	tenant, user, other := e.id.TenantID, uuid.New(), uuid.New()
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := db.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	sections := []uuid.UUID{authoringNewSection(t, e, 1), authoringNewSection(t, e, 1), authoringNewSection(t, e, 1)}
	version := authoringVersion(t, e, sections[0], user, nil, "drafting", 1)
	mine := uuid.New()
	comment := `INSERT INTO comment (id, tenant_id, section_id, content_version_id, author_subject_id, protected, system_authored)
		VALUES ($1, $2, $3, $4, $5, 'p', $6)`
	exec(comment, mine, tenant, sections[0], version, user, false)
	exec(comment, uuid.New(), tenant, sections[0], version, user, true)
	exec(comment, uuid.New(), tenant, sections[0], version, other, false)
	response := `INSERT INTO counterparty_response (id, tenant_id, tender_id, kind, received_at, recorded_by_subject_id, requested_valid_until, protected)
		VALUES ($1, $2, $3, 'validity_extension_request', now(), $4, '2027-03-15', $5)`
	answer := uuid.New()
	exec(response, answer, tenant, e.tender, user, "p")
	exec(response, uuid.New(), tenant, e.tender, user, nil)
	exec(response, uuid.New(), tenant, e.tender, other, "p")
	for i, who := range []uuid.UUID{user, user, other} {
		exec(`INSERT INTO section_draft (tenant_id, section_id, saved_by_subject_id, protected) VALUES ($1, $2, $3, 'p')`, tenant, sections[i], who)
	}

	pool := tenantPool(t, postgres.RolePurge)
	store, own := pglc.NewStore(pool), asTenant(tenant)
	ids := func(table string) []uuid.UUID {
		t.Helper()
		rows, err := store.AuthoredPage(own, table, tenant, user, uuid.Nil, 10)
		require.NoError(t, err)
		out := []uuid.UUID{}
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	assert.Equal(t, []uuid.UUID{mine}, ids(lifecycle.TableComment), "a system-written comment has no author to erase")
	assert.Equal(t, []uuid.UUID{answer}, ids(lifecycle.TableResponse), "a response that holds no text is not listed")

	replace := func(old string) int64 {
		t.Helper()
		n, err := store.ReplaceProtected(own, lifecycle.TableComment, tenant, []lifecycle.RowChange{{ID: mine, Old: old, New: "tombstone"}})
		require.NoError(t, err)
		return n
	}
	assert.Zero(t, replace("changed since the read"))
	assert.EqualValues(t, 1, replace("p"))
	assert.Zero(t, replace("p"))

	for _, want := range []int64{1, 1, 0} {
		n, err := store.DeleteDrafts(own, tenant, user, 1)
		require.NoError(t, err)
		assert.Equal(t, want, n)
	}
	var left uuid.UUID
	require.NoError(t, db.QueryRow(ctx, `SELECT saved_by_subject_id FROM section_draft WHERE tenant_id = $1`, tenant).Scan(&left))
	assert.Equal(t, other, left)

	exists, err := store.TenderExists(own, tenant, e.tender)
	require.NoError(t, err)
	assert.True(t, exists)
	stranger := uuid.New()
	exists, err = store.TenderExists(asTenant(stranger), stranger, e.tender)
	require.NoError(t, err)
	assert.False(t, exists, "another tenant's Tender")
	_, found, err := store.VersionCited(own, tenant, e.tender, uuid.New())
	require.NoError(t, err)
	assert.False(t, found)
}

func TestEvidenceOfAPersonIsReadFromTheRangeStartUpToButNotItsEnd(t *testing.T) {
	ctx := context.Background()
	tenant, actor := uuid.New(), uuid.New()
	var start time.Time
	require.NoError(t, admin(t).QueryRow(ctx, `SELECT date_trunc('second', clock_timestamp())`).Scan(&start))
	pool := tenantPool(t, postgres.RolePurge)
	own, tx, log := asTenant(tenant), postgres.NewTransactor(tenantPool(t, postgres.RoleApp)), pgevidence.NewLog()
	chain := uuid.New()
	var appended []uuid.UUID
	require.NoError(t, tx.RunInTenantTx(own, tenant, func(ctx context.Context) error {
		for i := range 3 {
			id := uuid.New()
			appended = append(appended, id)
			if _, err := log.Append(ctx, evidence.Draft{ID: id, TenantID: tenant, ChainKey: chain, OccurredAt: start.Add(time.Duration(i) * time.Second),
				EntryType: commercial.EntryPackagingRulesChanged, Actor: evidence.Actor{Kind: evidence.ActorPerson, SubjectID: actor},
				Payload: commercial.RulesFacts(chain, "ab")}); err != nil {
				return err
			}
		}
		return nil
	}))
	read := func(from, until time.Time) []uuid.UUID {
		t.Helper()
		refs, err := pglc.NewStore(pool).EvidenceByActor(own, tenant, actor, from, until, from.Add(-time.Second), uuid.Nil, 10)
		require.NoError(t, err)
		out := []uuid.UUID{}
		for _, r := range refs {
			out = append(out, r.ID)
		}
		return out
	}

	assert.Equal(t, appended[:2], read(start, start.Add(2*time.Second)), "an entry at the end belongs to the next range")
	assert.Equal(t, appended[1:], read(start.Add(time.Second), start.Add(time.Hour)))
}

func TestPrivacyRequestsCompleteAndExpireOnce(t *testing.T) {
	ctx, db := context.Background(), admin(t)
	tenant := uuid.New()
	t.Cleanup(func() { _, _ = db.Exec(ctx, `DELETE FROM privacy_request WHERE tenant_id = $1`, tenant) })
	insert := func(kind string, basis any) uuid.UUID {
		t.Helper()
		id := uuid.New()
		_, err := db.Exec(ctx, `INSERT INTO privacy_request (id, tenant_id, kind, subject_kind, subject_user_id, basis, reference, requested_by_subject_id)
			VALUES ($1, $2, $3::privacy_request_kind, 'user', $4, $5, 'ref', $6)`, id, tenant, kind, uuid.New(), basis, uuid.New())
		require.NoError(t, err)
		return id
	}
	own := asTenant(tenant)
	loop, purge := pglc.NewStore(tenantPool(t, postgres.RoleLoop)), pglc.NewStore(tenantPool(t, postgres.RolePurge))
	complete := func(id uuid.UUID) bool {
		t.Helper()
		_, ok, err := loop.CompleteExport(own, tenant, id, "exports/"+id.String(), 1, "hash", 30)
		require.NoError(t, err)
		return ok
	}
	expire := func(id uuid.UUID) bool {
		t.Helper()
		ok, err := loop.ExpireExport(own, tenant, id)
		require.NoError(t, err)
		return ok
	}
	erasure := insert("erasure", "data_subject_request")
	_, ok, err := purge.Complete(own, tenant, erasure, map[string]int64{})
	require.NoError(t, err)
	assert.True(t, ok)
	_, ok, err = purge.Complete(own, tenant, erasure, map[string]int64{})
	require.NoError(t, err)
	assert.False(t, ok, "a completed erasure is not completed again")

	later, earlier, open := insert("subject_access", nil), insert("subject_access", nil), insert("subject_access", nil)
	_, ok, err = purge.Complete(own, tenant, later, map[string]int64{})
	require.NoError(t, err)
	assert.False(t, ok, "the erasure completion leaves a subject access request")
	for _, id := range []uuid.UUID{later, earlier, open} {
		assert.True(t, complete(id))
		assert.False(t, complete(id), "a completed export is not completed again")
	}
	assert.False(t, expire(later), "not past its expiry")
	// Long past, so no request of another test is older.
	for id, at := range map[uuid.UUID]string{later: "1971-01-02", earlier: "1971-01-01"} {
		_, err := db.Exec(ctx, `UPDATE privacy_request SET export_expires_at = $2::timestamptz WHERE id = $1`, id, at)
		require.NoError(t, err)
	}
	claimed := func(limit int) []uuid.UUID {
		t.Helper()
		claims, err := loop.ClaimExpiredExports(own, limit)
		require.NoError(t, err)
		out := []uuid.UUID{}
		for _, c := range claims {
			if c.TenantID == tenant {
				out = append(out, c.RequestID)
			}
		}
		return out
	}
	assert.Equal(t, []uuid.UUID{earlier}, claimed(1), "oldest first, up to the limit")
	assert.Equal(t, []uuid.UUID{earlier, later}, claimed(100), "the export still open is not claimed")

	assert.True(t, expire(earlier))
	assert.False(t, expire(earlier))
	assert.True(t, expire(later))
}
