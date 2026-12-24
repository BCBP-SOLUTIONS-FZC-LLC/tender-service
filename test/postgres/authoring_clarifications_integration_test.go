//go:build integration

package postgres_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	authoringhttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/authoring"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/authoring"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	svcauth "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/authoring"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// §7.2.22 step 18: the source of a counterparty item is a clean document.
func TestCounterpartyItemSourceIsACleanDocument(t *testing.T) {
	create := func(e *registerEnv, svc *svcauth.Authoring, doc uuid.UUID) error {
		_, err := svc.CreateClarification(e.ctx, e.id, &write.Key{Value: "c", Fingerprint: "c"}, e.tender,
			svcauth.NewClarification{Counterparty: true, Question: "Bulletin 1", SourceVersionID: &doc})
		return err
	}
	items := func(t *testing.T, e *registerEnv) int {
		var n int
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM clarification_item WHERE tender_id = $1`, e.tender).Scan(&n))
		return n
	}
	for state, code := range uncleanStates {
		t.Run(state, func(t *testing.T) {
			e := newRegisterEnv(t)
			doc := insertDocumentVersion(t, e.id.TenantID, e.tender)
			setScan(t, doc, state)

			assert.Equal(t, code, codeName(t, create(e, e.svc, doc)))
			assert.Zero(t, items(t, e))
		})
	}
	t.Run("blocked after the first check", func(t *testing.T) {
		e := newRegisterEnv(t)
		doc := insertDocumentVersion(t, e.id.TenantID, e.tender)
		raced := &afterCheck{Store: pgdoc.NewStore(tenantPool(t, postgres.RoleApp)), after: func() { setScan(t, doc, "infected") }}
		e.deps.Citations = raced

		assert.Equal(t, "DOCUMENT_BLOCKED", codeName(t, create(e, svcauth.New(e.deps), doc)))
		assert.Nil(t, raced.after)
		assert.Zero(t, items(t, e))
	})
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
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a caller who holds a level in no working department raises no question (§7.3.21 step 1)")
	member := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{engDept: identity.LevelPreparator, elsewhere: identity.LevelPreparator}}
	_, err = e.svc.CreateClarification(e.ctx, member, &write.Key{Value: "x3b", Fingerprint: "x3b"}, e.tender,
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

func TestClarificationItemKeepsItsCreatorAndAnErasedTextReadsEmpty(t *testing.T) {
	ctx := context.Background()
	e := newRegisterEnv(t)
	mine := e.question(t, "author-q1", "Which damages rate applies?")
	counter, err := e.svc.CreateClarification(e.ctx, e.id, &write.Key{Value: "author-c1", Fingerprint: "author-c1"}, e.tender,
		svcauth.NewClarification{Counterparty: true, Question: "Bulletin 1", DepartmentID: nil})
	require.NoError(t, err)

	author := func(id uuid.UUID) *uuid.UUID {
		var by *uuid.UUID
		require.NoError(t, admin(t).QueryRow(ctx, `SELECT authored_by_subject_id FROM clarification_item WHERE id = $1`, id).Scan(&by))
		return by
	}
	require.NotNil(t, author(mine.ID), "an item a user creates keeps its creator (§19.4 step 3)")
	assert.Equal(t, e.preparator.UserID, *author(mine.ID))
	require.NotNil(t, author(counter.ID))
	assert.Equal(t, e.id.UserID, *author(counter.ID), "a counterparty item is the recording user's")

	// An erasure replaces the text with a tombstone object, which the reader decodes as empty fields.
	sealed, err := openCrypto{}.Encrypt(ctx, e.id.TenantID, "clarification_item", mine.ID, lifecycle.Tombstone(time.Now(), uuid.New()))
	require.NoError(t, err)
	_, err = admin(t).Exec(ctx, `UPDATE clarification_item SET protected = $2 WHERE id = $1`, mine.ID, sealed)
	require.NoError(t, err)

	got, err := e.svc.Clarification(e.ctx, e.id, e.tender, mine.ID)

	require.NoError(t, err)
	assert.Empty(t, got.Question)
	assert.Nil(t, got.Response)
	assert.Equal(t, mine.State, got.State, "the item stays in the Register")
}

func TestClarificationEventsNameTheirRecipients(t *testing.T) {
	sites := []struct {
		name  string
		event string
		// act makes the event; the Tender is restricted just before it when restrict is set.
		act func(t *testing.T, e *authHTTP, restrict func())
	}{
		{"a counterparty item", "TenderClarificationIssued", func(t *testing.T, e *authHTTP, restrict func()) {
			restrict()
			authoringRespondRaise(t, e, true, nil)
		}},
		{"an issued company question", "TenderClarificationIssued", func(t *testing.T, e *authHTTP, restrict func()) {
			item := authoringIssueDraft(t, e, nil)
			record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
			restrict()
			e.api.keyed(e.id, http.MethodPost, e.path("clarifications", item["id"].(string), "issue"),
				map[string]any{"submission_id": record, "record_version": item["record_version"]}).ok(t, http.StatusOK)
		}},
		{"an answered company question", "TenderClarificationAnswered", func(t *testing.T, e *authHTTP, restrict func()) {
			item := authoringRespondIssued(t, e, nil)
			restrict()
			e.api.keyed(e.id, http.MethodPost, e.path("clarifications", item["id"].(string), "response"), authoringRespondBody(item, nil)).ok(t, http.StatusOK)
		}},
	}
	for _, site := range sites {
		run := func(t *testing.T, acl func(actor uuid.UUID) *fakeACL, restricted bool) *authHTTP {
			t.Helper()
			e := newAuthHTTP(t)
			e.tenders.WithGrantList(acl(e.id.UserID))
			site.act(t, e, func() {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = $2 WHERE id = $1`, e.tender, restricted)
				require.NoError(t, err)
			})
			return e
		}
		t.Run(site.name+" on an ordinary Tender names departments only", func(t *testing.T) {
			e := run(t, func(uuid.UUID) *fakeACL { return &fakeACL{} }, false)
			got := recipientsOf(t, e.tender, site.event)
			require.NotEmpty(t, got, "a department works on the Tender")
			for _, r := range got {
				assert.True(t, strings.HasPrefix(r, "department:"), r)
			}
		})
		t.Run(site.name+" on a restricted Tender names the grant holders but not the actor", func(t *testing.T) {
			holder := uuid.New()
			e := run(t, func(actor uuid.UUID) *fakeACL {
				return &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{
					holder: {UserID: holder, Level: access.LevelView},
					actor:  {UserID: actor, Level: access.LevelApprove},
				}}
			}, true)
			assert.Equal(t, []string{"user:" + holder.String()}, recipientsOf(t, e.tender, site.event))
		})
		t.Run(site.name+" on a restricted Tender whose grant list cannot be read names no one", func(t *testing.T) {
			e := run(t, func(uuid.UUID) *fakeACL { return &fakeACL{listErr: errors.New("tender ACL service down")} }, true)
			assert.Equal(t, []string{}, recipientsOf(t, e.tender, site.event))
		})
	}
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

func TestDiscardOfAnItemAClosedGapWaitedOnClearsTheLinkAndKeepsTheGapClosed(t *testing.T) {
	e := newRegisterEnv(t)
	item, err := e.svc.CreateClarification(e.ctx, e.preparator, &write.Key{Value: "c1", Fingerprint: "c1"}, e.tender,
		svcauth.NewClarification{Question: "Are drawings coming?", DepartmentID: &engDept})
	require.NoError(t, err)
	g := e.insertGap(t, authoring.GapRequiredDocument, "drawings")
	_, err = e.resolve(e.preparator, "w1", g, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &item.ID})
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE gap SET state = 'closed', resolution = 're_extracted', closed_at = now() WHERE id = $1`, g.ID)
	require.NoError(t, err)

	require.NoError(t, e.svc.DiscardClarification(e.ctx, e.preparator, e.tender, item.ID, item.RecordVersion),
		"a gap that closed while it waited holds its item no longer (§7.3.20 step 13)")

	after, err := e.store.Gap(e.ctx, e.id.TenantID, e.tender, g.ID)
	require.NoError(t, err)
	assert.Equal(t, authoring.GapClosed, after.State)
	assert.Nil(t, after.ClarificationItemID)
	assert.Equal(t, 1, count(entryTypes(t, e.tender), "GapMoved"), "only the wait; a closed gap does not move")
}

func TestStaleRegisterAndGapWritesNameTheCurrentVersion(t *testing.T) {
	e := newRegisterEnv(t)
	names := func(t *testing.T, err error, current int64) {
		t.Helper()
		got, ok := errcode.As(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, errcode.OptimisticLockConflict, got.Code)
		assert.Equal(t, current, got.Extensions["current_record_version"], "§10.3")
	}
	key := func(k string) *write.Key { return &write.Key{Value: k, Fingerprint: k} }

	q := e.question(t, "q1", "Which rate applies?")
	stale := q.RecordVersion + 7
	text := "Which damages rate applies?"
	_, err := e.svc.PatchClarification(e.ctx, e.preparator, e.tender, q.ID, svcauth.ClarificationPatch{RecordVersion: stale, Question: &text})
	names(t, err, q.RecordVersion)
	names(t, e.svc.DiscardClarification(e.ctx, e.preparator, e.tender, q.ID, stale), q.RecordVersion)
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", time.Now())
	_, err = e.svc.IssueClarification(e.ctx, e.id, key("i-stale"), e.tender, q.ID, record, stale)
	names(t, err, q.RecordVersion)
	q, err = e.svc.IssueClarification(e.ctx, e.id, key("i1"), e.tender, q.ID, record, q.RecordVersion)
	require.NoError(t, err)

	_, err = e.svc.RespondClarification(e.ctx, e.id, key("r-stale"), e.tender, q.ID, svcauth.ClarificationResponse{Response: "8.7", RecordVersion: stale})
	names(t, err, q.RecordVersion)
	q, err = e.svc.RespondClarification(e.ctx, e.id, key("r1"), e.tender, q.ID, svcauth.ClarificationResponse{Response: "8.7", RecordVersion: q.RecordVersion})
	require.NoError(t, err)

	_, err = e.svc.AcceptClarification(e.ctx, e.id, key("a-stale"), e.tender, q.ID, nil, stale)
	names(t, err, q.RecordVersion)
	_, _, err = e.svc.FollowUpClarification(e.ctx, e.id, key("f-stale"), e.tender, q.ID,
		svcauth.FollowUp{Question: "Capped?", DepartmentID: engDept, RecordVersion: stale})
	names(t, err, q.RecordVersion)

	g := e.insertGap(t, authoring.GapRequiredDocument, "drawings")
	missed := g
	missed.RecordVersion += 7
	_, err = e.resolve(e.preparator, "g-stale", missed, svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &q.ID})
	names(t, err, g.RecordVersion)
	_, err = e.resolve(e.preparator, "s-stale", missed, svcauth.GapResolution{Action: svcauth.ActionSupplied})
	names(t, err, g.RecordVersion)
}

func TestClarificationChainLeavesOutAConfidentialItemForAnOutsider(t *testing.T) {
	e := newRegisterEnv(t)
	first := e.question(t, "q1", "Which damages rate applies?")
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", time.Now())
	first, err := e.svc.IssueClarification(e.ctx, e.id, &write.Key{Value: "i1", Fingerprint: "i1"}, e.tender, first.ID, record, first.RecordVersion)
	require.NoError(t, err)
	first, err = e.svc.RespondClarification(e.ctx, e.id, &write.Key{Value: "r1", Fingerprint: "r1"}, e.tender, first.ID,
		svcauth.ClarificationResponse{Response: "8.7", RecordVersion: first.RecordVersion})
	require.NoError(t, err)
	secret := true
	_, next, err := e.svc.FollowUpClarification(e.ctx, e.id, &write.Key{Value: "f1", Fingerprint: "f1"}, e.tender, first.ID,
		svcauth.FollowUp{Question: "Can we cap it?", DepartmentID: engDept, Confidential: &secret, RecordVersion: first.RecordVersion})
	require.NoError(t, err)
	require.Len(t, next.Chain, 2)

	seen, err := e.svc.Clarification(e.ctx, e.outsider, e.tender, first.ID)
	require.NoError(t, err)
	require.Len(t, seen.Chain, 1, "a confidential item is not listed for an outsider, in a chain either (§7.3.21 step 15)")
	assert.Equal(t, first.ID, seen.Chain[0].ID)
	seen, err = e.svc.Clarification(e.ctx, e.preparator, e.tender, first.ID)
	require.NoError(t, err)
	assert.Len(t, seen.Chain, 2)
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

// authoringListFaults makes the dependencies of the Register list fail where a test asks.
type authoringListFaults struct {
	deptsErr, listErr, decryptErr error
}

type authoringListStore struct {
	portauth.Store
	f *authoringListFaults
}

func (s *authoringListStore) Clarifications(ctx context.Context, tenantID, tenderID uuid.UUID, f portauth.ClarificationFilter) ([]authoring.Clarification, error) {
	if s.f.listErr != nil {
		return nil, s.f.listErr
	}
	return s.Store.Clarifications(ctx, tenantID, tenderID, f)
}

type authoringListTenders struct {
	portlc.TenderAccess
	f *authoringListFaults
}

func (s *authoringListTenders) WorkingDepartments(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error) {
	if s.f.deptsErr != nil {
		return nil, s.f.deptsErr
	}
	return s.TenderAccess.WorkingDepartments(ctx, tenantID, tenderID)
}

type authoringListCrypto struct {
	port.Encrypter
	f *authoringListFaults
}

func (c *authoringListCrypto) Decrypt(ctx context.Context, tenantID uuid.UUID, items []port.Protected) ([][]byte, error) {
	if c.f.decryptErr != nil {
		return nil, c.f.decryptErr
	}
	return c.Encrypter.Decrypt(ctx, tenantID, items)
}

// authoringListAPI is the router over the services with the faultable dependencies wrapped; replace swaps the Tender
// access beneath the wrapper.
func authoringListAPI(t *testing.T, e *authHTTP, f *authoringListFaults, replace func(d *svcauth.Deps)) *httpAPI {
	t.Helper()
	d := e.deps
	d.Store = &authoringListStore{Store: d.Store, f: f}
	d.Crypto = &authoringListCrypto{Encrypter: d.Crypto, f: f}
	if replace != nil {
		replace(&d)
	}
	d.Tenders = &authoringListTenders{TenderAccess: d.Tenders, f: f}
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))
}

// authoringListRaise raises a company question by the preparator.
func authoringListRaise(t *testing.T, e *authHTTP, question string, extra map[string]any) map[string]any {
	t.Helper()
	body := map[string]any{"kind": "company_question", "question": question, "raised_by_department_id": engDept}
	for k, v := range extra {
		body[k] = v
	}
	return e.api.keyed(e.preparator, http.MethodPost, e.path("clarifications"), body).ok(t, http.StatusCreated).JSON(t)
}

// authoringListIDs is the id of each item of a list response, in the order answered.
func authoringListIDs(t *testing.T, r *apiResponse) []string {
	t.Helper()
	items := r.Items(t)
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it["id"].(string)
	}
	return ids
}

func TestListClarificationsRoute_CallerStanding_DecidesWhetherConfidentialItemsAreListed(t *testing.T) {
	cases := []struct {
		name         string
		caller       func(e *authHTTP, shared uuid.UUID) identity.Identity
		confidential bool
	}{
		{"a member of a working department", func(e *authHTTP, _ uuid.UUID) identity.Identity { return e.preparator }, true},
		{"a Tender Admin in no working department", func(e *authHTTP, _ uuid.UUID) identity.Identity {
			return identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
		}, true},
		{"a caller who reaches the Tender through another department", func(e *authHTTP, shared uuid.UUID) identity.Identity {
			return identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{shared: identity.LevelApprover}}
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			shared := uuid.New()
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET shared_department_ids = ARRAY[$2::uuid] WHERE id = $1`, e.tender, shared)
			require.NoError(t, err)
			open1 := authoringListRaise(t, e, "Open question one?", nil)["id"].(string)
			open2 := authoringListRaise(t, e, "Open question two?", nil)["id"].(string)
			secret := authoringListRaise(t, e, "Confidential question?", map[string]any{"confidential": true})["id"].(string)
			want := []string{open1, open2}
			if tc.confidential {
				want = append(want, secret)
			}
			slices.Sort(want)

			got := e.api.do(tc.caller(e, shared), http.MethodGet, e.path("clarifications"), nil).ok(t, http.StatusOK)

			assert.Equal(t, want, authoringListIDs(t, got))
			got.lastPage(t)
			for _, it := range got.Items(t) {
				assert.NotContains(t, it, "chain", "a list item carries the item fields; the chain is on the single-item read")
				assert.NotEmpty(t, it["question"])
			}
			assert.Equal(t, tc.confidential, strings.Contains(string(got.Body), "Confidential question?"))
			one := e.api.do(tc.caller(e, shared), http.MethodGet, e.path("clarifications", secret), nil)
			if tc.confidential {
				assert.Equal(t, "Confidential question?", one.ok(t, http.StatusOK).JSON(t)["question"])
			} else {
				one.refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")
			}
		})
	}
}

func TestClarificationRoutes_ItemWithFollowUps_ChainIsOnTheSingleItemReadOnly(t *testing.T) {
	e := newAuthHTTP(t)
	root := authoringFollowUpResponded(t, e, nil)
	followed := e.api.keyed(e.id, http.MethodPost, e.path("clarifications", root["id"].(string), "follow-up"), authoringFollowUpBody(root, nil)).
		ok(t, http.StatusCreated).JSON(t)
	next := followed["follow_up"].(map[string]any)
	created := authoringItemReadRaise(t, e, nil)
	edited := e.api.do(e.preparator, http.MethodPatch, e.path("clarifications", created["id"].(string)),
		map[string]any{"record_version": created["record_version"], "question": "Edited?"}).ok(t, http.StatusOK).JSON(t)

	listed := e.api.do(e.id, http.MethodGet, e.path("clarifications"), nil).ok(t, http.StatusOK).Items(t)
	detail := e.api.do(e.id, http.MethodGet, e.path("clarifications", next["id"].(string)), nil).ok(t, http.StatusOK).JSON(t)

	require.Len(t, listed, 3)
	for _, it := range listed {
		assert.NotContains(t, it, "chain")
	}
	for name, body := range map[string]map[string]any{"created": created, "edited": edited, "previous": followed["previous"].(map[string]any), "follow_up": next} {
		assert.NotContains(t, body, "chain", name)
	}
	assert.Len(t, detail["chain"], 2, "the detail lists the parent and the item")
}

func TestListClarificationsRoute_Paging_CursorIsTheIDOfTheLastItemReturned(t *testing.T) {
	e := newAuthHTTP(t)
	want := make([]string, 5)
	for i := range want {
		want[i] = authoringListRaise(t, e, fmt.Sprintf("Question %d?", i), nil)["id"].(string)
	}
	slices.Sort(want)
	list := e.path("clarifications")

	first := e.api.do(e.id, http.MethodGet, list+"?limit=2", nil).ok(t, http.StatusOK)
	second := e.api.do(e.id, http.MethodGet, list+"?limit=2&cursor="+first.Next(t), nil).ok(t, http.StatusOK)
	third := e.api.do(e.id, http.MethodGet, list+"?limit=2&cursor="+second.Next(t), nil).ok(t, http.StatusOK)

	assert.Equal(t, want[:2], authoringListIDs(t, first))
	last := uuid.MustParse(want[1])
	assert.Equal(t, base64.RawURLEncoding.EncodeToString(last[:]), first.Next(t))
	assert.Equal(t, want[2:4], authoringListIDs(t, second))
	assert.Equal(t, want[4:], authoringListIDs(t, third))
	third.lastPage(t)
}

func TestListClarificationsRoute_TenderWithNoItems_AnswersAnEmptyLastPage(t *testing.T) {
	e := newAuthHTTP(t)

	got := e.api.do(e.id, http.MethodGet, e.path("clarifications"), nil).ok(t, http.StatusOK)

	assert.Contains(t, string(got.Body), `"items":[]`)
	got.lastPage(t)
}

func TestListClarificationsRoute_SeveralBadQueryValues_ListsEveryFailingField(t *testing.T) {
	e := newAuthHTTP(t)
	authoringListRaise(t, e, "Which damages rate applies?", nil)

	got := e.api.do(e.id, http.MethodGet, e.path("clarifications")+"?limit=0&state=lost&round=0", nil)

	got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	var problem struct {
		ValidationErrors []struct{ Field string } `json:"validationErrors"`
	}
	require.NoError(t, json.Unmarshal(got.Body, &problem))
	var fields []string
	for _, f := range problem.ValidationErrors {
		fields = append(fields, f.Field)
	}
	assert.ElementsMatch(t, []string{"limit", "state", "round"}, fields, "body: %s", got.Body)
}

func TestListClarificationsRoute_TenderNotReadable_Returns404AndNoItems(t *testing.T) {
	cases := []struct {
		name string
		api  func(t *testing.T, e *authHTTP) (*httpAPI, string)
	}{
		{"a Tender that does not exist", func(_ *testing.T, e *authHTTP) (*httpAPI, string) {
			return e.api, "/api/v1/tenders/" + uuid.NewString() + "/clarifications"
		}},
		{"a Tender of another tenant", func(t *testing.T, e *authHTTP) (*httpAPI, string) {
			_, tender := acceptedTender(t)
			return e.api, "/api/v1/tenders/" + tender.String() + "/clarifications"
		}},
		{"a restricted Tender with no grant", func(t *testing.T, e *authHTTP) (*httpAPI, string) {
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			ctrl := gomock.NewController(t)
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, gomock.Any()).Return(access.Grant{}, nil)
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			return authoringListAPI(t, e, &authoringListFaults{}, func(d *svcauth.Deps) {
				d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store), store,
					pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
			}), e.path("clarifications")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			authoringListRaise(t, e, "Which damages rate applies?", nil)
			api, path := tc.api(t, e)

			got := api.do(e.id, http.MethodGet, path, nil)

			got.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			assert.NotContains(t, got.JSON(t), "items")
			assert.NotContains(t, got.JSON(t), "next_cursor")
		})
	}
}

func TestExportClarificationsRoute_TenderOfAnotherTenant_Returns404(t *testing.T) {
	e := newAuthHTTP(t)
	_, tender := acceptedTender(t)

	e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+tender.String()+"/clarifications/export", nil).
		refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
}

func TestListClarificationsRoute_ReadFails_AnswersItsCodeAndNoItems(t *testing.T) {
	down := errors.New("dependency down")
	cases := []struct {
		name    string
		notJSON bool
		fail    func(f *authoringListFaults)
		status  int
		code    string
	}{
		{name: "the working-department lookup fails", fail: func(f *authoringListFaults) { f.deptsErr = down },
			status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
		{name: "the Register query fails", fail: func(f *authoringListFaults) { f.listErr = down },
			status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
		{name: "the transit engine cannot decrypt the page", fail: func(f *authoringListFaults) {
			f.decryptErr = errcode.Wrap(errcode.EncryptionUnavailable, "", down)
		}, status: http.StatusServiceUnavailable, code: "ENCRYPTION_UNAVAILABLE"},
		{name: "a stored payload is not JSON", notJSON: true, fail: func(*authoringListFaults) {},
			status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			authoringListRaise(t, e, "Which damages rate applies?", nil)
			broken := authoringListRaise(t, e, "Is the site visit mandatory?", nil)["id"].(string)
			if tc.notJSON {
				sealed, err := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, "clarification_item", uuid.MustParse(broken), []byte("not json"))
				require.NoError(t, err)
				_, err = admin(t).Exec(context.Background(), `UPDATE clarification_item SET protected = $2 WHERE id = $1`, uuid.MustParse(broken), sealed)
				require.NoError(t, err)
			}
			f := &authoringListFaults{}
			tc.fail(f)
			api := authoringListAPI(t, e, f, nil)

			got := api.do(e.id, http.MethodGet, e.path("clarifications"), nil)

			got.refused(t, tc.status, tc.code)
			assert.NotContains(t, got.JSON(t), "items")
			assert.NotContains(t, string(got.Body), "Which damages rate applies?")
		})
	}
}

func TestListClarificationsRoute_ItemsOnAPage_EachCarriesItsOwnDecryptedText(t *testing.T) {
	e := newAuthHTTP(t)
	issued := func() map[string]any {
		item := authoringListRaise(t, e, "Question A?", nil)
		record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
		return e.api.keyed(e.id, http.MethodPost, e.path("clarifications", item["id"].(string), "issue"),
			map[string]any{"submission_id": record, "record_version": item["record_version"]}).ok(t, http.StatusOK).JSON(t)
	}()
	a := issued["id"].(string)
	e.api.keyed(e.id, http.MethodPost, e.path("clarifications", a, "response"),
		map[string]any{"response": "Response A.", "impact": "none", "record_version": issued["record_version"]}).ok(t, http.StatusOK)
	bulletin := e.api.keyed(e.id, http.MethodPost, e.path("clarifications"), map[string]any{"kind": "counterparty_item", "question": "Question B?"}).
		ok(t, http.StatusCreated).JSON(t)
	b := bulletin["id"].(string)
	e.api.do(e.id, http.MethodPost, e.path("clarifications", b, "acceptance"),
		map[string]any{"note": "Note B.", "record_version": bulletin["record_version"]}).ok(t, http.StatusOK)
	c := authoringListRaise(t, e, "Question C?", nil)["id"].(string)
	type text struct{ question, response, note any }
	want := map[string]text{a: {"Question A?", "Response A.", nil}, b: {"Question B?", nil, "Note B."}, c: {"Question C?", nil, nil}}

	got := e.api.do(e.id, http.MethodGet, e.path("clarifications"), nil).ok(t, http.StatusOK)

	ids := authoringListIDs(t, got)
	assert.True(t, slices.IsSorted(ids), "the items are in list order")
	require.Len(t, ids, 3)
	for _, it := range got.Items(t) {
		w := want[it["id"].(string)]
		assert.Equal(t, w, text{it["question"], it["response"], it["acceptance_note"]}, "item %v", it["id"])
	}
}

func TestListClarificationsRoute_RoundAboveInt32_Returns400NamingRound(t *testing.T) {
	e := newAuthHTTP(t)
	authoringListRaise(t, e, "Round one?", nil)

	resp := e.api.do(e.id, http.MethodGet, e.path("clarifications")+"?round=4294967297", nil)

	resp.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Contains(t, string(resp.Body), `"field":"round"`)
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

// authoringDiscardDraft raises a company question through the route as the preparator.
func authoringDiscardDraft(t *testing.T, e *authHTTP, extra map[string]any) (id string, version int64) {
	t.Helper()
	body := map[string]any{"kind": "company_question", "question": "Which damages rate applies?", "raised_by_department_id": engDept}
	for k, v := range extra {
		body[k] = v
	}
	item := e.api.keyed(e.preparator, http.MethodPost, e.path("clarifications"), body).ok(t, http.StatusCreated).JSON(t)
	return item["id"].(string), int64(item["record_version"].(float64))
}

func authoringDiscardPath(tender, id string, version int64) string {
	return fmt.Sprintf("/api/v1/tenders/%s/clarifications/%s?record_version=%d", tender, id, version)
}

// authoringDiscardRow is how many rows the table holds for the item and the highest record version among them.
func authoringDiscardRow(t *testing.T, id string) (rows int, version int64) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*), coalesce(max(record_version), 0) FROM clarification_item WHERE id = $1`,
		uuid.MustParse(id)).Scan(&rows, &version))
	return rows, version
}

// authoringDiscardGap inserts an Open gap on the Tender and returns it.
func authoringDiscardGap(t *testing.T, e *authHTTP, subject string) authoring.Gap {
	t.Helper()
	id := uuid.New()
	b, err := json.Marshal(authoring.GapText{Description: "Missing " + subject + "."})
	require.NoError(t, err)
	sealed, err := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, "gap", id, b)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO gap (id, tenant_id, tender_id, source, subject_key, protected)
		VALUES ($1, $2, $3, $4, $5, $6)`, id, e.id.TenantID, e.tender, string(authoring.GapRequiredDocument), subject, sealed)
	require.NoError(t, err)
	g, err := e.store.Gap(e.ctx, e.id.TenantID, e.tender, id)
	require.NoError(t, err)
	return g
}

// authoringDiscardAwait moves the gap to Awaiting on the item.
func authoringDiscardAwait(t *testing.T, e *authHTTP, g authoring.Gap, item string) {
	t.Helper()
	itemID := uuid.MustParse(item)
	key := uuid.NewString()
	_, err := e.svc.ResolveGap(e.ctx, e.preparator, &write.Key{Value: key, Fingerprint: key}, e.tender, g.ID,
		svcauth.GapResolution{Action: svcauth.ActionAwaiting, ItemID: &itemID, RecordVersion: g.RecordVersion})
	require.NoError(t, err)
}

// authoringDiscardGaps is the id, state, record version and linked item of every gap of the Tender, in id order.
func authoringDiscardGaps(t *testing.T, tender uuid.UUID) []string {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT id::text || ':' || state::text || ':' || record_version::text || ':' || coalesce(clarification_item_id::text, '')
		FROM gap WHERE tender_id = $1 ORDER BY id`, tender)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	require.NoError(t, rows.Err())
	return out
}

// authoringDiscardAPI is the Authoring routes over the real services of the env, with the dependencies replace swaps.
func authoringDiscardAPI(t *testing.T, e *authHTTP, replace func(d *svcauth.Deps)) *httpAPI {
	t.Helper()
	d := e.deps
	replace(&d)
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))
}

// authoringDiscardOutsider is a caller who holds a level in no working department of the env's Tender and is no Tender
// Admin, over routes whose department catalogue answers for it.
func authoringDiscardOutsider(t *testing.T, e *authHTTP) (identity.Identity, *httpAPI) {
	t.Helper()
	bd := uuid.New()
	caller := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{bd: identity.LevelPreparator}}
	ctrl := gomock.NewController(t)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{TenderBD: bd}, nil).AnyTimes()
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	return caller, authoringDiscardAPI(t, e, func(d *svcauth.Deps) {
		d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, mocks.NewMockGrants(ctrl), store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
	})
}

// authoringDiscardTenders fails the working-departments read and forwards every other call.
type authoringDiscardTenders struct {
	portlc.TenderAccess
	err error
}

func (s authoringDiscardTenders) WorkingDepartments(context.Context, uuid.UUID, uuid.UUID) ([]uuid.UUID, error) {
	return nil, s.err
}

// authoringDiscardRaceStore runs after once the discard has read the item and before it opens its transaction.
type authoringDiscardRaceStore struct {
	portauth.Store
	once  sync.Once
	after func()
}

func (s *authoringDiscardRaceStore) Clarification(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (authoring.Clarification, error) {
	c, err := s.Store.Clarification(ctx, tenantID, tenderID, itemID)
	s.once.Do(s.after)
	return c, err
}

func TestDiscardClarificationRoute_DraftedItemWithNoAwaitingGap_Returns204AndMovesNoGap(t *testing.T) {
	e := newAuthHTTP(t)
	id, version := authoringDiscardDraft(t, e, nil)
	other, _ := authoringDiscardDraft(t, e, nil)
	authoringDiscardGap(t, e, "drawings")
	authoringDiscardAwait(t, e, authoringDiscardGap(t, e, "programme"), other)
	gaps := authoringDiscardGaps(t, e.tender)
	require.Len(t, gaps, 2)
	moved := count(entryTypes(t, e.tender), "GapMoved")
	require.Equal(t, 1, moved, "the wait on the other item is the one move so far")
	writes := tenderWrites(t, e.tender)
	before := writes()

	got := e.api.do(e.preparator, http.MethodDelete, authoringDiscardPath(e.tender.String(), id, version), nil)

	got.ok(t, http.StatusNoContent)
	rows, _ := authoringDiscardRow(t, id)
	assert.Zero(t, rows, "the item is deleted")
	assert.Equal(t, gaps, authoringDiscardGaps(t, e.tender), "no gap row changed")
	assert.Equal(t, moved, count(entryTypes(t, e.tender), "GapMoved"), "no gap-moved entry was written")
	assert.Equal(t, before, writes(), "the discard writes no entry and no event")
	rows, _ = authoringDiscardRow(t, other)
	assert.Equal(t, 1, rows, "another item of the Tender is untouched")
}

func TestDiscardClarificationRoute_UnknownTender_Returns404(t *testing.T) {
	cases := []struct {
		name    string
		foreign bool
	}{
		{"a Tender that does not exist", false},
		{"a Tender of another tenant", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id, version := authoringDiscardDraft(t, e, nil)
			tender := uuid.New()
			if tc.foreign {
				_, tender = acceptedTender(t)
			}
			writes, foreignWrites := tenderWrites(t, e.tender), tenderWrites(t, tender)
			before, foreignBefore := writes(), foreignWrites()

			e.api.do(e.id, http.MethodDelete, authoringDiscardPath(tender.String(), id, version), nil).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

			rows, got := authoringDiscardRow(t, id)
			assert.Equal(t, 1, rows, "the item is still there")
			assert.Equal(t, version, got)
			assert.Equal(t, before, writes())
			assert.Equal(t, foreignBefore, foreignWrites())
		})
	}
}

func TestDiscardClarificationRoute_RestrictedTender_RefusesAndKeepsTheItem(t *testing.T) {
	cases := []struct {
		name     string
		grant    access.Grant
		grantErr error
		status   int
		code     string
	}{
		{name: "a grant below edit", grant: access.Grant{Level: access.LevelView}, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "no grant", status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "the access lookup is unavailable", grantErr: errcode.Wrap(errcode.TenderACLUnavailable, "", errors.New("peer down")),
			status: http.StatusServiceUnavailable, code: "TENDER_ACL_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id, version := authoringDiscardDraft(t, e, nil)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			ctrl := gomock.NewController(t)
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, gomock.Any()).Return(tc.grant, tc.grantErr)
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			api := authoringDiscardAPI(t, e, func(d *svcauth.Deps) {
				d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
			})
			writes := tenderWrites(t, e.tender)
			before := writes()

			api.do(e.id, http.MethodDelete, authoringDiscardPath(e.tender.String(), id, version), nil).refused(t, tc.status, tc.code)

			rows, got := authoringDiscardRow(t, id)
			assert.Equal(t, 1, rows, "the item is still there")
			assert.Equal(t, version, got)
			assert.Equal(t, before, writes())
		})
	}
}

func TestDiscardClarificationRoute_ClosedTender_Returns409(t *testing.T) {
	cases := []struct {
		name  string
		close func(t *testing.T, tender uuid.UUID)
	}{
		{"a declined Tender", closeTender},
		{"a lapsed Tender", func(t *testing.T, tender uuid.UUID) {
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'lapsed' WHERE id = $1`, tender)
			require.NoError(t, err)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id, version := authoringDiscardDraft(t, e, nil)
			tc.close(t, e.tender)
			writes := tenderWrites(t, e.tender)
			before := writes()

			e.api.do(e.id, http.MethodDelete, authoringDiscardPath(e.tender.String(), id, version), nil).refused(t, http.StatusConflict, "TENDER_CLOSED")

			rows, got := authoringDiscardRow(t, id)
			assert.Equal(t, 1, rows, "the item is still there")
			assert.Equal(t, version, got)
			assert.Equal(t, before, writes())
		})
	}
}

func TestDiscardClarificationRoute_UnknownItem_Returns404(t *testing.T) {
	cases := []struct {
		name string
		// item answers the id the request names, and whether it is a stored item that must stay as it is.
		item func(t *testing.T, e *authHTTP) (id string, stored bool)
	}{
		{"an id that is not an item", func(*testing.T, *authHTTP) (string, bool) { return uuid.NewString(), false }},
		{"an item already discarded", func(t *testing.T, e *authHTTP) (string, bool) {
			id, version := authoringDiscardDraft(t, e, nil)
			e.api.do(e.preparator, http.MethodDelete, authoringDiscardPath(e.tender.String(), id, version), nil).ok(t, http.StatusNoContent)
			return id, false
		}},
		{"an item of another Tender of the tenant", func(t *testing.T, e *authHTTP) (string, bool) {
			other := uuid.New()
			require.NoError(t, insertTender(asTenant(e.id.TenantID), tenantPool(t, postgres.RoleApp), other, e.id.TenantID))
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'assessing' WHERE id = $1`, other)
			require.NoError(t, err)
			return e.api.keyed(e.id, http.MethodPost, "/api/v1/tenders/"+other.String()+"/clarifications",
				map[string]any{"kind": "counterparty_item", "question": "Bulletin 1."}).ok(t, http.StatusCreated).JSON(t)["id"].(string), true
		}},
		{"an item of another tenant", func(t *testing.T, _ *authHTTP) (string, bool) {
			id, _ := authoringDiscardDraft(t, newAuthHTTP(t), nil)
			return id, true
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id, stored := tc.item(t, e)
			var version int64
			if stored {
				_, version = authoringDiscardRow(t, id)
			}
			writes := tenderWrites(t, e.tender)
			before := writes()

			e.api.do(e.id, http.MethodDelete, authoringDiscardPath(e.tender.String(), id, 1), nil).refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")

			if stored {
				rows, got := authoringDiscardRow(t, id)
				assert.Equal(t, 1, rows, "a request on this Tender does not delete an item of another")
				assert.Equal(t, version, got)
			}
			assert.Equal(t, before, writes())
		})
	}
}

func TestDiscardClarificationRoute_CallerOutsideTheWorkingDepartments_ConfidentialItemIsNotFound(t *testing.T) {
	cases := []struct {
		name         string
		confidential bool
		status       int
		code         string
	}{
		{name: "a confidential item", confidential: true, status: http.StatusNotFound, code: "CLARIFICATION_NOT_FOUND"},
		{name: "an item that is not confidential", status: http.StatusForbidden, code: "ROLE_INSUFFICIENT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id, version := authoringDiscardDraft(t, e, map[string]any{"confidential": tc.confidential})
			caller, api := authoringDiscardOutsider(t, e)
			writes := tenderWrites(t, e.tender)
			before := writes()

			api.do(caller, http.MethodDelete, authoringDiscardPath(e.tender.String(), id, version), nil).refused(t, tc.status, tc.code)

			rows, got := authoringDiscardRow(t, id)
			assert.Equal(t, 1, rows, "the item is still there")
			assert.Equal(t, version, got)
			assert.Equal(t, before, writes())
		})
	}
}

func TestDiscardClarificationRoute_WorkingDepartmentsReadFails_Returns500AndKeepsTheItem(t *testing.T) {
	cases := []struct {
		name         string
		confidential bool
		status       int
		kept         bool
	}{
		{name: "a confidential item", confidential: true, status: http.StatusInternalServerError, kept: true},
		{name: "an item that is not confidential", status: http.StatusNoContent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id, version := authoringDiscardDraft(t, e, map[string]any{"confidential": tc.confidential})
			api := authoringDiscardAPI(t, e, func(d *svcauth.Deps) {
				d.Tenders = authoringDiscardTenders{TenderAccess: d.Tenders, err: errors.New("dependency down")}
			})
			writes := tenderWrites(t, e.tender)
			before := writes()

			got := api.do(e.id, http.MethodDelete, authoringDiscardPath(e.tender.String(), id, version), nil)

			if !tc.kept {
				got.ok(t, tc.status)
				rows, _ := authoringDiscardRow(t, id)
				assert.Zero(t, rows, "only a confidential item reads the working departments")
				return
			}
			got.refused(t, tc.status, "INTERNAL_ERROR")
			rows, gotVersion := authoringDiscardRow(t, id)
			assert.Equal(t, 1, rows, "the item is still there")
			assert.Equal(t, version, gotVersion)
			assert.Equal(t, before, writes())
		})
	}
}

func TestDiscardClarificationRoute_ItemIssuedBetweenReadAndDelete_Returns409AndRollsBack(t *testing.T) {
	e := newAuthHTTP(t)
	id, version := authoringDiscardDraft(t, e, nil)
	authoringDiscardAwait(t, e, authoringDiscardGap(t, e, "drawings"), id)
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
	writes := tenderWrites(t, e.tender)
	var gapsAfterIssue []string
	var writesAfterIssue int
	issued := false
	race := &authoringDiscardRaceStore{after: func() {
		e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "issue"), map[string]any{"submission_id": record, "record_version": version}).
			ok(t, http.StatusOK)
		issued = true
		gapsAfterIssue, writesAfterIssue = authoringDiscardGaps(t, e.tender), writes()
	}}
	api := authoringDiscardAPI(t, e, func(d *svcauth.Deps) { race.Store, d.Store = d.Store, race })

	api.do(e.preparator, http.MethodDelete, authoringDiscardPath(e.tender.String(), id, version), nil).refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")

	require.True(t, issued, "the issue committed after the discard read the item as drafted and before it deleted")
	require.Len(t, gapsAfterIssue, 1)
	assert.Contains(t, gapsAfterIssue[0], ":awaiting_external_input:2:"+id, "the gap waits on the item when the discard's transaction starts")
	assert.Equal(t, gapsAfterIssue, authoringDiscardGaps(t, e.tender), "the gap the discard reopened is back to Awaiting")
	assert.Equal(t, writesAfterIssue, writes(), "the discard's gap-moved entry rolled back")
	var state string
	var gotVersion int64
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, record_version FROM clarification_item WHERE id = $1`,
		uuid.MustParse(id)).Scan(&state, &gotVersion))
	assert.Equal(t, "issued", state)
	assert.Equal(t, version+1, gotVersion)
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

// authoringIssueDraft raises a Drafted company question through the routes, by the preparator.
func authoringIssueDraft(t *testing.T, e *authHTTP, extra map[string]any) map[string]any {
	t.Helper()
	body := map[string]any{"kind": "company_question", "question": "Which damages rate applies?", "raised_by_department_id": engDept}
	for k, v := range extra {
		body[k] = v
	}
	return e.api.keyed(e.preparator, http.MethodPost, e.path("clarifications"), body).ok(t, http.StatusCreated).JSON(t)
}

// authoringIssueRow is the state and record version the item holds in the table.
func authoringIssueRow(t *testing.T, id string) (state string, version int64) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, record_version FROM clarification_item WHERE id = $1`,
		uuid.MustParse(id)).Scan(&state, &version))
	return state, version
}

// authoringIssueJSONRows reads the first column of the rows as JSON objects.
func authoringIssueJSONRows(t *testing.T, query string, args ...any) []map[string]any {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		require.NoError(t, rows.Scan(&raw))
		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &obj))
		out = append(out, obj)
	}
	require.NoError(t, rows.Err())
	return out
}

// authoringIssueFacts are the facts of the ClarificationMoved entries that moved the item to issued.
func authoringIssueFacts(t *testing.T, tender uuid.UUID, item string) []map[string]any {
	t.Helper()
	return authoringIssueJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'ClarificationMoved'
		AND payload ->> 'clarification_id' = $2 AND payload ->> 'to_state' = 'issued' ORDER BY seq`, tender, item)
}

// authoringIssueEvents are the data of the TenderClarificationIssued events of the Tender.
func authoringIssueEvents(t *testing.T, tender uuid.UUID) []map[string]any {
	t.Helper()
	return authoringIssueJSONRows(t, `SELECT (payload::jsonb -> 'data')::text FROM outbox_events WHERE ordering_key = $1
		AND event_type = 'TenderClarificationIssued' ORDER BY ordering_seq`, tender.String())
}

// authoringIssueAPI is the Authoring routes over the real services of the env, with the dependencies replace swaps.
func authoringIssueAPI(t *testing.T, e *authHTTP, replace func(d *svcauth.Deps)) *httpAPI {
	t.Helper()
	d := e.deps
	replace(&d)
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))
}

// authoringIssueFailAt sends the request with the named dependency call failing with err and returns its answer and
// the Idempotency-Key of that attempt. The calls ahead of it are failed in turn on the way, each with a fresh key.
func authoringIssueFailAt(t *testing.T, e *authHTTP, target string, err error, send func(api *httpAPI, key string) *apiResponse) (*apiResponse, string) {
	t.Helper()
	f := newArmedFaults(t)
	f.err = err
	api := authoringIssueAPI(t, e, func(d *svcauth.Deps) { *d = faultyAuthoringDeps(f, *d) })
	for call := 1; call <= 20; call++ {
		f.arm(call)
		key := uuid.NewString()
		resp := send(api, key)
		name, fired := f.result()
		f.arm(0)
		require.True(t, fired, "%s is called before the request ends", target)
		if name == target {
			return resp, key
		}
	}
	require.FailNow(t, "the request never reached "+target)
	return nil, ""
}

// authoringIssueBarrierStore holds each read of a clarification until two reads have been made, so that two issues both
// read the item as Drafted before either writes.
type authoringIssueBarrierStore struct {
	portauth.Store
	mu    sync.Mutex
	reads int
	both  chan struct{}
}

func (s *authoringIssueBarrierStore) Clarification(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (authoring.Clarification, error) {
	c, err := s.Store.Clarification(ctx, tenantID, tenderID, itemID)
	s.mu.Lock()
	s.reads++
	if s.reads == 2 {
		close(s.both)
	}
	s.mu.Unlock()
	select {
	case <-s.both:
		return c, err
	case <-time.After(30 * time.Second):
		return c, errors.New("the other issue never read the item")
	}
}

func TestIssueClarificationRoute_RecordVersionMissing_Returns400(t *testing.T) {
	cases := []struct {
		name string
		body func(record uuid.UUID) map[string]any
	}{
		{"absent", func(record uuid.UUID) map[string]any { return map[string]any{"submission_id": record} }},
		{"null", func(record uuid.UUID) map[string]any {
			return map[string]any{"submission_id": record, "record_version": nil}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id := authoringIssueDraft(t, e, nil)["id"].(string)
			record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
			state, current := authoringIssueRow(t, id)
			writes := tenderWrites(t, e.tender)
			before := writes()

			got := e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "issue"), tc.body(record))

			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			var problem struct {
				ValidationErrors []struct{ Field, Message string } `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(got.Body, &problem))
			require.Len(t, problem.ValidationErrors, 1, "body: %s", got.Body)
			assert.Equal(t, "record_version", problem.ValidationErrors[0].Field)
			assert.Equal(t, "is required", problem.ValidationErrors[0].Message)
			gotState, gotVersion := authoringIssueRow(t, id)
			assert.Equal(t, state, gotState)
			assert.Equal(t, current, gotVersion)
			assert.Equal(t, before, writes(), "a refused issue writes no entry and no event")
		})
	}
}

func TestIssueClarificationRoute_RecordVersionBelowOne_Returns409(t *testing.T) {
	cases := []struct {
		name    string
		version int64
	}{
		{"zero", 0},
		{"negative", -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id := authoringIssueDraft(t, e, nil)["id"].(string)
			record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
			state, current := authoringIssueRow(t, id)
			writes := tenderWrites(t, e.tender)
			before := writes()

			e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "issue"), map[string]any{"submission_id": record, "record_version": tc.version}).
				refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")

			gotState, gotVersion := authoringIssueRow(t, id)
			assert.Equal(t, state, gotState)
			assert.Equal(t, current, gotVersion)
			assert.Equal(t, before, writes(), "a refused issue writes no entry and no event")
		})
	}
}

func TestIssueClarificationRoute_RacingIssues_OneWinsAndOneConflicts(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringIssueDraft(t, e, nil)
	id := item["id"].(string)
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
	barrier := &authoringIssueBarrierStore{both: make(chan struct{})}
	api := authoringIssueAPI(t, e, func(d *svcauth.Deps) { barrier.Store, d.Store = d.Store, barrier })
	body := map[string]any{"submission_id": record, "record_version": item["record_version"]}

	answers := make([]*apiResponse, 2)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Go(func() {
			answers[i] = api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "issue"), body)
		})
	}
	wg.Wait()

	barrier.mu.Lock()
	reads := barrier.reads
	barrier.mu.Unlock()
	require.GreaterOrEqual(t, reads, 2, "both issues read the item before either wrote")
	var won, lost *apiResponse
	for _, a := range answers {
		if a.Status == http.StatusOK {
			won = a
		} else {
			lost = a
		}
	}
	require.NotNil(t, won, "one issue wins")
	require.NotNil(t, lost, "the other does not")
	assert.Equal(t, "issued", won.JSON(t)["state"])
	lost.refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	assert.Len(t, authoringIssueFacts(t, e.tender, id), 1, "only the winner moved the item")
	assert.Len(t, authoringIssueEvents(t, e.tender), 1, "only the winner enqueued the event")
}

func TestIssueClarificationRoute_ClosedTender_Returns409(t *testing.T) {
	cases := []struct {
		name   string
		caller func(e *authHTTP) identity.Identity
	}{
		{"a Tender Admin", func(e *authHTTP) identity.Identity { return e.id }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringIssueDraft(t, e, nil)
			id := item["id"].(string)
			record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
			closeTender(t, e.tender)
			state, current := authoringIssueRow(t, id)
			writes := tenderWrites(t, e.tender)
			before := writes()

			e.api.keyed(tc.caller(e), http.MethodPost, e.path("clarifications", id, "issue"),
				map[string]any{"submission_id": record, "record_version": item["record_version"]}).
				refused(t, http.StatusConflict, "TENDER_CLOSED")

			gotState, gotVersion := authoringIssueRow(t, id)
			assert.Equal(t, state, gotState)
			assert.Equal(t, current, gotVersion)
			assert.Equal(t, before, writes(), "a refused issue writes no entry and no event")
		})
	}
}

func TestIssueClarificationRoute_RestrictedTender_RefusesBeforeAnyWrite(t *testing.T) {
	cases := []struct {
		name     string
		nonAdmin bool
		grant    access.Grant
		grantErr error
		deptsErr error
		status   int
		code     string
	}{
		{name: "a grant below edit", grant: access.Grant{Level: access.LevelView}, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "no grant", status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "the grant check is unavailable", grantErr: errcode.Wrap(errcode.TenderACLUnavailable, "", errors.New("peer down")),
			status: http.StatusServiceUnavailable, code: "TENDER_ACL_UNAVAILABLE"},
		{name: "an edit grant while the department catalogue fails at the role check", nonAdmin: true, grant: access.Grant{Level: access.LevelEdit},
			deptsErr: errcode.New(errcode.DepartmentsUnavailable, ""), status: http.StatusServiceUnavailable, code: "DEPARTMENTS_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringIssueDraft(t, e, nil)
			id := item["id"].(string)
			record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			caller := e.id
			if tc.nonAdmin {
				caller = identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New()}
			}
			ctrl := gomock.NewController(t)
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), caller.TenantID, e.tender, caller.UserID, gomock.Any()).Return(tc.grant, tc.grantErr)
			depts := mocks.NewMockSystemDepartments(ctrl)
			if tc.nonAdmin {
				// The standing check reads the catalogue first and gets an answer; the role check reads it again and fails.
				gomock.InOrder(
					depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{}, nil),
					depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{}, tc.deptsErr),
				)
			}
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			api := authoringIssueAPI(t, e, func(d *svcauth.Deps) {
				d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
			})
			state, current := authoringIssueRow(t, id)
			writes := tenderWrites(t, e.tender)
			before := writes()

			api.keyed(caller, http.MethodPost, e.path("clarifications", id, "issue"),
				map[string]any{"submission_id": record, "record_version": item["record_version"]}).refused(t, tc.status, tc.code)

			gotState, gotVersion := authoringIssueRow(t, id)
			assert.Equal(t, state, gotState)
			assert.Equal(t, current, gotVersion)
			assert.Equal(t, before, writes(), "a refused issue writes no entry and no event")
		})
	}
}

func TestIssueClarificationRoute_UnknownTender_Returns404(t *testing.T) {
	cases := []struct {
		name    string
		foreign bool
	}{
		{"a Tender that does not exist", false},
		{"a Tender of another tenant", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringIssueDraft(t, e, nil)
			id := item["id"].(string)
			record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
			tender := uuid.New()
			if tc.foreign {
				_, tender = acceptedTender(t)
			}
			state, current := authoringIssueRow(t, id)
			writes, foreignWrites := tenderWrites(t, e.tender), tenderWrites(t, tender)
			before, foreignBefore := writes(), foreignWrites()

			e.api.keyed(e.id, http.MethodPost, "/api/v1/tenders/"+tender.String()+"/clarifications/"+id+"/issue",
				map[string]any{"submission_id": record, "record_version": item["record_version"]}).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")

			gotState, gotVersion := authoringIssueRow(t, id)
			assert.Equal(t, state, gotState)
			assert.Equal(t, current, gotVersion)
			assert.Equal(t, before, writes())
			assert.Equal(t, foreignBefore, foreignWrites())
		})
	}
}

func TestIssueClarificationRoute_UnknownItem_Returns404(t *testing.T) {
	cases := []struct {
		name string
		// item answers the id the request names, and whether the id is a stored item that must stay as it is.
		item func(t *testing.T, e *authHTTP) (id string, stored bool)
	}{
		{"an id that is not an item", func(*testing.T, *authHTTP) (string, bool) { return uuid.NewString(), false }},
		{"an item of another Tender of the tenant", func(t *testing.T, e *authHTTP) (string, bool) {
			other := uuid.New()
			require.NoError(t, insertTender(asTenant(e.id.TenantID), tenantPool(t, postgres.RoleApp), other, e.id.TenantID))
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'assessing' WHERE id = $1`, other)
			require.NoError(t, err)
			return e.api.keyed(e.id, http.MethodPost, "/api/v1/tenders/"+other.String()+"/clarifications",
				map[string]any{"kind": "counterparty_item", "question": "Bulletin 1."}).ok(t, http.StatusCreated).JSON(t)["id"].(string), true
		}},
		{"an item of another tenant", func(t *testing.T, _ *authHTTP) (string, bool) {
			return authoringIssueDraft(t, newAuthHTTP(t), nil)["id"].(string), true
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
			id, stored := tc.item(t, e)
			var state string
			var current int64
			if stored {
				state, current = authoringIssueRow(t, id)
			}
			writes := tenderWrites(t, e.tender)
			before := writes()

			e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "issue"), map[string]any{"submission_id": record, "record_version": 1}).
				refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")

			if stored {
				gotState, gotVersion := authoringIssueRow(t, id)
				assert.Equal(t, state, gotState, "a request on this Tender does not move an item of another")
				assert.Equal(t, current, gotVersion)
			}
			assert.Equal(t, before, writes(), "a refused issue writes no entry and no event")
		})
	}
}

func TestIssueClarificationRoute_SubmissionRecordOfAnotherTenant_Returns404(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringIssueDraft(t, e, nil)
	id := item["id"].(string)
	other := newAuthHTTP(t)
	foreign := insertSubmission(t, other.id.TenantID, other.tender, "clarification", harnessClock)
	state, current := authoringIssueRow(t, id)
	writes := tenderWrites(t, e.tender)
	before := writes()

	e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "issue"), map[string]any{"submission_id": foreign, "record_version": item["record_version"]}).
		refused(t, http.StatusNotFound, "SUBMISSION_NOT_FOUND")

	gotState, gotVersion := authoringIssueRow(t, id)
	assert.Equal(t, state, gotState)
	assert.Equal(t, current, gotVersion)
	assert.Equal(t, before, writes(), "a refused issue writes no entry and no event")
}

func TestIssueClarificationRoute_CallerOutsideTheWorkingDepartments_ConfidentialItemIsNotFound(t *testing.T) {
	cases := []struct {
		name         string
		confidential bool
		status       int
		code         string
	}{
		{name: "a confidential item", confidential: true, status: http.StatusNotFound, code: "CLARIFICATION_NOT_FOUND"},
		{name: "an item that is not confidential", status: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringIssueDraft(t, e, map[string]any{"confidential": tc.confidential})
			id := item["id"].(string)
			record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
			bd := uuid.New()
			caller := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{bd: identity.LevelPreparator}}
			ctrl := gomock.NewController(t)
			depts := mocks.NewMockSystemDepartments(ctrl)
			depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{TenderBD: bd}, nil).AnyTimes()
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			api := authoringIssueAPI(t, e, func(d *svcauth.Deps) {
				d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, mocks.NewMockGrants(ctrl), store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
			})
			state, current := authoringIssueRow(t, id)
			writes := tenderWrites(t, e.tender)
			before := writes()

			got := api.keyed(caller, http.MethodPost, e.path("clarifications", id, "issue"),
				map[string]any{"submission_id": record, "record_version": item["record_version"]})

			if tc.status == http.StatusOK {
				got.ok(t, http.StatusOK)
				return
			}
			got.refused(t, tc.status, tc.code)
			gotState, gotVersion := authoringIssueRow(t, id)
			assert.Equal(t, state, gotState)
			assert.Equal(t, current, gotVersion)
			assert.Equal(t, before, writes(), "a refused issue writes no entry and no event")
		})
	}
}

func TestIssueClarificationRoute_SentAtAgainstTheDeadline_LateOnlyWhenAfter(t *testing.T) {
	deadline := harnessClock
	cases := []struct {
		name     string
		deadline *time.Time
		sent     time.Time
		late     bool
	}{
		{name: "sent at the deadline", deadline: &deadline, sent: deadline},
		{name: "a Tender with no deadline", sent: deadline},
		{name: "sent a second after the deadline", deadline: &deadline, sent: deadline.Add(time.Second), late: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringIssueDraft(t, e, nil)
			id := item["id"].(string)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET clarification_deadline = $2 WHERE id = $1`, e.tender, tc.deadline)
			require.NoError(t, err)
			record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", tc.sent)

			got := e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "issue"),
				map[string]any{"submission_id": record, "record_version": item["record_version"]}).ok(t, http.StatusOK).JSON(t)

			assert.Equal(t, "issued", got["state"])
			assert.Equal(t, tc.late, got["late"])
			facts := authoringIssueFacts(t, e.tender, id)
			require.Len(t, facts, 1)
			assert.Equal(t, tc.late, facts[0]["late"])
			events := authoringIssueEvents(t, e.tender)
			require.Len(t, events, 1)
			assert.Equal(t, tc.late, events[0]["late"])
		})
	}
}

func TestIssueClarificationRoute_ItemWithNoImpactPackageOrVendor_AnswersNulls(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringIssueDraft(t, e, nil)
	id := item["id"].(string)
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)

	got := e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "issue"),
		map[string]any{"submission_id": record, "record_version": item["record_version"]}).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "issued", got["state"])
	assert.Contains(t, got, "impact")
	assert.Nil(t, got["impact"])
	facts := authoringIssueFacts(t, e.tender, id)
	require.Len(t, facts, 1)
	for _, key := range []string{"impact", "package_id", "vendor_id"} {
		assert.Contains(t, facts[0], key, "the entry names %s", key)
		assert.Nil(t, facts[0][key], "the entry holds null for %s, not an empty string", key)
	}
	events := authoringIssueEvents(t, e.tender)
	require.Len(t, events, 1)
	for _, key := range []string{"package_id", "vendor_id"} {
		assert.Contains(t, events[0], key, "the event names %s", key)
		assert.Nil(t, events[0][key], "the event holds null for %s, not an empty string", key)
	}
	assert.Equal(t, record.String(), events[0]["submission_id"])
}

func TestIssueClarificationRoute_ReplayedKeyWithAnotherPath_Returns422(t *testing.T) {
	cases := []struct {
		name string
		path func(e *authHTTP, id string) string
	}{
		{"another Tender in the path", func(_ *authHTTP, id string) string {
			return "/api/v1/tenders/" + uuid.NewString() + "/clarifications/" + id + "/issue"
		}},
		{"another item in the path", func(e *authHTTP, _ string) string { return e.path("clarifications", uuid.NewString(), "issue") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringIssueDraft(t, e, nil)
			id := item["id"].(string)
			record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
			body := map[string]any{"submission_id": record, "record_version": item["record_version"]}
			key := uuid.NewString()
			send := func(path string) *apiResponse {
				return e.api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key)
			}

			first := send(e.path("clarifications", id, "issue")).ok(t, http.StatusOK).JSON(t)
			send(tc.path(e, id)).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
			again := send(e.path("clarifications", id, "issue")).ok(t, http.StatusOK).JSON(t)

			assert.Equal(t, first, again, "the same key on the same path answers with the item as it is")
			assert.Len(t, authoringIssueFacts(t, e.tender, id), 1, "no request after the first wrote an entry")
			assert.Len(t, authoringIssueEvents(t, e.tender), 1)
		})
	}
}

func TestIssueClarificationRoute_WorkingDepartmentsReadFails_Returns500AndWritesNothing(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringIssueDraft(t, e, map[string]any{"confidential": true})
	id := item["id"].(string)
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
	state, current := authoringIssueRow(t, id)
	writes := tenderWrites(t, e.tender)
	before := writes()

	got, _ := authoringIssueFailAt(t, e, "Tenders.WorkingDepartments", errors.New("dependency down"), func(api *httpAPI, key string) *apiResponse {
		return api.do(e.id, http.MethodPost, e.path("clarifications", id, "issue"),
			map[string]any{"submission_id": record, "record_version": item["record_version"]}, "Idempotency-Key", key)
	})

	got.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	gotState, gotVersion := authoringIssueRow(t, id)
	assert.Equal(t, state, gotState)
	assert.Equal(t, current, gotVersion)
	assert.Equal(t, before, writes(), "the failed issue leaves no entry and no event")
}

func TestIssueClarificationRoute_DecryptFailsAfterCommit_Returns503AndKeepsTheIssue(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringIssueDraft(t, e, nil)
	id := item["id"].(string)
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
	body := map[string]any{"submission_id": record, "record_version": item["record_version"]}

	got, key := authoringIssueFailAt(t, e, "Crypto.Decrypt", errcode.Wrap(errcode.EncryptionUnavailable, "", errors.New("transit down")),
		func(api *httpAPI, key string) *apiResponse {
			return api.do(e.id, http.MethodPost, e.path("clarifications", id, "issue"), body, "Idempotency-Key", key)
		})

	got.refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")
	state, version := authoringIssueRow(t, id)
	assert.Equal(t, "issued", state, "the issue committed before the view was built")
	assert.Equal(t, item["record_version"].(float64)+1, float64(version))
	assert.Len(t, authoringIssueFacts(t, e.tender, id), 1)
	assert.Len(t, authoringIssueEvents(t, e.tender), 1)

	replay := e.api.do(e.id, http.MethodPost, e.path("clarifications", id, "issue"), body, "Idempotency-Key", key).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "issued", replay["state"], "a replay answers with the item once the transit engine is back")
	assert.Len(t, authoringIssueFacts(t, e.tender, id), 1, "the replay wrote no second entry")
}

// authoringRespondRaise raises a company question by the preparator, or records a counterparty item that is Issued at once.
func authoringRespondRaise(t *testing.T, e *authHTTP, counterparty bool, extra map[string]any) map[string]any {
	t.Helper()
	body, who := map[string]any{"kind": "company_question", "question": "Which damages rate applies?", "raised_by_department_id": engDept}, e.preparator
	if counterparty {
		body, who = map[string]any{"kind": "counterparty_item", "question": "Bulletin 1."}, e.id
	}
	for k, v := range extra {
		body[k] = v
	}
	return e.api.keyed(who, http.MethodPost, e.path("clarifications"), body).ok(t, http.StatusCreated).JSON(t)
}

// authoringRespondIssued is a company question taken to Issued through the routes.
func authoringRespondIssued(t *testing.T, e *authHTTP, extra map[string]any) map[string]any {
	t.Helper()
	item := authoringRespondRaise(t, e, false, extra)
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
	return e.api.keyed(e.id, http.MethodPost, e.path("clarifications", item["id"].(string), "issue"),
		map[string]any{"submission_id": record, "record_version": item["record_version"]}).ok(t, http.StatusOK).JSON(t)
}

// authoringRespondBody is a response to the item, with the fields extra adds or replaces.
func authoringRespondBody(item map[string]any, extra map[string]any) map[string]any {
	body := map[string]any{"response": "Clause 8.7 applies.", "record_version": item["record_version"]}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

// authoringRespondText is n repetitions of unit.
func authoringRespondText(n int, unit string) string {
	var b []byte
	for range n {
		b = append(b, unit...)
	}
	return string(b)
}

type authoringRespondRow struct {
	State       string
	Version     int64
	RespondedAt *time.Time
	Protected   string
}

// authoringRespondRowOf is what the item holds in the table, the sealed text included.
func authoringRespondRowOf(t *testing.T, id string) authoringRespondRow {
	t.Helper()
	var r authoringRespondRow
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, record_version, responded_at, protected FROM clarification_item WHERE id = $1`,
		uuid.MustParse(id)).Scan(&r.State, &r.Version, &r.RespondedAt, &r.Protected))
	return r
}

// authoringRespondJSONRows reads the first column of the rows as JSON objects.
func authoringRespondJSONRows(t *testing.T, query string, args ...any) []map[string]any {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		require.NoError(t, rows.Scan(&raw))
		var obj map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &obj))
		out = append(out, obj)
	}
	require.NoError(t, rows.Err())
	return out
}

// authoringRespondFacts are the facts of the ClarificationMoved entries that moved the item to responded.
func authoringRespondFacts(t *testing.T, tender uuid.UUID, item string) []map[string]any {
	t.Helper()
	return authoringRespondJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'ClarificationMoved'
		AND payload ->> 'clarification_id' = $2 AND payload ->> 'to_state' = 'responded' ORDER BY seq`, tender, item)
}

// authoringRespondEvents are the data of the TenderClarificationAnswered events of the Tender.
func authoringRespondEvents(t *testing.T, tender uuid.UUID) []map[string]any {
	t.Helper()
	return authoringRespondJSONRows(t, `SELECT (payload::jsonb -> 'data')::text FROM outbox_events WHERE ordering_key = $1
		AND event_type = 'TenderClarificationAnswered' ORDER BY ordering_seq`, tender.String())
}

// authoringRespondAPI is the Authoring routes over the real services of the env, with the dependencies replace swaps.
func authoringRespondAPI(t *testing.T, e *authHTTP, replace func(d *svcauth.Deps)) *httpAPI {
	t.Helper()
	d := e.deps
	replace(&d)
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))
}

// authoringRespondFailAt sends the request with the named dependency call failing with err and returns its answer. The
// calls ahead of it are failed in turn on the way; each of those is made before the write commits.
func authoringRespondFailAt(t *testing.T, e *authHTTP, target string, err error, send func(api *httpAPI) *apiResponse) *apiResponse {
	t.Helper()
	f := newArmedFaults(t)
	f.err = err
	api := authoringRespondAPI(t, e, func(d *svcauth.Deps) { *d = faultyAuthoringDeps(f, *d) })
	for call := 1; call <= 20; call++ {
		f.arm(call)
		resp := send(api)
		name, fired := f.result()
		f.arm(0)
		require.True(t, fired, "%s is called before the request ends", target)
		if name == target {
			return resp
		}
	}
	require.FailNow(t, "the request never reached "+target)
	return nil
}

// authoringRespondStore fails the Register reads of a response where the test asks.
type authoringRespondStore struct {
	portauth.Store
	itemErr  error
	chainErr error
}

func (s *authoringRespondStore) Clarification(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (authoring.Clarification, error) {
	if s.itemErr != nil {
		return authoring.Clarification{}, s.itemErr
	}
	return s.Store.Clarification(ctx, tenantID, tenderID, itemID)
}

func (s *authoringRespondStore) ClarificationChain(ctx context.Context, tenantID, itemID uuid.UUID) ([]authoring.ChainLink, error) {
	if s.chainErr != nil {
		return nil, s.chainErr
	}
	return s.Store.ClarificationChain(ctx, tenantID, itemID)
}

func TestRespondClarificationRoute_ResponseLength_AcceptsTheBoundAndRefusesOneOver(t *testing.T) {
	cases := []struct {
		name     string
		response string
		status   int
	}{
		{"exactly 20000 characters", authoringRespondText(20000, "a"), http.StatusOK},
		{"20000 characters that are two bytes each", authoringRespondText(20000, "é"), http.StatusOK},
		{"20001 characters", authoringRespondText(20001, "a"), http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringRespondIssued(t, e, nil)
			id := item["id"].(string)
			before := authoringRespondRowOf(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			got := e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "response"), authoringRespondBody(item, map[string]any{"response": tc.response}))

			if tc.status == http.StatusOK {
				assert.Equal(t, tc.response, got.ok(t, http.StatusOK).JSON(t)["response"], "the response is stored whole")
				return
			}
			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			var problem struct {
				ValidationErrors []struct{ Field, Message string } `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(got.Body, &problem))
			require.Len(t, problem.ValidationErrors, 1, "body: %s", got.Body)
			assert.Equal(t, "response", problem.ValidationErrors[0].Field)
			assert.Equal(t, before, authoringRespondRowOf(t, id))
			assert.Equal(t, wrote, writes(), "a refused response writes no entry and no event")
		})
	}
}

func TestRespondClarificationRoute_InvalidBody_Returns400NamingEachField(t *testing.T) {
	cases := []struct {
		name   string
		body   func(rv any) map[string]any
		fields []string
	}{
		{"an empty response, an unknown impact and no record version", func(any) map[string]any {
			return map[string]any{"response": "", "impact": "cost"}
		}, []string{"response", "impact", "record_version"}},
		{"a response that is a number", func(rv any) map[string]any {
			return map[string]any{"response": 5, "record_version": rv}
		}, []string{"response"}},
		{"a record version that is a string", func(any) map[string]any {
			return map[string]any{"response": "R", "record_version": "1"}
		}, []string{"record_version"}},
		{"a record version that is a fraction", func(any) map[string]any {
			return map[string]any{"response": "R", "record_version": 1.5}
		}, []string{"record_version"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringRespondIssued(t, e, nil)
			id := item["id"].(string)
			before := authoringRespondRowOf(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			got := e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "response"), tc.body(item["record_version"]))

			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			var problem struct {
				ValidationErrors []struct{ Field, Message string } `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(got.Body, &problem))
			var fields []string
			for _, f := range problem.ValidationErrors {
				fields = append(fields, f.Field)
			}
			assert.Equal(t, tc.fields, fields, "body: %s", got.Body)
			assert.Equal(t, before, authoringRespondRowOf(t, id))
			assert.Equal(t, wrote, writes(), "a refused response writes no entry and no event")
		})
	}
}

func TestRespondClarificationRoute_RecordVersionBelowOne_Returns409(t *testing.T) {
	cases := []struct {
		name    string
		version int64
	}{
		{"zero", 0},
		{"negative", -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringRespondIssued(t, e, nil)
			id := item["id"].(string)
			before := authoringRespondRowOf(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "response"), authoringRespondBody(item, map[string]any{"record_version": tc.version})).
				refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")

			assert.Equal(t, before, authoringRespondRowOf(t, id))
			assert.Equal(t, wrote, writes(), "a refused response writes no entry and no event")
		})
	}
}

func TestRespondClarificationRoute_ClosedTender_Returns409(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringRespondIssued(t, e, nil)
	id := item["id"].(string)
	closeTender(t, e.tender)
	before := authoringRespondRowOf(t, id)
	writes := tenderWrites(t, e.tender)
	wrote := writes()

	e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "response"), authoringRespondBody(item, nil)).
		refused(t, http.StatusConflict, "TENDER_CLOSED")

	assert.Equal(t, before, authoringRespondRowOf(t, id))
	assert.Equal(t, wrote, writes(), "a refused response writes no entry and no event")
}

func TestRespondClarificationRoute_CallerWithoutTenderBDRole_Returns403(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringRespondIssued(t, e, nil)
	id := item["id"].(string)
	before := authoringRespondRowOf(t, id)
	writes := tenderWrites(t, e.tender)
	wrote := writes()

	e.api.keyed(e.preparator, http.MethodPost, e.path("clarifications", id, "response"), authoringRespondBody(item, nil)).
		refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

	assert.Equal(t, before, authoringRespondRowOf(t, id))
	assert.Equal(t, wrote, writes(), "a refused response writes no entry and no event")
}

func TestRespondClarificationRoute_RestrictedTender_RefusesBeforeAnyWrite(t *testing.T) {
	cases := []struct {
		name     string
		nonAdmin bool
		grant    access.Grant
		deptsErr error
		status   int
		code     string
	}{
		{name: "a view grant", grant: access.Grant{Level: access.LevelView}, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "an edit grant while the department catalogue fails at the role check", nonAdmin: true, grant: access.Grant{Level: access.LevelEdit},
			deptsErr: errcode.New(errcode.DepartmentsUnavailable, ""), status: http.StatusServiceUnavailable, code: "DEPARTMENTS_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringRespondIssued(t, e, nil)
			id := item["id"].(string)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			caller := e.id
			if tc.nonAdmin {
				caller = identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New()}
			}
			ctrl := gomock.NewController(t)
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), caller.TenantID, e.tender, caller.UserID, gomock.Any()).Return(tc.grant, nil)
			depts := mocks.NewMockSystemDepartments(ctrl)
			if tc.nonAdmin {
				// The standing check reads the catalogue first and gets an answer; the role check reads it again and fails.
				gomock.InOrder(
					depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{}, nil),
					depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{}, tc.deptsErr),
				)
			}
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			api := authoringRespondAPI(t, e, func(d *svcauth.Deps) {
				d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
			})
			before := authoringRespondRowOf(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			api.keyed(caller, http.MethodPost, e.path("clarifications", id, "response"), authoringRespondBody(item, nil)).refused(t, tc.status, tc.code)

			assert.Equal(t, before, authoringRespondRowOf(t, id))
			assert.Equal(t, wrote, writes(), "a refused response writes no entry and no event")
		})
	}
}

func TestRespondClarificationRoute_UnknownItem_Returns404(t *testing.T) {
	cases := []struct {
		name string
		// item answers the id the request names, and whether the id is a stored item that must stay as it is.
		item func(t *testing.T, e *authHTTP) (id string, stored bool)
	}{
		{"an id that is not an item", func(*testing.T, *authHTTP) (string, bool) { return uuid.NewString(), false }},
		{"an item of another Tender of the tenant", func(t *testing.T, e *authHTTP) (string, bool) {
			other := uuid.New()
			require.NoError(t, insertTender(asTenant(e.id.TenantID), tenantPool(t, postgres.RoleApp), other, e.id.TenantID))
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'assessing' WHERE id = $1`, other)
			require.NoError(t, err)
			return e.api.keyed(e.id, http.MethodPost, "/api/v1/tenders/"+other.String()+"/clarifications",
				map[string]any{"kind": "counterparty_item", "question": "Bulletin 1."}).ok(t, http.StatusCreated).JSON(t)["id"].(string), true
		}},
		{"an item of another tenant", func(t *testing.T, _ *authHTTP) (string, bool) {
			return authoringRespondIssued(t, newAuthHTTP(t), nil)["id"].(string), true
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id, stored := tc.item(t, e)
			var before authoringRespondRow
			if stored {
				before = authoringRespondRowOf(t, id)
			}
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "response"), map[string]any{"response": "R", "record_version": 1}).
				refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")

			if stored {
				assert.Equal(t, before, authoringRespondRowOf(t, id), "a request on this Tender does not answer an item of another")
			}
			assert.Equal(t, wrote, writes(), "a refused response writes no entry and no event")
		})
	}
}

func TestRespondClarificationRoute_CallerOutsideTheWorkingDepartments_ConfidentialItemIsNotFound(t *testing.T) {
	cases := []struct {
		name         string
		confidential bool
		status       int
		code         string
	}{
		{name: "a confidential item", confidential: true, status: http.StatusNotFound, code: "CLARIFICATION_NOT_FOUND"},
		{name: "an item that is not confidential", status: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringRespondIssued(t, e, map[string]any{"confidential": tc.confidential})
			id := item["id"].(string)
			bd := uuid.New()
			caller := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{bd: identity.LevelPreparator}}
			ctrl := gomock.NewController(t)
			depts := mocks.NewMockSystemDepartments(ctrl)
			depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{TenderBD: bd}, nil).AnyTimes()
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			api := authoringRespondAPI(t, e, func(d *svcauth.Deps) {
				d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, mocks.NewMockGrants(ctrl), store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
			})
			before := authoringRespondRowOf(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			got := api.keyed(caller, http.MethodPost, e.path("clarifications", id, "response"), authoringRespondBody(item, nil))

			if tc.status == http.StatusOK {
				got.ok(t, http.StatusOK)
				return
			}
			got.refused(t, tc.status, tc.code)
			assert.Equal(t, before, authoringRespondRowOf(t, id))
			assert.Equal(t, wrote, writes(), "a refused response writes no entry and no event")
		})
	}
}

func TestRespondClarificationRoute_ItemNotAnIssuedCompanyQuestion_Returns409(t *testing.T) {
	cases := []struct {
		name string
		item func(t *testing.T, e *authHTTP) map[string]any
	}{
		{"an item the counterparty raised", func(t *testing.T, e *authHTTP) map[string]any { return authoringRespondRaise(t, e, true, nil) }},
		{"a Drafted question", func(t *testing.T, e *authHTTP) map[string]any { return authoringRespondRaise(t, e, false, nil) }},
		{"a question already Responded", func(t *testing.T, e *authHTTP) map[string]any {
			item := authoringRespondIssued(t, e, nil)
			return e.api.keyed(e.id, http.MethodPost, e.path("clarifications", item["id"].(string), "response"), authoringRespondBody(item, nil)).
				ok(t, http.StatusOK).JSON(t)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := tc.item(t, e)
			id := item["id"].(string)
			before := authoringRespondRowOf(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "response"), authoringRespondBody(item, nil)).
				refused(t, http.StatusConflict, "CLARIFICATION_STATE_CONFLICT")

			assert.Equal(t, before, authoringRespondRowOf(t, id))
			assert.Equal(t, wrote, writes(), "a refused response writes no entry and no event")
		})
	}
}

func TestRespondClarificationRoute_DependencyFailsBeforeTheWrite_AnswersItsCodeAndWritesNothing(t *testing.T) {
	down := errors.New("dependency down")
	unavailable := errcode.Wrap(errcode.EncryptionUnavailable, "", down)
	cases := []struct {
		name         string
		call         string
		err          error
		confidential bool
		status       int
		code         string
	}{
		{"the transit engine cannot encrypt the response", "Crypto.Encrypt", unavailable, false, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE"},
		{"the transit engine cannot decrypt the stored text", "Crypto.Decrypt", unavailable, false, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE"},
		{"the working-departments read of a confidential item fails", "Tenders.WorkingDepartments", down, true, http.StatusInternalServerError, "INTERNAL_ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringRespondIssued(t, e, map[string]any{"confidential": tc.confidential})
			id := item["id"].(string)
			before := authoringRespondRowOf(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			authoringRespondFailAt(t, e, tc.call, tc.err, func(api *httpAPI) *apiResponse {
				return api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "response"), authoringRespondBody(item, nil))
			}).refused(t, tc.status, tc.code)

			assert.Equal(t, before, authoringRespondRowOf(t, id))
			assert.Equal(t, wrote, writes(), "the failed response leaves no entry and no event")
		})
	}
}

func TestRespondClarificationRoute_StoredTextIsNotJSON_Returns500(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringRespondIssued(t, e, nil)
	id := item["id"].(string)
	sealed, err := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, "clarification_item", uuid.MustParse(id), []byte("not json"))
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE clarification_item SET protected = $2 WHERE id = $1`, uuid.MustParse(id), sealed)
	require.NoError(t, err)
	before := authoringRespondRowOf(t, id)
	writes := tenderWrites(t, e.tender)
	wrote := writes()

	e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "response"), authoringRespondBody(item, nil)).
		refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")

	assert.Equal(t, before, authoringRespondRowOf(t, id))
	assert.Equal(t, wrote, writes())
}

func TestRespondClarificationRoute_ReadAfterTheCommitFails_Returns500(t *testing.T) {
	down := errors.New("database down")
	cases := []struct {
		name string
		// replay answers the same key a second time with the item read failing, after a first answer that succeeded.
		replay bool
	}{
		{"the chain read after the commit fails", false},
		{"the item read of a replayed key fails", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringRespondIssued(t, e, nil)
			id := item["id"].(string)
			var store *authoringRespondStore
			api := authoringRespondAPI(t, e, func(d *svcauth.Deps) { store = &authoringRespondStore{Store: d.Store}; d.Store = store })
			path, key := e.path("clarifications", id, "response"), uuid.NewString()
			body := authoringRespondBody(item, nil)
			send := func() *apiResponse { return api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key) }

			if tc.replay {
				send().ok(t, http.StatusOK)
				store.itemErr = down
			} else {
				store.chainErr = down
			}
			send().refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")

			assert.Equal(t, "responded", authoringRespondRowOf(t, id).State, "the response committed before the read")
			assert.Len(t, authoringRespondFacts(t, e.tender, id), 1)
			assert.Len(t, authoringRespondEvents(t, e.tender), 1)
			store.itemErr, store.chainErr = nil, nil
			again := send().ok(t, http.StatusOK).JSON(t)
			assert.Equal(t, "responded", again["state"], "the key replays once the read works")
			assert.Len(t, authoringRespondFacts(t, e.tender, id), 1, "the replay wrote no second entry")
		})
	}
}

func TestRespondClarificationRoute_ItemWithNoImpactPackageOrVendor_AnswersNulls(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringRespondIssued(t, e, nil)
	id := item["id"].(string)

	got := e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "response"), authoringRespondBody(item, nil)).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, "responded", got["state"])
	assert.Contains(t, got, "impact")
	assert.Nil(t, got["impact"])
	facts := authoringRespondFacts(t, e.tender, id)
	require.Len(t, facts, 1)
	assert.Equal(t, "issued", facts[0]["from_state"])
	assert.Equal(t, "responded", facts[0]["to_state"])
	for _, key := range []string{"impact", "package_id", "vendor_id"} {
		assert.Contains(t, facts[0], key, "the entry names %s", key)
		assert.Nil(t, facts[0][key], "the entry holds null for %s, not an empty string", key)
	}
	events := authoringRespondEvents(t, e.tender)
	require.Len(t, events, 1)
	for _, key := range []string{"impact", "package_id", "vendor_id"} {
		assert.Contains(t, events[0], key, "the event names %s", key)
		assert.Nil(t, events[0][key], "the event holds null for %s, not an empty string", key)
	}
	assert.Equal(t, id, events[0]["clarification_id"])
}

// authoringItemReadFaults makes the dependencies a Register item read goes through fail where a test asks.
type authoringItemReadFaults struct {
	itemErr    error
	chainErr   error
	noChain    bool
	deptsErr   error
	decryptErr error
	deptsCalls atomic.Int32
}

type authoringItemReadStore struct {
	portauth.Store
	f *authoringItemReadFaults
}

func (s *authoringItemReadStore) Clarification(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (authoring.Clarification, error) {
	if s.f.itemErr != nil {
		return authoring.Clarification{}, s.f.itemErr
	}
	return s.Store.Clarification(ctx, tenantID, tenderID, itemID)
}

func (s *authoringItemReadStore) ClarificationChain(ctx context.Context, tenantID, itemID uuid.UUID) ([]authoring.ChainLink, error) {
	if s.f.chainErr != nil {
		return nil, s.f.chainErr
	}
	if s.f.noChain {
		return nil, nil
	}
	return s.Store.ClarificationChain(ctx, tenantID, itemID)
}

type authoringItemReadTenders struct {
	portlc.TenderAccess
	f *authoringItemReadFaults
}

func (s *authoringItemReadTenders) WorkingDepartments(ctx context.Context, tenantID, tenderID uuid.UUID) ([]uuid.UUID, error) {
	s.f.deptsCalls.Add(1)
	if s.f.deptsErr != nil {
		return nil, s.f.deptsErr
	}
	return s.TenderAccess.WorkingDepartments(ctx, tenantID, tenderID)
}

type authoringItemReadCrypto struct {
	port.Encrypter
	f *authoringItemReadFaults
}

func (c *authoringItemReadCrypto) Decrypt(ctx context.Context, tenantID uuid.UUID, items []port.Protected) ([][]byte, error) {
	if c.f.decryptErr != nil {
		return nil, c.f.decryptErr
	}
	return c.Encrypter.Decrypt(ctx, tenantID, items)
}

// authoringItemReadAPI is the router over the services with every faultable dependency wrapped; replace then swaps
// the Tender access beneath the wrapper.
func authoringItemReadAPI(t *testing.T, e *authHTTP, f *authoringItemReadFaults, replace func(d *svcauth.Deps)) *httpAPI {
	t.Helper()
	d := e.deps
	d.Store = &authoringItemReadStore{Store: d.Store, f: f}
	d.Crypto = &authoringItemReadCrypto{Encrypter: d.Crypto, f: f}
	if replace != nil {
		replace(&d)
	}
	d.Tenders = &authoringItemReadTenders{TenderAccess: d.Tenders, f: f}
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))
}

// authoringItemReadRaise raises a company question by the preparator.
func authoringItemReadRaise(t *testing.T, e *authHTTP, extra map[string]any) map[string]any {
	t.Helper()
	body := map[string]any{"kind": "company_question", "question": "Which damages rate applies?", "raised_by_department_id": engDept}
	for k, v := range extra {
		body[k] = v
	}
	return e.api.keyed(e.preparator, http.MethodPost, e.path("clarifications"), body).ok(t, http.StatusCreated).JSON(t)
}

// authoringItemReadOutsider is a caller who reaches the Tender through the Tender/BD department, which does not work
// on it, so that the caller is no insider.
func authoringItemReadOutsider(t *testing.T, e *authHTTP) (identity.Identity, func(d *svcauth.Deps)) {
	t.Helper()
	bd := uuid.New()
	caller := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{bd: identity.LevelPreparator}}
	ctrl := gomock.NewController(t)
	depts := mocks.NewMockSystemDepartments(ctrl)
	depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{TenderBD: bd}, nil).AnyTimes()
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	return caller, func(d *svcauth.Deps) {
		d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, mocks.NewMockGrants(ctrl), store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
	}
}

func TestGetClarificationRoute_StoreReturnsNoChainLinks_AnswersAnEmptyChainArray(t *testing.T) {
	e := newAuthHTTP(t)
	id := authoringItemReadRaise(t, e, nil)["id"].(string)
	api := authoringItemReadAPI(t, e, &authoringItemReadFaults{noChain: true}, nil)

	got := api.do(e.preparator, http.MethodGet, e.path("clarifications", id), nil).ok(t, http.StatusOK)

	assert.Contains(t, string(got.Body), `"chain":[]`)
	assert.Equal(t, []any{}, got.JSON(t)["chain"], "the chain is an empty array, never null")
	assert.Equal(t, id, got.JSON(t)["id"])
}

func TestGetClarificationRoute_UnknownTender_Returns404(t *testing.T) {
	cases := []struct {
		name    string
		foreign bool
	}{
		{"a Tender that does not exist", false},
		{"a Tender of another tenant", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id := authoringItemReadRaise(t, e, nil)["id"].(string)
			tender := uuid.New()
			if tc.foreign {
				_, tender = acceptedTender(t)
			}

			e.api.do(e.id, http.MethodGet, "/api/v1/tenders/"+tender.String()+"/clarifications/"+id, nil).
				refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
		})
	}
}

func TestGetClarificationRoute_ItemOfAnotherTenant_Returns404(t *testing.T) {
	e := newAuthHTTP(t)
	foreign := authoringItemReadRaise(t, newAuthHTTP(t), nil)["id"].(string)
	own := authoringItemReadRaise(t, e, nil)["id"].(string)

	e.api.do(e.id, http.MethodGet, e.path("clarifications", foreign), nil).refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")
	e.api.do(e.id, http.MethodGet, e.path("clarifications", own), nil).ok(t, http.StatusOK)
}

func TestGetClarificationRoute_RestrictedTender_AnswersByTheGrant(t *testing.T) {
	down := errcode.Wrap(errcode.TenderACLUnavailable, "", errors.New("peer down"))
	cases := []struct {
		name     string
		grant    access.Grant
		grantErr error
		status   int
		code     string
	}{
		{name: "no grant", status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "a view grant", grant: access.Grant{Level: access.LevelView}, status: http.StatusOK},
		{name: "the grant check is unavailable", grantErr: down, status: http.StatusServiceUnavailable, code: "TENDER_ACL_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id := authoringItemReadRaise(t, e, nil)["id"].(string)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			ctrl := gomock.NewController(t)
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, gomock.Any()).Return(tc.grant, tc.grantErr)
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			api := authoringItemReadAPI(t, e, &authoringItemReadFaults{}, func(d *svcauth.Deps) {
				d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store), store,
					pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
			})

			got := api.do(e.id, http.MethodGet, e.path("clarifications", id), nil)

			if tc.status == http.StatusOK {
				assert.Equal(t, id, got.ok(t, http.StatusOK).JSON(t)["id"])
				return
			}
			got.refused(t, tc.status, tc.code)
		})
	}
}

func TestGetClarificationRoute_InsiderReadsAConfidentialItem_Returns200(t *testing.T) {
	e := newAuthHTTP(t)
	id := authoringItemReadRaise(t, e, map[string]any{"confidential": true})["id"].(string)

	got := e.api.do(e.preparator, http.MethodGet, e.path("clarifications", id), nil).ok(t, http.StatusOK).JSON(t)

	assert.Equal(t, id, got["id"])
	assert.Equal(t, true, got["confidential"])
	assert.Equal(t, "Which damages rate applies?", got["question"], "the member of a working department reads the full item")
}

func TestGetClarificationRoute_CallerWhoIsNoInsider_ChecksTheDepartmentsOnlyForAConfidentialItem(t *testing.T) {
	cases := []struct {
		name         string
		confidential bool
		status       int
		code         string
		deptsCalls   int32
	}{
		{name: "an item that is not confidential skips the check", status: http.StatusOK},
		{name: "a confidential item makes the check", confidential: true, status: http.StatusNotFound, code: "CLARIFICATION_NOT_FOUND", deptsCalls: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id := authoringItemReadRaise(t, e, map[string]any{"confidential": tc.confidential})["id"].(string)
			caller, tenders := authoringItemReadOutsider(t, e)
			f := &authoringItemReadFaults{}
			api := authoringItemReadAPI(t, e, f, tenders)

			got := api.do(caller, http.MethodGet, e.path("clarifications", id), nil)

			if tc.status == http.StatusOK {
				assert.Equal(t, id, got.ok(t, http.StatusOK).JSON(t)["id"])
			} else {
				got.refused(t, tc.status, tc.code)
			}
			assert.Equal(t, tc.deptsCalls, f.deptsCalls.Load(), "the working departments are read for a confidential item only")
		})
	}
}

func TestGetClarificationRoute_ReadFails_AnswersItsCodeAndNoItem(t *testing.T) {
	down := errors.New("dependency down")
	cases := []struct {
		name         string
		confidential bool
		notJSON      bool
		fail         func(f *authoringItemReadFaults)
		status       int
		code         string
	}{
		{name: "the item lookup fails", fail: func(f *authoringItemReadFaults) { f.itemErr = down },
			status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
		{name: "the working-department lookup of a confidential item fails", confidential: true, fail: func(f *authoringItemReadFaults) { f.deptsErr = down },
			status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
		{name: "the transit engine cannot decrypt the text", fail: func(f *authoringItemReadFaults) {
			f.decryptErr = errcode.Wrap(errcode.EncryptionUnavailable, "", down)
		}, status: http.StatusServiceUnavailable, code: "ENCRYPTION_UNAVAILABLE"},
		{name: "the chain query fails", fail: func(f *authoringItemReadFaults) { f.chainErr = down },
			status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
		{name: "the stored text is not JSON", notJSON: true, fail: func(*authoringItemReadFaults) {},
			status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id := authoringItemReadRaise(t, e, map[string]any{"confidential": tc.confidential})["id"].(string)
			if tc.notJSON {
				sealed, err := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, "clarification_item", uuid.MustParse(id), []byte("not json"))
				require.NoError(t, err)
				_, err = admin(t).Exec(context.Background(), `UPDATE clarification_item SET protected = $2 WHERE id = $1`, uuid.MustParse(id), sealed)
				require.NoError(t, err)
			}
			f := &authoringItemReadFaults{}
			tc.fail(f)
			api := authoringItemReadAPI(t, e, f, nil)

			got := api.do(e.id, http.MethodGet, e.path("clarifications", id), nil)

			got.refused(t, tc.status, tc.code)
			assert.NotContains(t, string(got.Body), "Which damages rate applies?", "no item is written to the body")
			assert.NotContains(t, string(got.Body), `"chain"`)
		})
	}
}

// authoringFollowUpResponded is a company question taken through Issued to Responded through the routes.
func authoringFollowUpResponded(t *testing.T, e *authHTTP, extra map[string]any) map[string]any {
	t.Helper()
	body := map[string]any{"kind": "company_question", "question": "Which damages rate applies?", "raised_by_department_id": engDept}
	for k, v := range extra {
		body[k] = v
	}
	item := e.api.keyed(e.preparator, http.MethodPost, e.path("clarifications"), body).ok(t, http.StatusCreated).JSON(t)
	id := item["id"].(string)
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
	issued := e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "issue"),
		map[string]any{"submission_id": record, "record_version": item["record_version"]}).ok(t, http.StatusOK).JSON(t)
	return e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "response"),
		map[string]any{"response": "Clause 8.7 applies.", "record_version": issued["record_version"]}).ok(t, http.StatusOK).JSON(t)
}

// authoringFollowUpBody is a follow-up of the item, with the fields extra adds or replaces.
func authoringFollowUpBody(item map[string]any, extra map[string]any) map[string]any {
	body := map[string]any{"question": "And the retention?", "raised_by_department_id": engDept, "record_version": item["record_version"]}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

type authoringFollowUpState struct {
	State   string
	Version int64
	Items   int
}

// authoringFollowUpStateOf is the item's stored state and version with the number of items the Tender holds.
func authoringFollowUpStateOf(t *testing.T, e *authHTTP, id string) authoringFollowUpState {
	t.Helper()
	var s authoringFollowUpState
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, record_version,
		(SELECT count(*) FROM clarification_item WHERE tender_id = $2) FROM clarification_item WHERE id = $1`,
		uuid.MustParse(id), e.tender).Scan(&s.State, &s.Version, &s.Items))
	return s
}

// authoringFollowUpMoves counts the entries that moved the item to followed up.
func authoringFollowUpMoves(t *testing.T, e *authHTTP, id string) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM evidence_log WHERE chain_key = $1
		AND entry_type = 'ClarificationMoved' AND payload ->> 'clarification_id' = $2 AND payload ->> 'to_state' = 'followed_up'`,
		e.tender, id).Scan(&n))
	return n
}

// authoringFollowUpAPI is the Authoring routes over the real services of the env, with the dependencies replace swaps.
func authoringFollowUpAPI(t *testing.T, e *authHTTP, replace func(d *svcauth.Deps)) *httpAPI {
	t.Helper()
	d := e.deps
	replace(&d)
	return newHTTPAPI(t, authoringhttp.Routes(authoringhttp.Services{Reads: e.reads, Authoring: svcauth.New(d)}))
}

// authoringFollowUpFailAt sends the request with the named dependency call failing with err and returns its answer. The
// calls ahead of it are failed in turn on the way; each of those is made before the write commits.
func authoringFollowUpFailAt(t *testing.T, e *authHTTP, target string, err error, send func(api *httpAPI) *apiResponse) *apiResponse {
	t.Helper()
	f := newArmedFaults(t)
	f.err = err
	api := authoringFollowUpAPI(t, e, func(d *svcauth.Deps) { *d = faultyAuthoringDeps(f, *d) })
	for call := 1; call <= 20; call++ {
		f.arm(call)
		resp := send(api)
		name, fired := f.result()
		f.arm(0)
		require.True(t, fired, "%s is called before the request ends", target)
		if name == target {
			return resp
		}
	}
	require.FailNow(t, "the request never reached "+target)
	return nil
}

// authoringFollowUpRestrictedAPI is the routes over a Tender access that answers from the given grants and department
// catalogue, for a restricted Tender.
func authoringFollowUpRestrictedAPI(t *testing.T, e *authHTTP, grants *mocks.MockGrants, depts *mocks.MockSystemDepartments) *httpAPI {
	t.Helper()
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	return authoringFollowUpAPI(t, e, func(d *svcauth.Deps) {
		d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
	})
}

// authoringFollowUpBarrierStore holds each read of a clarification until two reads have been made, so that two
// follow-ups both read the item as Responded before either writes.
type authoringFollowUpBarrierStore struct {
	portauth.Store
	mu    sync.Mutex
	reads int
	both  chan struct{}
}

func (s *authoringFollowUpBarrierStore) Clarification(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (authoring.Clarification, error) {
	c, err := s.Store.Clarification(ctx, tenantID, tenderID, itemID)
	s.mu.Lock()
	s.reads++
	if s.reads == 2 {
		close(s.both)
	}
	s.mu.Unlock()
	select {
	case <-s.both:
		return c, err
	case <-time.After(30 * time.Second):
		return c, errors.New("the other follow-up never read the item")
	}
}

func TestFollowUpClarificationRoute_QuestionLength_AcceptsTheBoundAndRefusesOneOver(t *testing.T) {
	cases := []struct {
		name     string
		question string
		status   int
	}{
		{"exactly 20000 characters", strings.Repeat("a", 20000), http.StatusCreated},
		{"20000 characters that are two bytes each", strings.Repeat("é", 20000), http.StatusCreated},
		{"20001 characters", strings.Repeat("a", 20001), http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringFollowUpResponded(t, e, nil)
			id := item["id"].(string)
			before := authoringFollowUpStateOf(t, e, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			got := e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "follow-up"), authoringFollowUpBody(item, map[string]any{"question": tc.question}))

			if tc.status == http.StatusCreated {
				created := got.ok(t, http.StatusCreated).JSON(t)
				assert.Equal(t, tc.question, created["follow_up"].(map[string]any)["question"], "the question is stored whole")
				return
			}
			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			var problem struct {
				ValidationErrors []struct{ Field, Message string } `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(got.Body, &problem))
			require.Len(t, problem.ValidationErrors, 1, "body: %s", got.Body)
			assert.Equal(t, "question", problem.ValidationErrors[0].Field)
			assert.Equal(t, before, authoringFollowUpStateOf(t, e, id))
			assert.Equal(t, wrote, writes(), "a refused follow-up writes no entry and no event")
		})
	}
}

func TestFollowUpClarificationRoute_RacingFollowUps_OneWinsAndOneConflicts(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringFollowUpResponded(t, e, nil)
	id := item["id"].(string)
	barrier := &authoringFollowUpBarrierStore{both: make(chan struct{})}
	api := authoringFollowUpAPI(t, e, func(d *svcauth.Deps) { barrier.Store, d.Store = d.Store, barrier })
	body := authoringFollowUpBody(item, nil)

	answers := make([]*apiResponse, 2)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Go(func() {
			answers[i] = api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "follow-up"), body)
		})
	}
	wg.Wait()

	barrier.mu.Lock()
	reads := barrier.reads
	barrier.mu.Unlock()
	require.GreaterOrEqual(t, reads, 2, "both follow-ups read the item before either wrote")
	var won, lost *apiResponse
	for _, a := range answers {
		if a.Status == http.StatusCreated {
			won = a
		} else {
			lost = a
		}
	}
	require.NotNil(t, won, "one follow-up wins")
	require.NotNil(t, lost, "the other does not")
	assert.Equal(t, "followed_up", won.JSON(t)["previous"].(map[string]any)["state"])
	lost.refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	after := authoringFollowUpStateOf(t, e, id)
	assert.Equal(t, "followed_up", after.State)
	assert.Equal(t, 2, after.Items, "only the winner inserted a follow-up")
	assert.Equal(t, 1, authoringFollowUpMoves(t, e, id), "only the winner moved the item")
}

func TestFollowUpClarificationRoute_CounterpartyItem_Returns409(t *testing.T) {
	cases := []struct {
		name     string
		accepted bool
	}{
		{"an item the counterparty raised, Issued", false},
		{"an item the counterparty raised, Accepted", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := e.api.keyed(e.id, http.MethodPost, e.path("clarifications"), map[string]any{"kind": "counterparty_item", "question": "Bulletin 1."}).
				ok(t, http.StatusCreated).JSON(t)
			id := item["id"].(string)
			if tc.accepted {
				item = e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "acceptance"), map[string]any{"record_version": item["record_version"]}).
					ok(t, http.StatusOK).JSON(t)
			}
			before := authoringFollowUpStateOf(t, e, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "follow-up"), authoringFollowUpBody(item, nil)).
				refused(t, http.StatusConflict, "CLARIFICATION_STATE_CONFLICT")

			assert.Equal(t, before, authoringFollowUpStateOf(t, e, id))
			assert.Equal(t, wrote, writes(), "a refused follow-up writes no entry and no event")
		})
	}
}

func TestFollowUpClarificationRoute_ConfidentialOmitted_FollowsTheEarlierItem(t *testing.T) {
	cases := []struct {
		name     string
		earlier  bool
		extra    map[string]any
		wantFlag bool
	}{
		{"a confidential item with the flag omitted", true, nil, true},
		{"a confidential item with the flag false", true, map[string]any{"confidential": false}, false},
		{"an item that is not confidential with the flag omitted", false, nil, false},
		{"an item that is not confidential with the flag true", false, map[string]any{"confidential": true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringFollowUpResponded(t, e, map[string]any{"confidential": tc.earlier})

			got := e.api.keyed(e.id, http.MethodPost, e.path("clarifications", item["id"].(string), "follow-up"), authoringFollowUpBody(item, tc.extra)).
				ok(t, http.StatusCreated).JSON(t)

			assert.Equal(t, tc.wantFlag, got["follow_up"].(map[string]any)["confidential"])
		})
	}
}

func TestClarificationRoutes_HighestRoundIsTheMaximum_DefaultRoundIsRefusedNamingRound(t *testing.T) {
	const maxRound = 2147483647
	e := newAuthHTTP(t)
	item := authoringFollowUpResponded(t, e, map[string]any{"round": maxRound})
	before := authoringFollowUpStateOf(t, e, item["id"].(string))

	created := e.api.keyed(e.preparator, http.MethodPost, e.path("clarifications"),
		map[string]any{"kind": "company_question", "question": "One more?", "raised_by_department_id": engDept})
	followed := e.api.keyed(e.id, http.MethodPost, e.path("clarifications", item["id"].(string), "follow-up"), authoringFollowUpBody(item, nil))

	created.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Contains(t, string(created.Body), `"field":"round"`)
	followed.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
	assert.Contains(t, string(followed.Body), `"field":"round"`)
	assert.Equal(t, before, authoringFollowUpStateOf(t, e, item["id"].(string)), "a refused follow-up moves nothing and inserts nothing")
}

// authoringClosedStranger is a Tenant Admin, who has standing on any Tender, holds a level in no working department and
// is neither a Tender/BD user nor a Tender Admin.
func authoringClosedStranger(e *authHTTP) identity.Identity {
	return identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Roles: []string{identity.RoleTenantAdmin}}
}

// authoringLinkRows are the Stage and document version ids a Register request may name, with those it may not.
type authoringLinkRows struct {
	stage, version uuid.UUID
	foreign        map[string]uuid.UUID
}

func authoringLinkSetup(t *testing.T, e *authHTTP) authoringLinkRows {
	t.Helper()
	tenant := e.id.TenantID
	sibling := uuid.New()
	require.NoError(t, insertTender(asTenant(tenant), tenantPool(t, postgres.RoleApp), sibling, tenant))
	otherTenant, otherTender := acceptedTender(t)
	return authoringLinkRows{
		stage: insertStage(t, tenant, e.tender, "bid_preparation", false), version: insertDocumentVersion(t, tenant, e.tender),
		foreign: map[string]uuid.UUID{
			"a Stage of another Tender":            insertStage(t, tenant, sibling, "bid_preparation", false),
			"a Stage of another tenant":            insertStage(t, otherTenant, otherTender, "bid_preparation", false),
			"a document version of another Tender": insertDocumentVersion(t, tenant, sibling),
			"a document version of another tenant": insertDocumentVersion(t, otherTenant, otherTender),
			"an unknown id":                        uuid.New(),
		},
	}
}

func authoringLinkItems(t *testing.T, e *authHTTP) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM clarification_item WHERE tender_id = $1`, e.tender).Scan(&n))
	return n
}

func TestCreateClarificationRoute_StageAndSourceVersion_MustBelongToTheTender(t *testing.T) {
	e := newAuthHTTP(t)
	rows := authoringLinkSetup(t, e)
	cases := []struct {
		name    string
		field   string
		counter bool
		id      uuid.UUID
		ok      bool
	}{
		{"the Tender's own Stage", "stage_id", false, rows.stage, true},
		{"the Tender's own document version", "source_document_version_id", true, rows.version, true},
		{"a Stage of another Tender", "stage_id", false, rows.foreign["a Stage of another Tender"], false},
		{"a Stage of another tenant", "stage_id", false, rows.foreign["a Stage of another tenant"], false},
		{"an unknown Stage", "stage_id", false, rows.foreign["an unknown id"], false},
		{"a document version of another Tender", "source_document_version_id", true, rows.foreign["a document version of another Tender"], false},
		{"a document version of another tenant", "source_document_version_id", true, rows.foreign["a document version of another tenant"], false},
		{"an unknown document version", "source_document_version_id", true, rows.foreign["an unknown id"], false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"kind": "company_question", "question": "Q?", "raised_by_department_id": engDept, tc.field: tc.id}
			caller := e.preparator
			if tc.counter {
				body = map[string]any{"kind": "counterparty_item", "question": "Bulletin.", tc.field: tc.id}
				caller = e.id
			}
			before := authoringLinkItems(t, e)

			resp := e.api.keyed(caller, http.MethodPost, e.path("clarifications"), body)

			if tc.ok {
				resp.ok(t, http.StatusCreated)
				assert.Equal(t, before+1, authoringLinkItems(t, e))
				return
			}
			resp.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			assert.Contains(t, string(resp.Body), `"field":"`+tc.field+`"`)
			assert.Equal(t, before, authoringLinkItems(t, e), "nothing is stored")
		})
	}
}

func TestPatchClarificationRoute_Stage_MustBelongToTheTender(t *testing.T) {
	e := newAuthHTTP(t)
	rows := authoringLinkSetup(t, e)
	cases := []struct {
		name string
		id   uuid.UUID
		ok   bool
	}{
		{"the Tender's own Stage", rows.stage, true},
		{"a Stage of another Tender", rows.foreign["a Stage of another Tender"], false},
		{"a Stage of another tenant", rows.foreign["a Stage of another tenant"], false},
		{"an unknown Stage", rows.foreign["an unknown id"], false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := authoringItemReadRaise(t, e, nil)

			resp := e.api.do(e.preparator, http.MethodPatch, e.path("clarifications", item["id"].(string)),
				map[string]any{"record_version": item["record_version"], "stage_id": tc.id})

			if tc.ok {
				assert.Equal(t, tc.id.String(), resp.ok(t, http.StatusOK).JSON(t)["stage_id"])
				return
			}
			resp.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			assert.Contains(t, string(resp.Body), `"field":"stage_id"`)
			after := e.api.do(e.preparator, http.MethodGet, e.path("clarifications", item["id"].(string)), nil).ok(t, http.StatusOK).JSON(t)
			assert.Nil(t, after["stage_id"])
			assert.Equal(t, item["record_version"], after["record_version"])
		})
	}
}

func TestClarificationRoutes_ClosedTender_CallerWithoutTheRoleIsRefusedForItsRoleNotForTheClosedTender(t *testing.T) {
	e := newAuthHTTP(t)
	stranger := authoringClosedStranger(e)
	drafted := authoringItemReadRaise(t, e, nil)
	issued := authoringItemReadRaise(t, e, nil)
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
	issued = e.api.keyed(e.id, http.MethodPost, e.path("clarifications", issued["id"].(string), "issue"),
		map[string]any{"submission_id": record, "record_version": issued["record_version"]}).ok(t, http.StatusOK).JSON(t)
	responded := authoringFollowUpResponded(t, e, nil)
	closeTender(t, e.tender)
	writes := tenderWrites(t, e.tender)
	wrote := writes()
	item := func(m map[string]any, parts ...string) string {
		return e.path(append([]string{"clarifications", m["id"].(string)}, parts...)...)
	}
	cases := []struct {
		name   string
		caller identity.Identity
		method string
		path   string
		body   any
	}{
		{"a counterparty item recorded by a preparator", e.preparator, http.MethodPost, e.path("clarifications"),
			map[string]any{"kind": "counterparty_item", "question": "Bulletin 2."}},
		{"a company question raised by a caller in no working department", stranger, http.MethodPost, e.path("clarifications"),
			map[string]any{"kind": "company_question", "question": "Q?", "raised_by_department_id": engDept}},
		{"a Drafted item edited by a caller outside its department", stranger, http.MethodPatch, item(drafted),
			map[string]any{"record_version": drafted["record_version"], "question": "Edited?"}},
		{"an Issued item assessed by a preparator", e.preparator, http.MethodPatch, item(issued),
			map[string]any{"record_version": issued["record_version"], "impact": "price"}},
		{"a Drafted item discarded by a caller outside its department", stranger, http.MethodDelete,
			item(drafted) + "?record_version=" + fmt.Sprint(drafted["record_version"]), nil},
		{"a Drafted item issued by a preparator", e.preparator, http.MethodPost, item(drafted, "issue"),
			map[string]any{"submission_id": record, "record_version": drafted["record_version"]}},
		{"a response recorded by a preparator", e.preparator, http.MethodPost, item(issued, "response"),
			map[string]any{"response": "R", "record_version": issued["record_version"]}},
		{"an acceptance by a preparator", e.preparator, http.MethodPost, item(responded, "acceptance"),
			map[string]any{"record_version": responded["record_version"]}},
		{"a follow-up by a preparator", e.preparator, http.MethodPost, item(responded, "follow-up"), authoringFollowUpBody(responded, nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e.api.do(tc.caller, tc.method, tc.path, tc.body, "Idempotency-Key", uuid.NewString()).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

			assert.Equal(t, wrote, writes(), "a refused write leaves no entry and no event")
		})
	}
}

func TestDiscardClarificationRoute_ClosedTenderAndConfidentialItemOfAnOutsider_Returns404(t *testing.T) {
	e := newAuthHTTP(t)
	id, version := authoringDiscardDraft(t, e, map[string]any{"confidential": true})
	outsider, api := authoringDiscardOutsider(t, e)
	closeTender(t, e.tender)

	api.do(outsider, http.MethodDelete, authoringDiscardPath(e.tender.String(), id, version), nil).refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")

	rows, _ := authoringDiscardRow(t, id)
	assert.Equal(t, 1, rows)
}

func TestAcceptClarificationRoute_UnknownItemHiddenItemAndClosedTender_AnswerEachOwnRefusal(t *testing.T) {
	e := newAuthHTTP(t)
	open := authoringAcceptMove(t, e, authoringAcceptRaise(t, e, false, nil), "", "responded")
	hidden := authoringAcceptMove(t, e, authoringAcceptRaise(t, e, false, map[string]any{"confidential": true}), "", "responded")
	outsider, outsiderAPI := authoringDiscardOutsider(t, e)
	writes := tenderWrites(t, e.tender)
	wrote := writes()
	accept := func(item map[string]any) string { return e.path("clarifications", item["id"].(string), "acceptance") }

	e.api.keyed(e.id, http.MethodPost, e.path("clarifications", uuid.NewString(), "acceptance"), map[string]any{"record_version": 1}).
		refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")
	outsiderAPI.keyed(outsider, http.MethodPost, accept(hidden), map[string]any{"record_version": hidden["record_version"]}).
		refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")
	closeTender(t, e.tender)
	e.api.keyed(e.id, http.MethodPost, accept(open), map[string]any{"record_version": open["record_version"]}).refused(t, http.StatusConflict, "TENDER_CLOSED")

	assert.Equal(t, wrote, writes(), "a refused acceptance writes no entry and no event")
	state, _ := authoringAcceptRow(t, open["id"].(string))
	assert.Equal(t, "responded", state)
}

// authoringReplayStore holds the first read each request makes of a clarification, or of the highest round, until two
// requests have made one, so that two requests of one key both pass the replay check before either writes.
type authoringReplayStore struct {
	portauth.Store
	mu    sync.Mutex
	reads int
	both  chan struct{}
}

func (s *authoringReplayStore) wait() error {
	s.mu.Lock()
	s.reads++
	if s.reads == 2 {
		close(s.both)
	}
	s.mu.Unlock()
	select {
	case <-s.both:
		return nil
	case <-time.After(30 * time.Second):
		return errors.New("the other request never reached the read")
	}
}

func (s *authoringReplayStore) Clarification(ctx context.Context, tenantID, tenderID, itemID uuid.UUID) (authoring.Clarification, error) {
	c, err := s.Store.Clarification(ctx, tenantID, tenderID, itemID)
	if werr := s.wait(); werr != nil {
		return c, werr
	}
	return c, err
}

func (s *authoringReplayStore) MaxClarificationRound(ctx context.Context, tenantID, tenderID uuid.UUID, packageID *uuid.UUID) (int, error) {
	n, err := s.Store.MaxClarificationRound(ctx, tenantID, tenderID, packageID)
	if werr := s.wait(); werr != nil {
		return n, werr
	}
	return n, err
}

func TestClarificationRoutes_SameKeyRaced_LoserAnswersTheFirstAnswer(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		prepare func(t *testing.T, e *authHTTP) (caller identity.Identity, path string, body any)
	}{
		{"a creation", http.StatusCreated, func(t *testing.T, e *authHTTP) (identity.Identity, string, any) {
			return e.preparator, e.path("clarifications"), map[string]any{"kind": "company_question", "question": "Q?", "raised_by_department_id": engDept}
		}},
		{"an issue", http.StatusOK, func(t *testing.T, e *authHTTP) (identity.Identity, string, any) {
			item := authoringIssueDraft(t, e, nil)
			record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
			return e.id, e.path("clarifications", item["id"].(string), "issue"), map[string]any{"submission_id": record, "record_version": item["record_version"]}
		}},
		{"a response", http.StatusOK, func(t *testing.T, e *authHTTP) (identity.Identity, string, any) {
			item := authoringRespondIssued(t, e, nil)
			return e.id, e.path("clarifications", item["id"].(string), "response"), map[string]any{"response": "R", "record_version": item["record_version"]}
		}},
		{"an acceptance", http.StatusOK, func(t *testing.T, e *authHTTP) (identity.Identity, string, any) {
			item := authoringFollowUpResponded(t, e, nil)
			return e.id, e.path("clarifications", item["id"].(string), "acceptance"), map[string]any{"note": "ok", "record_version": item["record_version"]}
		}},
		{"a follow-up", http.StatusCreated, func(t *testing.T, e *authHTTP) (identity.Identity, string, any) {
			item := authoringFollowUpResponded(t, e, nil)
			return e.id, e.path("clarifications", item["id"].(string), "follow-up"), authoringFollowUpBody(item, nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			caller, path, body := tc.prepare(t, e)
			barrier := &authoringReplayStore{both: make(chan struct{})}
			api := authoringFollowUpAPI(t, e, func(d *svcauth.Deps) { barrier.Store, d.Store = d.Store, barrier })
			key := uuid.NewString()
			before := authoringLinkItems(t, e)

			answers := make([]*apiResponse, 2)
			var wg sync.WaitGroup
			for i := range answers {
				wg.Go(func() { answers[i] = api.do(caller, http.MethodPost, path, body, "Idempotency-Key", key) })
			}
			wg.Wait()

			barrier.mu.Lock()
			reads := barrier.reads
			barrier.mu.Unlock()
			require.GreaterOrEqual(t, reads, 2, "both requests passed the replay check before either wrote")
			first, second := answers[0].ok(t, tc.status), answers[1].ok(t, tc.status)
			assert.Equal(t, first.JSON(t), second.JSON(t), "the loser answers what the winner answered")
			created := 0
			if tc.status == http.StatusCreated {
				created = 1
			}
			assert.Equal(t, before+created, authoringLinkItems(t, e), "the key wrote once")
		})
	}
}

func TestFollowUpClarificationRoute_ClosedTender_Returns409(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringFollowUpResponded(t, e, nil)
	id := item["id"].(string)
	closeTender(t, e.tender)
	before := authoringFollowUpStateOf(t, e, id)
	writes := tenderWrites(t, e.tender)
	wrote := writes()

	e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "follow-up"), authoringFollowUpBody(item, nil)).
		refused(t, http.StatusConflict, "TENDER_CLOSED")

	assert.Equal(t, before, authoringFollowUpStateOf(t, e, id))
	assert.Equal(t, wrote, writes(), "a refused follow-up writes no entry and no event")
}

func TestFollowUpClarificationRoute_CallerWithoutTenderBDRole_Returns403(t *testing.T) {
	cases := []struct {
		name string
		id   func(item map[string]any) string
	}{
		{"an item of the Tender", func(item map[string]any) string { return item["id"].(string) }},
		{"an id that is no item, which the role gate answers before the lookup", func(map[string]any) string { return uuid.NewString() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringFollowUpResponded(t, e, nil)
			own := item["id"].(string)
			before := authoringFollowUpStateOf(t, e, own)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			e.api.keyed(e.preparator, http.MethodPost, e.path("clarifications", tc.id(item), "follow-up"), authoringFollowUpBody(item, nil)).
				refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

			assert.Equal(t, before, authoringFollowUpStateOf(t, e, own))
			assert.Equal(t, wrote, writes(), "a refused follow-up writes no entry and no event")
		})
	}
}

func TestFollowUpClarificationRoute_RestrictedTender_RefusesBeforeAnyWrite(t *testing.T) {
	cases := []struct {
		name   string
		grant  access.Grant
		status int
		code   string
	}{
		{"a view grant", access.Grant{Level: access.LevelView}, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT"},
		{"no grant", access.Grant{}, http.StatusNotFound, "TENDER_NOT_FOUND"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringFollowUpResponded(t, e, nil)
			id := item["id"].(string)
			ctrl := gomock.NewController(t)
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, gomock.Any()).Return(tc.grant, nil)
			api := authoringFollowUpRestrictedAPI(t, e, grants, mocks.NewMockSystemDepartments(ctrl))
			before := authoringFollowUpStateOf(t, e, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "follow-up"), authoringFollowUpBody(item, nil)).refused(t, tc.status, tc.code)

			assert.Equal(t, before, authoringFollowUpStateOf(t, e, id))
			assert.Equal(t, wrote, writes(), "a refused follow-up writes no entry and no event")
		})
	}
}

func TestFollowUpClarificationRoute_AccessLookupUnavailable_Returns503(t *testing.T) {
	down := errors.New("peer down")
	cases := []struct {
		name     string
		nonAdmin bool
		grant    access.Grant
		grantErr error
		deptsErr error
		code     string
	}{
		{name: "the grant check is unavailable", grantErr: errcode.Wrap(errcode.TenderACLUnavailable, "", down), code: "TENDER_ACL_UNAVAILABLE"},
		{name: "an edit grant while the department catalogue fails at the role check", nonAdmin: true, grant: access.Grant{Level: access.LevelEdit},
			deptsErr: errcode.Wrap(errcode.DepartmentsUnavailable, "", down), code: "DEPARTMENTS_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringFollowUpResponded(t, e, nil)
			id := item["id"].(string)
			caller := e.id
			if tc.nonAdmin {
				caller = identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New()}
			}
			ctrl := gomock.NewController(t)
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), caller.TenantID, e.tender, caller.UserID, gomock.Any()).Return(tc.grant, tc.grantErr)
			depts := mocks.NewMockSystemDepartments(ctrl)
			if tc.nonAdmin {
				// The standing check reads the catalogue first and gets an answer; the role check reads it again and fails.
				gomock.InOrder(
					depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{}, nil),
					depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{}, tc.deptsErr),
				)
			}
			api := authoringFollowUpRestrictedAPI(t, e, grants, depts)
			before := authoringFollowUpStateOf(t, e, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			api.keyed(caller, http.MethodPost, e.path("clarifications", id, "follow-up"), authoringFollowUpBody(item, nil)).
				refused(t, http.StatusServiceUnavailable, tc.code)

			assert.Equal(t, before, authoringFollowUpStateOf(t, e, id))
			assert.Equal(t, wrote, writes(), "a refused follow-up writes no entry and no event")
		})
	}
}

func TestFollowUpClarificationRoute_UnknownItem_Returns404(t *testing.T) {
	cases := []struct {
		name string
		// item answers the id the request names, and whether the id is a stored item that must stay as it is.
		item func(t *testing.T, e *authHTTP) (id string, stored bool)
	}{
		{"an id that is not an item", func(*testing.T, *authHTTP) (string, bool) { return uuid.NewString(), false }},
		{"an item of another Tender of the tenant", func(t *testing.T, e *authHTTP) (string, bool) {
			other := uuid.New()
			require.NoError(t, insertTender(asTenant(e.id.TenantID), tenantPool(t, postgres.RoleApp), other, e.id.TenantID))
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'assessing' WHERE id = $1`, other)
			require.NoError(t, err)
			return e.api.keyed(e.id, http.MethodPost, "/api/v1/tenders/"+other.String()+"/clarifications",
				map[string]any{"kind": "counterparty_item", "question": "Bulletin 1."}).ok(t, http.StatusCreated).JSON(t)["id"].(string), true
		}},
		{"an item of another tenant", func(t *testing.T, _ *authHTTP) (string, bool) {
			return authoringFollowUpResponded(t, newAuthHTTP(t), nil)["id"].(string), true
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			id, stored := tc.item(t, e)
			var before string
			if stored {
				before = authoringFollowUpStateOf(t, e, id).State
			}
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "follow-up"), map[string]any{"question": "Q?", "raised_by_department_id": engDept, "record_version": 1}).
				refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")

			if stored {
				assert.Equal(t, before, authoringFollowUpStateOf(t, e, id).State, "a request on this Tender does not follow up an item of another")
			}
			assert.Equal(t, wrote, writes(), "a refused follow-up writes no entry and no event")
		})
	}
}

func TestFollowUpClarificationRoute_CallerOutsideTheWorkingDepartments_ConfidentialItemIsNotFound(t *testing.T) {
	cases := []struct {
		name         string
		confidential bool
		status       int
		code         string
	}{
		{name: "a confidential item", confidential: true, status: http.StatusNotFound, code: "CLARIFICATION_NOT_FOUND"},
		{name: "an item that is not confidential", status: http.StatusCreated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringFollowUpResponded(t, e, map[string]any{"confidential": tc.confidential})
			id := item["id"].(string)
			bd := uuid.New()
			caller := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(), Departments: map[uuid.UUID]identity.Level{bd: identity.LevelPreparator}}
			ctrl := gomock.NewController(t)
			depts := mocks.NewMockSystemDepartments(ctrl)
			depts.EXPECT().Resolve(gomock.Any(), caller.TenantID).Return(access.SystemDepartments{TenderBD: bd}, nil).AnyTimes()
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			api := authoringFollowUpAPI(t, e, func(d *svcauth.Deps) {
				d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, mocks.NewMockGrants(ctrl), store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
			})
			before := authoringFollowUpStateOf(t, e, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			got := api.keyed(caller, http.MethodPost, e.path("clarifications", id, "follow-up"), authoringFollowUpBody(item, nil))

			if tc.status == http.StatusCreated {
				got.ok(t, http.StatusCreated)
				return
			}
			got.refused(t, tc.status, tc.code)
			assert.Equal(t, before, authoringFollowUpStateOf(t, e, id))
			assert.Equal(t, wrote, writes(), "a refused follow-up writes no entry and no event")
		})
	}
}

func TestFollowUpClarificationRoute_TransitEngineUnavailable_Returns503AndWritesNothing(t *testing.T) {
	unavailable := errcode.Wrap(errcode.EncryptionUnavailable, "", errors.New("transit engine down"))
	cases := []struct {
		name string
		call string
	}{
		{"the transit engine cannot decrypt the parent question", "Crypto.Decrypt"},
		{"the transit engine cannot encrypt the new question", "Crypto.Encrypt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringFollowUpResponded(t, e, nil)
			id := item["id"].(string)
			before := authoringFollowUpStateOf(t, e, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			authoringFollowUpFailAt(t, e, tc.call, unavailable, func(api *httpAPI) *apiResponse {
				return api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "follow-up"), authoringFollowUpBody(item, nil))
			}).refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")

			assert.Equal(t, before, authoringFollowUpStateOf(t, e, id), "the parent stays Responded and no follow-up exists")
			assert.Equal(t, wrote, writes(), "the failed follow-up leaves no entry and no event")
		})
	}
}

func TestFollowUpClarificationRoute_ReadFailsBeforeTheWrite_Returns500AndWritesNothing(t *testing.T) {
	down := errors.New("database down")
	cases := []struct {
		name         string
		call         string
		confidential bool
		notJSON      bool
	}{
		{name: "the Tender load fails", call: "Tenders.Load"},
		{name: "the item read fails", call: "Store.Clarification"},
		{name: "the working-department read of a confidential parent fails", call: "Tenders.WorkingDepartments", confidential: true},
		{name: "the working-department read of the raising department fails", call: "Tenders.WorkingDepartments"},
		{name: "the highest-round read fails", call: "Store.MaxClarificationRound"},
		{name: "the stored text of the parent is not JSON", notJSON: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringFollowUpResponded(t, e, map[string]any{"confidential": tc.confidential})
			id := item["id"].(string)
			if tc.notJSON {
				sealed, err := openCrypto{}.Encrypt(context.Background(), e.id.TenantID, "clarification_item", uuid.MustParse(id), []byte("not json"))
				require.NoError(t, err)
				_, err = admin(t).Exec(context.Background(), `UPDATE clarification_item SET protected = $2 WHERE id = $1`, uuid.MustParse(id), sealed)
				require.NoError(t, err)
			}
			before := authoringFollowUpStateOf(t, e, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()
			send := func(api *httpAPI) *apiResponse {
				return api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "follow-up"), authoringFollowUpBody(item, nil))
			}

			var got *apiResponse
			if tc.notJSON {
				got = send(e.api)
			} else {
				got = authoringFollowUpFailAt(t, e, tc.call, down, send)
			}

			got.refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
			assert.Equal(t, before, authoringFollowUpStateOf(t, e, id))
			assert.Equal(t, wrote, writes(), "the failed follow-up leaves no entry and no event")
		})
	}
}

// authoringPatchStored is the columns of an item that a patch can change, as the table holds them.
type authoringPatchStored struct {
	State                                     string
	Version                                   int64
	Confidential                              bool
	Reference, Impact, Package, Vendor, Stage *string
}

func authoringPatchRow(t *testing.T, id string) authoringPatchStored {
	t.Helper()
	var s authoringPatchStored
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text, record_version, confidential, reference, impact::text,
		package_id::text, vendor_id::text, stage_id::text FROM clarification_item WHERE id = $1`, uuid.MustParse(id)).
		Scan(&s.State, &s.Version, &s.Confidential, &s.Reference, &s.Impact, &s.Package, &s.Vendor, &s.Stage))
	return s
}

// authoringPatchFixture inserts a Package of the env's Tender, a vendor of its tenant and a Stage of the Tender.
func authoringPatchFixture(t *testing.T, e *authHTTP) (pkg, vendor, stage uuid.UUID) {
	t.Helper()
	pkg, vendor = uuid.New(), uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
		VALUES ($1, $2, $3, 1, 'Steelwork', $4)`, pkg, e.id.TenantID, e.tender, engDept)
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `INSERT INTO vendor_copy (id, tenant_id, name, source_version, restore_epoch)
		VALUES ($1, $2, 'Acme Steel', 1, 1)`, vendor, e.id.TenantID)
	require.NoError(t, err)
	return pkg, vendor, insertStage(t, e.id.TenantID, e.tender, "generic", false)
}

// authoringPatchSecondTender inserts another Tender of the same tenant and returns a Package of it.
func authoringPatchSecondTender(t *testing.T, e *authHTTP) uuid.UUID {
	t.Helper()
	var tender uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at)
		VALUES (gen_random_uuid(), $1, 'Second works', now()) RETURNING id`, e.id.TenantID).Scan(&tender))
	pkg := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO package (id, tenant_id, tender_id, ordinal, name, owning_department_id)
		VALUES ($1, $2, $3, 1, 'Roofing', $4)`, pkg, e.id.TenantID, tender, engDept)
	require.NoError(t, err)
	return pkg
}

// authoringPatchProblemFields is each validation error of a problem as "field message".
func authoringPatchProblemFields(t *testing.T, r *apiResponse) []string {
	t.Helper()
	var problem struct {
		ValidationErrors []struct{ Field, Message string } `json:"validationErrors"`
	}
	require.NoError(t, json.Unmarshal(r.Body, &problem))
	var out []string
	for _, f := range problem.ValidationErrors {
		out = append(out, f.Field+" "+f.Message)
	}
	return out
}

func TestPatchClarificationRoute_OnlyRecordVersion_Returns200AndChangesNoField(t *testing.T) {
	e := newAuthHTTP(t)
	pkg, vendor, stage := authoringPatchFixture(t, e)
	item := authoringIssueDraft(t, e, map[string]any{"package_id": pkg, "vendor_id": vendor, "stage_id": stage, "reference": "RFI-1", "confidential": true})
	id := item["id"].(string)
	before := authoringPatchRow(t, id)

	got := e.api.do(e.preparator, http.MethodPatch, e.path("clarifications", id), map[string]any{"record_version": item["record_version"]}).
		ok(t, http.StatusOK).JSON(t)

	after := authoringPatchRow(t, id)
	before.Version, after.Version = 0, 0
	assert.Equal(t, before, after, "no column changed")
	delete(item, "record_version")
	delete(got, "record_version")
	assert.Equal(t, item, got, "the item answers as it was")
}

func TestPatchClarificationRoute_InvalidBody_Returns400NamingEachField(t *testing.T) {
	cases := []struct {
		name   string
		body   func(rv any) map[string]any
		fields []string
	}{
		{"an empty question", func(rv any) map[string]any {
			return map[string]any{"record_version": rv, "question": ""}
		}, []string{"question is required"}},
		{"an empty reference", func(rv any) map[string]any {
			return map[string]any{"record_version": rv, "reference": ""}
		}, []string{"reference is required"}},
		{"no record version, an empty question, a reference of 201 characters and an unknown impact", func(any) map[string]any {
			return map[string]any{"question": "", "reference": strings.Repeat("r", 201), "impact": "x"}
		}, []string{"record_version is required", "question is required", "reference", "impact is not an allowed value"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringIssueDraft(t, e, map[string]any{"reference": "RFI-1"})
			id := item["id"].(string)
			before := authoringPatchRow(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			got := e.api.do(e.preparator, http.MethodPatch, e.path("clarifications", id), tc.body(item["record_version"]))

			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			fields := authoringPatchProblemFields(t, got)
			require.Len(t, fields, len(tc.fields), "body: %s", got.Body)
			for i, want := range tc.fields {
				assert.Contains(t, fields[i], want, "body: %s", got.Body)
			}
			assert.Equal(t, before, authoringPatchRow(t, id))
			assert.Equal(t, wrote, writes())
		})
	}
}

func TestPatchClarificationRoute_PackageNotOfTheTender_Returns400(t *testing.T) {
	cases := []struct {
		name    string
		foreign func(t *testing.T, e *authHTTP) uuid.UUID
	}{
		{"an id that is no Package", func(*testing.T, *authHTTP) uuid.UUID { return uuid.New() }},
		{"a Package of another Tender of the tenant", func(t *testing.T, e *authHTTP) uuid.UUID {
			return authoringPatchSecondTender(t, e)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringIssueDraft(t, e, nil)
			id := item["id"].(string)
			foreign := tc.foreign(t, e)
			before := authoringPatchRow(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			got := e.api.do(e.preparator, http.MethodPatch, e.path("clarifications", id),
				map[string]any{"record_version": item["record_version"], "package_id": foreign})

			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			assert.Equal(t, []string{"package_id is not a Package of the Tender"}, authoringPatchProblemFields(t, got), "body: %s", got.Body)
			assert.Equal(t, before, authoringPatchRow(t, id), "the item keeps its Package")
			assert.Equal(t, wrote, writes())
		})
	}
}

func TestPatchClarificationRoute_VendorUnknownToTheTenant_Returns404(t *testing.T) {
	cases := []struct {
		name   string
		vendor func(t *testing.T, e *authHTTP) uuid.UUID
	}{
		{"an id that is no vendor", func(*testing.T, *authHTTP) uuid.UUID { return uuid.New() }},
		{"a vendor of another tenant", func(t *testing.T, _ *authHTTP) uuid.UUID {
			vendor := uuid.New()
			_, err := admin(t).Exec(context.Background(), `INSERT INTO vendor_copy (id, tenant_id, name, source_version, restore_epoch)
				VALUES ($1, $2, 'Other tenant steel', 1, 1)`, vendor, uuid.New())
			require.NoError(t, err)
			return vendor
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			pkg, _, _ := authoringPatchFixture(t, e)
			item := authoringIssueDraft(t, e, nil)
			id := item["id"].(string)
			vendor := tc.vendor(t, e)
			before := authoringPatchRow(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			got := e.api.do(e.preparator, http.MethodPatch, e.path("clarifications", id),
				map[string]any{"record_version": item["record_version"], "package_id": pkg, "vendor_id": vendor})

			got.refused(t, http.StatusNotFound, "VENDOR_NOT_FOUND")
			assert.Equal(t, before, authoringPatchRow(t, id), "the item keeps its Package and vendor")
			assert.Equal(t, wrote, writes())
		})
	}
}

func TestPatchClarificationRoute_AssessByCallerWithoutTenderBDRole_Returns403(t *testing.T) {
	cases := []struct {
		name  string
		state string
		item  func(t *testing.T, e *authHTTP) map[string]any
	}{
		{"an issued item", "issued", func(t *testing.T, e *authHTTP) map[string]any { return authoringRespondIssued(t, e, nil) }},
		{"a responded item", "responded", func(t *testing.T, e *authHTTP) map[string]any {
			item := authoringRespondIssued(t, e, nil)
			return e.api.keyed(e.id, http.MethodPost, e.path("clarifications", item["id"].(string), "response"), authoringRespondBody(item, nil)).
				ok(t, http.StatusOK).JSON(t)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := tc.item(t, e)
			id := item["id"].(string)
			require.Equal(t, tc.state, item["state"])
			before := authoringPatchRow(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			e.api.do(e.preparator, http.MethodPatch, e.path("clarifications", id), map[string]any{"record_version": item["record_version"], "impact": "price"}).
				refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

			assert.Equal(t, before, authoringPatchRow(t, id), "the item is not assessed")
			assert.Equal(t, wrote, writes())
		})
	}
}

func TestPatchClarificationRoute_CallerOutsideTheWorkingDepartments_ConfidentialItemIsNotFound(t *testing.T) {
	cases := []struct {
		name         string
		confidential bool
		status       int
		code         string
	}{
		{name: "a confidential item", confidential: true, status: http.StatusNotFound, code: "CLARIFICATION_NOT_FOUND"},
		{name: "an item that is not confidential", status: http.StatusForbidden, code: "ROLE_INSUFFICIENT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringIssueDraft(t, e, map[string]any{"confidential": tc.confidential})
			id := item["id"].(string)
			caller, api := authoringDiscardOutsider(t, e)
			before := authoringPatchRow(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			api.do(caller, http.MethodPatch, e.path("clarifications", id), map[string]any{"record_version": item["record_version"], "reference": "RFI-9"}).
				refused(t, tc.status, tc.code)

			assert.Equal(t, before, authoringPatchRow(t, id), "the item is unchanged")
			assert.Equal(t, wrote, writes())
		})
	}
}

func TestPatchClarificationRoute_RestrictedTender_RefusesBeforeAnyWrite(t *testing.T) {
	cases := []struct {
		name   string
		grant  access.Grant
		status int
		code   string
	}{
		{name: "a grant below edit", grant: access.Grant{Level: access.LevelView}, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringIssueDraft(t, e, nil)
			id := item["id"].(string)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			ctrl := gomock.NewController(t)
			grants := mocks.NewMockGrants(ctrl)
			grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, gomock.Any()).Return(tc.grant, nil)
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			api := authoringDiscardAPI(t, e, func(d *svcauth.Deps) {
				d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
			})
			before := authoringPatchRow(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			api.do(e.id, http.MethodPatch, e.path("clarifications", id), map[string]any{"record_version": item["record_version"], "reference": "RFI-9"}).
				refused(t, tc.status, tc.code)

			assert.Equal(t, before, authoringPatchRow(t, id), "the item is unchanged")
			assert.Equal(t, wrote, writes())
		})
	}
}

func TestPatchClarificationRoute_ClosedTender_Returns409(t *testing.T) {
	cases := []struct {
		name  string
		close func(t *testing.T, tender uuid.UUID)
	}{
		{"a declined Tender", closeTender},
		{"a lapsed Tender", func(t *testing.T, tender uuid.UUID) {
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'lapsed' WHERE id = $1`, tender)
			require.NoError(t, err)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item := authoringIssueDraft(t, e, nil)
			id := item["id"].(string)
			tc.close(t, e.tender)
			before := authoringPatchRow(t, id)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			e.api.do(e.id, http.MethodPatch, e.path("clarifications", id), map[string]any{"record_version": item["record_version"], "reference": "RFI-9"}).
				refused(t, http.StatusConflict, "TENDER_CLOSED")

			assert.Equal(t, before, authoringPatchRow(t, id), "the item is unchanged")
			assert.Equal(t, wrote, writes())
		})
	}
}

func TestPatchClarificationRoute_RacingPatches_OneWinsAndOneConflicts(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringIssueDraft(t, e, nil)
	id := item["id"].(string)
	barrier := &authoringIssueBarrierStore{both: make(chan struct{})}
	api := authoringIssueAPI(t, e, func(d *svcauth.Deps) { barrier.Store, d.Store = d.Store, barrier })
	refs := []string{"RFI-A", "RFI-B"}

	answers := make([]*apiResponse, len(refs))
	var wg sync.WaitGroup
	for i := range refs {
		wg.Go(func() {
			answers[i] = api.do(e.preparator, http.MethodPatch, e.path("clarifications", id),
				map[string]any{"record_version": item["record_version"], "reference": refs[i]})
		})
	}
	wg.Wait()

	barrier.mu.Lock()
	reads := barrier.reads
	barrier.mu.Unlock()
	require.GreaterOrEqual(t, reads, 2, "both patches read the item before either wrote")
	winner := -1
	for i, a := range answers {
		if a.Status == http.StatusOK {
			require.Equal(t, -1, winner, "one patch wins")
			winner = i
		}
	}
	require.NotEqual(t, -1, winner, "one patch wins")
	answers[1-winner].refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")
	stored := authoringPatchRow(t, id)
	require.NotNil(t, stored.Reference)
	assert.Equal(t, refs[winner], *stored.Reference, "only the winner's edit is stored")
}

// authoringCreateItems is how many Register items the Tender holds.
func authoringCreateItems(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM clarification_item WHERE tender_id = $1`, tender).Scan(&n))
	return n
}

func TestCreateClarificationRoute_QuestionLength_AcceptsTheBoundAndRefusesOneOver(t *testing.T) {
	cases := []struct {
		name     string
		question string
		status   int
	}{
		{"exactly 20000 characters", authoringRespondText(20000, "a"), http.StatusCreated},
		{"20000 characters that are two bytes each", authoringRespondText(20000, "é"), http.StatusCreated},
		{"20001 characters", authoringRespondText(20001, "a"), http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			writes := tenderWrites(t, e.tender)
			wrote := writes()

			got := e.api.keyed(e.preparator, http.MethodPost, e.path("clarifications"),
				map[string]any{"kind": "company_question", "question": tc.question, "raised_by_department_id": engDept})

			if tc.status == http.StatusCreated {
				assert.Equal(t, tc.question, got.ok(t, http.StatusCreated).JSON(t)["question"], "the question is stored whole")
				assert.Equal(t, 1, authoringCreateItems(t, e.tender))
				return
			}
			got.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			var problem struct {
				ValidationErrors []struct{ Field, Message string } `json:"validationErrors"`
			}
			require.NoError(t, json.Unmarshal(got.Body, &problem))
			require.Len(t, problem.ValidationErrors, 1, "body: %s", got.Body)
			assert.Equal(t, "question", problem.ValidationErrors[0].Field)
			assert.Zero(t, authoringCreateItems(t, e.tender), "a refused question stores no item")
			assert.Equal(t, wrote, writes(), "a refused question writes no entry and no event")
		})
	}
}

func TestCreateClarificationRoute_CounterpartyItemByCallerWithoutTenderBDRole_Returns403(t *testing.T) {
	e := newAuthHTTP(t)
	writes := tenderWrites(t, e.tender)
	wrote := writes()

	e.api.keyed(e.preparator, http.MethodPost, e.path("clarifications"), map[string]any{"kind": "counterparty_item", "question": "Bulletin 1."}).
		refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")

	assert.Zero(t, authoringCreateItems(t, e.tender), "a refused item stores nothing")
	assert.Equal(t, wrote, writes(), "a refused item writes no entry and no event")
}

func TestCreateClarificationRoute_RestrictedTenderWithAViewGrantOnly_Returns403(t *testing.T) {
	e := newAuthHTTP(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), e.id.TenantID, e.tender, e.id.UserID, gomock.Any()).Return(access.Grant{Level: access.LevelView}, nil)
	store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
	api := authoringIssueAPI(t, e, func(d *svcauth.Deps) {
		d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(mocks.NewMockSystemDepartments(ctrl), grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), e.writes, openCrypto{}))
	})
	writes := tenderWrites(t, e.tender)
	wrote := writes()

	api.keyed(e.id, http.MethodPost, e.path("clarifications"), map[string]any{"kind": "counterparty_item", "question": "Bulletin 1."}).
		refused(t, http.StatusForbidden, "GRANT_LEVEL_INSUFFICIENT")

	assert.Zero(t, authoringCreateItems(t, e.tender))
	assert.Equal(t, wrote, writes(), "a refused item writes no entry and no event")
}

func TestPatchClarificationRoute_LinkFieldsGivenAsNull_Return200AndKeepTheStoredLinks(t *testing.T) {
	for _, field := range []string{"package_id", "vendor_id", "stage_id"} {
		t.Run(field, func(t *testing.T) {
			e := newAuthHTTP(t)
			pkg, vendor, stage := authoringPatchFixture(t, e)
			item := authoringIssueDraft(t, e, map[string]any{"package_id": pkg, "vendor_id": vendor, "stage_id": stage})
			id := item["id"].(string)
			before := authoringPatchRow(t, id)

			got := e.api.do(e.preparator, http.MethodPatch, e.path("clarifications", id),
				map[string]any{"record_version": item["record_version"], field: nil}).ok(t, http.StatusOK).JSON(t)

			after := authoringPatchRow(t, id)
			before.Version, after.Version = 0, 0
			assert.Equal(t, before, after, "a null field leaves the stored link as it was")
			assert.Equal(t, item[field], got[field])
			assert.NotNil(t, got[field])
		})
	}
}

func TestAcceptClarificationRoute_StaleRecordVersion_Returns409AndWritesNothing(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringAcceptMove(t, e, authoringAcceptRaise(t, e, false, nil), "", "responded")
	id := item["id"].(string)
	stateBefore, versionBefore := authoringAcceptRow(t, id)
	writes := tenderWrites(t, e.tender)
	wrote := writes()

	e.api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "acceptance"), map[string]any{"note": "Agreed.", "record_version": versionBefore - 1}).
		refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")

	state, version := authoringAcceptRow(t, id)
	assert.Equal(t, stateBefore, state)
	assert.Equal(t, versionBefore, version)
	assert.Equal(t, wrote, writes(), "no entry and no event follow a stale acceptance")
}

func TestCreateClarificationRoute_ReplayAfterTheCallerLostAccessToTheTender_Returns404AndNamesNoItem(t *testing.T) {
	e := newAuthHTTP(t)
	body := map[string]any{"kind": "company_question", "question": "Which damages rate applies?", "raised_by_department_id": engDept}
	key := uuid.NewString()
	e.api.do(e.preparator, http.MethodPost, e.path("clarifications"), body, "Idempotency-Key", key).ok(t, http.StatusCreated)
	api := authoringResolveRestrictedAPI(t, e, e.preparator, access.Grant{})

	resp := api.do(e.preparator, http.MethodPost, e.path("clarifications"), body, "Idempotency-Key", key)

	resp.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.NotContains(t, string(resp.Body), "damages", "a refused replay names no item text")
}

func TestFollowUpClarificationRoute_ReplayAfterTheCallerLostAccessToTheTender_Returns404AndNamesNoItem(t *testing.T) {
	e := newAuthHTTP(t)
	root := authoringFollowUpResponded(t, e, nil)
	path := e.path("clarifications", root["id"].(string), "follow-up")
	body := authoringFollowUpBody(root, map[string]any{"question": "And the retention percentage?"})
	key := uuid.NewString()
	e.api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusCreated)
	api := authoringResolveRestrictedAPI(t, e, e.id, access.Grant{})

	resp := api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key)

	resp.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.NotContains(t, string(resp.Body), "retention", "a refused replay names no item text")
}

// authoringLifeFacts are the facts of the ClarificationMoved entries of one item, in chain order.
func authoringLifeFacts(t *testing.T, tender uuid.UUID, item string) []map[string]any {
	t.Helper()
	return authoringIssueJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'ClarificationMoved'
		AND payload ->> 'clarification_id' = $2 ORDER BY seq`, tender, item)
}

func TestClarificationRoutes_EachStepRecordsItsFactsAndEventAndARepeatedKeyWritesNothing(t *testing.T) {
	e := newAuthHTTP(t)
	pkg, vendor, stage := authoringPatchFixture(t, e)
	writes := tenderWrites(t, e.tender)

	create := map[string]any{"kind": "company_question", "question": "Which damages rate applies?", "raised_by_department_id": engDept,
		"package_id": pkg, "vendor_id": vendor, "stage_id": stage}
	createKey := uuid.NewString()
	send := func() *apiResponse {
		return e.api.do(e.preparator, http.MethodPost, e.path("clarifications"), create, "Idempotency-Key", createKey)
	}
	item := send().ok(t, http.StatusCreated).JSON(t)
	id, author := item["id"].(string), e.preparator.UserID.String()
	wrote := writes()
	assert.Equal(t, id, send().ok(t, http.StatusCreated).JSON(t)["id"])
	assert.Equal(t, wrote, writes(), "a repeated create writes nothing")

	g := authoringDiscardGap(t, e, "drawings")
	authoringDiscardAwait(t, e, g, id)

	other := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO tender (id, tenant_id, title, received_at) VALUES ($1, $2, 'Second works', now())`,
		other, e.id.TenantID)
	require.NoError(t, err)
	issue := e.path("clarifications", id, "issue")
	record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
	issueBody := map[string]any{"submission_id": record, "record_version": item["record_version"]}
	wrote = writes()
	e.api.keyed(e.preparator, http.MethodPost, issue, issueBody).refused(t, http.StatusForbidden, "ROLE_INSUFFICIENT")
	e.api.keyed(e.id, http.MethodPost, issue, map[string]any{"record_version": item["record_version"],
		"submission_id": insertSubmission(t, e.id.TenantID, other, "clarification", harnessClock)}).
		refused(t, http.StatusConflict, "SUBMISSION_RECORD_MISMATCH")
	assert.Equal(t, wrote, writes())

	issueKey := uuid.NewString()
	issued := e.api.do(e.id, http.MethodPost, issue, issueBody, "Idempotency-Key", issueKey).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, "issued", issued["state"])
	assert.Equal(t, record.String(), issued["issued_in_submission_id"])
	sent, err := time.Parse(time.RFC3339Nano, issued["issued_at"].(string))
	require.NoError(t, err)
	assert.WithinDuration(t, harnessClock, sent, time.Millisecond, "the item was issued when the record was sent")
	wrote = writes()
	again := e.api.do(e.id, http.MethodPost, issue, issueBody, "Idempotency-Key", issueKey).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, issued["record_version"], again["record_version"])
	assert.Equal(t, wrote, writes(), "a repeated issue writes nothing")

	events := authoringIssueEvents(t, e.tender)
	require.Len(t, events, 1)
	assert.Subset(t, events[0], map[string]any{"tender_id": e.tender.String(), "clarification_id": id, "direction": "company", "round": 1.0,
		"package_id": pkg.String(), "vendor_id": vendor.String(), "submission_id": record.String(), "late": false, "confidential": false})
	assert.NotEmpty(t, events[0]["occurred_at"])

	// The waiting gap's term is now present, so the response closes it.
	e.deps.Terms.(*fixedTerms).present = []uuid.UUID{g.ID}
	response := e.path("clarifications", id, "response")
	responseKey := uuid.NewString()
	assessedIssued := e.api.keyed(e.id, http.MethodPatch, e.path("clarifications", id), map[string]any{"record_version": issued["record_version"],
		"impact": "scope"}).ok(t, http.StatusOK).JSON(t)
	responseBody := map[string]any{"response": "Clause 8.7 applies.", "record_version": assessedIssued["record_version"]}
	before := time.Now().Add(-time.Second)
	responded := e.api.do(e.id, http.MethodPost, response, responseBody, "Idempotency-Key", responseKey).ok(t, http.StatusOK).JSON(t)
	at, err := time.Parse(time.RFC3339Nano, responded["responded_at"].(string))
	require.NoError(t, err)
	assert.WithinRange(t, at, before, time.Now().Add(time.Second), "an omitted responded_at is the service's time")
	assert.Equal(t, "scope", responded["impact"], "an omitted impact keeps the item's")
	wrote = writes()
	e.api.do(e.id, http.MethodPost, response, responseBody, "Idempotency-Key", responseKey).ok(t, http.StatusOK)
	assert.Equal(t, wrote, writes(), "a repeated response writes nothing")
	closed := authoringIssueJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'GapClosed'
		AND payload ->> 'gap_id' = $2`, e.tender, g.ID.String())
	require.Len(t, closed, 1)
	assert.Nil(t, closed[0]["closed_by"])
	assert.Nil(t, closed[0]["assumption_hash"])
	resolved := authoringIssueJSONRows(t, `SELECT (payload::jsonb -> 'data')::text FROM outbox_events WHERE ordering_key = $1
		AND event_type = 'TenderGapResolved'`, e.tender.String())
	require.Len(t, resolved, 1)
	assert.Subset(t, resolved[0], map[string]any{"tender_id": e.tender.String(), "gap_id": g.ID.String(), "resolution": "re_extracted",
		"subject_key": "drawings", "closed_by": nil})

	e.api.keyed(e.id, http.MethodPatch, e.path("clarifications", id), map[string]any{"record_version": responded["record_version"],
		"impact": "price", "reference": "CL-7"}).ok(t, http.StatusOK)
	assessed := e.api.do(e.id, http.MethodGet, e.path("clarifications", id), nil).ok(t, http.StatusOK).JSON(t)
	assert.Subset(t, assessed, map[string]any{"state": "responded", "impact": "price", "reference": "CL-7"})

	// An item of the same Package in a later round: the follow-up's round follows the highest, not the parent's.
	e.api.keyed(e.preparator, http.MethodPost, e.path("clarifications"), map[string]any{"kind": "company_question", "question": "Round three?",
		"raised_by_department_id": engDept, "package_id": pkg, "round": 3}).ok(t, http.StatusCreated)
	followUp := e.path("clarifications", id, "follow-up")
	followKey := uuid.NewString()
	followBody := map[string]any{"question": "Is the cap 10%?", "raised_by_department_id": engDept, "record_version": assessed["record_version"]}
	pair := e.api.do(e.id, http.MethodPost, followUp, followBody, "Idempotency-Key", followKey).ok(t, http.StatusCreated).JSON(t)
	next := pair["follow_up"].(map[string]any)
	assert.Subset(t, next, map[string]any{"state": "drafted", "parent_item_id": id, "round": 4.0, "package_id": pkg.String(),
		"vendor_id": vendor.String(), "stage_id": stage.String(), "from_counterparty": false, "raised_by_department_id": engDept.String(),
		"impact": nil, "reference": nil})
	var sealed string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT protected FROM clarification_item WHERE id = $1`,
		uuid.MustParse(next["id"].(string))).Scan(&sealed))
	assert.NotContains(t, sealed, "cap 10%")
	wrote = writes()
	e.api.do(e.id, http.MethodPost, e.path("clarifications", next["id"].(string), "follow-up"), followBody, "Idempotency-Key", followKey).
		refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
	assert.Equal(t, wrote, writes())

	bd := e.id.UserID.String()
	facts := authoringLifeFacts(t, e.tender, id)
	require.Len(t, facts, 4)
	assert.Subset(t, facts[0], map[string]any{"from_state": nil, "to_state": "drafted", "actor_id": author, "parent_item_id": nil,
		"impact": nil, "submission_id": nil, "package_id": pkg.String(), "vendor_id": vendor.String(), "from_counterparty": false})
	assert.Subset(t, facts[1], map[string]any{"from_state": "drafted", "to_state": "issued", "actor_id": bd, "submission_id": record.String(),
		"late": false, "impact": nil, "round": 1.0})
	assert.Subset(t, facts[2], map[string]any{"from_state": "issued", "to_state": "responded", "actor_id": bd})
	assert.Subset(t, facts[3], map[string]any{"from_state": "responded", "to_state": "followed_up", "actor_id": bd})
	nextFacts := authoringLifeFacts(t, e.tender, next["id"].(string))
	require.Len(t, nextFacts, 1)
	assert.Subset(t, nextFacts[0], map[string]any{"from_state": nil, "to_state": "drafted", "actor_id": bd, "parent_item_id": id})
}

func TestClarificationRoutes_CounterpartyItemIsRecordedIssuedWithItsEvent(t *testing.T) {
	e := newAuthHTTP(t)

	item := e.api.keyed(e.id, http.MethodPost, e.path("clarifications"), map[string]any{"kind": "counterparty_item", "question": "Bulletin 1."}).
		ok(t, http.StatusCreated).JSON(t)

	assert.Equal(t, "issued", item["state"])
	assert.NotEmpty(t, item["issued_at"])
	events := authoringIssueEvents(t, e.tender)
	require.Len(t, events, 1)
	assert.Subset(t, events[0], map[string]any{"clarification_id": item["id"], "direction": "counterparty", "late": false,
		"package_id": nil, "vendor_id": nil, "submission_id": nil})
	facts := authoringLifeFacts(t, e.tender, item["id"].(string))
	require.Len(t, facts, 1)
	assert.Subset(t, facts[0], map[string]any{"from_state": nil, "to_state": "issued", "actor_id": e.id.UserID.String()})
}

// A gap that another writer changes between the response's read of it and its close rolls the whole response back.
func TestRespondClarificationRoute_AWaitingGapChangedMeanwhileRollsTheResponseBack(t *testing.T) {
	e := newAuthHTTP(t)
	item := authoringRespondIssued(t, e, nil)
	id := item["id"].(string)
	g := authoringDiscardGap(t, e, "drawings")
	authoringDiscardAwait(t, e, g, id)
	e.deps.Terms.(*fixedTerms).present = []uuid.UUID{g.ID}
	store := &authoringRacedGapStore{Store: e.deps.Store, t: t, admin: admin(t)}
	api := authoringRespondAPI(t, e, func(d *svcauth.Deps) { d.Store = store })
	before := authoringRespondRowOf(t, id)

	api.keyed(e.id, http.MethodPost, e.path("clarifications", id, "response"), authoringRespondBody(item, nil)).
		refused(t, http.StatusConflict, "OPTIMISTIC_LOCK_CONFLICT")

	require.True(t, store.raced.Load(), "the gap changed between the read and the close")
	assert.Equal(t, before, authoringRespondRowOf(t, id))
	assert.Empty(t, authoringRespondFacts(t, e.tender, id))
	assert.Empty(t, authoringRespondEvents(t, e.tender))
}

// A completed key answers only a caller who may still read the confidential item it names (§10.3 rule 8).
func TestClarificationReplaysByACallerNoLongerAmongTheInsiders_NameNoConfidentialItem(t *testing.T) {
	cases := []struct {
		name, action string
		status       int
		setUp        func(t *testing.T, e *authHTTP) (map[string]any, map[string]any)
	}{
		{"issue", "issue", http.StatusOK, func(t *testing.T, e *authHTTP) (map[string]any, map[string]any) {
			item := authoringIssueDraft(t, e, map[string]any{"confidential": true})
			record := insertSubmission(t, e.id.TenantID, e.tender, "clarification", harnessClock)
			return item, map[string]any{"submission_id": record, "record_version": item["record_version"]}
		}},
		{"follow-up", "follow-up", http.StatusCreated, func(t *testing.T, e *authHTTP) (map[string]any, map[string]any) {
			item := authoringFollowUpResponded(t, e, map[string]any{"confidential": true})
			return item, authoringFollowUpBody(item, nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthHTTP(t)
			item, body := tc.setUp(t, e)
			bd := uuid.New()
			insider := identity.Identity{TenantID: e.id.TenantID, UserID: uuid.New(),
				Departments: map[uuid.UUID]identity.Level{bd: identity.LevelPreparator, engDept: identity.LevelPreparator}}
			outsider := insider
			outsider.Departments = map[uuid.UUID]identity.Level{bd: identity.LevelPreparator}
			ctrl := gomock.NewController(t)
			depts := mocks.NewMockSystemDepartments(ctrl)
			depts.EXPECT().Resolve(gomock.Any(), insider.TenantID).Return(access.SystemDepartments{TenderBD: bd}, nil).AnyTimes()
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			api := authoringIssueAPI(t, e, func(d *svcauth.Deps) {
				d.Tenders = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(depts, mocks.NewMockGrants(ctrl), store), store, pgevidence.NewLog(),
					postgres.NewOutbox(), e.writes, openCrypto{}))
			})
			path := e.path("clarifications", item["id"].(string), tc.action)
			key := uuid.NewString()
			api.do(insider, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, tc.status)
			api.do(insider, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, tc.status)
			writes := tenderWrites(t, e.tender)
			before := writes()

			api.do(outsider, http.MethodPost, path, body, "Idempotency-Key", key).refused(t, http.StatusNotFound, "CLARIFICATION_NOT_FOUND")

			assert.Equal(t, before, writes())
		})
	}
}

type authoringRacedGapStore struct {
	portauth.Store
	t     *testing.T
	admin *pgx.Conn
	raced atomic.Bool
}

func (s *authoringRacedGapStore) AwaitingGapsOfItem(ctx context.Context, tenantID, itemID uuid.UUID) ([]authoring.Gap, error) {
	gaps, err := s.Store.AwaitingGapsOfItem(ctx, tenantID, itemID)
	if err != nil {
		return nil, err
	}
	bounded, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, g := range gaps {
		if _, err := s.admin.Exec(bounded, `UPDATE gap SET record_version = record_version + 1 WHERE id = $1`, g.ID); err != nil {
			return nil, err
		}
		s.raced.Store(true)
	}
	return gaps, nil
}
