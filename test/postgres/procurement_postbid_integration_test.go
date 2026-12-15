//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	portproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/procurement"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

var pbiBDDept = uuid.MustParse("0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7b30")

type pbiEnv struct {
	svc     *svcproc.PostBids
	tx      port.Transactor
	tenders portlc.TenderAccess
	tenant  uuid.UUID
	tender  uuid.UUID
	ctx     context.Context
	// admin is a Tender Admin, bd a Tender/BD member and outsider a member of no system department.
	admin, bd, outsider identity.Identity
	keys                int
}

func newPbiEnv(t *testing.T, state string) *pbiEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	pbiSetState(t, tender, state)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: pbiBDDept}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	log := pgevidence.NewLog()
	lc := svclc.NewTenders(svclc.NewAccess(sysDepts, mocks.NewMockGrants(ctrl), store), store, log, postgres.NewOutbox(), writes, openCrypto{})
	gate := svclc.NewGate(lc)
	e := &pbiEnv{tx: tx, tenders: gate, tenant: tenant, tender: tender, ctx: asTenant(tenant)}
	e.svc = svcproc.NewPostBids(svcproc.PostBidDeps{
		Tx: tx, Store: pgproc.NewPostBidStore(pool), Tenders: gate, Crypto: openCrypto{}, Evidence: log, Writes: writes,
	})
	person := func(roles []string, dept uuid.UUID) identity.Identity {
		id := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: roles}
		if dept != uuid.Nil {
			id.Departments = map[uuid.UUID]identity.Level{dept: identity.LevelPreparator}
		}
		return id
	}
	e.admin = person([]string{identity.RoleTenderAdmin}, uuid.Nil)
	e.bd = person(nil, pbiBDDept)
	e.outsider = person(nil, uuid.New())
	return e
}

// pbiSetState puts the Tender in the state with the columns the state's checks tie to it.
func pbiSetState(t *testing.T, tender uuid.UUID, state string) {
	t.Helper()
	terminal, held, executed := "NULL", "NULL", "NULL"
	switch state {
	case "rejected", "declined", "lost", "lapsed", "withdrawn":
		terminal = "now()"
	case "contracted":
		terminal, executed = "now()", "current_date"
	case "on_hold":
		held = "'active'"
	}
	asReplica(t, "UPDATE tender SET state = '"+state+"', terminal_at = "+terminal+", held_from_state = "+held+
		", contract_executed_on = "+executed+" WHERE id = '"+tender.String()+"'")
}

func (e *pbiEnv) key() *write.Key {
	e.keys++
	k := "pbi-key-" + strings.Repeat("k", e.keys)
	return &write.Key{Value: k, Fingerprint: k}
}

func (e *pbiEnv) create(t *testing.T, in procurement.NewPostBidItem) procurement.PostBidItem {
	t.Helper()
	got, _, err := e.svc.Create(e.ctx, e.admin, e.key(), e.tender, in)
	require.NoError(t, err)
	return got
}

// offer stores a Submission record of the Tender with the kind; the proof it must carry is a document the tests do not store.
func (e *pbiEnv) offer(t *testing.T, tender uuid.UUID, kind string, revises, corrects *uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	conn := admin(t)
	_, err := conn.Exec(context.Background(), `SET session_replication_role = replica`)
	require.NoError(t, err)
	_, err = conn.Exec(context.Background(), `INSERT INTO submission_record (id, tenant_id, tender_id, kind, channel, sent_at, issued_by_subject_id,
		revises_submission_id, corrects_submission_id, proof_document_version_id, proof_kind, sealed_object_key, sealed_hash, seal_key_version, sealed_at)
		VALUES ($1, $2, $3, $4::submission_kind, 'portal', now(), $5, $6, $7,
		CASE WHEN $4::text IN ('main_offer', 'revised_offer') THEN gen_random_uuid() END,
		CASE WHEN $4::text IN ('main_offer', 'revised_offer') THEN 'portal_receipt' END, 'k', 'h', 1, now())`,
		id, e.tenant, tender, kind, uuid.New(), revises, corrects)
	require.NoError(t, err)
	return id
}

func (e *pbiEnv) otherTender(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	require.NoError(t, insertTender(e.ctx, tenantPool(t, postgres.RoleApp), id, e.tenant))
	return id
}

func pbiCount(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

func pbiText(t *testing.T, query string, args ...any) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), query, args...).Scan(&s))
	return s
}

func pbiGrading(text string) procurement.NewPostBidItem {
	return procurement.NewPostBidItem{Kind: procurement.PostBidGrading, Text: text}
}

func TestPostBidsCreateStoresTheItemSealedAndAppendsTheEntry(t *testing.T) {
	e := newPbiEnv(t, "submitted")
	key := e.key()
	in := pgGradingWithSubmission(e, t)
	events := pbiCount(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1`, e.tender)

	got, replayed, err := e.svc.Create(e.ctx, e.admin, key, e.tender, in)

	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, in.Text, got.Text)
	assert.Equal(t, int64(1), got.RecordVersion)
	assert.Equal(t, e.admin.UserID, got.RecordedBy)
	assert.Equal(t, procurement.PostBidGrading, got.Kind)
	stored := pbiText(t, `SELECT protected FROM post_bid_item WHERE id = $1`, got.ID)
	assert.NotContains(t, stored, in.Text, "the text is stored encrypted (§7.5.9 step 5)")
	assert.Equal(t, 1, pbiCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PostBidItemRecorded'
		AND payload->>'item_id' = $2 AND payload->>'kind' = 'grading' AND payload->>'text_hash' = $3`, e.tender, got.ID.String(), evidence.HashText(in.Text)))
	assert.Equal(t, events, pbiCount(t, `SELECT count(*) FROM outbox_events WHERE ordering_key = $1`, e.tender), "no event is enqueued (§7.5.9 step 11)")

	again, replayed, err := e.svc.Create(e.ctx, e.admin, key, e.tender, in)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, got.ID, again.ID)
	assert.Equal(t, 1, pbiCount(t, `SELECT count(*) FROM post_bid_item WHERE tender_id = $1`, e.tender))
}

func pgGradingWithSubmission(e *pbiEnv, t *testing.T) procurement.NewPostBidItem {
	sub := e.offer(t, e.tender, "main_offer", nil, nil)
	return procurement.NewPostBidItem{Kind: procurement.PostBidGrading, Text: "Technical B, commercial A", SubmissionID: &sub}
}

func TestPostBidsCreateRolesAndStanding(t *testing.T) {
	e := newPbiEnv(t, "submitted")
	_, _, err := e.svc.Create(e.ctx, e.bd, e.key(), e.tender, pbiGrading("by BD"))
	require.NoError(t, err, "a Tender/BD user records an item")
	_, _, err = e.svc.Create(e.ctx, e.outsider, e.key(), e.tender, pbiGrading("by nobody"))
	assert.Contains(t, []string{"ROLE_INSUFFICIENT", "TENDER_NOT_FOUND"}, codeName(t, err))
	_, _, err = e.svc.Create(e.ctx, e.admin, e.key(), uuid.New(), pbiGrading("no tender"))
	assert.Equal(t, "TENDER_NOT_FOUND", codeName(t, err))
	assert.Equal(t, 1, pbiCount(t, `SELECT count(*) FROM post_bid_item WHERE tender_id = $1`, e.tender))
}

func TestPostBidsCreateStateGate(t *testing.T) {
	for _, state := range []string{"submitted", "won", "contracted", "lost"} {
		t.Run(state+" takes an item", func(t *testing.T) {
			e := newPbiEnv(t, state)
			e.create(t, pbiGrading("graded"))
		})
	}
	for _, state := range []string{"assessing", "on_hold", "withdrawn", "lapsed", "declined", "rejected"} {
		t.Run(state+" refuses an item", func(t *testing.T) {
			e := newPbiEnv(t, state)
			_, _, err := e.svc.Create(e.ctx, e.admin, e.key(), e.tender, pbiGrading("graded"))
			assert.Equal(t, "POST_BID_NOT_ALLOWED_IN_STATE", codeName(t, err))
			assert.Zero(t, pbiCount(t, `SELECT count(*) FROM post_bid_item WHERE tender_id = $1`, e.tender))
		})
	}
	t.Run("an Active Tender with no main offer refuses", func(t *testing.T) {
		e := newPbiEnv(t, "active")
		e.offer(t, e.tender, "client_letter", nil, nil)
		_, _, err := e.svc.Create(e.ctx, e.admin, e.key(), e.tender, pbiGrading("graded"))
		assert.Equal(t, "POST_BID_NOT_ALLOWED_IN_STATE", codeName(t, err), "a record of another kind is no main offer")
	})
	t.Run("an Active Tender with a current main offer takes an item", func(t *testing.T) {
		e := newPbiEnv(t, "active")
		first := e.offer(t, e.tender, "main_offer", nil, nil)
		e.offer(t, e.tender, "main_offer", nil, &first)
		e.create(t, pbiGrading("graded"))
	})
	t.Run("another Tender's main offer does not open the register", func(t *testing.T) {
		e := newPbiEnv(t, "active")
		e.offer(t, e.otherTender(t), "main_offer", nil, nil)
		_, _, err := e.svc.Create(e.ctx, e.admin, e.key(), e.tender, pbiGrading("graded"))
		assert.Equal(t, "POST_BID_NOT_ALLOWED_IN_STATE", codeName(t, err))
	})
}

func TestPostBidsCreateReferences(t *testing.T) {
	e := newPbiEnv(t, "submitted")
	query := e.create(t, procurement.NewPostBidItem{Kind: procurement.PostBidQuery, Text: "Clarify clause 4"})
	grading := e.create(t, pbiGrading("graded"))
	other := e.otherTender(t)
	otherQuery := uuid.New()
	_, err := admin(t).Exec(context.Background(), `INSERT INTO post_bid_item (id, tenant_id, tender_id, kind, recorded_by_subject_id, recorded_at, protected)
		VALUES ($1, $2, $3, 'query', $4, now(), 'x')`, otherQuery, e.tenant, other, uuid.New())
	require.NoError(t, err)
	main := e.offer(t, e.tender, "main_offer", nil, nil)
	revised := e.offer(t, e.tender, "revised_offer", &main, nil)
	corrected := e.offer(t, e.tender, "main_offer", nil, nil)
	e.offer(t, e.tender, "main_offer", nil, &corrected)
	letter := e.offer(t, e.tender, "client_letter", nil, nil)
	foreign := e.offer(t, other, "main_offer", nil, nil)
	day := "2026-12-20"

	refused := []struct {
		name string
		in   procurement.NewPostBidItem
	}{
		{"an answer to a grading", procurement.NewPostBidItem{Kind: procurement.PostBidAnswer, Text: "a", ParentItemID: &grading.ID}},
		{"an answer to another Tender's query", procurement.NewPostBidItem{Kind: procurement.PostBidAnswer, Text: "a", ParentItemID: &otherQuery}},
		{"an answer to nothing", procurement.NewPostBidItem{Kind: procurement.PostBidAnswer, Text: "a", ParentItemID: ptrUUID(uuid.New())}},
		{"a concession on a corrected offer", procurement.NewPostBidItem{Kind: procurement.PostBidConcession, Text: "c", SubmissionID: &corrected}},
		{"a concession on a client letter", procurement.NewPostBidItem{Kind: procurement.PostBidConcession, Text: "c", SubmissionID: &letter}},
		{"a grading on another Tender's record", procurement.NewPostBidItem{Kind: procurement.PostBidGrading, Text: "g", SubmissionID: &foreign}},
		{"a concession on another Tender's offer", procurement.NewPostBidItem{Kind: procurement.PostBidConcession, Text: "c", SubmissionID: &foreign}},
		{"a follow-up of another Tender's item", procurement.NewPostBidItem{Kind: procurement.PostBidQuery, Text: "f", ParentItemID: &otherQuery}},
	}
	for _, c := range refused {
		t.Run(c.name+" is refused", func(t *testing.T) {
			_, _, err := e.svc.Create(e.ctx, e.admin, e.key(), e.tender, c.in)
			assert.Equal(t, "POST_BID_REFERENCE_INVALID", codeName(t, err))
		})
	}
	accepted := []struct {
		name string
		in   procurement.NewPostBidItem
	}{
		{"an answer to a query of the Tender", procurement.NewPostBidItem{Kind: procurement.PostBidAnswer, Text: "a", ParentItemID: &query.ID}},
		{"a concession on a main offer", procurement.NewPostBidItem{Kind: procurement.PostBidConcession, Text: "c", SubmissionID: &main}},
		{"a concession on a revised offer", procurement.NewPostBidItem{Kind: procurement.PostBidConcession, Text: "c", SubmissionID: &revised}},
		{"a meeting with its date", procurement.NewPostBidItem{Kind: procurement.PostBidMeeting, Text: "m", OccurredOn: &day}},
		{"a grading about a client letter", procurement.NewPostBidItem{Kind: procurement.PostBidGrading, Text: "g", SubmissionID: &letter}},
		{"a follow-up query continuing a grading", procurement.NewPostBidItem{Kind: procurement.PostBidQuery, Text: "f", ParentItemID: &grading.ID}},
	}
	for _, c := range accepted {
		t.Run(c.name+" is recorded", func(t *testing.T) {
			got := e.create(t, c.in)
			assert.Equal(t, c.in.ParentItemID, got.ParentItemID)
			assert.Equal(t, c.in.SubmissionID, got.SubmissionID)
			assert.Equal(t, c.in.OccurredOn, got.OccurredOn)
		})
	}
	assert.Equal(t, "2026-12-20", pbiText(t, `SELECT occurred_on::text FROM post_bid_item WHERE tender_id = $1 AND kind = 'meeting'`, e.tender))
}

func ptrUUID(id uuid.UUID) *uuid.UUID { return &id }

func TestPostBidsUpdate(t *testing.T) {
	e := newPbiEnv(t, "submitted")
	item := e.create(t, pbiGrading("first text"))
	text := "second text"

	got, err := e.svc.Update(e.ctx, e.admin, e.tender, item.ID, item.RecordVersion, procurement.PostBidPatch{Text: &text})

	require.NoError(t, err)
	assert.Equal(t, text, got.Text)
	assert.Equal(t, item.RecordVersion+1, got.RecordVersion)
	assert.Equal(t, procurement.PostBidGrading, got.Kind, "the kind never changes")
	read, err := e.svc.Get(e.ctx, e.bd, e.tender, item.ID)
	require.NoError(t, err)
	assert.Equal(t, text, read.Text)
	assert.Equal(t, 1, pbiCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PostBidItemRecorded'
		AND payload->>'item_id' = $2 AND payload->>'text_hash' = $3`, e.tender, item.ID.String(), evidence.HashText(text)))
	assert.Equal(t, 2, pbiCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PostBidItemRecorded'
		AND payload->>'item_id' = $2`, e.tender, item.ID.String()), "the edit appends beside the first entry")

	_, err = e.svc.Update(e.ctx, e.admin, e.tender, item.ID, item.RecordVersion, procurement.PostBidPatch{Text: &text})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err), "the first version is stale")
	conflict, ok := errcode.As(err)
	require.True(t, ok)
	assert.Equal(t, got.RecordVersion, conflict.Extensions["current_record_version"])

	_, err = e.svc.Update(e.ctx, e.admin, e.tender, uuid.New(), 1, procurement.PostBidPatch{Text: &text})
	assert.Equal(t, "POST_BID_ITEM_NOT_FOUND", codeName(t, err))
	_, err = e.svc.Update(e.ctx, e.admin, e.otherTender(t), item.ID, 1, procurement.PostBidPatch{Text: &text})
	assert.Equal(t, "POST_BID_ITEM_NOT_FOUND", codeName(t, err), "an item is read through its own Tender only")
}

func TestPostBidsUpdateReferencesAndUnchangedEdits(t *testing.T) {
	e := newPbiEnv(t, "submitted")
	query := e.create(t, procurement.NewPostBidItem{Kind: procurement.PostBidQuery, Text: "q"})
	answer := e.create(t, procurement.NewPostBidItem{Kind: procurement.PostBidAnswer, Text: "a", ParentItemID: &query.ID})
	grading := e.create(t, pbiGrading("g"))

	_, err := e.svc.Update(e.ctx, e.admin, e.tender, answer.ID, answer.RecordVersion, procurement.PostBidPatch{ParentItemID: &grading.ID})
	assert.Equal(t, "POST_BID_REFERENCE_INVALID", codeName(t, err), "an answer's parent stays a query")
	second := e.create(t, procurement.NewPostBidItem{Kind: procurement.PostBidQuery, Text: "q2"})
	moved, err := e.svc.Update(e.ctx, e.admin, e.tender, answer.ID, answer.RecordVersion, procurement.PostBidPatch{ParentItemID: &second.ID})
	require.NoError(t, err)
	assert.Equal(t, &second.ID, moved.ParentItemID)
	assert.Equal(t, "a", moved.Text, "an edit that names no text keeps it")

	before := pbiCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PostBidItemRecorded'`, e.tender)
	same := "g"
	unchanged, err := e.svc.Update(e.ctx, e.admin, e.tender, grading.ID, grading.RecordVersion, procurement.PostBidPatch{Text: &same})
	require.NoError(t, err)
	assert.Equal(t, grading.RecordVersion, unchanged.RecordVersion)
	assert.Equal(t, before, pbiCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PostBidItemRecorded'`, e.tender),
		"an edit that changes nothing appends nothing")

	letter := e.offer(t, e.tender, "client_letter", nil, nil)
	withSub, err := e.svc.Update(e.ctx, e.admin, e.tender, grading.ID, grading.RecordVersion, procurement.PostBidPatch{SubmissionID: &letter})
	require.NoError(t, err)
	assert.Equal(t, &letter, withSub.SubmissionID)
	assert.Equal(t, int64(2), withSub.RecordVersion)
}

func TestPostBidsUpdateStateGate(t *testing.T) {
	e := newPbiEnv(t, "submitted")
	item := e.create(t, pbiGrading("g"))
	pbiSetState(t, e.tender, "withdrawn")
	text := "changed"
	_, err := e.svc.Update(e.ctx, e.admin, e.tender, item.ID, item.RecordVersion, procurement.PostBidPatch{Text: &text})
	assert.Equal(t, "POST_BID_NOT_ALLOWED_IN_STATE", codeName(t, err))
	_, err = e.svc.Update(e.ctx, e.admin, e.tender, item.ID, item.RecordVersion+7, procurement.PostBidPatch{Text: &text})
	assert.Equal(t, "POST_BID_NOT_ALLOWED_IN_STATE", codeName(t, err), "the state is judged before the version")
	pbiSetState(t, e.tender, "contracted")
	_, err = e.svc.Update(e.ctx, e.admin, e.tender, item.ID, item.RecordVersion, procurement.PostBidPatch{Text: &text})
	require.NoError(t, err, "the register stays open after Contracted")
	_, err = e.svc.Update(e.ctx, e.admin, e.tender, item.ID, item.RecordVersion, procurement.PostBidPatch{Text: &text})
	assert.Equal(t, "OPTIMISTIC_LOCK_CONFLICT", codeName(t, err))
}

func TestPostBidsListAndGet(t *testing.T) {
	e := newPbiEnv(t, "submitted")
	letter := e.offer(t, e.tender, "client_letter", nil, nil)
	for _, in := range []procurement.NewPostBidItem{
		{Kind: procurement.PostBidQuery, Text: "one", SubmissionID: &letter}, pbiGrading("two"), pbiGrading("three"),
		{Kind: procurement.PostBidQuery, Text: "four"},
	} {
		e.create(t, in)
	}
	otherTender := e.otherTender(t)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO post_bid_item (id, tenant_id, tender_id, kind, recorded_by_subject_id, recorded_at, protected)
		VALUES ($1, $2, $3, 'grading', $4, now(), $5)`, uuid.New(), e.tenant, otherTender, uuid.New(), "vault:v1:eA==")
	require.NoError(t, err)

	var all []procurement.PostBidItem
	var after *procurement.PostBidItem
	for pages := 0; ; pages++ {
		require.Less(t, pages, 10)
		f := portproc.PostBidFilter{Limit: 3}
		if after != nil {
			f.AfterAt, f.AfterID = &after.RecordedAt, &after.ID
		}
		page, more, err := e.svc.List(e.ctx, e.bd, e.tender, f)
		require.NoError(t, err)
		all = append(all, page...)
		if !more {
			break
		}
		after = &page[len(page)-1]
	}
	require.Len(t, all, 4, "the pages hold the Tender's items once each and no other Tender's")
	seen := map[uuid.UUID]bool{}
	for i, it := range all {
		assert.False(t, seen[it.ID])
		seen[it.ID] = true
		assert.NotEmpty(t, it.Text, "the text of every item of a page is opened")
		if i > 0 {
			prev := all[i-1]
			assert.True(t, prev.RecordedAt.Before(it.RecordedAt) || (prev.RecordedAt.Equal(it.RecordedAt) && prev.ID.String() < it.ID.String()),
				"the order is the time recorded, then the id")
		}
	}

	kind := procurement.PostBidQuery
	queries, more, err := e.svc.List(e.ctx, e.admin, e.tender, portproc.PostBidFilter{Limit: 10, Kind: &kind})
	require.NoError(t, err)
	assert.False(t, more)
	assert.Len(t, queries, 2)
	named, _, err := e.svc.List(e.ctx, e.admin, e.tender, portproc.PostBidFilter{Limit: 10, SubmissionID: &letter})
	require.NoError(t, err)
	require.Len(t, named, 1)
	assert.Equal(t, "one", named[0].Text)

	one, err := e.svc.Get(e.ctx, e.bd, e.tender, named[0].ID)
	require.NoError(t, err)
	assert.Equal(t, "one", one.Text)
	_, err = e.svc.Get(e.ctx, e.admin, e.tender, uuid.New())
	assert.Equal(t, "POST_BID_ITEM_NOT_FOUND", codeName(t, err))
}

func TestPostBidsRecordInTxWritesInTheCallersTransaction(t *testing.T) {
	e := newPbiEnv(t, "submitted")
	sub := e.offer(t, e.tender, "main_offer", nil, nil)
	actor := evidence.Actor{Kind: evidence.ActorPerson, SubjectID: e.admin.UserID}
	record := func(ctx context.Context, protected, hash string, id uuid.UUID) error {
		if _, err := e.tenders.Lock(ctx, e.tenant, e.tender); err != nil {
			return err
		}
		return e.svc.RecordInTx(ctx, actor, "trace-pbi", e.tenant, e.tender, id, "concession", nil, &sub, nil, protected, hash)
	}

	id, protected, hash, err := e.svc.Seal(e.ctx, e.tenant, "payment terms accepted")
	require.NoError(t, err)
	fail := errors.New("the caller's transaction fails after the record")
	err = e.tx.RunInTx(e.ctx, func(ctx context.Context) error {
		require.NoError(t, record(ctx, protected, hash, id))
		return fail
	})
	assert.ErrorIs(t, err, fail)
	assert.Zero(t, pbiCount(t, `SELECT count(*) FROM post_bid_item WHERE id = $1`, id), "a rolled-back caller leaves no item")
	assert.Zero(t, pbiCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PostBidItemRecorded'`, e.tender))

	require.NoError(t, e.tx.RunInTx(e.ctx, func(ctx context.Context) error { return record(ctx, protected, hash, id) }))
	got, err := e.svc.Get(e.ctx, e.admin, e.tender, id)
	require.NoError(t, err)
	assert.Equal(t, "payment terms accepted", got.Text)
	assert.Equal(t, procurement.PostBidConcession, got.Kind)
	assert.Equal(t, &sub, got.SubmissionID)
	assert.Equal(t, e.admin.UserID, got.RecordedBy)
	assert.Equal(t, 1, pbiCount(t, `SELECT count(*) FROM evidence_log WHERE chain_key = $1 AND entry_type = 'PostBidItemRecorded'
		AND payload->>'item_id' = $2 AND payload->>'text_hash' = $3`, e.tender, id.String(), hash))
}
