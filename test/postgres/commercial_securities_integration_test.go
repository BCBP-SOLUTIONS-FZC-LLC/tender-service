//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"slices"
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
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	portcomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/commercial"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svccomm "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/commercial"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// secsFar is a validity end no run of this suite reaches, so "later than today" holds whatever day the suite runs.
const (
	secsFar      = "2099-06-30"
	secsFarLater = "2099-12-31"
	secsPast     = "2000-01-01"
)

type secsEnv struct {
	svc            *svccomm.Securities
	tenant, tender uuid.UUID
	ctx            context.Context
	bd             identity.Identity
	dept           uuid.UUID
	keys           int
	deps           svccomm.SecurityDeps
	// grant is what the Tender ACL answers for a restricted Tender.
	grant access.Grant
	// grantErr fails the grant check of a restricted Tender.
	grantErr error
}

// secsBrokenList is a Tender ACL whose grant list cannot be read.
type secsBrokenList struct{}

func (secsBrokenList) SystemGrants(context.Context, uuid.UUID, uuid.UUID, int, int) ([]lifecycle.AccessGrant, bool, error) {
	return nil, false, errInjected
}

func newSecsEnv(t *testing.T) *secsEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	bdDept, workDept := uuid.New(), uuid.New()
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: bdDept}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	log := pgevidence.NewLog()
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, log, postgres.NewOutbox(), writes, openCrypto{}).
		WithGrantList(secsBrokenList{})
	e := &secsEnv{ctx: asTenant(tenant), tenant: tenant, tender: tender, dept: workDept}
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
			return e.grant, e.grantErr
		}).AnyTimes()
	e.deps = svccomm.SecurityDeps{
		Tx: tx, Store: pgcomm.NewStore(pool), Documents: pgdoc.NewStore(pool), Tenders: svclc.NewGate(tenders), Evidence: log,
		Outbox: postgres.NewOutbox(), Writes: writes,
	}
	e.svc = svccomm.NewSecurities(e.deps)
	e.bd = identity.Identity{TenantID: tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{bdDept: identity.LevelPreparator}}
	stage := insertStage(t, tenant, tender, "bid_preparation", false)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title,
		profile_version, eligibility, owning_department_id) VALUES ($1, $2, $3, $4, 'bond_pack', 'Bond pack', 'v1', 'not_generatable', $5)`,
		uuid.New(), tenant, tender, stage, workDept)
	require.NoError(t, err)
	return e
}

func (e *secsEnv) key() *write.Key {
	e.keys++
	k := "sec-key-" + strconv.Itoa(e.keys)
	return &write.Key{Value: k, Fingerprint: k}
}

func (e *secsEnv) create(t *testing.T, kind commercial.SecurityKind, f commercial.SecurityFields) commercial.Security {
	t.Helper()
	s, _, err := e.svc.Create(e.ctx, e.bd, e.key(), e.tender, svccomm.NewSecurity{Kind: kind, Fields: f})
	require.NoError(t, err)
	return s
}

// document files a document version of the Tender.
func (e *secsEnv) document(t *testing.T, tender uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO document_version (id, tenant_id, tender_id, document_id, version_no, object_key,
		content_hash, size_bytes, media_type, received_at, document_role, role_source, role_confidence, scan_state, scan_completed_at)
		VALUES ($1, $2, $3, $4, 1, $5, $6, 4, 'application/pdf', now(), 'other', 'claim', 0, 'clean', now())`,
		id, e.tenant, tender, uuid.New(), "k-"+id.String(), id.String())
	require.NoError(t, err)
	return id
}

// §7.2.22 step 18: a security instrument is a clean document.
func TestSecurityInstrumentIsACleanDocument(t *testing.T) {
	receive := func(t *testing.T, e *secsEnv, doc uuid.UUID) (commercial.Security, error) {
		s := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})
		valid := secsFar
		_, err := e.svc.SetStatus(e.ctx, e.bd, e.tender, s.ID, s.RecordVersion,
			svccomm.SecurityMove{To: commercial.SecurityReceived, DocumentID: &doc, ValidUntil: &valid})
		return s, err
	}
	refused := func(t *testing.T, e *secsEnv, s commercial.Security, err error, code string) {
		assert.Equal(t, code, codeName(t, err))
		got, err := e.svc.Get(e.ctx, e.bd, e.tender, s.ID)
		require.NoError(t, err)
		assert.Equal(t, s.Status, got.Status, "nothing is written")
	}
	for state, code := range uncleanStates {
		t.Run(state, func(t *testing.T) {
			e := newSecsEnv(t)
			doc := e.document(t, e.tender)
			setScan(t, doc, state)

			s, err := receive(t, e, doc)

			refused(t, e, s, err, code)
		})
	}
	t.Run("blocked after the first check", func(t *testing.T) {
		e := newSecsEnv(t)
		doc := e.document(t, e.tender)
		raced := &afterCheck{Store: pgdoc.NewStore(tenantPool(t, postgres.RoleApp)), after: func() { setScan(t, doc, "infected") }}
		e.deps.Documents = raced
		e.svc = svccomm.NewSecurities(e.deps)

		s, err := receive(t, e, doc)

		refused(t, e, s, err, "DOCUMENT_BLOCKED")
		assert.Nil(t, raced.after)
	})
}

// sibling adds a second Tender of the tenant.
func (e *secsEnv) sibling(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Sibling', now())`, id, e.tenant)
	require.NoError(t, err)
	return id
}

func (e *secsEnv) file(t *testing.T, s commercial.Security, to commercial.SecurityStatus, valid string) (commercial.Security, uuid.UUID) {
	t.Helper()
	doc := e.document(t, e.tender)
	got, err := e.svc.SetStatus(e.ctx, e.bd, e.tender, s.ID, s.RecordVersion, svccomm.SecurityMove{To: to, DocumentID: &doc, ValidUntil: &valid})
	require.NoError(t, err)
	return got, doc
}

func (e *secsEnv) move(t *testing.T, s commercial.Security, to commercial.SecurityStatus) commercial.Security {
	t.Helper()
	got, err := e.svc.SetStatus(e.ctx, e.bd, e.tender, s.ID, s.RecordVersion, svccomm.SecurityMove{To: to})
	require.NoError(t, err)
	return got
}

// askExtension makes the deadline job's move to extension_requested, which the status route does not offer.
func (e *secsEnv) askExtension(t *testing.T, id uuid.UUID) commercial.Security {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE security_record SET status = 'extension_requested' WHERE id = $1`, id)
	require.NoError(t, err)
	got, err := e.svc.Get(e.ctx, e.bd, e.tender, id)
	require.NoError(t, err)
	return got
}

func secsCount(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

// entries counts the Tender's chain entries of a type; the chain is the Tender's own, so no other test's rows count.
func (e *secsEnv) entries(t *testing.T, entryType string) int {
	t.Helper()
	return secsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = $2`, e.tender, entryType)
}

func (e *secsEnv) status(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT status::text FROM security_record WHERE id = $1`, id).Scan(&s))
	return s
}

func secsStr(s string) *string { return &s }

func TestSecuritiesCreateStoresARequestAndReplaysItsKey(t *testing.T) {
	e := newSecsEnv(t)
	key := e.key()
	in := svccomm.NewSecurity{Kind: commercial.SecurityPerformanceBond, Fields: commercial.SecurityFields{
		Amount: secsStr("1500.00"), Currency: secsStr("AED"), Beneficiary: secsStr("Client"), Issuer: secsStr("Bank"), RequiredForm: secsStr("on demand"),
		RequiredUntil: secsStr(secsFarLater), DueOn: secsStr(secsFar), ReturnableKey: secsStr("perf_bond"),
	}}

	got, replayed, err := e.svc.Create(e.ctx, e.bd, key, e.tender, in)

	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, commercial.SecurityRequested, got.Status)
	assert.Equal(t, commercial.SecurityPerformanceBond, got.Kind)
	assert.Equal(t, int64(1), got.RecordVersion)
	assert.False(t, got.ReleaseDue)
	assert.Nil(t, got.ValidUntil, "a new record carries no validity end (§7.6.3 rule 2)")
	assert.Nil(t, got.DocumentVersionID)
	assert.Equal(t, in.Fields.Amount, got.Amount)
	assert.Equal(t, in.Fields.Currency, got.Currency)
	assert.Equal(t, in.Fields.Beneficiary, got.Beneficiary)
	assert.Equal(t, in.Fields.Issuer, got.Issuer)
	assert.Equal(t, in.Fields.RequiredForm, got.RequiredForm)
	assert.Equal(t, in.Fields.RequiredUntil, got.RequiredUntil)
	assert.Equal(t, in.Fields.DueOn, got.DueOn)
	assert.Equal(t, in.Fields.ReturnableKey, got.ReturnableKey)
	assert.Equal(t, 1, secsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'SecurityRecordMoved'
		AND payload->>'from_state' IS NULL AND payload->>'to_state' = 'requested' AND payload->>'security_id' = $2`, e.tender, got.ID.String()))

	again, replayed, err := e.svc.Create(e.ctx, e.bd, key, e.tender, in)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, got.ID, again.ID)
	assert.Equal(t, 1, secsCount(t, `SELECT count(*) FROM security_record WHERE tender_id = $1`, e.tender), "the key made one record")
	assert.Equal(t, 1, e.entries(t, "SecurityRecordMoved"))
}

func TestSecuritiesRunFromRequestToRelease(t *testing.T) {
	e := newSecsEnv(t)
	s := e.create(t, commercial.SecurityPerformanceBond, commercial.SecurityFields{Amount: secsStr("10.00"), Currency: secsStr("AED")})

	received, doc := e.file(t, s, commercial.SecurityReceived, secsFar)
	assert.Equal(t, commercial.SecurityReceived, received.Status)
	assert.Equal(t, secsFar, *received.ValidUntil)
	require.NotNil(t, received.DocumentVersionID)
	assert.Equal(t, doc, *received.DocumentVersionID)
	assert.Equal(t, s.RecordVersion+1, received.RecordVersion)
	assert.Equal(t, 1, secsCount(t, `SELECT count(*) FROM document_version WHERE id = $1 AND cited`, doc), "the filed instrument is marked cited (§7.6.3 rule 8)")

	submitted := e.move(t, received, commercial.SecuritySubmitted)
	assert.Equal(t, commercial.SecuritySubmitted, submitted.Status)
	assert.Equal(t, secsFar, *submitted.ValidUntil, "a move that files nothing leaves the validity end")
	assert.Equal(t, doc, *submitted.DocumentVersionID)

	updated, err := e.svc.Update(e.ctx, e.bd, e.tender, s.ID, submitted.RecordVersion, commercial.SecurityFields{Issuer: secsStr("New bank")})
	require.NoError(t, err)
	assert.Equal(t, "New bank", *updated.Issuer)
	assert.Equal(t, "10.00", *updated.Amount, "a field the update leaves out keeps its value")
	assert.Equal(t, commercial.SecuritySubmitted, updated.Status)
	assert.Equal(t, secsFar, *updated.ValidUntil, "an update never moves the validity end (§7.6.3 rule 7)")

	released := e.move(t, updated, commercial.SecurityReleased)
	assert.Equal(t, commercial.SecurityReleased, released.Status)
	assert.Equal(t, 4, e.entries(t, "SecurityRecordMoved"), "the request, then received, submitted and released")
	assert.Zero(t, e.entries(t, "SecurityCancelled"))

	_, err = e.svc.Update(e.ctx, e.bd, e.tender, s.ID, released.RecordVersion, commercial.SecurityFields{Issuer: secsStr("Late")})
	assert.Equal(t, "SECURITY_STATE_INVALID", codeName(t, err), "released is terminal")
	_, err = e.svc.SetStatus(e.ctx, e.bd, e.tender, s.ID, released.RecordVersion, svccomm.SecurityMove{To: commercial.SecurityReleased})
	assert.Equal(t, "SECURITY_STATE_INVALID", codeName(t, err), "a replay of the move after it committed")
}

func TestSecuritiesFilingRefusalsLeaveTheRecordRequested(t *testing.T) {
	e := newSecsEnv(t)
	otherTender := e.sibling(t)
	cases := []struct {
		name  string
		code  string
		move  func(doc uuid.UUID) svccomm.SecurityMove
		other bool
	}{
		{name: "no validity end", code: "SECURITY_VALIDITY_REQUIRED", move: func(d uuid.UUID) svccomm.SecurityMove {
			return svccomm.SecurityMove{To: commercial.SecurityReceived, DocumentID: &d}
		}},
		{name: "a validity end before today", code: "SECURITY_VALIDITY_REQUIRED", move: func(d uuid.UUID) svccomm.SecurityMove {
			return svccomm.SecurityMove{To: commercial.SecurityReceived, DocumentID: &d, ValidUntil: secsStr(secsPast)}
		}},
		{name: "no document", code: "DOCUMENT_REFERENCE_INVALID", move: func(uuid.UUID) svccomm.SecurityMove {
			return svccomm.SecurityMove{To: commercial.SecurityReceived, ValidUntil: secsStr(secsFar)}
		}},
		{name: "a document that does not exist", code: "DOCUMENT_REFERENCE_INVALID", move: func(uuid.UUID) svccomm.SecurityMove {
			missing := uuid.New()
			return svccomm.SecurityMove{To: commercial.SecurityReceived, DocumentID: &missing, ValidUntil: secsStr(secsFar)}
		}},
		{name: "a document of another Tender", code: "DOCUMENT_REFERENCE_INVALID", other: true, move: func(d uuid.UUID) svccomm.SecurityMove {
			return svccomm.SecurityMove{To: commercial.SecurityReceived, DocumentID: &d, ValidUntil: secsStr(secsFar)}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})
			tender := e.tender
			if c.other {
				tender = otherTender
			}
			_, err := e.svc.SetStatus(e.ctx, e.bd, e.tender, s.ID, s.RecordVersion, c.move(e.document(t, tender)))
			assert.Equal(t, c.code, codeName(t, err))
			assert.Equal(t, "requested", e.status(t, s.ID))
			assert.Zero(t, secsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'SecurityRecordMoved'
				AND payload->>'security_id' = $2 AND payload->>'to_state' = 'received'`, e.tender, s.ID.String()))
		})
	}
}

func TestSecuritiesBidBondReleaseWaitsForTheMark(t *testing.T) {
	e := newSecsEnv(t)
	bond := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})
	received, _ := e.file(t, bond, commercial.SecurityReceived, secsFar)

	_, err := e.svc.SetStatus(e.ctx, e.bd, e.tender, bond.ID, received.RecordVersion, svccomm.SecurityMove{To: commercial.SecurityReleased})
	assert.Equal(t, "SECURITY_STATE_INVALID", codeName(t, err), "the release of a bid bond is not due")
	assert.Equal(t, "received", e.status(t, bond.ID))

	_, err = admin(t).Exec(context.Background(), `UPDATE security_record SET release_due = true WHERE id = $1`, bond.ID)
	require.NoError(t, err)
	current, err := e.svc.Get(e.ctx, e.bd, e.tender, bond.ID)
	require.NoError(t, err)
	assert.True(t, current.ReleaseDue)

	released, err := e.svc.SetStatus(e.ctx, e.bd, e.tender, bond.ID, current.RecordVersion, svccomm.SecurityMove{To: commercial.SecurityReleased})
	require.NoError(t, err)
	assert.Equal(t, commercial.SecurityReleased, released.Status)
}

func TestSecuritiesAmendmentMovesTheValidityEndAndTellsTheWorkingDepartments(t *testing.T) {
	e := newSecsEnv(t)
	bond := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})
	received, _ := e.file(t, bond, commercial.SecurityReceived, secsFar)
	// An accepted validity extension sets extension_requested (§2.18.3 rule 14); another group builds that move.
	_, err := admin(t).Exec(context.Background(), `UPDATE security_record SET status = 'extension_requested' WHERE id = $1`, bond.ID)
	require.NoError(t, err)
	waiting, err := e.svc.Get(e.ctx, e.bd, e.tender, bond.ID)
	require.NoError(t, err)
	require.Greater(t, waiting.RecordVersion, received.RecordVersion)
	doc := e.document(t, e.tender)

	for name, move := range map[string]svccomm.SecurityMove{
		"a validity end that is not later": {To: commercial.SecurityExtended, DocumentID: &doc, ValidUntil: secsStr(secsFar)},
		"a validity end before today":      {To: commercial.SecurityExtended, DocumentID: &doc, ValidUntil: secsStr(secsPast)},
	} {
		_, err = e.svc.SetStatus(e.ctx, e.bd, e.tender, bond.ID, waiting.RecordVersion, move)
		assert.Equal(t, "SECURITY_VALIDITY_REQUIRED", codeName(t, err), name)
	}
	assert.Zero(t, secsCount(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDeadlineMoved'`, e.tender.String()),
		"a refused amendment announces nothing")

	extended, err := e.svc.SetStatus(e.ctx, e.bd, e.tender, bond.ID, waiting.RecordVersion,
		svccomm.SecurityMove{To: commercial.SecurityExtended, DocumentID: &doc, ValidUntil: secsStr(secsFarLater)})

	require.NoError(t, err)
	assert.Equal(t, commercial.SecurityExtended, extended.Status)
	assert.Equal(t, secsFarLater, *extended.ValidUntil)
	assert.Equal(t, doc, *extended.DocumentVersionID, "the record names the latest filed version")
	assert.Equal(t, 1, secsCount(t, `SELECT count(*) FROM document_version WHERE id = $1 AND cited`, doc))
	assert.Equal(t, 1, secsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'SecurityRecordMoved'
		AND payload->>'from_state' = 'extension_requested' AND payload->>'to_state' = 'extended'`, e.tender))
	var raw []byte
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (payload::jsonb -> 'data')::text FROM outbox_events
		WHERE ordering_key = $1 AND event_type = 'TenderDeadlineMoved'`, e.tender.String()).Scan(&raw))
	var ev struct {
		DeadlineKind string           `json:"deadline_kind"`
		Source       string           `json:"source"`
		SubjectID    string           `json:"subject_id"`
		CausedByID   string           `json:"caused_by_id"`
		PreviousAt   string           `json:"previous_at"`
		NewAt        string           `json:"new_at"`
		Recipients   []map[string]any `json:"recipients"`
	}
	require.NoError(t, json.Unmarshal(raw, &ev))
	assert.Equal(t, "security_validity", ev.DeadlineKind)
	assert.Equal(t, "security_amendment", ev.Source)
	assert.Equal(t, bond.ID.String(), ev.SubjectID)
	assert.Equal(t, bond.ID.String(), ev.CausedByID)
	assert.Equal(t, secsFar+"T23:59:59Z", ev.PreviousAt)
	assert.Equal(t, secsFarLater+"T23:59:59Z", ev.NewAt)
	assert.Equal(t, []map[string]any{{"kind": "department", "id": e.dept.String()}}, ev.Recipients)
}

func TestSecuritiesCancelOnlyARequest(t *testing.T) {
	e := newSecsEnv(t)
	requested := e.create(t, commercial.SecurityRetentionBond, commercial.SecurityFields{})
	held := e.create(t, commercial.SecurityInsuranceCertificate, commercial.SecurityFields{})
	receivedHeld, _ := e.file(t, held, commercial.SecurityReceived, secsFar)

	cancelled := e.move(t, requested, commercial.SecurityCancelled)

	assert.Equal(t, commercial.SecurityCancelled, cancelled.Status)
	assert.Equal(t, 1, e.entries(t, "SecurityCancelled"))
	assert.Zero(t, secsCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'SecurityRecordMoved'
		AND payload->>'to_state' = 'cancelled'`, e.tender), "a cancellation is recorded once, as SecurityCancelled (§7.6.15 rule 1)")
	_, err := e.svc.SetStatus(e.ctx, e.bd, e.tender, held.ID, receivedHeld.RecordVersion, svccomm.SecurityMove{To: commercial.SecurityCancelled})
	assert.Equal(t, "SECURITY_STATE_INVALID", codeName(t, err), "a record that holds an instrument is not cancelled")
	_, err = e.svc.SetStatus(e.ctx, e.bd, e.tender, requested.ID, cancelled.RecordVersion, svccomm.SecurityMove{To: commercial.SecurityCancelled})
	assert.Equal(t, "SECURITY_STATE_INVALID", codeName(t, err), "a cancelled request is not reopened")
	assert.Equal(t, 1, e.entries(t, "SecurityCancelled"))
}

func TestSecuritiesStaleRecordVersionConflicts(t *testing.T) {
	e := newSecsEnv(t)
	s := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})
	updated, err := e.svc.Update(e.ctx, e.bd, e.tender, s.ID, s.RecordVersion, commercial.SecurityFields{Issuer: secsStr("Bank")})
	require.NoError(t, err)
	require.Greater(t, updated.RecordVersion, s.RecordVersion)

	_, err = e.svc.Update(e.ctx, e.bd, e.tender, s.ID, s.RecordVersion, commercial.SecurityFields{Issuer: secsStr("Other")})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	refusal, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, updated.RecordVersion, refusal.Extensions["current_record_version"])
	_, err = e.svc.SetStatus(e.ctx, e.bd, e.tender, s.ID, s.RecordVersion, svccomm.SecurityMove{To: commercial.SecurityCancelled})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	assert.Equal(t, "requested", e.status(t, s.ID))
	got, err := e.svc.Get(e.ctx, e.bd, e.tender, s.ID)
	require.NoError(t, err)
	assert.Equal(t, "Bank", *got.Issuer)

	cancelled := e.move(t, got, commercial.SecurityCancelled)
	_, err = e.svc.Update(e.ctx, e.bd, e.tender, s.ID, cancelled.RecordVersion, commercial.SecurityFields{Issuer: secsStr("Other")})
	assert.Equal(t, "SECURITY_STATE_INVALID", codeName(t, err))
	refusal, ok = errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, "cancelled", refusal.Extensions["status"])
}

func TestSecuritiesAFailedEntryLeavesTheKeyUncompleted(t *testing.T) {
	e := newSecsEnv(t)
	deps := e.deps
	deps.Evidence = lifecycleFailingEvidence{}

	_, _, err := svccomm.NewSecurities(deps).Create(e.ctx, e.bd, &write.Key{Value: "failed-entry", Fingerprint: "f"}, e.tender,
		svccomm.NewSecurity{Kind: commercial.SecurityBidBond})

	require.ErrorContains(t, err, "evidence log unavailable")
	assert.Zero(t, secsCount(t, `SELECT count(*) FROM security_record WHERE tender_id = $1`, e.tender))
	assert.Zero(t, secsCount(t, `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = 'failed-entry'`, e.tenant))
}

func TestSecuritiesAmendmentOfARestrictedTenderSurvivesAnUnreadableGrantList(t *testing.T) {
	e := newSecsEnv(t)
	s := e.create(t, commercial.SecurityPerformanceBond, commercial.SecurityFields{})
	received, _ := e.file(t, s, commercial.SecurityReceived, "2099-01-31")
	requested := e.askExtension(t, received.ID)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	e.grant = access.Grant{Level: access.LevelEdit}

	amended, _ := e.file(t, requested, commercial.SecurityExtended, secsFar)

	assert.Equal(t, commercial.SecurityExtended, amended.Status)
	assert.Equal(t, 1, secsCount(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderDeadlineMoved'
		AND payload::jsonb -> 'data' -> 'recipients' = '[]'::jsonb`, e.tender.String()))
}

func TestSecuritiesOfATenderWithoutStandingAreNotFound(t *testing.T) {
	e := newSecsEnv(t)
	s := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})
	outsider := identity.Identity{TenantID: e.tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelPreparator}}

	_, err := e.svc.Get(e.ctx, outsider, e.tender, s.ID)
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))
	_, err = e.svc.Update(e.ctx, outsider, e.tender, s.ID, s.RecordVersion, commercial.SecurityFields{Issuer: secsStr("Bank")})
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))
	got, err := e.svc.Get(e.ctx, e.bd, e.tender, s.ID)
	require.NoError(t, err)
	assert.Equal(t, s.RecordVersion, got.RecordVersion)
}

func TestSecuritiesAmountAndCurrencyTravelTogether(t *testing.T) {
	e := newSecsEnv(t)
	_, _, err := e.svc.Create(e.ctx, e.bd, e.key(), e.tender, svccomm.NewSecurity{Kind: commercial.SecurityBidBond,
		Fields: commercial.SecurityFields{Amount: secsStr("5.00")}})
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err))
	s := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})
	_, err = e.svc.Update(e.ctx, e.bd, e.tender, s.ID, s.RecordVersion, commercial.SecurityFields{Currency: secsStr("USD")})
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err))
	got, err := e.svc.Update(e.ctx, e.bd, e.tender, s.ID, s.RecordVersion, commercial.SecurityFields{Amount: secsStr("5.00"), Currency: secsStr("USD")})
	require.NoError(t, err)
	assert.Equal(t, "5.00", *got.Amount)
}

func TestSecuritiesOnAClosedTender(t *testing.T) {
	e := newSecsEnv(t)
	held := e.create(t, commercial.SecurityPerformanceBond, commercial.SecurityFields{})
	received, _ := e.file(t, held, commercial.SecurityReceived, secsFar)
	open := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})
	late := e.create(t, commercial.SecurityRetentionBond, commercial.SecurityFields{})
	asked, _ := e.file(t, e.create(t, commercial.SecurityPerformanceBond, commercial.SecurityFields{}), commercial.SecurityReceived, "2099-01-31")
	asked = e.askExtension(t, asked.ID)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'lost' WHERE id = $1`, e.tender)
	require.NoError(t, err)

	filed, _ := e.file(t, late, commercial.SecurityReceived, secsFar)
	assert.Equal(t, commercial.SecurityReceived, filed.Status, "a filing is recorded on a closed Tender")
	amended, _ := e.file(t, asked, commercial.SecurityExtended, secsFar)
	assert.Equal(t, commercial.SecurityExtended, amended.Status, "so is an amendment")

	_, _, err = e.svc.Create(e.ctx, e.bd, e.key(), e.tender, svccomm.NewSecurity{Kind: commercial.SecurityBidBond})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))
	_, err = e.svc.Update(e.ctx, e.bd, e.tender, open.ID, open.RecordVersion, commercial.SecurityFields{Issuer: secsStr("Bank")})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err))

	released, err := e.svc.SetStatus(e.ctx, e.bd, e.tender, held.ID, received.RecordVersion, svccomm.SecurityMove{To: commercial.SecurityReleased})
	require.NoError(t, err, "a release is recorded after a loss (§7.6.3 rule 10)")
	assert.Equal(t, commercial.SecurityReleased, released.Status)
	cancelled := e.move(t, open, commercial.SecurityCancelled)
	assert.Equal(t, commercial.SecurityCancelled, cancelled.Status)
}

func TestSecuritiesListPagesAndFilters(t *testing.T) {
	e := newSecsEnv(t)
	bid := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})
	perf := e.create(t, commercial.SecurityPerformanceBond, commercial.SecurityFields{})
	e.file(t, perf, commercial.SecurityReceived, secsFar)
	ids := []string{bid.ID.String(), perf.ID.String()}
	slices.Sort(ids)

	first, more, err := e.svc.List(e.ctx, e.bd, e.tender, portcomm.SecurityFilter{Limit: 1})
	require.NoError(t, err)
	assert.True(t, more)
	require.Len(t, first, 1)
	assert.Equal(t, ids[0], first[0].ID.String(), "id order")
	second, more, err := e.svc.List(e.ctx, e.bd, e.tender, portcomm.SecurityFilter{Limit: 1, After: first[0].ID})
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, second, 1)
	assert.Equal(t, ids[1], second[0].ID.String())

	kind, status := commercial.SecurityPerformanceBond, commercial.SecurityReceived
	byKind, _, err := e.svc.List(e.ctx, e.bd, e.tender, portcomm.SecurityFilter{Limit: 10, Kind: &kind})
	require.NoError(t, err)
	require.Len(t, byKind, 1)
	assert.Equal(t, perf.ID, byKind[0].ID)
	byStatus, _, err := e.svc.List(e.ctx, e.bd, e.tender, portcomm.SecurityFilter{Limit: 10, Status: &status})
	require.NoError(t, err)
	require.Len(t, byStatus, 1)
	assert.Equal(t, perf.ID, byStatus[0].ID)
	assert.Equal(t, secsFar, *byStatus[0].ValidUntil)
}

func TestSecuritiesListHoldsOnlyTheRecordsOfThePathTenderAndTenant(t *testing.T) {
	e := newSecsEnv(t)
	other := newSecsEnv(t)
	sibling := e.sibling(t)
	mine := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})
	mineToo := e.create(t, commercial.SecurityPerformanceBond, commercial.SecurityFields{})
	_, _, err := e.svc.Create(e.ctx, e.bd, e.key(), sibling, svccomm.NewSecurity{Kind: commercial.SecurityBidBond})
	require.NoError(t, err, "a record of a second Tender of the same tenant")
	foreign := other.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})

	got, more, err := e.svc.List(e.ctx, e.bd, e.tender, portcomm.SecurityFilter{Limit: 50})

	require.NoError(t, err)
	assert.False(t, more)
	var ids []uuid.UUID
	for _, s := range got {
		ids = append(ids, s.ID)
		assert.Equal(t, e.tender, s.TenderID, "every record belongs to the path Tender")
		assert.Equal(t, e.tenant, s.TenantID)
	}
	assert.ElementsMatch(t, []uuid.UUID{mine.ID, mineToo.ID}, ids)
	assert.NotContains(t, ids, foreign.ID, "another tenant's record never appears")

	store := pgcomm.NewStore(tenantPool(t, postgres.RoleApp))
	siblings, err := store.ListSecurities(e.ctx, e.tenant, sibling, portcomm.SecurityFilter{Limit: 50})
	require.NoError(t, err)
	assert.Len(t, siblings, 1, "the second Tender's list holds its own record only")
	crossed, err := store.ListSecurities(e.ctx, other.tenant, other.tender, portcomm.SecurityFilter{Limit: 50})
	require.NoError(t, err)
	assert.Empty(t, crossed, "another tenant's Tender lists nothing under this tenant's session")
}

func TestSecuritiesOfAnotherTenderOrTenantAreNotFound(t *testing.T) {
	e := newSecsEnv(t)
	other := newSecsEnv(t)
	mine := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})

	_, err := other.svc.Get(other.ctx, other.bd, other.tender, mine.ID)
	assert.Equal(t, "SECURITY_NOT_FOUND", codeName(t, err), "another tenant's record is invisible to row-level security")
	_, err = other.svc.Update(other.ctx, other.bd, other.tender, mine.ID, mine.RecordVersion, commercial.SecurityFields{Issuer: secsStr("Bank")})
	assert.Equal(t, "SECURITY_NOT_FOUND", codeName(t, err))
	_, err = other.svc.SetStatus(other.ctx, other.bd, other.tender, mine.ID, mine.RecordVersion, svccomm.SecurityMove{To: commercial.SecurityCancelled})
	assert.Equal(t, "SECURITY_NOT_FOUND", codeName(t, err))
	assert.Equal(t, "requested", e.status(t, mine.ID))

	_, err = e.svc.Get(e.ctx, e.bd, e.sibling(t), mine.ID)
	assert.Equal(t, "SECURITY_NOT_FOUND", codeName(t, err), "a record is read under its own Tender only")
}

func TestSecuritiesCoverageComparesTheValidityEndWithTheDateToCover(t *testing.T) {
	e := newSecsEnv(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET offer_valid_until = '2099-07-31T23:59:59Z' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	gap := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})
	e.file(t, gap, commercial.SecurityReceived, secsFar)
	covered := e.create(t, commercial.SecurityPerformanceBond, commercial.SecurityFields{RequiredUntil: secsStr("2099-01-31")})
	e.file(t, covered, commercial.SecurityReceived, secsFar)
	e.create(t, commercial.SecurityRetentionBond, commercial.SecurityFields{RequiredUntil: secsStr(secsFarLater)})

	got, err := e.svc.Coverage(e.ctx, e.bd, e.tender)

	require.NoError(t, err)
	assert.False(t, got.AllCovered)
	require.Len(t, got.Items, 2, "a requested record holds no instrument and is left out")
	assert.Equal(t, gap.ID, got.Items[0].SecurityID, "bid_bond sorts before performance_bond")
	assert.False(t, got.Items[0].Covers)
	assert.Equal(t, "2099-07-31", *got.Items[0].MustCoverUntil, "a bid security covers the offer validity end")
	assert.Equal(t, secsFar, *got.Items[0].ValidUntil)
	assert.Positive(t, got.Items[0].DaysRemaining)
	assert.Equal(t, covered.ID, got.Items[1].SecurityID)
	assert.True(t, got.Items[1].Covers)
	assert.Equal(t, "2099-01-31", *got.Items[1].MustCoverUntil, "a post-award security covers its contractual period end")

	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET offer_valid_until = '2099-06-30T00:00:00Z' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	got, err = e.svc.Coverage(e.ctx, e.bd, e.tender)
	require.NoError(t, err)
	assert.True(t, got.AllCovered, "a validity end on the date to cover covers it")

	// A second bid bond, and one released, one expired and one cancelled record.
	second := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})
	e.file(t, second, commercial.SecurityReceived, secsFar)
	released := e.create(t, commercial.SecurityRetentionBond, commercial.SecurityFields{})
	received, _ := e.file(t, released, commercial.SecurityReceived, secsFar)
	e.move(t, received, commercial.SecurityReleased)
	expired := e.create(t, commercial.SecurityRetentionBond, commercial.SecurityFields{})
	e.file(t, expired, commercial.SecurityReceived, secsFar)
	_, err = admin(t).Exec(context.Background(), `UPDATE security_record SET status = 'expired' WHERE id = $1`, expired.ID)
	require.NoError(t, err)
	e.move(t, e.create(t, commercial.SecurityRetentionBond, commercial.SecurityFields{}), commercial.SecurityCancelled)

	end := time.Date(2099, 6, 30, 0, 0, 0, 0, time.UTC)
	days := func(now time.Time) int { return int(end.Sub(now.UTC().Truncate(24*time.Hour)) / (24 * time.Hour)) }
	before := days(time.Now())
	got, err = e.svc.Coverage(e.ctx, e.bd, e.tender)
	require.NoError(t, err)

	bids := []string{gap.ID.String(), second.ID.String()}
	slices.Sort(bids)
	require.Len(t, got.Items, 3)
	assert.Equal(t, []string{bids[0], bids[1], covered.ID.String()},
		[]string{got.Items[0].SecurityID.String(), got.Items[1].SecurityID.String(), got.Items[2].SecurityID.String()}, "by kind, then id")
	assert.Contains(t, []int{before, days(time.Now())}, got.Items[0].DaysRemaining)
}

func TestSecuritiesCoverageTakesTheDateToCoverFromTheKind(t *testing.T) {
	e := newSecsEnv(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET offer_valid_until = '2099-07-31T23:59:59Z' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	bid := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{RequiredUntil: secsStr("2099-01-31")})
	e.file(t, bid, commercial.SecurityReceived, "2099-03-31")
	award := e.create(t, commercial.SecurityPerformanceBond, commercial.SecurityFields{})
	e.file(t, award, commercial.SecurityReceived, "2099-03-31")

	got, err := e.svc.Coverage(e.ctx, e.bd, e.tender)

	require.NoError(t, err)
	require.Len(t, got.Items, 2)
	assert.Equal(t, bid.ID, got.Items[0].SecurityID)
	assert.Equal(t, "2099-07-31", *got.Items[0].MustCoverUntil, "a bid security covers the offer validity end whatever its required_until (§7.6.3 rule 11)")
	assert.False(t, got.Items[0].Covers)
	assert.Equal(t, award.ID, got.Items[1].SecurityID)
	assert.Nil(t, got.Items[1].MustCoverUntil, "a post-award security with no contractual period end has nothing to cover")
	assert.True(t, got.Items[1].Covers)
}

func TestSecurityStoreRefusesAValueThePostgresTypesCannotHold(t *testing.T) {
	store := stxStore(t)
	tenant := uuid.New()
	ctx := asTenant(tenant)
	badNumber, badDate := stxNotANumber, stxNotADate
	record := func(mutate func(*commercial.Security)) commercial.Security {
		s := commercial.Security{ID: uuid.New(), TenantID: tenant, TenderID: uuid.New(), Kind: commercial.SecurityBidBond}
		mutate(&s)
		return s
	}
	amount := record(func(s *commercial.Security) { s.Amount = &badNumber })
	required := record(func(s *commercial.Security) { s.RequiredUntil = &badDate })
	due := record(func(s *commercial.Security) { s.DueOn = &badDate })

	stxAssertNotANumber(t, store.InsertSecurity(ctx, amount))
	stxAssertNotADate(t, store.InsertSecurity(ctx, required))
	stxAssertNotADate(t, store.InsertSecurity(ctx, due))
	stxAssertNotANumber(t, store.UpdateSecurityDetails(ctx, tenant, 1, amount))
	stxAssertNotADate(t, store.SetSecurityStatus(ctx, tenant, uuid.New(), 1, commercial.SecurityReceived, nil, &badDate))
	moves, err := store.RequestBidBondExtensions(ctx, tenant, uuid.New(), badDate)
	stxAssertNotADate(t, err)
	assert.Nil(t, moves)
}

func TestSecuritiesOfARestrictedTenderFailWhileTheGrantCheckDoes(t *testing.T) {
	e := newSecsEnv(t)
	kept := e.create(t, commercial.SecurityBidBond, commercial.SecurityFields{})
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	e.grantErr = errcode.New(errcode.TenderACLUnavailable, "")
	calls := map[string]func() error{
		"list": func() error {
			_, _, err := e.svc.List(e.ctx, e.bd, e.tender, portcomm.SecurityFilter{Limit: 10})
			return err
		},
		"create": func() error {
			_, _, err := e.svc.Create(e.ctx, e.bd, e.key(), e.tender, svccomm.NewSecurity{Kind: commercial.SecurityBidBond})
			return err
		},
		"coverage": func() error { _, err := e.svc.Coverage(e.ctx, e.bd, e.tender); return err },
		"read":     func() error { _, err := e.svc.Get(e.ctx, e.bd, e.tender, kept.ID); return err },
		"update": func() error {
			_, err := e.svc.Update(e.ctx, e.bd, e.tender, kept.ID, kept.RecordVersion, commercial.SecurityFields{})
			return err
		},
	}

	for name, call := range calls {
		assert.Equal(t, "TENDER_ACL_UNAVAILABLE", codeName(t, call()), name)
	}
	var rows int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM security_record WHERE tender_id = $1`, e.tender).Scan(&rows))
	assert.Equal(t, 1, rows)
}
