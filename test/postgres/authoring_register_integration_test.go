//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/documents"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svcdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/documents"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// registerEnv is a review env whose Authoring also records supplied key fields through the documents module.
type registerEnv struct {
	*reviewEnv
	keys     *svcdoc.Keys
	outsider identity.Identity
	terms    *fixedTerms
}

// fixedTerms reports the gaps it holds as having their term present.
type fixedTerms struct{ present []uuid.UUID }

func (f *fixedTerms) Present(context.Context, uuid.UUID, uuid.UUID, []authoring.Gap) ([]uuid.UUID, error) {
	return f.present, nil
}

func newRegisterEnv(t *testing.T) *registerEnv {
	t.Helper()
	e := newReviewEnv(t)
	pool := tenantPool(t, postgres.RoleApp)
	prof, err := profile.Parse([]byte(`{"version":"7"}`))
	require.NoError(t, err)
	keys := svcdoc.NewKeys(postgres.NewTransactor(pool), svclc.NewGate(e.tenders), svclc.NewDates(pglc.NewStore(pool), postgres.NewOutbox()),
		pgdoc.NewStore(pool), fixedProfile{prof}, openCrypto{}, pgevidence.NewLog())
	terms := &fixedTerms{}
	e.svc = svcauth.New(svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: e.store, Reads: e.store, Tenders: svclc.NewGate(e.tenders), Engine: e.engine,
		Steps: e.engine, Failures: svclc.NewRecorder(pglc.NewStore(pool), pgevidence.NewLog(), "authoring"), Grants: e.grants,
		Profiles: e.profiles, Objects: e.objects, Crypto: openCrypto{}, Cache: e.cache, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), Writes: e.writes, Lease: 10 * time.Second, FileMaxBytes: 1 << 30,
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(pool), e.objects, openCrypto{}, pgevidence.NewLog()),
		Keys:      keys, Terms: terms,
	})
	shared := uuid.New()
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = ARRAY[$2::uuid] WHERE id = $1`, e.tender, shared)
	require.NoError(t, err)
	return &registerEnv{
		reviewEnv: e, keys: keys, terms: terms,
		outsider: identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{shared: identity.LevelApprover}},
	}
}

func (e *registerEnv) insertGap(t *testing.T, source authoring.GapSource, subject string) authoring.Gap {
	t.Helper()
	id := uuid.New()
	b, err := json.Marshal(authoring.GapText{Description: "Missing " + subject + "."})
	require.NoError(t, err)
	sealed, _ := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, "gap", id, b)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, protected)
		VALUES ($1, $2, $3, $4, $5, $6)`, id, e.id.TenantID, e.tender, string(source), subject, sealed)
	require.NoError(t, err)
	g, err := e.store.Gap(e.ctx, e.id.TenantID, e.tender, id)
	require.NoError(t, err)
	return g
}

func (e *registerEnv) resolve(id identity.Identity, key string, g authoring.Gap, in svcauth.GapResolution) (svcauth.GapView, error) {
	if in.RecordVersion == 0 {
		in.RecordVersion = g.RecordVersion
	}
	return e.svc.ResolveGap(e.ctx, id, &write.Key{Value: key, Fingerprint: key + in.Action}, e.tender, g.ID, in)
}

func (e *registerEnv) question(t *testing.T, key, text string) svcauth.ClarificationView {
	t.Helper()
	v, err := e.svc.CreateClarification(e.ctx, e.preparator, &write.Key{Value: key, Fingerprint: key}, e.tender,
		svcauth.NewClarification{Question: text, DepartmentID: &engDept})
	require.NoError(t, err)
	return v
}

func TestGapResolutionsFollowTheRolesAndStates(t *testing.T) {
	e := newRegisterEnv(t)
	scope := e.section(t, "scope")
	_, _, err := e.submitDraft(t, scope, "Scope.", "s1")
	require.NoError(t, err)
	page, err := e.svc.Gaps(e.ctx, e.id, e.tender, portauth.GapFilter{Limit: 50, OpenOnly: true})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	fact := page.Items[0]
	assert.Equal(t, "The Section does not state the fact liquidated_damages.", fact.Description,
		"the description is a protected value read back under the gap's own id")

	_, err = e.resolve(e.outsider, "g1", fact.Gap, svcauth.GapResolution{Action: svcauth.ActionNotInScope})
	assert.Error(t, err, "not in scope needs a member of a working department (§7.3.20 step 6)")
	assumption := "The damages clause follows the client's standard form."
	_, err = e.resolve(e.preparator, "g2", fact.Gap, svcauth.GapResolution{Action: svcauth.ActionAccepted, Assumption: &assumption})
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "accepted needs a reviewer or a Tender Admin (§7.3.20 step 7)")
	_, err = e.resolve(e.reviewer, "g3", fact.Gap, svcauth.GapResolution{Action: svcauth.ActionAccepted})
	assert.Equal(t, "GAP_ASSUMPTION_REQUIRED", codeName(t, err))
	_, err = e.resolve(e.preparator, "g4", fact.Gap, svcauth.GapResolution{Action: svcauth.ActionReopen})
	assert.Equal(t, "GAP_STATE_CONFLICT", codeName(t, err), "only a waiting gap reopens (§7.3.20 step 8)")

	item := e.question(t, "q1", "Which damages rate applies?")
	waiting, err := e.resolve(e.preparator, "g5", fact.Gap, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &item.ID})
	require.NoError(t, err)
	assert.Equal(t, authoring.GapAwaiting, waiting.State)
	assert.Equal(t, item.ID, *waiting.ClarificationItemID)
	other := e.insertGap(t, authoring.GapRequiredDocument, "drawings")
	_, err = e.resolve(e.preparator, "g6", other, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &item.ID})
	assert.Equal(t, "GAP_STATE_CONFLICT", codeName(t, err), "a Register item serves at most one gap (§7.3.20 step 8)")

	reopened, err := e.resolve(e.preparator, "g7", waiting.Gap, svcauth.GapResolution{Action: svcauth.ActionReopen})
	require.NoError(t, err)
	assert.Equal(t, authoring.GapOpen, reopened.State)
	assert.Nil(t, reopened.ClarificationItemID, "the reopen clears the item link")

	_, err = e.resolve(e.reviewer, "g8", reopened.Gap, svcauth.GapResolution{Action: svcauth.ActionAccepted, Assumption: &assumption,
		RecordVersion: reopened.RecordVersion - 1})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	accepted, err := e.resolve(e.reviewer, "g9", reopened.Gap, svcauth.GapResolution{Action: svcauth.ActionAccepted, Assumption: &assumption})
	require.NoError(t, err)
	assert.Equal(t, authoring.GapClosed, accepted.State)
	assert.Equal(t, authoring.ResolutionAccepted, *accepted.Resolution)
	assert.Equal(t, e.reviewer.UserID, *accepted.ClosedBy)
	assert.Equal(t, assumption, *accepted.Assumption, "the assumption stays in the gap's protected value (§7.3.20 step 10)")
	again, err := e.resolve(e.reviewer, "g9", reopened.Gap, svcauth.GapResolution{Action: svcauth.ActionAccepted, Assumption: &assumption})
	require.NoError(t, err, "the same key replays the resolution")
	assert.Equal(t, accepted.RecordVersion, again.RecordVersion)
	_, err = e.resolve(e.preparator, "g10", accepted.Gap, svcauth.GapResolution{Action: svcauth.ActionNotInScope})
	assert.Equal(t, "GAP_STATE_CONFLICT", codeName(t, err), "a closed gap refuses every action (§7.3.20 step 9)")

	var hash string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT payload ->> 'assumption_hash' FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'GapClosed'`, e.tender).Scan(&hash))
	assert.Len(t, hash, 64, "GapClosed carries the SHA-256 of the assumption")
	types := entryTypes(t, e.tender)
	assert.Equal(t, 2, count(types, "GapMoved"), "the wait and the reopen each append GapMoved")
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderGapAccepted")

	closed := authoring.GapClosed
	list, err := e.svc.Gaps(e.ctx, e.id, e.tender, portauth.GapFilter{Limit: 1, State: &closed})
	require.NoError(t, err)
	assert.Len(t, list.Items, 1)
	assert.Nil(t, list.Next)
}

func count(items []string, want string) int {
	n := 0
	for _, s := range items {
		if s == want {
			n++
		}
	}
	return n
}

func TestSuppliedKeyFieldIsRecordedWithTheGapClose(t *testing.T) {
	e := newRegisterEnv(t)
	insertKey(t, e.id.TenantID, e.tender, 1, keyInfo("15 January"))
	g := e.insertGap(t, authoring.GapKeyInformationField, "insurance")

	_, err := e.resolve(e.preparator, "k1", g, svcauth.GapResolution{Action: svcauth.ActionSupplied})
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err), "a supplied key field names its value")
	value := "Contractor's all risk, 5 million"
	_, err = e.resolve(e.preparator, "k2", g, svcauth.GapResolution{Action: svcauth.ActionSupplied, Value: &value, RecordVersion: g.RecordVersion + 1})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	view, err := e.keys.Get(e.ctx, e.id, e.tender, svcdoc.KeyQuery{FieldKeys: []string{"insurance"}})
	require.NoError(t, err)
	assert.Equal(t, documents.OutcomeNoSupport, view.Info.Fields[0].Outcome, "a refused gap close leaves the field as it was: one transaction (§7.3.20 step 6)")

	closed, err := e.resolve(e.preparator, "k3", g, svcauth.GapResolution{Action: svcauth.ActionSupplied, Value: &value})
	require.NoError(t, err)
	assert.Equal(t, authoring.ResolutionSupplied, *closed.Resolution)
	view, err = e.keys.Get(e.ctx, e.id, e.tender, svcdoc.KeyQuery{FieldKeys: []string{"insurance"}})
	require.NoError(t, err)
	f := view.Info.Fields[0]
	assert.Equal(t, documents.OutcomeFound, f.Outcome)
	assert.Equal(t, documents.ProvenancePerson, f.Provenance, "provenanced to the caller")
	assert.Equal(t, e.preparator.UserID, *f.SuppliedBy)
	assert.Equal(t, value, f.Interpretation["value"])
	assert.Equal(t, []string{"KeyInformationVerified", "GapClosed"}, entryTypes(t, e.tender)[len(entryTypes(t, e.tender))-2:])
	assert.Contains(t, outboxTypes(t, e.tender.String()), "TenderGapResolved")
}

func TestClarificationQuestionIssueResponseAndFollowUp(t *testing.T) {
	e := newRegisterEnv(t)
	_, err := e.svc.CreateClarification(e.ctx, e.preparator, &write.Key{Value: "x1", Fingerprint: "x1"}, e.tender,
		svcauth.NewClarification{Question: "Q?"})
	assert.Equal(t, "CLARIFICATION_DIRECTION_INVALID", codeName(t, err), "a company question names its department (§7.3.21 step 4)")
	_, err = e.svc.CreateClarification(e.ctx, e.id, &write.Key{Value: "x2", Fingerprint: "x2"}, e.tender,
		svcauth.NewClarification{Counterparty: true, Question: "Bulletin 1", DepartmentID: &engDept})
	assert.Equal(t, "CLARIFICATION_DIRECTION_INVALID", codeName(t, err))
	elsewhere := uuid.New()
	stranger := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{elsewhere: identity.LevelPreparator},
		Roles: []string{identity.RoleTenderAdmin}}
	_, err = e.svc.CreateClarification(e.ctx, stranger, &write.Key{Value: "x3", Fingerprint: "x3"}, e.tender,
		svcauth.NewClarification{Question: "Q?", DepartmentID: &elsewhere})
	assert.Equal(t, "DEPARTMENT_NOT_WORKING", codeName(t, err), "the raising department works on the Tender (§7.3.21 step 1)")
	_, err = e.svc.CreateClarification(e.ctx, e.preparator, &write.Key{Value: "x4", Fingerprint: "x4"}, e.tender,
		svcauth.NewClarification{Question: "Q?", DepartmentID: &engDept, VendorID: &elsewhere})
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err), "a vendor item names its Package (§7.3.21 step 2)")

	q1 := e.question(t, "q1", "Which damages rate applies?")
	assert.Equal(t, authoring.ClarificationDrafted, q1.State)
	assert.Equal(t, 1, q1.Round)
	assert.Equal(t, "Which damages rate applies?", q1.Question)
	q2 := e.question(t, "q2", "Is the site visit mandatory?")
	assert.Equal(t, 2, q2.Round, "one more than the client's highest round")

	edited := "Which liquidated damages rate applies?"
	_, err = e.svc.PatchClarification(e.ctx, e.outsider, e.tender, q1.ID, svcauth.ClarificationPatch{RecordVersion: q1.RecordVersion, Question: &edited})
	assert.Error(t, err, "its raising department or a Tender Admin edits (§7.3.21 step 5)")
	price := "price"
	_, err = e.svc.PatchClarification(e.ctx, e.preparator, e.tender, q1.ID, svcauth.ClarificationPatch{RecordVersion: q1.RecordVersion, Impact: &price})
	assert.Equal(t, "CLARIFICATION_STATE_CONFLICT", codeName(t, err), "a Drafted item is not assessed")
	q1, err = e.svc.PatchClarification(e.ctx, e.preparator, e.tender, q1.ID, svcauth.ClarificationPatch{RecordVersion: q1.RecordVersion, Question: &edited})
	require.NoError(t, err)
	assert.Equal(t, edited, q1.Question)

	issue := func(key string, submission uuid.UUID) (svcauth.ClarificationView, error) {
		return e.svc.IssueClarification(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, q1.ID, submission, q1.RecordVersion)
	}
	_, err = issue("i1", uuid.New())
	assert.Equal(t, "SUBMISSION_NOT_FOUND", codeName(t, err))
	letter := insertSubmission(t, e.id.TenantID, e.tender, "client_letter", time.Now())
	_, err = issue("i2", letter)
	assert.Equal(t, "SUBMISSION_RECORD_MISMATCH", codeName(t, err), "the record is of kind clarification (§7.3.21 step 7)")
	deadline := time.Now().Add(-time.Hour)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET clarification_deadline = $2 WHERE id = $1`, e.tender, deadline)
	require.NoError(t, err)
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", time.Now())
	q1, err = issue("i3", record)
	require.NoError(t, err)
	assert.Equal(t, authoring.ClarificationIssued, q1.State)
	assert.True(t, q1.Late, "sent after the clarification deadline (§7.3.21 step 8)")
	assert.Equal(t, record, *q1.IssuedInSubmissionID)
	assert.Equal(t, "CLARIFICATION_NOT_DISCARDABLE", codeName(t, e.svc.DiscardClarification(e.ctx, e.id, e.tender, q1.ID, q1.RecordVersion)),
		"an issued item is never deleted (§7.3.21 step 14)")

	q1, err = e.svc.RespondClarification(e.ctx, e.id, &write.Key{Value: "r1", Fingerprint: "r1"}, e.tender, q1.ID,
		svcauth.ClarificationResponse{Response: "Clause 8.7 applies.", RecordVersion: q1.RecordVersion})
	require.NoError(t, err)
	assert.Equal(t, authoring.ClarificationResponded, q1.State)
	assert.Equal(t, "Clause 8.7 applies.", *q1.Response)

	prev, next, err := e.svc.FollowUpClarification(e.ctx, e.id, &write.Key{Value: "f1", Fingerprint: "f1"}, e.tender, q1.ID,
		svcauth.FollowUp{Question: "Is the cap 10%?", DepartmentID: engDept, RecordVersion: q1.RecordVersion})
	require.NoError(t, err)
	assert.Equal(t, authoring.ClarificationFollowedUp, prev.State)
	assert.Equal(t, authoring.ClarificationDrafted, next.State)
	assert.Equal(t, q1.ID, *next.ParentItemID)
	assert.Equal(t, 3, next.Round, "the next round")
	require.Len(t, next.Chain, 2, "the chain runs from the first item through the follow-up")
	assert.Equal(t, q1.ID, next.Chain[0].ID)
	assert.Equal(t, "CLARIFICATION_NOT_DISCARDABLE", codeName(t, e.svc.DiscardClarification(e.ctx, e.preparator, e.tender, next.ID, next.RecordVersion)),
		"a follow-up continues an earlier item (§7.3.21 step 6)")

	types := outboxTypes(t, e.tender.String())
	assert.Contains(t, types, "TenderClarificationIssued")
	assert.Contains(t, types, "TenderClarificationAnswered")
	assert.Equal(t, 6, count(entryTypes(t, e.tender), "ClarificationMoved"), "two inserts, issue, response, and two for the follow-up")
}

func TestClarificationStoreFiltersItemsByStateRoundAndDirection(t *testing.T) {
	e := newRegisterEnv(t)
	company := e.question(t, "filter-q", "Which damages rate applies?")
	bulletin, err := e.svc.CreateClarification(e.ctx, e.id, &write.Key{Value: "filter-b", Fingerprint: "filter-b"}, e.tender,
		svcauth.NewClarification{Counterparty: true, Question: "Bulletin 1: the tender period is extended."})
	require.NoError(t, err)
	ids := func(f portauth.ClarificationFilter) []uuid.UUID {
		f.Limit = 10
		items, err := e.store.Clarifications(e.ctx, e.id.TenantID, e.tender, f)
		require.NoError(t, err)
		var out []uuid.UUID
		for _, it := range items {
			out = append(out, it.ID)
		}
		return out
	}
	issued, drafted := authoring.ClarificationIssued, authoring.ClarificationDrafted
	fromClient, fromUs := true, false

	assert.ElementsMatch(t, []uuid.UUID{company.ID, bulletin.ID}, ids(portauth.ClarificationFilter{}))
	assert.Equal(t, []uuid.UUID{bulletin.ID}, ids(portauth.ClarificationFilter{State: &issued}), "a counterparty item is recorded Issued")
	assert.Equal(t, []uuid.UUID{company.ID}, ids(portauth.ClarificationFilter{State: &drafted}))
	assert.Equal(t, []uuid.UUID{bulletin.ID}, ids(portauth.ClarificationFilter{FromCounterparty: &fromClient}))
	assert.Equal(t, []uuid.UUID{company.ID}, ids(portauth.ClarificationFilter{FromCounterparty: &fromUs}))
	round := company.Round
	assert.Equal(t, []uuid.UUID{company.ID}, ids(portauth.ClarificationFilter{Round: &round, FromCounterparty: &fromUs}))
	missing := company.Round + 10
	assert.Empty(t, ids(portauth.ClarificationFilter{Round: &missing}), "no item is in that round")
}

func TestCounterpartyItemsConfidentialityAndDiscard(t *testing.T) {
	e := newRegisterEnv(t)
	bulletin, err := e.svc.CreateClarification(e.ctx, e.id, &write.Key{Value: "b1", Fingerprint: "b1"}, e.tender,
		svcauth.NewClarification{Counterparty: true, Question: "Bulletin 1: the tender period is extended."})
	require.NoError(t, err)
	assert.Equal(t, authoring.ClarificationIssued, bulletin.State, "a counterparty item is recorded Issued (§7.3.21 step 4)")
	assert.True(t, bulletin.FromCounterparty)
	note := "Programme updated."
	accepted, err := e.svc.AcceptClarification(e.ctx, e.id, &write.Key{Value: "a1", Fingerprint: "a1"}, e.tender, bulletin.ID, &note, bulletin.RecordVersion)
	require.NoError(t, err)
	assert.Equal(t, authoring.ClarificationAccepted, accepted.State)
	assert.Equal(t, note, *accepted.AcceptanceNote)

	secret, err := e.svc.CreateClarification(e.ctx, e.preparator, &write.Key{Value: "c1", Fingerprint: "c1"}, e.tender,
		svcauth.NewClarification{Question: "Can we propose an alternative?", DepartmentID: &engDept, Confidential: true})
	require.NoError(t, err)
	_, err = e.svc.Clarification(e.ctx, e.outsider, e.tender, secret.ID)
	assert.Equal(t, "CLARIFICATION_NOT_FOUND", codeName(t, err), "a confidential item is for working departments and Tender Admins (§7.3.21 step 15)")
	page, err := e.svc.Clarifications(e.ctx, e.outsider, e.tender, portauth.ClarificationFilter{Limit: 50})
	require.NoError(t, err)
	assert.Len(t, page.Items, 1)
	page, err = e.svc.Clarifications(e.ctx, e.preparator, e.tender, portauth.ClarificationFilter{Limit: 50})
	require.NoError(t, err)
	assert.Len(t, page.Items, 2)

	g := e.insertGap(t, authoring.GapRequiredDocument, "drawings")
	waiting, err := e.resolve(e.preparator, "w1", g, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &secret.ID})
	require.NoError(t, err)
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, e.svc.DiscardClarification(e.ctx, e.preparator, e.tender, secret.ID, secret.RecordVersion+1)))
	require.NoError(t, e.svc.DiscardClarification(e.ctx, e.preparator, e.tender, secret.ID, secret.RecordVersion))
	after, err := e.store.Gap(e.ctx, e.id.TenantID, e.tender, g.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.GapOpen, after.State, "discarding the item returns its gap to Open (§7.3.20 step 13)")
	assert.Nil(t, after.ClarificationItemID)
	assert.Greater(t, after.RecordVersion, waiting.RecordVersion)
	assert.Equal(t, 2, count(entryTypes(t, e.tender), "GapMoved"), "the wait and the discard's return")
	_, err = e.svc.Clarification(e.ctx, e.id, e.tender, secret.ID)
	assert.Equal(t, "CLARIFICATION_NOT_FOUND", codeName(t, err))
}

func TestResponseReevaluatesTheGapsThatWaitOnIt(t *testing.T) {
	e := newRegisterEnv(t)
	q := e.question(t, "q1", "Please send the drawings.")
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", time.Now())
	q, err := e.svc.IssueClarification(e.ctx, e.id, &write.Key{Value: "i1", Fingerprint: "i1"}, e.tender, q.ID, record, q.RecordVersion)
	require.NoError(t, err)
	g := e.insertGap(t, authoring.GapRequiredDocument, "drawings")
	_, err = e.resolve(e.preparator, "w1", g, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &q.ID})
	require.NoError(t, err)
	e.terms.present = []uuid.UUID{g.ID}

	_, err = e.svc.RespondClarification(e.ctx, e.id, &write.Key{Value: "r1", Fingerprint: "r1"}, e.tender, q.ID,
		svcauth.ClarificationResponse{Response: "Drawings attached.", RecordVersion: q.RecordVersion})
	require.NoError(t, err)
	after, err := e.store.Gap(e.ctx, e.id.TenantID, e.tender, g.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.GapClosed, after.State, "a waiting gap whose term is now present closes (§7.3.21 step 10)")
	assert.Equal(t, authoring.ResolutionReExtracted, *after.Resolution)
	assert.Nil(t, after.ClosedBy)
}

func insertSubmission(t *testing.T, tenant, tender uuid.UUID, kind string, sent time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at,
		issued_by_subject_id, sealed_object_key, sealed_hash, seal_key_version, sealed_at)
		VALUES ($1, $2, $3, $4, 'email', $5, $6, 'k', 'h', 1, now())`, id, tenant, tender, kind, sent, uuid.New())
	require.NoError(t, err)
	return id
}
