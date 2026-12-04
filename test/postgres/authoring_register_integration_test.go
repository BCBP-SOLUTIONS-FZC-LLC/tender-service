//go:build integration

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	e.deps = svcauth.Deps{
		Tx: postgres.NewTransactor(pool), Store: e.store, Reads: e.store, Tenders: svclc.NewGate(e.tenders), Engine: e.engine,
		Steps: e.engine, Failures: svclc.NewRecorder(pglc.NewStore(pool), pgevidence.NewLog(), "authoring"), Grants: e.grants,
		Profiles: e.profiles, Objects: e.objects, Crypto: openCrypto{}, Cache: e.cache, Evidence: pgevidence.NewLog(),
		Outbox: postgres.NewOutbox(), Writes: e.writes, Lease: 10 * time.Second, FileMaxBytes: 1 << 30,
		Artifacts: svcseal.NewArtifacts(pgseal.NewStore(pool), e.objects, openCrypto{}, pgevidence.NewLog()),
		Keys:      keys, Terms: terms,
	}
	e.svc = svcauth.New(e.deps)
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

// sweepInSubtest runs failEveryDependency in a subtest, so that the connections its readings open close with the
// subtest and a long test stays within the database's connection limit.
func sweepInSubtest(t *testing.T, name string, f *armedFaults, tenant uuid.UUID, op func(attempt int) error) (failed []string) {
	t.Helper()
	t.Run(name, func(t *testing.T) { failed = failEveryDependency(t, f, tenant, op) })
	return failed
}

// sweepRefusal fails every dependency call of an operation that ends in a refusal, in a subtest. A failed call ends in
// the injected error with the tenant's rows as they were; the first run that no failure reaches ends in the refusal.
func sweepRefusal(t *testing.T, name string, f *armedFaults, tenant uuid.UUID, code string, op func(attempt int) error) (failed []string) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		before := tenantRows(t, tenant)
		for call := 1; call <= 200; call++ {
			f.arm(call)
			err := op(call)
			failedCall, fired := f.result()
			f.arm(0)
			if !fired {
				assert.Equal(t, code, codeName(t, err))
				return
			}
			failed = append(failed, failedCall)
			assert.ErrorIs(t, err, f.err, "a failed %s is the cause", failedCall)
			after := tenantRows(t, tenant)
			for table, digest := range before {
				assert.Equal(t, digest, after[table], "a failed %s writes nothing to %s", failedCall, table)
			}
		}
		require.Fail(t, "the operation made more than 200 dependency calls")
	})
	return failed
}

func TestClarificationWritesFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newRegisterEnv(t)
	tenant := e.id.TenantID
	// The item is read back after the commit, so a failed read-back is swept on the reads and the replays (fr) and spared
	// on the writes (f).
	f, fr := newArmedFaults(t), newArmedFaults(t)
	f.spare("Crypto.Decrypt", "Store.ClarificationChain", "Store.Clarification")
	svc, svcR := e.failing(f), e.failing(fr)
	pkg, vendor := uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
		VALUES ($1, $2, $3, 1, 'Steelwork', $4)`, pkg, tenant, e.tender, engDept)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO vendor_copy (id, tenant_id, name, source_version, restore_epoch)
		VALUES ($1, $2, 'Acme Steel', 1, 1)`, vendor, tenant)
	require.NoError(t, err)

	var created svcauth.ClarificationView
	var createKey string
	failed := sweepInSubtest(t, "sweep-1", f, tenant, func(attempt int) error {
		createKey = fmt.Sprintf("create-%d", attempt)
		var err error
		created, err = svc.CreateClarification(e.ctx, e.preparator, &write.Key{Value: createKey, Fingerprint: "create"}, e.tender,
			svcauth.NewClarification{Question: "Which grade of steel?", DepartmentID: &engDept, PackageID: &pkg, VendorID: &vendor})
		return err
	})
	assert.Contains(t, failed, "Store.PackageOfTender")
	assert.Contains(t, failed, "Store.VendorExists")
	assert.Contains(t, failed, "Store.InsertClarification")
	assert.Contains(t, failed, "Evidence.Append")
	assert.Equal(t, authoring.ClarificationDrafted, created.State)

	var replayed svcauth.ClarificationView
	failed = sweepInSubtest(t, "sweep-2", fr, tenant, func(int) error {
		var err error
		replayed, err = svcR.CreateClarification(e.ctx, e.preparator, &write.Key{Value: createKey, Fingerprint: "create"}, e.tender,
			svcauth.NewClarification{Question: "Which grade of steel?", DepartmentID: &engDept, PackageID: &pkg, VendorID: &vendor})
		return err
	})
	assert.Contains(t, failed, "Store.Clarification", "the replay reads the item the key names")
	assert.Equal(t, created.ID, replayed.ID, "the same key answers with the same item")

	second := e.question(t, "second", "Is the site visit mandatory?")
	for name, who := range map[string]identity.Identity{"insider": e.preparator, "outsider": e.outsider} {
		var page svcauth.ClarificationPage
		failed = sweepInSubtest(t, "sweep-3", fr, tenant, func(int) error {
			var err error
			page, err = svcR.Clarifications(e.ctx, who, e.tender, portauth.ClarificationFilter{Limit: 1})
			return err
		})
		assert.Contains(t, failed, "Tenders.WorkingDepartments", name)
		assert.Contains(t, failed, "Crypto.Decrypt", name)
		require.Len(t, page.Items, 1, name)
		require.NotNil(t, page.Next, "%s: a second item remains", name)
	}
	failed = sweepInSubtest(t, "sweep-4", fr, tenant, func(int) error {
		_, err := svcR.Clarification(e.ctx, e.preparator, e.tender, second.ID)
		return err
	})
	assert.Contains(t, failed, "Store.ClarificationChain")

	edited := "Which grade of structural steel?"
	failed = sweepRefusal(t, "stale-patch", fr, tenant, "OPTIMISTIC_LOCK_CONFLICT", func(int) error {
		_, err := svcR.PatchClarification(e.ctx, e.preparator, e.tender, created.ID,
			svcauth.ClarificationPatch{RecordVersion: created.RecordVersion + 7, Question: &edited})
		return err
	})
	assert.Contains(t, failed, "Crypto.Decrypt", "the item is read and decrypted before the write")
	assert.Contains(t, failed, "Store.EditClarification")
	var patched svcauth.ClarificationView
	failed = sweepInSubtest(t, "sweep-5", f, tenant, func(int) error {
		var err error
		patched, err = svc.PatchClarification(e.ctx, e.preparator, e.tender, created.ID,
			svcauth.ClarificationPatch{RecordVersion: created.RecordVersion, Question: &edited})
		return err
	})
	assert.Contains(t, failed, "Store.EditClarification")
	assert.Equal(t, edited, patched.Question)

	record := insertSubmission(t, tenant, e.tender, "clarification", dbNow(t))
	failed = sweepRefusal(t, "stale-issue", fr, tenant, "OPTIMISTIC_LOCK_CONFLICT", func(attempt int) error {
		_, err := svcR.IssueClarification(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("stale-issue-%d", attempt), Fingerprint: "issue"},
			e.tender, created.ID, record, patched.RecordVersion+7)
		return err
	})
	assert.Contains(t, failed, "Store.IssueClarification")
	var issued svcauth.ClarificationView
	failed = sweepInSubtest(t, "sweep-6", f, tenant, func(attempt int) error {
		var err error
		issued, err = svc.IssueClarification(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("issue-%d", attempt), Fingerprint: "issue"},
			e.tender, created.ID, record, patched.RecordVersion)
		return err
	})
	assert.Contains(t, failed, "Store.SubmissionRecord")
	assert.Contains(t, failed, "Store.IssueClarification")
	assert.Contains(t, failed, "Outbox.Enqueue")
	assert.Equal(t, authoring.ClarificationIssued, issued.State)
	issueKey := fmt.Sprintf("issue-%d", len(failed)+1)
	var issuedAgain svcauth.ClarificationView
	sweepInSubtest(t, "replay-issue", fr, tenant, func(int) error {
		var err error
		issuedAgain, err = svcR.IssueClarification(e.ctx, e.id, &write.Key{Value: issueKey, Fingerprint: "issue"},
			e.tender, created.ID, record, patched.RecordVersion)
		return err
	})
	assert.Equal(t, issued.RecordVersion, issuedAgain.RecordVersion, "a repeat of the key answers with the item as it is")

	impact := "price"
	var assessed svcauth.ClarificationView
	failed = sweepInSubtest(t, "sweep-7", f, tenant, func(int) error {
		var err error
		assessed, err = svc.PatchClarification(e.ctx, e.id, e.tender, created.ID,
			svcauth.ClarificationPatch{RecordVersion: issued.RecordVersion, Impact: &impact})
		return err
	})
	assert.Contains(t, failed, "Store.AssessClarification")
	assert.Equal(t, impact, *assessed.Impact)

	gap := e.insertGap(t, authoring.GapRequiredDocument, "drawings")
	_, err = e.resolve(e.preparator, "wait", gap, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &created.ID})
	require.NoError(t, err)
	e.terms.present = []uuid.UUID{gap.ID}
	failed = sweepRefusal(t, "stale-respond", fr, tenant, "OPTIMISTIC_LOCK_CONFLICT", func(attempt int) error {
		_, err := svcR.RespondClarification(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("stale-respond-%d", attempt), Fingerprint: "respond"},
			e.tender, created.ID, svcauth.ClarificationResponse{Response: "Grade S355.", RecordVersion: assessed.RecordVersion + 7})
		return err
	})
	assert.Contains(t, failed, "Store.RespondClarification")
	answeredAt := dbNow(t)
	var responded svcauth.ClarificationView
	failed = sweepInSubtest(t, "sweep-8", f, tenant, func(attempt int) error {
		var err error
		responded, err = svc.RespondClarification(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("respond-%d", attempt), Fingerprint: "respond"},
			e.tender, created.ID, svcauth.ClarificationResponse{Response: "Grade S355.", RespondedAt: &answeredAt, RecordVersion: assessed.RecordVersion})
		return err
	})
	respondKey := fmt.Sprintf("respond-%d", len(failed)+1)
	assert.WithinDuration(t, answeredAt, *responded.RespondedAt, time.Second, "the answer carries the time the counterparty gave")
	sweepInSubtest(t, "replay-respond", fr, tenant, func(int) error {
		_, err := svcR.RespondClarification(e.ctx, e.id, &write.Key{Value: respondKey, Fingerprint: "respond"},
			e.tender, created.ID, svcauth.ClarificationResponse{Response: "Grade S355.", RecordVersion: assessed.RecordVersion})
		return err
	})
	assert.Contains(t, failed, "Store.RespondClarification")
	assert.Contains(t, failed, "Store.AwaitingGapsOfItem")
	assert.Contains(t, failed, "Terms.Present")
	assert.Contains(t, failed, "Store.CloseGap", "the gap that waited on the item closes in the same transaction")
	closedGap, err := e.store.Gap(e.ctx, tenant, e.tender, gap.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.GapClosed, closedGap.State)

	note := "Grade confirmed."
	failed = sweepRefusal(t, "stale-accept", fr, tenant, "OPTIMISTIC_LOCK_CONFLICT", func(attempt int) error {
		_, err := svcR.AcceptClarification(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("stale-accept-%d", attempt), Fingerprint: "accept"},
			e.tender, created.ID, &note, responded.RecordVersion+7)
		return err
	})
	assert.Contains(t, failed, "Store.AcceptClarification")
	failed = sweepInSubtest(t, "sweep-9", f, tenant, func(attempt int) error {
		_, err := svc.AcceptClarification(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("accept-%d", attempt), Fingerprint: "accept"},
			e.tender, created.ID, &note, responded.RecordVersion)
		return err
	})
	assert.Contains(t, failed, "Store.AcceptClarification")
	acceptKey := fmt.Sprintf("accept-%d", len(failed)+1)
	sweepInSubtest(t, "replay-accept", fr, tenant, func(int) error {
		_, err := svcR.AcceptClarification(e.ctx, e.id, &write.Key{Value: acceptKey, Fingerprint: "accept"},
			e.tender, created.ID, &note, responded.RecordVersion)
		return err
	})

	// A counterparty bulletin is recorded Issued and accepted.
	round := 4
	var bulletin svcauth.ClarificationView
	failed = sweepInSubtest(t, "sweep-10", f, tenant, func(attempt int) error {
		var err error
		bulletin, err = svc.CreateClarification(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("bulletin-%d", attempt), Fingerprint: "bulletin"},
			e.tender, svcauth.NewClarification{Counterparty: true, Question: "Bulletin 2.", PackageID: &pkg, Round: &round})
		return err
	})
	assert.Contains(t, failed, "Tenders.RequireTenderBDOrAdmin")
	assert.Contains(t, failed, "Outbox.Enqueue")
	assert.Equal(t, round, bulletin.Round)
	sweepInSubtest(t, "sweep-11", f, tenant, func(attempt int) error {
		_, err := svc.AcceptClarification(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("bulletin-accept-%d", attempt), Fingerprint: "ba"},
			e.tender, bulletin.ID, nil, bulletin.RecordVersion)
		return err
	})

	// A Responded item takes a follow-up, and a repeat of the key answers with the pair.
	q := e.question(t, "followed", "Is the cap 10%?")
	q, err = e.svc.IssueClarification(e.ctx, e.id, &write.Key{Value: "followed-issue", Fingerprint: "fi"}, e.tender, q.ID,
		insertSubmission(t, tenant, e.tender, "clarification", dbNow(t)), q.RecordVersion)
	require.NoError(t, err)
	q, err = e.svc.RespondClarification(e.ctx, e.id, &write.Key{Value: "followed-respond", Fingerprint: "fr"}, e.tender, q.ID,
		svcauth.ClarificationResponse{Response: "Yes.", RecordVersion: q.RecordVersion})
	require.NoError(t, err)
	failed = sweepRefusal(t, "stale-follow", fr, tenant, "OPTIMISTIC_LOCK_CONFLICT", func(attempt int) error {
		_, _, err := svcR.FollowUpClarification(e.ctx, e.id, &write.Key{Value: fmt.Sprintf("stale-follow-%d", attempt), Fingerprint: "follow"}, e.tender, q.ID,
			svcauth.FollowUp{Question: "And the retention?", DepartmentID: engDept, RecordVersion: q.RecordVersion + 7})
		return err
	})
	assert.Contains(t, failed, "Store.FollowUpClarification")
	var followKey string
	var next svcauth.ClarificationView
	failed = sweepInSubtest(t, "sweep-12", f, tenant, func(attempt int) error {
		followKey = fmt.Sprintf("follow-%d", attempt)
		var err error
		_, next, err = svc.FollowUpClarification(e.ctx, e.id, &write.Key{Value: followKey, Fingerprint: "follow"}, e.tender, q.ID,
			svcauth.FollowUp{Question: "And the retention?", DepartmentID: engDept, RecordVersion: q.RecordVersion})
		return err
	})
	assert.Contains(t, failed, "Store.FollowUpClarification")
	assert.Contains(t, failed, "Store.InsertClarification")
	var again svcauth.ClarificationView
	failed = sweepInSubtest(t, "sweep-13", fr, tenant, func(int) error {
		var err error
		_, again, err = svcR.FollowUpClarification(e.ctx, e.id, &write.Key{Value: followKey, Fingerprint: "follow"}, e.tender, q.ID,
			svcauth.FollowUp{Question: "And the retention?", DepartmentID: engDept, RecordVersion: q.RecordVersion})
		return err
	})
	assert.Contains(t, failed, "Store.Clarification")
	assert.Equal(t, next.ID, again.ID, "a repeat of the key answers with the same pair")
	_, _, err = svc.FollowUpClarification(e.ctx, e.id, &write.Key{Value: followKey, Fingerprint: "another body"}, e.tender, q.ID,
		svcauth.FollowUp{Question: "A different question?", DepartmentID: engDept, RecordVersion: q.RecordVersion})
	assert.Equal(t, "IDEMPOTENCY_KEY_REUSED", codeName(t, err), "a key used with another body is refused before anything else")

	// Discarding a drafted item returns the gap that waits on it to Open, all or nothing.
	draft := e.question(t, "discard", "Withdrawn question.")
	waiting := e.insertGap(t, authoring.GapRequiredDocument, "specification")
	_, err = e.resolve(e.preparator, "wait-discard", waiting, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &draft.ID})
	require.NoError(t, err)
	failed = sweepRefusal(t, "stale-discard", fr, tenant, "OPTIMISTIC_LOCK_CONFLICT", func(int) error {
		return svcR.DiscardClarification(e.ctx, e.preparator, e.tender, draft.ID, draft.RecordVersion+7)
	})
	assert.Contains(t, failed, "Store.DeleteClarification")
	failed = sweepInSubtest(t, "sweep-14", f, tenant, func(int) error {
		return svc.DiscardClarification(e.ctx, e.preparator, e.tender, draft.ID, draft.RecordVersion)
	})
	assert.Contains(t, failed, "Store.ClearGapLinks")
	assert.Contains(t, failed, "Store.DeleteClarification")
	reopened, err := e.store.Gap(e.ctx, tenant, e.tender, waiting.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.GapOpen, reopened.State)
}

func TestClarificationRefusals(t *testing.T) {
	e := newRegisterEnv(t)
	tenant := e.id.TenantID
	empty, err := e.svc.Clarifications(e.ctx, e.id, e.tender, portauth.ClarificationFilter{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, empty.Items, "a Tender with no Register items lists none")
	assert.Nil(t, empty.Next)
	stranger := uuid.New()
	finMember := identity.Identity{TenantID: tenant, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{finDept: identity.LevelPreparator}}
	_, err = e.svc.CreateClarification(e.ctx, e.preparator, &write.Key{Value: "p1", Fingerprint: "p1"}, e.tender,
		svcauth.NewClarification{Question: "Q?", DepartmentID: &engDept, PackageID: &stranger})
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err), "a Package that is not the Tender's")
	pkg := uuid.New()
	_, err = admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
		VALUES ($1, $2, $3, 1, 'Steelwork', $4)`, pkg, tenant, e.tender, engDept)
	require.NoError(t, err)
	_, err = e.svc.CreateClarification(e.ctx, e.preparator, &write.Key{Value: "p2", Fingerprint: "p2"}, e.tender,
		svcauth.NewClarification{Question: "Q?", DepartmentID: &engDept, PackageID: &pkg, VendorID: &stranger})
	assert.Equal(t, "VENDOR_NOT_FOUND", codeName(t, err))
	_, err = e.svc.CreateClarification(e.ctx, e.id, &write.Key{Value: "p3", Fingerprint: "p3"}, e.tender,
		svcauth.NewClarification{Question: "Q?", DepartmentID: &engDept})
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a question is raised from the caller's own department")

	q := e.question(t, "q1", "Which rate?")
	for name, call := range map[string]func() error{
		"patch": func() error {
			_, err := e.svc.PatchClarification(e.ctx, finMember, e.tender, q.ID, svcauth.ClarificationPatch{RecordVersion: q.RecordVersion})
			return err
		},
		"discard": func() error { return e.svc.DiscardClarification(e.ctx, finMember, e.tender, q.ID, q.RecordVersion) },
	} {
		assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, call()), "%s: only the raising department or a Tender Admin", name)
	}
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, func() error {
		_, err := e.svc.PatchClarification(e.ctx, e.preparator, e.tender, q.ID, svcauth.ClarificationPatch{RecordVersion: q.RecordVersion + 5})
		return err
	}()), "a stale record version matches no row")
	missing := uuid.New()
	_, err = e.svc.PatchClarification(e.ctx, e.preparator, e.tender, missing, svcauth.ClarificationPatch{RecordVersion: 1})
	assert.Equal(t, "CLARIFICATION_NOT_FOUND", codeName(t, err))
	room := true
	_, err = e.svc.PatchClarification(e.ctx, e.preparator, e.tender, q.ID, svcauth.ClarificationPatch{RecordVersion: q.RecordVersion, Confidential: &room, VendorID: &stranger})
	assert.Equal(t, "VALIDATION_FAILED", codeName(t, err), "an edit that names a vendor names its Package")

	// An Issued item is assessed and nothing else; an accepted one takes no edit.
	record := insertSubmission(t, tenant, e.tender, "clarification", dbNow(t))
	issued, err := e.svc.IssueClarification(e.ctx, e.id, &write.Key{Value: "i1", Fingerprint: "i1"}, e.tender, q.ID, record, q.RecordVersion)
	require.NoError(t, err)
	edited := "Reworded."
	_, err = e.svc.PatchClarification(e.ctx, e.id, e.tender, q.ID, svcauth.ClarificationPatch{RecordVersion: issued.RecordVersion, Question: &edited})
	assert.Equal(t, "CLARIFICATION_STATE_CONFLICT", codeName(t, err), "an issued item's question is not edited")
	_, err = e.svc.IssueClarification(e.ctx, e.id, &write.Key{Value: "i2", Fingerprint: "i2"}, e.tender, q.ID, record, issued.RecordVersion)
	assert.Equal(t, "CLARIFICATION_STATE_CONFLICT", codeName(t, err), "only a drafted item is issued")
	_, err = e.svc.IssueClarification(e.ctx, e.preparator, &write.Key{Value: "i3", Fingerprint: "i3"}, e.tender, q.ID, record, issued.RecordVersion)
	assert.Error(t, err, "issuing is for Tender/BD users and Tender Admins")
	_, err = e.svc.RespondClarification(e.ctx, e.id, &write.Key{Value: "r0", Fingerprint: "r0"}, e.tender, q.ID,
		svcauth.ClarificationResponse{Response: "x", RecordVersion: issued.RecordVersion + 7})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "a stale record version matches no row")
	_, err = e.svc.AcceptClarification(e.ctx, e.id, &write.Key{Value: "a0", Fingerprint: "a0"}, e.tender, q.ID, nil, issued.RecordVersion)
	assert.Equal(t, "CLARIFICATION_STATE_CONFLICT", codeName(t, err), "a company question is accepted once Responded")
	_, _, err = e.svc.FollowUpClarification(e.ctx, e.id, &write.Key{Value: "f0", Fingerprint: "f0"}, e.tender, q.ID,
		svcauth.FollowUp{Question: "More?", DepartmentID: engDept, RecordVersion: issued.RecordVersion})
	assert.Equal(t, "CLARIFICATION_STATE_CONFLICT", codeName(t, err), "a follow-up continues a Responded item")
	responded, err := e.svc.RespondClarification(e.ctx, e.id, &write.Key{Value: "r1", Fingerprint: "r1"}, e.tender, q.ID,
		svcauth.ClarificationResponse{Response: "Clause 8.7.", RecordVersion: issued.RecordVersion})
	require.NoError(t, err)
	_, err = e.svc.RespondClarification(e.ctx, e.id, &write.Key{Value: "r2", Fingerprint: "r2"}, e.tender, q.ID,
		svcauth.ClarificationResponse{Response: "Again.", RecordVersion: responded.RecordVersion})
	assert.Equal(t, "CLARIFICATION_STATE_CONFLICT", codeName(t, err), "an answered item takes no second answer")
	_, _, err = e.svc.FollowUpClarification(e.ctx, e.id, &write.Key{Value: "f1", Fingerprint: "f1"}, e.tender, q.ID,
		svcauth.FollowUp{Question: "More?", DepartmentID: uuid.New(), RecordVersion: responded.RecordVersion})
	assert.Equal(t, "DEPARTMENT_NOT_WORKING", codeName(t, err))
	_, _, err = e.svc.FollowUpClarification(e.ctx, e.id, &write.Key{Value: "f2", Fingerprint: "f2"}, e.tender, q.ID,
		svcauth.FollowUp{Question: "More?", DepartmentID: engDept, RecordVersion: responded.RecordVersion + 7})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
	accepted, err := e.svc.AcceptClarification(e.ctx, e.id, &write.Key{Value: "a1", Fingerprint: "a1"}, e.tender, q.ID, nil, responded.RecordVersion)
	require.NoError(t, err)
	_, err = e.svc.AcceptClarification(e.ctx, e.id, &write.Key{Value: "a2", Fingerprint: "a2"}, e.tender, q.ID, nil, accepted.RecordVersion+7)
	assert.Equal(t, "CLARIFICATION_STATE_CONFLICT", codeName(t, err), "an accepted item is not accepted again")
	_, err = e.svc.PatchClarification(e.ctx, e.id, e.tender, q.ID, svcauth.ClarificationPatch{RecordVersion: accepted.RecordVersion})
	assert.Equal(t, "CLARIFICATION_STATE_CONFLICT", codeName(t, err), "an accepted item takes no edit")

	// A store that reports the item as referenced keeps it, at every call the discard makes before the delete.
	referenced := newArmedFaults(t)
	referenced.err = authoring.ErrReferenced
	kept := e.question(t, "kept", "Referenced elsewhere.")
	for call := 1; ; call++ {
		referenced.arm(call)
		err := e.failing(referenced).DiscardClarification(e.ctx, e.preparator, e.tender, kept.ID, kept.RecordVersion)
		name, fired := referenced.result()
		require.True(t, fired, "the discard reaches the delete")
		if name == "Store.DeleteClarification" {
			assert.Equal(t, "CLARIFICATION_NOT_DISCARDABLE", codeName(t, err))
			break
		}
	}
	still, err := e.svc.Clarification(e.ctx, e.id, e.tender, kept.ID)
	require.NoError(t, err)
	assert.Equal(t, kept.RecordVersion, still.RecordVersion, "the item is still there")

	// An item whose sealed text is not a text object cannot be shown.
	garbled := e.question(t, "garbled", "Soon unreadable.")
	sealed, err := openCrypto{}.Encrypt(context.Background(), tenant, "clarification_item", garbled.ID, []byte("not json"))
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE clarification_item SET protected = $2 WHERE id = $1`, garbled.ID, sealed)
	require.NoError(t, err)
	_, err = e.svc.Clarification(e.ctx, e.id, e.tender, garbled.ID)
	var syntax *json.SyntaxError
	assert.ErrorAs(t, err, &syntax, "an unreadable sealed text is an error and not an empty item")

	_, err = e.svc.Clarification(e.ctx, e.id, e.tender, missing)
	assert.Equal(t, "CLARIFICATION_NOT_FOUND", codeName(t, err))
	assert.Equal(t, "TENDER_CLOSED", codeName(t, func() error {
		closeTender(t, e.tender)
		_, err := e.svc.CreateClarification(e.ctx, e.preparator, &write.Key{Value: "closed", Fingerprint: "c"}, e.tender,
			svcauth.NewClarification{Question: "Q?", DepartmentID: &engDept})
		return err
	}()), "a closed Tender takes no Register write")
}

// failingApply is a key supplier whose prepared write fails when it runs inside the gap's transaction.
type failingApply struct {
	portauth.KeySupplier
	err error
}

func (f failingApply) Supply(context.Context, identity.Identity, uuid.UUID, string, string) (func(context.Context) error, error) {
	return func(context.Context) error { return f.err }, nil
}

func TestDiscardOfAClarificationAnotherRowNamesIsRefused(t *testing.T) {
	e := newRegisterEnv(t)
	kept := e.question(t, "kept", "Named by a compliance item.")
	_, err := admin(t).Exec(context.Background(), `INSERT INTO compliance_item (id, tenant_id, tender_id, from_contract_review, field_key, statement,
		handling, clarification_item_id, recorded_by_subject_id, protected) VALUES ($1, $2, $3, true, 'payment_days', 'deviates', 'clarify', $4, $5,
		'vault:v1:x')`, uuid.New(), e.id.TenantID, e.tender, kept.ID, uuid.New())
	require.NoError(t, err)

	err = e.svc.DiscardClarification(e.ctx, e.preparator, e.tender, kept.ID, kept.RecordVersion)
	assert.Equal(t, "CLARIFICATION_NOT_DISCARDABLE", codeName(t, err), "the foreign key restricts the delete (§7.3.21 step 14)")
	still, err := e.svc.Clarification(e.ctx, e.id, e.tender, kept.ID)
	require.NoError(t, err)
	assert.Equal(t, kept.RecordVersion, still.RecordVersion, "the item is still there")
}

func TestGapWritesFailWholeOnAnyDependencyFailure(t *testing.T) {
	e := newRegisterEnv(t)
	tenant := e.id.TenantID
	// The gap is read back after the commit, so a failed read-back is swept on the reads and the replays (fr).
	f, fr := newArmedFaults(t), newArmedFaults(t)
	f.spare("Crypto.Decrypt", "Store.Gap")
	svc, svcR := e.failing(f), e.failing(fr)
	insertKey(t, tenant, e.tender, 1, keyInfo("15 January"))
	item := e.question(t, "gap-question", "Which drawings apply?")

	none := authoring.GapAwaiting
	empty, err := e.svc.Gaps(e.ctx, e.id, e.tender, portauth.GapFilter{Limit: 10, State: &none})
	require.NoError(t, err)
	assert.Empty(t, empty.Items, "no gap waits yet")

	waits := e.insertGap(t, authoring.GapRequiredDocument, "drawings")
	supplies := e.insertGap(t, authoring.GapKeyInformationField, "insurance")
	accepts := e.insertGap(t, authoring.GapRequiredDocument, "bond")
	leaves := e.insertGap(t, authoring.GapRequiredDocument, "programme")
	resolve := func(who identity.Identity, svc *svcauth.Authoring, key string, g authoring.Gap, in svcauth.GapResolution) (svcauth.GapView, error) {
		if in.RecordVersion == 0 {
			in.RecordVersion = g.RecordVersion
		}
		return svc.ResolveGap(e.ctx, who, &write.Key{Value: key, Fingerprint: "fp-" + in.Action}, e.tender, g.ID, in)
	}

	page := sweepInSubtest(t, "list", fr, tenant, func(int) error {
		got, err := svcR.Gaps(e.ctx, e.id, e.tender, portauth.GapFilter{Limit: 1})
		if err == nil {
			require.Len(t, got.Items, 1)
			require.NotNil(t, got.Next, "more gaps follow the first")
		}
		return err
	})
	assert.Contains(t, page, "Store.Gaps")
	assert.Contains(t, page, "Crypto.Decrypt")

	sweepRefusal(t, "unknown-gap", fr, tenant, "GAP_NOT_FOUND", func(attempt int) error {
		_, err := svcR.ResolveGap(e.ctx, e.preparator, &write.Key{Value: fmt.Sprintf("unknown-%d", attempt), Fingerprint: "fp"}, e.tender, uuid.New(),
			svcauth.GapResolution{Action: svcauth.ActionNotInScope, RecordVersion: 1})
		return err
	})
	missing := uuid.New()
	failed := sweepRefusal(t, "unknown-item", fr, tenant, "CLARIFICATION_NOT_FOUND", func(attempt int) error {
		_, err := resolve(e.preparator, svcR, fmt.Sprintf("unknown-item-%d", attempt), waits, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &missing})
		return err
	})
	assert.Contains(t, failed, "Store.Clarification")
	failed = sweepRefusal(t, "stale-await", fr, tenant, "OPTIMISTIC_LOCK_CONFLICT", func(attempt int) error {
		_, err := resolve(e.preparator, svcR, fmt.Sprintf("stale-await-%d", attempt), waits,
			svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &item.ID, RecordVersion: waits.RecordVersion + 7})
		return err
	})
	assert.Contains(t, failed, "Store.AwaitGap")

	note := "Asked of the client."
	var waiting svcauth.GapView
	failed = sweepInSubtest(t, "await", f, tenant, func(attempt int) error {
		var err error
		waiting, err = resolve(e.preparator, svc, fmt.Sprintf("await-%d", attempt), waits,
			svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &item.ID, Note: &note})
		return err
	})
	assert.Contains(t, failed, "Crypto.Encrypt", "a note reseals the gap's text")
	assert.Contains(t, failed, "Store.AwaitGap")
	assert.Contains(t, failed, "Evidence.Append")
	assert.Equal(t, authoring.GapAwaiting, waiting.State)
	awaitKey := fmt.Sprintf("await-%d", len(failed)+1)
	var again svcauth.GapView
	sweepInSubtest(t, "replay-await", fr, tenant, func(int) error {
		var err error
		again, err = resolve(e.preparator, svcR, awaitKey, waits, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &item.ID, Note: &note})
		return err
	})
	assert.Equal(t, waiting.RecordVersion, again.RecordVersion, "a repeat of the key answers with the gap as it is")
	_, err = resolve(e.preparator, svc, "await-twice", waiting.Gap, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &item.ID})
	assert.Equal(t, "GAP_STATE_CONFLICT", codeName(t, err), "only an open gap waits")

	var reopened svcauth.GapView
	failed = sweepInSubtest(t, "reopen", f, tenant, func(attempt int) error {
		var err error
		reopened, err = resolve(e.preparator, svc, fmt.Sprintf("reopen-%d", attempt), waiting.Gap, svcauth.GapResolution{Action: svcauth.ActionReopen})
		return err
	})
	assert.Contains(t, failed, "Store.ReopenGap")
	assert.Equal(t, authoring.GapOpen, reopened.State)

	assumption := "The bond follows the standard form."
	failed = sweepRefusal(t, "stale-accept", fr, tenant, "OPTIMISTIC_LOCK_CONFLICT", func(attempt int) error {
		_, err := resolve(e.reviewer, svcR, fmt.Sprintf("stale-accept-%d", attempt), accepts,
			svcauth.GapResolution{Action: svcauth.ActionAccepted, Assumption: &assumption, RecordVersion: accepts.RecordVersion + 7})
		return err
	})
	assert.Contains(t, failed, "Store.CloseGap")
	var accepted svcauth.GapView
	failed = sweepInSubtest(t, "accept", f, tenant, func(attempt int) error {
		var err error
		accepted, err = resolve(e.reviewer, svc, fmt.Sprintf("accept-%d", attempt), accepts,
			svcauth.GapResolution{Action: svcauth.ActionAccepted, Assumption: &assumption})
		return err
	})
	assert.Contains(t, failed, "Store.CloseGap")
	assert.Contains(t, failed, "Outbox.Enqueue")
	assert.Equal(t, authoring.GapClosed, accepted.State)

	value := "Contractor's all risk, 5 million"
	failed = sweepInSubtest(t, "supply", f, tenant, func(attempt int) error {
		_, err := resolve(e.preparator, svc, fmt.Sprintf("supply-%d", attempt), supplies, svcauth.GapResolution{Action: svcauth.ActionSupplied, Value: &value})
		return err
	})
	assert.Contains(t, failed, "Keys.Supply")
	failed = sweepInSubtest(t, "leave", f, tenant, func(attempt int) error {
		_, err := resolve(e.preparator, svc, fmt.Sprintf("leave-%d", attempt), leaves, svcauth.GapResolution{Action: svcauth.ActionNotInScope, Note: &note})
		return err
	})
	assert.Contains(t, failed, "Tenders.WorkingDepartments")
	assert.Contains(t, failed, "Store.CloseGap")
	_, err = resolve(e.preparator, svc, awaitKey, waiting.Gap, svcauth.GapResolution{Action: svcauth.ActionNotInScope})
	assert.Equal(t, "IDEMPOTENCY_KEY_REUSED", codeName(t, err), "a key used with another body is refused before anything else")

	// A key field whose write fails inside the gap's transaction leaves the gap open.
	broken := e.insertGap(t, authoring.GapKeyInformationField, "retention")
	deps := e.deps
	refused := errors.New("the key write was refused")
	deps.Keys = failingApply{err: refused}
	before := tenantRows(t, tenant)
	_, err = resolve(e.preparator, svcauth.New(deps), "broken-supply", broken, svcauth.GapResolution{Action: svcauth.ActionSupplied, Value: &value})
	assert.ErrorIs(t, err, refused)
	assert.Equal(t, before, tenantRows(t, tenant), "the refused key write rolls the whole resolution back")

	// A gap whose sealed text is not a text object cannot be listed.
	garbled := e.insertGap(t, authoring.GapRequiredDocument, "garbled")
	sealed, err := openCrypto{}.Encrypt(context.Background(), tenant, "gap", garbled.ID, []byte("not json"))
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE gap SET protected = $2 WHERE id = $1`, garbled.ID, sealed)
	require.NoError(t, err)
	_, err = e.svc.Gaps(e.ctx, e.id, e.tender, portauth.GapFilter{Limit: 50})
	var syntax *json.SyntaxError
	assert.ErrorAs(t, err, &syntax)

	closeTender(t, e.tender)
	_, err = resolve(e.preparator, svc, "closed", broken, svcauth.GapResolution{Action: svcauth.ActionNotInScope})
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "a closed Tender takes no gap resolution")

	closedState := authoring.GapClosed
	closed, err := e.store.Gap(e.ctx, tenant, e.tender, leaves.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.ResolutionNotInScope, *closed.Resolution)
	view, err := e.svc.Gaps(e.ctx, e.id, e.tender, portauth.GapFilter{Limit: 50, State: &closedState})
	require.NoError(t, err)
	for _, g := range view.Items {
		if g.ID == leaves.ID {
			assert.Equal(t, note, *g.Note, "a closing note stays in the gap's sealed text")
		}
	}
}
