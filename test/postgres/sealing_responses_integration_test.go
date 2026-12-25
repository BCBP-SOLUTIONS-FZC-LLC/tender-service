//go:build integration

package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	sealinghttp "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/inbound/http/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres"
	pgdoc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/documents"
	pgevidence "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/evidence"
	pgidem "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/idempotency"
	pglc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/lifecycle"
	pgproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/procurement"
	pgseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/adapter/outbound/postgres/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/access"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/evidence"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/idempotency"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/profile"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks"
	lifecyclemocks "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/mocks/lifecycle"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	svcproc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/procurement"
	svcseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/sealing"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

// respEngine answers the node read of an instance and records the outside answers posted to it.
type respEngine struct {
	live  map[uuid.UUID][]string
	calls []respCall
	err   error
}

type respCall struct {
	caller   uuid.UUID
	instance uuid.UUID
	node     string
	vars     map[string]any
	key      string
}

func (e *respEngine) Instance(_ context.Context, _, id uuid.UUID) (portlc.Instance, error) {
	return portlc.Instance{ID: id, LiveNodes: e.live[id]}, nil
}

func (e *respEngine) CompleteNode(_ context.Context, caller identity.Identity, instance uuid.UUID, node string, vars map[string]any, key string) error {
	e.calls = append(e.calls, respCall{caller: caller.UserID, instance: instance, node: node, vars: vars, key: key})
	if e.err == nil {
		e.live[instance] = nil
	}
	return e.err
}

type respEnv struct {
	svc    *svcseal.Responses
	lock   *lockHook
	engine *respEngine
	acl    *fakeACL
	id     identity.Identity
	tender uuid.UUID
	ctx    context.Context
}

const respProfile = `{"intake_flow":{"response_nodes":{"award":"AwaitAward","qualification_result":"AwaitQualification"}}}`

func newRespEnv(t *testing.T, state ...string) *respEnv {
	t.Helper()
	return newRespEnvWith(t, nil, state...)
}

// newRespEnvWith builds the service with every port of its dependencies wrapped by f, when f is set.
func newRespEnvWith(t *testing.T, f *faults, state ...string) *respEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	for _, s := range state {
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, tender, s)
		require.NoError(t, err)
	}
	bciFill(t, tender, "AED", "100.00", "0", "20.00", "30.00") // a move to Won or Lost needs the bid cost (LLD §7.6.12 rule 8)
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	// An explicit grant admits the caller to a restricted Tender, which a Tender Admin's role does not.
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).Return(access.Grant{Level: access.LevelEdit}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store),
		wrapped[portlc.Store](t, f, "TenderStore", lifecyclemocks.NewMockStore, portlc.Store(store)),
		wrapped[port.EvidenceLog](t, f, "TenderEvidence", mocks.NewMockEvidenceLog, pgevidence.NewLog()),
		wrapped[port.Outbox](t, f, "TenderOutbox", mocks.NewMockOutbox, postgres.NewOutbox()), writes, openCrypto{})
	acl := &fakeACL{grants: map[uuid.UUID]lifecycle.AccessGrant{}}
	tenders = tenders.WithGrantList(acl)
	prof, err := profile.Parse([]byte(respProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(prof, nil).AnyTimes()
	e := &respEnv{acl: acl, engine: &respEngine{live: map[uuid.UUID][]string{}}, lock: &lockHook{TenderAccess: svclc.NewGate(tenders)}, tender: tender, ctx: asTenant(tenant),
		id: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}}
	deps := svcseal.ResponseDeps{
		Tx: tx, Store: pgseal.NewStore(pool), Refs: pgseal.NewStore(pool), Tenders: e.lock, Moves: tenders, Reader: e.engine,
		Engine: e.engine, Profiles: profiles, Failures: svclc.NewRecorder(store, pgevidence.NewLog(), "counterparty_response"),
		Crypto: openCrypto{}, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Writes: writes, Cited: pgdoc.NewStore(pool),
	}
	if f != nil {
		faultDeps(t, f, &deps)
		deps.Writes = write.NewRunner(deps.Tx, wrapped[port.IdempotencyStore](t, f, "Idem", mocks.NewMockIdempotencyStore, pgidem.NewStore()))
	}
	e.svc = svcseal.NewResponses(deps)
	return e
}

func (e *respEnv) record(key string, in svcseal.ResponseInput) (svcseal.Response, bool, error) {
	if in.ReceivedAt.IsZero() {
		in.ReceivedAt = time.Now().UTC().Truncate(time.Second)
	}
	return e.svc.Record(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, in)
}

func (e *respEnv) correct(key string, of uuid.UUID, in svcseal.CorrectInput) (svcseal.Response, bool, error) {
	if in.ReceivedAt.IsZero() {
		in.ReceivedAt = time.Now().UTC().Truncate(time.Second)
	}
	return e.svc.Correct(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, e.tender, of, in)
}

func respStageState(t *testing.T, stage uuid.UUID) string {
	t.Helper()
	var s string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT state::text FROM stage WHERE id = $1`, stage).Scan(&s))
	return s
}

func respAward(favourable bool) svcseal.ResponseInput {
	in := svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: &favourable, AwardedOn: new("2026-12-03")}
	if favourable {
		in.AwardKind, in.ContractValue, in.Currency = new("letter_of_award"), new("2500000.50"), new("AED")
	}
	return in
}

func respRows(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, tender).Scan(&n))
	return n
}

// §7.2.22 step 18: a response and its correction name only a clean document.
func TestResponseTakesOnlyACleanDocument(t *testing.T) {
	for state, code := range uncleanStates {
		t.Run(state, func(t *testing.T) {
			e := newRespEnv(t, "active", "submitted")
			doc := insertDocumentVersion(t, e.id.TenantID, e.tender)
			setScan(t, doc, state)
			in := respAward(true)
			in.DocumentVersionID = &doc

			_, _, err := e.record("unclean", in)

			assert.Equal(t, code, codeName(t, err))
			assert.Zero(t, respRows(t, e.tender))
			assert.Empty(t, e.engine.calls)

			first, _, err := e.record("first", respAward(true))
			require.NoError(t, err)
			_, _, err = e.correct("unclean-correction", first.ID, svcseal.CorrectInput{ResponseInput: in})
			assert.Equal(t, code, codeName(t, err))
			assert.Equal(t, 1, respRows(t, e.tender))
		})
	}
}

func TestResponseMarksItsDocumentCitedAndRefusesOneBlockedAfterItsFirstCheck(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	doc, late := insertDocumentVersion(t, e.id.TenantID, e.tender), insertDocumentVersion(t, e.id.TenantID, e.tender)
	in := respAward(true)
	in.DocumentVersionID = &late
	e.lock.before = func() { setScan(t, late, "infected") }

	_, _, err := e.record("raced", in)

	assert.Equal(t, "DOCUMENT_BLOCKED", codeName(t, err))
	assert.Nil(t, e.lock.before, "the verdict landed inside the recording")
	assert.Zero(t, respRows(t, e.tender))
	assert.False(t, documentCited(t, late))

	in.DocumentVersionID = &doc
	_, _, err = e.record("clean", in)
	require.NoError(t, err)
	assert.True(t, documentCited(t, doc), "a response document is cited (§3.4)")
}

func TestRecordFavourableAwardWinsAndAnswersTheWorkflow(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	award := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, award).Scan(&instance))
	e.engine.live[instance] = []string{"AwaitAward"}
	reason := "Best technical score."

	in := respAward(true)
	in.ReasonCategory, in.Competitors = new("best_value"), []sealing.Competitor{{Name: "Rival LLC", Price: new("2900000.00"), Currency: new("AED"), Rank: new(2)}}
	in.Text = sealing.ResponseText{CounterpartyReason: &reason, Notes: new("Call with the client.")}
	got, replayed, err := e.record("award", in)
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, "won", tenderState(t, e.tender), "a favourable award moves a Submitted Tender to Won (§7.4.18 step 8)")
	assert.Equal(t, "awarded", respStageState(t, award), "the post_bid_award Stage moves to awarded")
	assert.Equal(t, reason, *got.Text.CounterpartyReason)
	assert.Equal(t, "Rival LLC", got.Competitors[0].Name)
	assert.Equal(t, "2500000.50", *got.ContractValue)
	require.NotNil(t, got.WorkflowCompletion)
	assert.Equal(t, "completed", *got.WorkflowCompletion, "the receive task was answered (§7.4.18 step 13)")
	require.Len(t, e.engine.calls, 1)
	assert.Equal(t, e.id.UserID, e.engine.calls[0].caller, "with the recorder's identity")
	assert.Equal(t, "response-answer-"+got.ID.String(), e.engine.calls[0].key)
	assert.Equal(t, instance, e.engine.calls[0].instance)
	assert.Equal(t, "AwaitAward", e.engine.calls[0].node)
	assert.Equal(t, "favourable", e.engine.calls[0].vars["outcome"])
	assert.Subset(t, outboxTypes(t, e.tender.String()), []string{"TenderSubmissionResponseReceived", "TenderWon"})
	types := entryTypes(t, e.tender)
	assert.Equal(t, []string{"TenderMoved", "StageMoved", "CounterpartyResponseRecorded"}, types[len(types)-3:])

	again, replayed, err := e.record("award", in)
	require.NoError(t, err)
	assert.True(t, replayed, "a repeated key answers the first response")
	assert.Equal(t, got.ID, again.ID)
	assert.Len(t, e.engine.calls, 1, "the replay posts no second answer")

	_, _, err = e.record("award-2", respAward(false))
	assert.Equal(t, "RESPONSE_NOT_ALLOWED_IN_STATE", codeName(t, err), "an unfavourable award on a Won Tender is refused (§7.4.18 step 3)")
	other, _, err := e.record("award-3", respAward(true))
	require.NoError(t, err, "a second favourable award on a Won Tender is a fact and moves nothing")
	assert.Equal(t, "won", tenderState(t, e.tender))
	assert.Equal(t, "none", *other.WorkflowCompletion, "no node of a live instance waits for it now")

	row := admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, e.tender)
	var n int
	require.NoError(t, row.Scan(&n))
	assert.Equal(t, 2, n)
	_, err = admin(t).Exec(context.Background(), `UPDATE counterparty_response SET reason_category = 'x' WHERE id = $1`, got.ID)
	require.ErrorContains(t, err, "immutable table", "a response stays as recorded")
	_, err = admin(t).Exec(context.Background(), `UPDATE counterparty_response SET workflow_completion = 'failed' WHERE id = $1`, got.ID)
	require.ErrorContains(t, err, "immutable table", "the outside answer is recorded once")
}

func TestRecordUnfavourableAwardLosesAndCancelsTheOtherStages(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	award := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
	other := insertStage(t, e.id.TenantID, e.tender, "generic", false)

	got, _, err := e.record("lost", respAward(false))
	require.NoError(t, err)
	assert.Equal(t, "lost", tenderState(t, e.tender))
	assert.Equal(t, "not_awarded", respStageState(t, award))
	assert.Equal(t, "cancelled", respStageState(t, other), "a move to Lost cancels the other live Stages")
	assert.Equal(t, "none", *got.WorkflowCompletion, "the instance's node does not wait for an award")
	assert.Subset(t, outboxTypes(t, e.tender.String()), []string{"TenderLost", "TenderSubmissionResponseReceived"})

	_, _, err = e.record("late", respAward(false))
	assert.Equal(t, "TENDER_CLOSED", codeName(t, err), "§7.4.18 step 1")
}

func TestRecordAwardWithoutAStageMovesOnlyTheTender(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	_, _, err := e.record("won", respAward(true))
	require.NoError(t, err)
	assert.Equal(t, "won", tenderState(t, e.tender))
}

func TestRecordQualificationResults(t *testing.T) {
	e := newRespEnv(t)
	prequal := insertStage(t, e.id.TenantID, e.tender, "prequalification", false)
	yes := true
	_, _, err := e.record("q-yes", svcseal.ResponseInput{Kind: sealing.ResponseQualificationResult, Favourable: &yes})
	require.NoError(t, err)
	assert.Equal(t, "qualified", respStageState(t, prequal), "a favourable result moves the Stage and leaves the Tender in Assessing (§7.4.18 step 7)")
	assert.Equal(t, "assessing", tenderState(t, e.tender))

	n := newRespEnv(t)
	prequal = insertStage(t, n.id.TenantID, n.tender, "prequalification", false)
	no := false
	got, _, err := n.record("q-no", svcseal.ResponseInput{Kind: sealing.ResponseQualificationResult, Favourable: &no})
	require.NoError(t, err)
	assert.Equal(t, "not_qualified", respStageState(t, prequal))
	assert.Equal(t, "lost", tenderState(t, n.tender))
	assert.Equal(t, "none", *got.WorkflowCompletion)
	assert.Subset(t, outboxTypes(t, n.tender.String()), []string{"TenderLost"})
}

func TestRecordRefusals(t *testing.T) {
	e := newRespEnv(t)
	missing := uuid.New()
	tests := []struct {
		name string
		in   svcseal.ResponseInput
		code string
	}{
		{"an award on an Assessing Tender", respAward(true), "RESPONSE_NOT_ALLOWED_IN_STATE"},
		{"a validity request outside Submitted", svcseal.ResponseInput{Kind: sealing.ResponseValidityExtensionReq, RequestedValidUntil: new("2027-01-01")}, "RESPONSE_NOT_ALLOWED_IN_STATE"},
		{"a favourable value on an EOI reply", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply, Favourable: new(true)}, "RESPONSE_FIELDS_INVALID"},
		{"an award without its date", svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_award")}, "RESPONSE_FIELDS_INVALID"},
		{"a value without a currency", svcseal.ResponseInput{Kind: sealing.ResponseAward, Favourable: new(true), AwardKind: new("letter_of_award"),
			AwardedOn: new("2026-12-03"), ContractValue: new("10.00")}, "RESPONSE_FIELDS_INVALID"},
		{"a bad reason category", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply, ReasonCategory: new("Not A Token")}, "REASON_CATEGORY_INVALID"},
		{"an unknown submission", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply, SubmissionID: &missing}, "SUBMISSION_REFERENCE_INVALID"},
		{"an unknown document", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply, DocumentVersionID: &missing}, "DOCUMENT_REFERENCE_INVALID"},
	}
	writes := tenderWrites(t, e.tender)
	before := writes()
	for i, tt := range tests {
		key := "refused-" + string(rune('a'+i))
		_, _, err := e.record(key, tt.in)
		assert.Equal(t, tt.code, codeName(t, err), tt.name)
		assert.Zero(t, sealingKeyRows(t, e.id.TenantID, key), "%s: a refusal before the claim leaves no key row", tt.name)
	}
	assert.Equal(t, before, writes(), "no evidence entry and no event")
	var count int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, e.tender).Scan(&count))
	assert.Zero(t, count, "a refused response writes nothing")

	bd := e.id
	bd.Roles = []string{"tender_member"}
	_, _, err := e.svc.Record(e.ctx, bd, &write.Key{Value: "role", Fingerprint: "role"}, e.tender, svcseal.ResponseInput{Kind: sealing.ResponseEOIReply, ReceivedAt: time.Now()})
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err))

	ok, _, err := e.record("eoi", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply})
	require.NoError(t, err)
	assert.Equal(t, "none", *ok.WorkflowCompletion, "a kind the profile maps to no node completes nothing")
}

func TestRecordResponse_NamingADocumentVersion_KeepsItOnTheRow(t *testing.T) {
	e := newRespEnv(t)
	document := insertDocumentVersion(t, e.id.TenantID, e.tender)

	got, _, err := e.record("with-document", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply, DocumentVersionID: &document})
	require.NoError(t, err)
	require.NotNil(t, got.DocumentVersionID)
	assert.Equal(t, document, *got.DocumentVersionID)
	var stored *uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT document_version_id FROM counterparty_response WHERE id = $1`, got.ID).Scan(&stored))
	require.NotNil(t, stored, "the row keeps the document version the response names (§7.4.18 step 4)")
	assert.Equal(t, document, *stored)
}

func TestRecordFailedOutsideAnswerWritesAFailureRecord(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	award := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, award).Scan(&instance))
	e.engine.live[instance] = []string{"AwaitAward"}
	e.engine.err = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "NOT_WAITING"}

	got, _, err := e.record("failed", respAward(true))
	require.NoError(t, err, "the recorded response stands whatever the engine did (§7.4.18 step 15)")
	assert.Equal(t, "failed", *got.WorkflowCompletion)
	assert.Equal(t, "won", tenderState(t, e.tender))
	var op, code string
	var inputs []byte
	require.NoError(t, admin(t).QueryRow(context.Background(),
		`SELECT operation, error_code, inputs::text::bytea FROM terminal_failure WHERE tender_id = $1`, e.tender).Scan(&op, &code, &inputs))
	assert.Equal(t, "response_receive_completion", op)
	assert.Equal(t, "NOT_WAITING", code)
	assert.Contains(t, string(inputs), got.ID.String())
}

func TestCorrectResponse(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	first, _, err := e.record("first", respAward(true))
	require.NoError(t, err)
	before := len(entryTypes(t, e.tender))

	fixed := respAward(true)
	fixed.ContractValue, fixed.ReasonCategory = new("2600000.00"), new("best_value")
	got, _, err := e.correct("fix", first.ID, svcseal.CorrectInput{ResponseInput: fixed})
	require.NoError(t, err)
	assert.Equal(t, first.ID, *got.SupersedesID)
	assert.Equal(t, sealing.ResponseAward, got.Kind, "a correction takes the kind of the response it supersedes")
	assert.Equal(t, "2600000.00", *got.ContractValue)
	assert.Nil(t, got.WorkflowCompletion, "a correction completes no workflow task (§7.4.19 step 8)")
	assert.Equal(t, "won", tenderState(t, e.tender))
	after := entryTypes(t, e.tender)
	assert.Equal(t, []string{"CounterpartyResponseRecorded"}, after[before:], "a correction moves nothing")
	old, err := e.svc.Get(e.ctx, e.id, e.tender, first.ID)
	require.NoError(t, err)
	assert.True(t, old.Superseded)

	_, _, err = e.correct("fix-2", first.ID, svcseal.CorrectInput{ResponseInput: fixed})
	assert.Equal(t, "RESPONSE_ALREADY_SUPERSEDED", codeName(t, err), "§7.4.19 step 2")
	unfav := sealing.ResponseKind("award")
	_, _, err = e.correct("fix-3", got.ID, svcseal.CorrectInput{ResponseInput: respAward(true), SameKind: &unfav, SameFavourable: new(false)})
	assert.Equal(t, "SUPERSEDE_MISMATCH", codeName(t, err), "the favourable value cannot change (§7.4.19 step 3)")
	_, _, err = e.correct("fix-4", got.ID, svcseal.CorrectInput{ResponseInput: svcseal.ResponseInput{AwardKind: new("letter_of_award")}})
	assert.Equal(t, "RESPONSE_FIELDS_INVALID", codeName(t, err), "a correction states the fields in full")
	_, _, err = e.correct("fix-5", uuid.New(), svcseal.CorrectInput{ResponseInput: fixed})
	assert.Equal(t, "RESPONSE_NOT_FOUND", codeName(t, err))

	closed := newRespEnv(t, "active", "submitted")
	lost, _, err := closed.record("lost", respAward(false))
	require.NoError(t, err)
	fix := respAward(false)
	fix.ReasonCategory = new("price")
	corrected, _, err := closed.correct("fix-lost", lost.ID, svcseal.CorrectInput{ResponseInput: fix})
	require.NoError(t, err, "a correction runs on a closed Tender, with no state check")
	assert.Equal(t, "lost", tenderState(t, closed.tender))
	assert.Equal(t, "price", *corrected.ReasonCategory)
}

func TestCorrectResponse_RequestedValidityNotAfterTheOfferValidityEnd_AnswersResponseFieldsInvalid(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET offer_valid_until = '2027-01-31T23:59:59Z' WHERE id = $1`, e.tender)
	require.NoError(t, err)
	extension := func(until string) svcseal.ResponseInput {
		return svcseal.ResponseInput{Kind: sealing.ResponseValidityExtensionReq, RequestedValidUntil: &until}
	}
	first, _, err := e.record("extension", extension("2027-03-01"))
	require.NoError(t, err)

	_, _, err = e.correct("extension-early", first.ID, svcseal.CorrectInput{ResponseInput: extension("2027-01-31")})
	assert.Equal(t, "RESPONSE_FIELDS_INVALID", codeName(t, err), "a correction applies the offer validity rule of the kind it inherits (§7.4.18 step 2)")
	fixed, _, err := e.correct("extension-later", first.ID, svcseal.CorrectInput{ResponseInput: extension("2027-04-01")})
	require.NoError(t, err)
	assert.Equal(t, "2027-04-01", *fixed.RequestedValidUntil)
}

func TestCorrectResponse_KindAndFavourableOfTheSupersededResponse(t *testing.T) {
	t.Run("absent values are taken from it", func(t *testing.T) {
		e := newRespEnv(t, "active", "submitted")
		first, _, err := e.record("first", respAward(true))
		require.NoError(t, err)

		got, _, err := e.correct("fix", first.ID, svcseal.CorrectInput{ResponseInput: svcseal.ResponseInput{
			AwardKind: new("letter_of_award"), AwardedOn: new("2026-12-03"), ContractValue: new("2600000.00"), Currency: new("AED")}})

		require.NoError(t, err)
		assert.Equal(t, sealing.ResponseAward, got.Kind)
		require.NotNil(t, got.Favourable)
		assert.True(t, *got.Favourable)
	})
	t.Run("a favourable value on a response that has none is a mismatch", func(t *testing.T) {
		e := newRespEnv(t)
		outcomes := &outcomeFake{}
		e.svc.WithOutcomes(outcomes)
		first, _, err := e.record("eoi", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply})
		require.NoError(t, err)

		_, _, err = e.correct("fix", first.ID, svcseal.CorrectInput{SameFavourable: new(true)})
		assert.Equal(t, "SUPERSEDE_MISMATCH", codeName(t, err))

		_, _, err = e.correct("fix-2", first.ID, svcseal.CorrectInput{})
		require.NoError(t, err)
		assert.Empty(t, outcomes.calls, "a response that is no award never reaches the outcome record")
	})
}

func TestRecordAwardOnAWonTender_NeedsNoBidCostAndMovesNothing(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	_, _, err := e.record("first", respAward(true))
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE tender SET bid_cost_hours = NULL, bid_cost_amount = NULL, bid_cost_currency = NULL WHERE id = $1`, e.tender)
	require.NoError(t, err)

	_, _, err = e.record("second", respAward(true))

	require.NoError(t, err)
	assert.Equal(t, "won", tenderState(t, e.tender))
}

func TestRecordValidityExtensionRequest_LeavesTheTenderSubmitted(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")

	got, replayed, err := e.record("v", svcseal.ResponseInput{Kind: sealing.ResponseValidityExtensionReq, RequestedValidUntil: new("2027-12-31")})

	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, "2027-12-31", *got.RequestedValidUntil)
	assert.Equal(t, "submitted", tenderState(t, e.tender))
}

func TestRecordProfileReadFailsAfterTheCommit_AnswersTheResponseWithTheAnswerFailed(t *testing.T) {
	f := newFaults()
	f.target = "Profiles.Latest#1"
	e := newRespEnvWith(t, f, "active", "submitted")
	f.armed = true

	got, _, err := e.record("award", respAward(true))

	require.NoError(t, err)
	require.NotNil(t, got.WorkflowCompletion)
	assert.Equal(t, "failed", *got.WorkflowCompletion)
	open, all := answerFailures(t, got.ID)
	assert.Equal(t, 1, open)
	assert.Equal(t, 1, all)
}

// outcomeFake records the standing awards handed to the outcome record, one list for each call.
type outcomeFake struct {
	calls [][]lifecycle.AwardFacts
	err   error
}

func (o *outcomeFake) ReadAwards(_ context.Context, _ evidence.Actor, _ string, _, _ uuid.UUID, a []lifecycle.AwardFacts) error {
	o.calls = append(o.calls, a)
	return o.err
}

func TestCorrectResponse_SupersedingAward_HandsItsFactsToTheOutcomeRecord(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	outcomes := &outcomeFake{}
	e.svc.WithOutcomes(outcomes)
	first, _, err := e.record("first", respAward(true))
	require.NoError(t, err)
	require.Len(t, outcomes.calls, 1, "a recorded award is read again (§7.4.18 step 8)")

	fixed := respAward(true)
	fixed.ContractValue, fixed.ReasonCategory = new("2600000.00"), new("best_value")
	_, _, err = e.correct("fix", first.ID, svcseal.CorrectInput{ResponseInput: fixed})
	require.NoError(t, err)
	require.Len(t, outcomes.calls, 2, "a superseding award is read again (§7.4.19 step 5)")
	require.Len(t, outcomes.calls[1], 1, "the superseded award no longer stands")
	assert.Equal(t, "2026-12-03", outcomes.calls[1][0].AwardedOn)
	assert.Equal(t, "2600000.00", *outcomes.calls[1][0].Value)
	assert.Equal(t, "best_value", *outcomes.calls[1][0].ReasonCategory)

	outcomes.err = errors.New("the outcome record is down")
	page, _, err := e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page, 1)
	_, _, err = e.correct("fix-failing", page[0].ID, svcseal.CorrectInput{ResponseInput: fixed})
	require.ErrorIs(t, err, outcomes.err, "a failure of the outcome record fails the correction")
	after, _, err := e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, page[0].ID, after[0].ID, "the failed correction stored nothing")
}

func TestCorrectResponse_NamingAnotherKind_AnswersSupersedeMismatchAndSupersedesNothing(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	first, _, err := e.record("first", respAward(true))
	require.NoError(t, err)
	other := sealing.ResponseClientVerdict

	_, _, err = e.correct("fix", first.ID, svcseal.CorrectInput{ResponseInput: respAward(true), SameKind: &other})
	assert.Equal(t, "SUPERSEDE_MISMATCH", codeName(t, err), "the kind cannot change (§7.4.19 step 3)")
	got, err := e.svc.Get(e.ctx, e.id, e.tender, first.ID)
	require.NoError(t, err)
	assert.False(t, got.Superseded)
}

func TestCorrectResponse_CallerOutsideTenderBDAndNotAdmin_AnswersRoleInsufficientAndSupersedesNothing(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	first, _, err := e.record("first", respAward(true))
	require.NoError(t, err)
	member := e.id
	member.Roles = []string{"tender_member"}

	_, _, err = e.svc.Correct(e.ctx, member, &write.Key{Value: "role", Fingerprint: "role"}, e.tender, first.ID,
		svcseal.CorrectInput{ResponseInput: svcseal.ResponseInput{ReceivedAt: time.Now().UTC(), AwardKind: new("letter_of_award"), AwardedOn: new("2026-12-03")}})
	assert.Equal(t, "ROLE_INSUFFICIENT", codeName(t, err), "a response is corrected by Tender/BD or a Tender Admin (§7.4.19 step 1)")
	got, err := e.svc.Get(e.ctx, e.id, e.tender, first.ID)
	require.NoError(t, err)
	assert.False(t, got.Superseded)
}

func TestListAndGetResponses(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	received := time.Now().UTC().Truncate(time.Second)
	first, _, err := e.record("one", svcseal.ResponseInput{Kind: sealing.ResponseClientVerdict, ReceivedAt: received.Add(-2 * time.Hour),
		Text: sealing.ResponseText{Notes: new("verdict note")}})
	require.NoError(t, err)
	fixed, _, err := e.correct("two", first.ID, svcseal.CorrectInput{ResponseInput: svcseal.ResponseInput{ReceivedAt: received.Add(-time.Hour)}})
	require.NoError(t, err)
	third, _, err := e.record("three", svcseal.ResponseInput{Kind: sealing.ResponseRevisedOfferRequestKind, ReceivedAt: received})
	require.NoError(t, err)

	page, more, err := e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 10})
	require.NoError(t, err)
	assert.False(t, more)
	require.Len(t, page, 2, "the superseded response is hidden")
	assert.Equal(t, []uuid.UUID{third.ID, fixed.ID}, []uuid.UUID{page[0].ID, page[1].ID}, "newest received first")

	all, _, err := e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 10, IncludeSuperseded: true})
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.True(t, all[2].Superseded)
	assert.Equal(t, "verdict note", *all[2].Text.Notes, "the texts are decrypted in the list")

	kind := sealing.ResponseClientVerdict
	byKind, _, err := e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 10, IncludeSuperseded: true, Kind: &kind})
	require.NoError(t, err)
	assert.Len(t, byKind, 2)

	paged, more, err := e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 1, IncludeSuperseded: true})
	require.NoError(t, err)
	assert.True(t, more)
	next, _, err := e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 5, IncludeSuperseded: true, After: &paged[0].Response})
	require.NoError(t, err)
	assert.Len(t, next, 2, "the cursor continues after the last response of the page")

	got, err := e.svc.Get(e.ctx, e.id, e.tender, first.ID)
	require.NoError(t, err)
	assert.Equal(t, "verdict note", *got.Text.Notes)
	_, err = e.svc.Get(e.ctx, e.id, e.tender, uuid.New())
	assert.Equal(t, "RESPONSE_NOT_FOUND", codeName(t, err))
	elsewhere := newRespEnv(t)
	_, err = elsewhere.svc.Get(elsewhere.ctx, elsewhere.id, elsewhere.tender, first.ID)
	assert.Equal(t, "RESPONSE_NOT_FOUND", codeName(t, err), "another tenant's response is not found")
}

func TestRecordRepeatsTheStateCheckUnderTheTenderLock(t *testing.T) {
	tests := []struct {
		name  string
		state string
		code  string
	}{
		{"a Tender closed before the lock", "lost", "TENDER_CLOSED"},
		{"a Tender moved to a state the kind does not allow", "on_hold", "RESPONSE_NOT_ALLOWED_IN_STATE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newRespEnv(t, "active", "submitted")
			e.lock.before = func() {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, e.tender, tt.state)
				require.NoError(t, err)
			}

			_, _, err := e.record("late", svcseal.ResponseInput{Kind: sealing.ResponseValidityExtensionReq, RequestedValidUntil: new("2027-01-01")})
			assert.Equal(t, tt.code, codeName(t, err), "the check passed before the lock and fails under it (§7.4.18)")
			assert.Equal(t, 1, e.lock.locks, "the refusal came from the one locked transaction")
			var count int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, e.tender).Scan(&count))
			assert.Zero(t, count, "a refused response writes nothing")
		})
	}
}

func TestCorrectOfAResponseSupersededBeforeTheInsertIsRefused(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	first, _, err := e.record("first", respAward(true))
	require.NoError(t, err)
	fix := respAward(true)
	fix.ReasonCategory = new("best_value")
	e.lock.before = func() {
		_, _, err := e.correct("rival", first.ID, svcseal.CorrectInput{ResponseInput: fix})
		require.NoError(t, err, "a second writer corrects the same response and commits first")
	}

	_, _, err = e.correct("late", first.ID, svcseal.CorrectInput{ResponseInput: fix})
	assert.Equal(t, "RESPONSE_ALREADY_SUPERSEDED", codeName(t, err), "the unique index refuses the second correction (§7.4.19)")
	var corrections int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE supersedes_response_id = $1`, first.ID).Scan(&corrections))
	assert.Equal(t, 1, corrections, "only the rival's correction stands")
}

// eventRecipients reads the recipients the Tender's event of the type carries.
func eventRecipients(t *testing.T, tender uuid.UUID, eventType string) []map[string]string {
	t.Helper()
	var raw []byte
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (payload::jsonb -> 'data' -> 'recipients')::text::bytea FROM outbox_events
		WHERE ordering_key = $1 AND event_type = $2`, tender.String(), eventType).Scan(&raw))
	var out []map[string]string
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func TestResponseEventRecipients(t *testing.T) {
	owner, contributor, bdOwner := uuid.New(), uuid.New(), uuid.New()
	dept := func(id uuid.UUID) map[string]string {
		return map[string]string{"kind": "department", "id": id.String()}
	}
	user := func(id uuid.UUID) map[string]string { return map[string]string{"kind": "user", "id": id.String()} }
	tests := []struct {
		name       string
		restricted bool
		bdOwner    *uuid.UUID
		want       func(issuer uuid.UUID) []map[string]string
	}{
		{"an ordinary Tender names the working departments and the issuer", false, nil, func(issuer uuid.UUID) []map[string]string {
			return []map[string]string{dept(owner), dept(contributor), user(issuer)}
		}},
		{"a restricted Tender names the issuer and the business-development owner only", true, &bdOwner, func(issuer uuid.UUID) []map[string]string {
			return []map[string]string{user(issuer), user(bdOwner)}
		}},
		{"a restricted Tender with no business-development owner names the issuer", true, nil, func(issuer uuid.UUID) []map[string]string {
			return []map[string]string{user(issuer)}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newRespEnv(t)
			stage := insertStage(t, e.id.TenantID, e.tender, "bid_preparation", false)
			_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version,
				eligibility, owning_department_id, contributing_department_ids) VALUES ($1, $2, $3, $4, 'offer', 'Offer', 'v1', 'generatable', $5, $6)`,
				uuid.New(), e.id.TenantID, e.tender, stage, owner, []uuid.UUID{contributor})
			require.NoError(t, err)
			_, err = admin(t).Exec(context.Background(), `UPDATE tender SET restricted = $2, bd_owner_user_id = $3 WHERE id = $1`, e.tender, tt.restricted, tt.bdOwner)
			require.NoError(t, err)

			first, _, err := e.record("recipients", svcseal.ResponseInput{Kind: sealing.ResponseEOIReply})
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.want(e.id.UserID), eventRecipients(t, e.tender, "TenderSubmissionResponseReceived"), "§6.2.4.3")

			_, _, err = e.correct("fix", first.ID, svcseal.CorrectInput{})
			require.NoError(t, err)
			var raw []byte
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT (payload::jsonb -> 'data' -> 'recipients')::text::bytea FROM outbox_events
				WHERE ordering_key = $1 AND payload::jsonb -> 'data' ->> 'supersedes_response_id' = $2`, e.tender.String(), first.ID.String()).Scan(&raw))
			var corrected []map[string]string
			require.NoError(t, json.Unmarshal(raw, &corrected))
			assert.ElementsMatch(t, tt.want(e.id.UserID), corrected, "a correction names the same recipients")
		})
	}
}

// responseJSONRows reads the JSON documents a query returns, one per row.
func responseJSONRows(t *testing.T, query string, args ...any) []map[string]any {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		require.NoError(t, rows.Scan(&raw))
		var doc map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &doc))
		out = append(out, doc)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestRecordAndCorrectWriteTheirEvidenceAndEventFacts(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	e.id.RequestID = "trace-response"
	in := respAward(true)
	in.Text = sealing.ResponseText{CounterpartyReason: new("Best technical score.")}
	first, _, err := e.record("first", in)
	require.NoError(t, err)
	second, _, err := e.correct("fix", first.ID, svcseal.CorrectInput{ResponseInput: in})
	require.NoError(t, err)
	plain, err := json.Marshal(in.Text)
	require.NoError(t, err)
	sum := sha256.Sum256(plain)
	hash := hex.EncodeToString(sum[:])

	entries := responseJSONRows(t, `SELECT payload::text FROM evidence_log WHERE chain_key = $1 AND entry_type = 'CounterpartyResponseRecorded' ORDER BY seq`, e.tender)
	require.Len(t, entries, 2)
	who := responseJSONRows(t, `SELECT json_build_object('kind', actor_kind, 'subject', actor_subject_id, 'trace', trace_id)::text FROM evidence_log
		WHERE chain_key = $1 AND entry_type = 'CounterpartyResponseRecorded' ORDER BY seq`, e.tender)
	for _, w := range who {
		assert.Equal(t, map[string]any{"kind": "person", "subject": e.id.UserID.String(), "trace": "trace-response"}, w,
			"the entry names who recorded it, on the Tender's chain")
	}
	recorded := map[string]any{"response_id": first.ID.String(), "kind": "award", "favourable": true, "award_kind": "letter_of_award", "text_hash": hash}
	assert.Subset(t, entries[0], recorded, "the recording binds the response, its grade and the hash of its text (§7.4.18 step 11)")
	assert.NotContains(t, entries[0], "supersedes_response_id")
	corrected := map[string]any{"response_id": second.ID.String(), "kind": "award", "favourable": true, "award_kind": "letter_of_award", "text_hash": hash,
		"supersedes_response_id": first.ID.String()}
	assert.Subset(t, entries[1], corrected, "the correction names the response it supersedes (§7.4.19 step 7)")

	events := responseJSONRows(t, `SELECT (payload::jsonb -> 'data')::text FROM outbox_events WHERE ordering_key = $1 AND event_type = 'TenderSubmissionResponseReceived'
		ORDER BY ordering_seq`, e.tender.String())
	require.Len(t, events, 2)
	assert.Subset(t, events[0], map[string]any{"response_id": first.ID.String(), "kind": "award", "favourable": true, "award_kind": "letter_of_award",
		"contract_value": "2500000.50", "currency": "AED", "awarded_on": "2026-12-03"})
	assert.NotContains(t, events[0], "supersedes_response_id")
	assert.Subset(t, events[1], map[string]any{"response_id": second.ID.String(), "favourable": true, "supersedes_response_id": first.ID.String()})
}

// answerAbsorbed is why a failure of the outside answer is not returned: the recorded response stands and the answer
// is marked failed, with a failure record for repair (§7.4.18 step 15).
const answerAbsorbed = "the outside answer follows the committed response"

func TestRecordingAResponseReturnsEveryStoreAndPeerFailure(t *testing.T) {
	absorbed := map[string]string{
		"Engine.CompleteNode": answerAbsorbed, "Reader.Instance": answerAbsorbed, "Failures.Record": answerAbsorbed,
		"Profiles.Latest": answerAbsorbed, "Moves.LiveInstances": answerAbsorbed, "Tx.RunInTx#3": answerAbsorbed,
		"Store.SetWorkflowCompletion": answerAbsorbed, "TenderStore.Stages": answerAbsorbed,
	}
	t.Run("a favourable award that answers the workflow", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newRespEnvWith(t, f, "active", "submitted")
			award := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
			var instance uuid.UUID
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, award).Scan(&instance))
			e.engine.live[instance] = []string{"AwaitAward"}
			in := respAward(true)
			in.Competitors = []sealing.Competitor{{Name: "Rival LLC", Price: new("2900000.00"), Currency: new("AED"), Rank: new(2)}}
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.record("award", in)
				return err
			}}
		}, absorbed, nil)
	})
	t.Run("an unfavourable award on a Tender with other Stages", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newRespEnvWith(t, f, "active", "submitted")
			insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
			insertStage(t, e.id.TenantID, e.tender, "generic", false)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.record("lost", respAward(false))
				return err
			}}
		}, absorbed, nil)
	})
	t.Run("a validity extension request", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newRespEnvWith(t, f, "active", "submitted")
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.record("v", svcseal.ResponseInput{Kind: sealing.ResponseValidityExtensionReq, RequestedValidUntil: new("2027-12-31")})
				return err
			}}
		}, absorbed, nil)
	})
	t.Run("a qualification result", func(t *testing.T) {
		sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
			e := newRespEnvWith(t, f)
			insertStage(t, e.id.TenantID, e.tender, "prequalification", false)
			document := insertDocumentVersion(t, e.id.TenantID, e.tender)
			return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
				_, _, err := e.record("q", svcseal.ResponseInput{Kind: sealing.ResponseQualificationResult, Favourable: new(true),
					DocumentVersionID: &document, Text: sealing.ResponseText{Notes: new("Called the client.")}})
				return err
			}}
		}, absorbed, nil)
	})
}

func TestCorrectingAndReadingResponsesReturnEveryStoreFailure(t *testing.T) {
	sweepFailures(t, func(t *testing.T, f *faults) failureScenario {
		e := newRespEnvWith(t, f, "active", "submitted")
		first, _, err := e.record("first", respAward(true))
		require.NoError(t, err)
		fixed := respAward(true)
		fixed.ContractValue = new("2600000.00")
		fixed.Text = sealing.ResponseText{Notes: new("Corrected after the client's call.")}
		return failureScenario{writes: tenderWrites(t, e.tender), run: func() error {
			got, _, err := e.correct("fix", first.ID, svcseal.CorrectInput{ResponseInput: fixed})
			if err != nil {
				return err
			}
			if _, err := e.svc.Get(e.ctx, e.id, e.tender, got.ID); err != nil {
				return err
			}
			_, _, err = e.svc.List(e.ctx, e.id, e.tender, sealing.ResponseFilter{Limit: 10})
			return err
		}}
	}, nil, nil)
}

// sealingDepts answers the department catalogue as set.
type sealingDepts struct {
	sys access.SystemDepartments
	err error
}

func (d sealingDepts) Resolve(context.Context, uuid.UUID) (access.SystemDepartments, error) {
	return d.sys, d.err
}

// sealingGrants answers the Tender ACL peer with one level for every caller; a level of none is no grant.
type sealingGrants struct {
	level access.Level
	err   error
}

func (g *sealingGrants) Check(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, bool) (access.Grant, error) {
	return access.Grant{Level: g.level}, g.err
}

func (g *sealingGrants) BatchCheck(_ context.Context, _ uuid.UUID, pairs []port.GrantPair) ([]access.Grant, error) {
	out := make([]access.Grant, len(pairs))
	for i := range out {
		out[i] = access.Grant{Level: g.level}
	}
	return out, g.err
}

// sealingCrypto counts the calls of the encryption service and fails or seals as set. A request runs on the test's
// goroutine, so the counts need no lock.
type sealingCrypto struct {
	openCrypto
	sealed     string
	encryptErr error
	onEncrypt  func()
	encrypts   int
	decrypts   int
	decryptErr error
	// decryptAs, when set, is what every decrypted item reads as.
	decryptAs []byte
}

func (c *sealingCrypto) Encrypt(ctx context.Context, tenantID uuid.UUID, table string, rowID uuid.UUID, plain []byte) (string, error) {
	c.encrypts++
	if f := c.onEncrypt; f != nil {
		c.onEncrypt = nil
		f()
	}
	switch {
	case c.encryptErr != nil:
		return "", c.encryptErr
	case c.sealed != "":
		return c.sealed, nil
	}
	return c.openCrypto.Encrypt(ctx, tenantID, table, rowID, plain)
}

func (c *sealingCrypto) Decrypt(ctx context.Context, tenantID uuid.UUID, items []port.Protected) ([][]byte, error) {
	c.decrypts++
	if c.decryptErr != nil {
		return nil, c.decryptErr
	}
	if c.decryptAs != nil {
		out := make([][]byte, len(items))
		for i := range out {
			out[i] = c.decryptAs
		}
		return out, nil
	}
	return c.openCrypto.Decrypt(ctx, tenantID, items)
}

// sealingHeldKey commits the key row of another request just before the first claim: what a request that holds the key
// leaves behind, appearing after the replay check.
type sealingHeldKey struct {
	port.IdempotencyStore
	t     *testing.T
	armed bool
}

func (k *sealingHeldKey) Claim(ctx context.Context, tenantID uuid.UUID, key, fingerprint string, lease *time.Time) (*idempotency.Record, error) {
	if k.armed {
		k.armed = false
		_, err := admin(k.t).Exec(context.Background(), `INSERT INTO idempotency_key (tenant_id, idempotency_key, fingerprint, lease_until, expires_at)
			VALUES ($1, $2, $3, now() + interval '6 hours', now() + interval '1 day')`, tenantID, key, fingerprint)
		require.NoError(k.t, err)
	}
	return k.IdempotencyStore.Claim(ctx, tenantID, key, fingerprint, lease)
}

type sealingCorrectionOpts struct {
	deptsErr error
	grants   *sealingGrants
	crypto   *sealingCrypto
	faults   *faults
	keys     port.IdempotencyStore
}

// sealingCorrection is the Responses service of a Submitted Tender behind the real router, with the peers the options set.
type sealingCorrection struct {
	*respEnv
	api    *httpAPI
	crypto *sealingCrypto
	grants *sealingGrants
}

func newSealingCorrection(t *testing.T, o sealingCorrectionOpts) *sealingCorrection {
	t.Helper()
	tenant, tender := acceptedTender(t)
	bciFill(t, tender, "AED", "100.00", "0", "20.00", "30.00")
	for _, s := range []string{"active", "submitted"} {
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, tender, s)
		require.NoError(t, err)
	}
	if o.grants == nil {
		o.grants = &sealingGrants{level: access.LevelEdit}
	}
	if o.crypto == nil {
		o.crypto = &sealingCrypto{}
	}
	if o.keys == nil {
		o.keys = pgidem.NewStore()
	}
	pool := tenantPool(t, postgres.RoleApp)
	store := pglc.NewStore(pool)
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, o.keys)
	depts := sealingDepts{sys: access.SystemDepartments{TenderBD: uuid.New()}, err: o.deptsErr}
	tenders := svclc.NewTenders(svclc.NewAccess(depts, o.grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), writes, openCrypto{})
	prof, err := profile.Parse([]byte(respProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(gomock.NewController(t))
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(prof, nil).AnyTimes()
	e := &respEnv{engine: &respEngine{live: map[uuid.UUID][]string{}}, lock: &lockHook{TenderAccess: svclc.NewGate(tenders)}, tender: tender, ctx: asTenant(tenant),
		id: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}}
	deps := svcseal.ResponseDeps{
		Tx: tx, Store: pgseal.NewStore(pool), Refs: pgseal.NewStore(pool), Tenders: e.lock, Moves: tenders, Reader: e.engine,
		Engine: e.engine, Profiles: profiles, Failures: svclc.NewRecorder(store, pgevidence.NewLog(), "counterparty_response"),
		Crypto: o.crypto, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Writes: writes,
	}
	if o.faults != nil {
		faultDeps(t, o.faults, &deps)
	}
	e.svc = svcseal.NewResponses(deps)
	return &sealingCorrection{respEnv: e, crypto: o.crypto, grants: o.grants,
		api: newHTTPAPI(t, sealinghttp.Routes(sealinghttp.Services{Responses: e.svc}))}
}

// recorded records a favourable award with no text and answers its id.
func (e *sealingCorrection) recorded(t *testing.T) uuid.UUID {
	t.Helper()
	got, _, err := e.record("first-"+uuid.NewString(), respAward(true))
	require.NoError(t, err)
	return got.ID
}

// sibling makes another Tender of the same tenant and records an answer to it, answering the answer's id.
func (e *sealingCorrection) sibling(t *testing.T) (tender, response uuid.UUID) {
	t.Helper()
	tender = uuid.New()
	require.NoError(t, insertTender(asTenant(e.id.TenantID), tenantPool(t, postgres.RoleApp), tender, e.id.TenantID))
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = 'assessing' WHERE id = $1`, tender)
	require.NoError(t, err)
	got, _, err := e.svc.Record(e.ctx, e.id, &write.Key{Value: "sibling-" + uuid.NewString(), Fingerprint: "sibling"}, tender,
		svcseal.ResponseInput{Kind: sealing.ResponseEOIReply, ReceivedAt: time.Now().UTC().Truncate(time.Second)})
	require.NoError(t, err)
	return tender, got.ID
}

func (e *sealingCorrection) path(tender, response uuid.UUID) string {
	return "/api/v1/tenders/" + tender.String() + "/counterparty-responses/" + response.String() + "/correction"
}

// corrections counts the responses that supersede the response.
func (e *sealingCorrection) corrections(t *testing.T, of uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE supersedes_response_id = $1`, of).Scan(&n))
	return n
}

func (e *sealingCorrection) keyRows(t *testing.T, key string) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM idempotency_key WHERE tenant_id = $1 AND idempotency_key = $2`,
		e.id.TenantID, key).Scan(&n))
	return n
}

// sealingFix is a full restatement of the award the tests record, with its texts.
func sealingFix() map[string]any {
	body := awardBody()
	delete(body, "kind")
	return body
}

func TestCorrectionRouteRefusesTheCaller(t *testing.T) {
	tests := []struct {
		name       string
		member     bool
		deptsErr   error
		restricted bool
		level      access.Level
		grantErr   error
		noTender   bool
		status     int
		code       string
	}{
		{name: "a non-admin caller while the department catalogue is down", member: true, deptsErr: errcode.New(errcode.DepartmentsUnavailable, ""),
			status: http.StatusServiceUnavailable, code: "DEPARTMENTS_UNAVAILABLE"},
		{name: "a restricted Tender with a view grant", restricted: true, level: access.LevelView, status: http.StatusForbidden, code: "GRANT_LEVEL_INSUFFICIENT"},
		{name: "a restricted Tender with no grant", restricted: true, level: access.LevelNone, status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
		{name: "a restricted Tender while the Tender ACL peer is down", restricted: true, grantErr: errcode.New(errcode.TenderACLUnavailable, ""),
			status: http.StatusServiceUnavailable, code: "TENDER_ACL_UNAVAILABLE"},
		{name: "a Tender that does not exist", noTender: true, status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			grants := &sealingGrants{level: access.LevelEdit}
			e := newSealingCorrection(t, sealingCorrectionOpts{deptsErr: tt.deptsErr, grants: grants})
			first := e.recorded(t)
			if tt.restricted {
				_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
				require.NoError(t, err)
				grants.level, grants.err = tt.level, tt.grantErr
			}
			caller, tender := e.id, e.tender
			if tt.member {
				caller.Roles = []string{"tender_member"}
			}
			if tt.noTender {
				tender = uuid.New()
			}
			writes := tenderWrites(t, e.tender)
			before := writes()

			e.api.keyed(caller, http.MethodPost, e.path(tender, first), sealingFix()).refused(t, tt.status, tt.code)
			assert.Zero(t, e.corrections(t, first), "a refused correction writes no response")
			assert.Equal(t, before, writes(), "and no evidence entry or event")
		})
	}
}

func TestCorrectionRouteNamesWhatIsNotFound(t *testing.T) {
	tests := []struct {
		name   string
		status int
		code   string
		call   func(t *testing.T, e *sealingCorrection, first uuid.UUID) *apiResponse
	}{
		{"a response of another Tender of the same tenant", http.StatusNotFound, "RESPONSE_NOT_FOUND",
			func(t *testing.T, e *sealingCorrection, _ uuid.UUID) *apiResponse {
				_, elsewhere := e.sibling(t)
				return e.api.keyed(e.id, http.MethodPost, e.path(e.tender, elsewhere), sealingFix())
			}},
		{"a Tender of another tenant", http.StatusNotFound, "TENDER_NOT_FOUND",
			func(t *testing.T, e *sealingCorrection, first uuid.UUID) *apiResponse {
				tenant, _ := acceptedTender(t)
				other := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
				return e.api.keyed(other, http.MethodPost, e.path(e.tender, first), sealingFix())
			}},
		{"a response of another tenant", http.StatusNotFound, "RESPONSE_NOT_FOUND",
			func(t *testing.T, e *sealingCorrection, first uuid.UUID) *apiResponse {
				tenant, tender := acceptedTender(t)
				other := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
				return e.api.keyed(other, http.MethodPost, e.path(tender, first), sealingFix())
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSealingCorrection(t, sealingCorrectionOpts{})
			first := e.recorded(t)
			writes := tenderWrites(t, e.tender)
			before := writes()

			tt.call(t, e, first).refused(t, tt.status, tt.code)
			assert.Zero(t, e.corrections(t, first), "the response is not corrected")
			assert.Equal(t, before, writes())
		})
	}
}

func TestCorrectionRouteAnswers500WhenAReadFails(t *testing.T) {
	tests := []struct {
		name   string
		target string
		extra  map[string]any
	}{
		{"the response store read", "Store.Response#1", nil},
		{"the submission lookup", "Refs.CurrentSubmission#1", map[string]any{"submission_id": uuid.NewString()}},
		{"the document version lookup", "Refs.LiveDocumentVersion#1", map[string]any{"document_version_id": uuid.NewString()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFaults()
			f.target = tt.target
			e := newSealingCorrection(t, sealingCorrectionOpts{faults: f})
			first := e.recorded(t)
			writes := tenderWrites(t, e.tender)
			before := writes()
			body := sealingFix()
			for k, v := range tt.extra {
				body[k] = v
			}

			f.armed = true
			e.api.keyed(e.id, http.MethodPost, e.path(e.tender, first), body).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
			assert.Contains(t, f.calls, faultCall{id: tt.target}, "the failing call was reached")
			assert.Zero(t, e.corrections(t, first))
			assert.Equal(t, before, writes())
		})
	}
}

func TestCorrectionRouteRefusesTheBody(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, e *sealingCorrection, body map[string]any)
		code   string
	}{
		{"a document version that does not exist", func(_ *testing.T, _ *sealingCorrection, body map[string]any) {
			body["document_version_id"] = uuid.NewString()
		}, "DOCUMENT_REFERENCE_INVALID"},
		{"a document version of another Tender", func(t *testing.T, e *sealingCorrection, body map[string]any) {
			elsewhere, _ := e.sibling(t)
			body["document_version_id"] = insertDocumentVersion(t, e.id.TenantID, elsewhere).String()
		}, "DOCUMENT_REFERENCE_INVALID"},
		{"a submission that is not a current record of the Tender", func(_ *testing.T, _ *sealingCorrection, body map[string]any) {
			body["submission_id"] = uuid.NewString()
		}, "SUBMISSION_REFERENCE_INVALID"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSealingCorrection(t, sealingCorrectionOpts{})
			first := e.recorded(t)
			body := sealingFix()
			tt.change(t, e, body)
			writes := tenderWrites(t, e.tender)
			before := writes()

			e.api.keyed(e.id, http.MethodPost, e.path(e.tender, first), body).refused(t, http.StatusUnprocessableEntity, tt.code)
			assert.Zero(t, e.corrections(t, first))
			assert.Equal(t, before, writes())
		})
	}
}

func TestResponseTexts_AreStoredSealedAndLeaveOnlyTheirHash(t *testing.T) {
	// The fake seals every text as base64 of an empty object, which the pass-through decrypt can still open.
	e := newSealingCorrection(t, sealingCorrectionOpts{crypto: &sealingCrypto{sealed: "e30="}})
	in := respAward(true)
	in.Text = sealing.ResponseText{CounterpartyReason: new("Best technical score."), Notes: new("Called the client.")}

	first, _, err := e.record("first", in)
	require.NoError(t, err)
	second, _, err := e.correct("fix", first.ID, svcseal.CorrectInput{ResponseInput: in})
	require.NoError(t, err)

	for _, id := range []uuid.UUID{first.ID, second.ID} {
		var row string
		require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT row_to_json(r)::text FROM counterparty_response r WHERE id = $1`, id).Scan(&row))
		assert.Contains(t, row, "e30=")
		assert.NotContains(t, row, "Best technical score.")
		assert.NotContains(t, row, "Called the client.")
	}
	var written string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT
		(SELECT string_agg(payload::text, ' ') FROM evidence_log WHERE chain_key = $1) ||
		(SELECT string_agg(payload::text, ' ') FROM outbox_events WHERE ordering_key = $1::text)`, e.tender).Scan(&written))
	assert.NotContains(t, written, "Best technical score.")
	assert.NotContains(t, written, "Called the client.")
}

func TestCorrectionRouteStoresNoTextAsNothing(t *testing.T) {
	tests := []struct {
		name      string
		sealed    string
		dropTexts bool
		encrypts  int
		protected *string
	}{
		{name: "neither reason nor notes", dropTexts: true, encrypts: 0, protected: nil},
		{name: "a stored text that is the redacted marker", sealed: "redacted", encrypts: 1, protected: new("redacted")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSealingCorrection(t, sealingCorrectionOpts{crypto: &sealingCrypto{sealed: tt.sealed}})
			first := e.recorded(t)
			body := sealingFix()
			if tt.dropTexts {
				delete(body, "counterparty_reason")
				delete(body, "notes")
			}
			key := uuid.NewString()
			path := e.path(e.tender, first)

			created := e.api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
			assert.Nil(t, created["counterparty_reason"])
			assert.Nil(t, created["notes"])
			assert.Equal(t, tt.encrypts, e.crypto.encrypts, "the encryption service is called only for a text")
			var protected *string
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT protected FROM counterparty_response WHERE id = $1`, created["id"]).Scan(&protected))
			assert.Equal(t, tt.protected, protected)

			replayed := e.api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
			assert.Equal(t, created["id"], replayed["id"])
			assert.Nil(t, replayed["counterparty_reason"])
			assert.Nil(t, replayed["notes"])
			assert.Zero(t, e.crypto.decrypts, "nothing is decrypted, on the reply or on the replay")
		})
	}
}

func TestCorrectionRouteAnswers503WhenTheTextCannotBeSealed(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	first := e.recorded(t)
	writes := tenderWrites(t, e.tender)
	before := writes()
	key := uuid.NewString()
	path := e.path(e.tender, first)

	e.crypto.encryptErr = errcode.New(errcode.EncryptionUnavailable, "")
	e.api.do(e.id, http.MethodPost, path, sealingFix(), "Idempotency-Key", key).refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")
	assert.Zero(t, e.corrections(t, first), "no response row")
	assert.Zero(t, e.keyRows(t, key), "no key row, so the retry runs from the start")
	assert.Equal(t, before, writes())

	e.crypto.encryptErr = nil
	e.api.do(e.id, http.MethodPost, path, sealingFix(), "Idempotency-Key", key).ok(t, http.StatusCreated)
	assert.Equal(t, 1, e.corrections(t, first))
}

func TestCorrectionRouteRollsBackWhenTheDepartmentLookupFails(t *testing.T) {
	f := newFaults()
	f.target = "Tenders.WorkingDepartments#1"
	e := newSealingCorrection(t, sealingCorrectionOpts{faults: f})
	first := e.recorded(t)
	writes := tenderWrites(t, e.tender)
	before := writes()
	key := uuid.NewString()

	f.armed = true
	e.api.do(e.id, http.MethodPost, e.path(e.tender, first), sealingFix(), "Idempotency-Key", key).refused(t, http.StatusInternalServerError, "INTERNAL_ERROR")
	assert.Contains(t, f.calls, faultCall{id: f.target, inTx: true}, "the lookup failed inside the write transaction")
	assert.Zero(t, e.corrections(t, first), "the response insert is rolled back")
	assert.Zero(t, e.keyRows(t, key), "so is the key claim")
	assert.Equal(t, before, writes(), "and the evidence entry")
}

func TestCorrectionRouteAnswersARepeatedKey(t *testing.T) {
	tests := []struct {
		name   string
		change func(body map[string]any)
		status int
		code   string
	}{
		{name: "the same body answers the first correction", change: func(map[string]any) {}, status: http.StatusCreated},
		{name: "another body is refused", change: func(body map[string]any) { body["contract_value"] = "2700000.00" },
			status: http.StatusUnprocessableEntity, code: "IDEMPOTENCY_KEY_REUSED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSealingCorrection(t, sealingCorrectionOpts{})
			first := e.recorded(t)
			key := uuid.NewString()
			path := e.path(e.tender, first)
			created := e.api.do(e.id, http.MethodPost, path, sealingFix(), "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
			writes := tenderWrites(t, e.tender)
			before := writes()

			again := sealingFix()
			tt.change(again)
			res := e.api.do(e.id, http.MethodPost, path, again, "Idempotency-Key", key)
			if tt.code != "" {
				res.refused(t, tt.status, tt.code)
			} else {
				assert.Equal(t, created["id"], res.ok(t, tt.status).JSON(t)["id"])
			}
			assert.Equal(t, 1, e.corrections(t, first), "one correction row")
			assert.Equal(t, before, writes(), "no new evidence entry or event")
		})
	}
}

func TestCorrectionRouteReplayAfterLosingAccessIsNotFound(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	first := e.recorded(t)
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	key := uuid.NewString()
	path := e.path(e.tender, first)
	e.api.do(e.id, http.MethodPost, path, sealingFix(), "Idempotency-Key", key).ok(t, http.StatusCreated)

	e.grants.level = access.LevelNone
	e.api.do(e.id, http.MethodPost, path, sealingFix(), "Idempotency-Key", key).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.Equal(t, 1, e.corrections(t, first))
}

func TestCorrectionRouteReplayOfAMissingResponseIsNotFound(t *testing.T) {
	tests := []struct {
		name   string
		result func(t *testing.T, e *sealingCorrection) uuid.UUID
	}{
		{"the stored correction row is gone", func(*testing.T, *sealingCorrection) uuid.UUID { return uuid.New() }},
		{"the stored correction belongs to another Tender", func(t *testing.T, e *sealingCorrection) uuid.UUID {
			_, elsewhere := e.sibling(t)
			return elsewhere
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSealingCorrection(t, sealingCorrectionOpts{})
			first := e.recorded(t)
			key := uuid.NewString()
			path := e.path(e.tender, first)
			e.api.do(e.id, http.MethodPost, path, sealingFix(), "Idempotency-Key", key).ok(t, http.StatusCreated)
			_, err := admin(t).Exec(context.Background(), `UPDATE idempotency_key SET result_id = $3 WHERE tenant_id = $1 AND idempotency_key = $2`,
				e.id.TenantID, key, tt.result(t, e))
			require.NoError(t, err)

			e.api.do(e.id, http.MethodPost, path, sealingFix(), "Idempotency-Key", key).refused(t, http.StatusNotFound, "RESPONSE_NOT_FOUND")
		})
	}
}

func TestCorrectionRouteAnswersAKeyThatAppearsBeforeTheWrite(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	first := e.recorded(t)
	key := uuid.NewString()
	path := e.path(e.tender, first)
	var rival map[string]any
	e.crypto.onEncrypt = func() {
		rival = e.api.do(e.id, http.MethodPost, path, sealingFix(), "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	}

	got := e.api.do(e.id, http.MethodPost, path, sealingFix(), "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	require.NotNil(t, rival, "the same request committed between the replay check and the write")
	assert.Equal(t, rival["id"], got["id"], "the stored correction is answered")
	assert.Equal(t, 1, e.corrections(t, first), "no second row")
}

func TestCorrectionRouteRefusesAKeyHeldByAnotherRequest(t *testing.T) {
	keys := &sealingHeldKey{IdempotencyStore: pgidem.NewStore(), t: t}
	e := newSealingCorrection(t, sealingCorrectionOpts{keys: keys})
	first := e.recorded(t)
	writes := tenderWrites(t, e.tender)
	before := writes()

	keys.armed = true
	e.api.keyed(e.id, http.MethodPost, e.path(e.tender, first), sealingFix()).refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")
	assert.False(t, keys.armed, "the key was claimed while another row held it")
	assert.Zero(t, e.corrections(t, first))
	assert.Equal(t, before, writes())
}

// sealingParkedClaim parks the armed claim after it has inserted the key row, so that request holds the row inside its
// transaction until release closes. pid is the database backend of that transaction.
type sealingParkedClaim struct {
	port.IdempotencyStore
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
	pid     int32
}

func (k *sealingParkedClaim) Claim(ctx context.Context, tenantID uuid.UUID, key, fingerprint string, lease *time.Time) (*idempotency.Record, error) {
	parked := k.armed.CompareAndSwap(true, false)
	rec, err := k.IdempotencyStore.Claim(ctx, tenantID, key, fingerprint, lease)
	if !parked || err != nil {
		return rec, err
	}
	tx, ok := postgres.TxFrom(ctx)
	if !ok {
		return nil, postgres.ErrNoTx
	}
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&k.pid); err != nil {
		return nil, err
	}
	close(k.entered)
	select {
	case <-k.release:
		return rec, nil
	case <-time.After(30 * time.Second):
		return nil, errors.New("the parked claim was never released")
	}
}

func TestCorrectionRoute_TwoRequestsWithOneKeyAndBody_SecondWaitsOnTheKeyRowAndReplaysTheFirstAnswer(t *testing.T) {
	keys := &sealingParkedClaim{IdempotencyStore: pgidem.NewStore(), entered: make(chan struct{}), release: make(chan struct{})}
	e := newSealingCorrection(t, sealingCorrectionOpts{keys: keys})
	first := e.recorded(t)
	path, key := e.path(e.tender, first), uuid.NewString()
	// Without a text neither request calls the encryption fake, whose counters are unguarded.
	body := sealingFix()
	delete(body, "counterparty_reason")
	delete(body, "notes")
	var running sync.WaitGroup
	release := sync.OnceFunc(func() { close(keys.release) })
	t.Cleanup(func() {
		release()
		running.Wait()
	})
	send := func() <-chan *apiResponse {
		out := make(chan *apiResponse, 1)
		running.Add(1)
		go func() {
			defer running.Done()
			out <- e.api.do(e.id, http.MethodPost, path, body, "Idempotency-Key", key)
		}()
		return out
	}
	answer := func(from <-chan *apiResponse, who string) *apiResponse {
		select {
		case res := <-from:
			return res
		case <-time.After(30 * time.Second):
			t.Fatalf("the %s request was not answered", who)
			return nil
		}
	}

	keys.armed.Store(true)
	firstAnswer := send()
	select {
	case <-keys.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the first request did not claim the key")
	}
	secondAnswer := send()
	watcher := admin(t)
	require.Eventually(t, func() bool {
		var waiting int
		err := watcher.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))
			AND wait_event_type = 'Lock' AND query LIKE '%INSERT INTO idempotency_key%'`, keys.pid).Scan(&waiting)
		return err == nil && waiting == 1
	}, 30*time.Second, 5*time.Millisecond, "the second request waits on the key row the first one holds (§10.3 rule 4)")
	select {
	case res := <-secondAnswer:
		t.Fatalf("the second request was answered while the first held the key: %d %s", res.Status, res.Body)
	default:
	}

	release()
	won, again := answer(firstAnswer, "first"), answer(secondAnswer, "second")

	created := won.ok(t, http.StatusCreated).JSON(t)
	assert.NotEmpty(t, created["id"])
	assert.Equal(t, created, again.ok(t, http.StatusCreated).JSON(t), "the second request replays the first answer, not IDEMPOTENCY_KEY_IN_FLIGHT")
	assert.Equal(t, 1, e.corrections(t, first), "one correction stored")
}

func sealingRecordPath(tender uuid.UUID) string {
	return "/api/v1/tenders/" + tender.String() + "/counterparty-responses"
}

// sealingVerdict is an answer that every working state of a Tender takes.
func sealingVerdict() map[string]any {
	return map[string]any{"kind": "client_verdict", "received_at": "2026-12-03T10:00:00Z"}
}

func sealingResponseCount(t *testing.T, tender uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, tender).Scan(&n))
	return n
}

// sealingSetState puts the Tender in a state the move table would not reach from where it is.
func sealingSetState(t *testing.T, tender uuid.UUID, state string) {
	t.Helper()
	held := "NULL"
	if state == "on_hold" {
		held = "'submitted'"
	}
	asReplica(t, "UPDATE tender SET state = '"+state+"', held_from_state = "+held+" WHERE id = '"+tender.String()+"'")
}

// sealingFields lists the field of each entry of a problem's validationErrors, in the order the problem names them.
func sealingFields(t *testing.T, res *apiResponse) []string {
	t.Helper()
	var problem struct {
		Errors []struct {
			Field string `json:"field"`
		} `json:"validationErrors"`
	}
	require.NoError(t, json.Unmarshal(res.Body, &problem), "body: %s", res.Body)
	var out []string
	for _, e := range problem.Errors {
		out = append(out, e.Field)
	}
	return out
}

func TestRecordRouteOnAnotherTenantsTenderIsNotFound(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	tenant, _ := acceptedTender(t)
	other := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}
	writes := tenderWrites(t, e.tender)
	before := writes()

	e.api.keyed(other, http.MethodPost, sealingRecordPath(e.tender), sealingVerdict()).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.Zero(t, sealingResponseCount(t, e.tender))
	assert.Equal(t, before, writes())
}

func TestRecordRouteRefusesTheBody(t *testing.T) {
	valid := `"kind":"client_verdict","received_at":"2026-12-03T10:00:00Z"`
	tests := []struct {
		name   string
		body   string
		fields []string
	}{
		{name: "a body that is not JSON", body: `{`},
		{name: "a second JSON value", body: `{` + valid + `}{` + valid + `}`},
		{name: "a received_at that is not a timestamp", body: `{"kind":"client_verdict","received_at":"yesterday"}`},
		{name: "a favourable that is not a bool", body: `{` + valid + `,"favourable":"yes"}`, fields: []string{"favourable"}},
		{name: "several invalid fields", body: `{` + valid + `,"awarded_on":"12/03","contract_value":"1.234","currency":"aed","notes":"` +
			strings.Repeat("a", 5001) + `"}`, fields: []string{"awarded_on", "contract_value", "currency", "notes"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSealingCorrection(t, sealingCorrectionOpts{})
			writes := tenderWrites(t, e.tender)
			before := writes()

			res := e.api.keyed(e.id, http.MethodPost, sealingRecordPath(e.tender), tt.body)
			res.refused(t, http.StatusBadRequest, "VALIDATION_FAILED")
			if tt.fields != nil {
				got := sealingFields(t, res)
				require.NotEmpty(t, got)
				assert.ElementsMatch(t, tt.fields, got, "one entry per failing field")
				if len(tt.fields) == 1 {
					assert.Equal(t, tt.fields[0], got[0])
				}
			}
			assert.Zero(t, sealingResponseCount(t, e.tender))
			assert.Equal(t, before, writes())
		})
	}
}

func TestRecordRouteTakesTheLimits(t *testing.T) {
	tests := []struct {
		name string
		add  map[string]any
	}{
		{"a reason_category of 64 characters", map[string]any{"reason_category": "a" + strings.Repeat("b", 63)}},
		{"texts of 5000 characters, the notes of multi-byte ones", map[string]any{
			"counterparty_reason": strings.Repeat("a", 5000), "notes": strings.Repeat("世", 5000)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSealingCorrection(t, sealingCorrectionOpts{})
			body := sealingVerdict()
			for k, v := range tt.add {
				body[k] = v
			}

			got := e.api.keyed(e.id, http.MethodPost, sealingRecordPath(e.tender), body).ok(t, http.StatusCreated).JSON(t)
			for k, v := range tt.add {
				assert.Equal(t, v, got[k], k)
			}
			assert.Equal(t, 1, sealingResponseCount(t, e.tender))
		})
	}
}

func TestRecordRouteRefusesAStateTheKindDoesNotTake(t *testing.T) {
	for _, state := range []string{"received", "on_hold"} {
		t.Run(state, func(t *testing.T) {
			e := newSealingCorrection(t, sealingCorrectionOpts{})
			sealingSetState(t, e.tender, state)
			writes := tenderWrites(t, e.tender)
			before := writes()

			e.api.keyed(e.id, http.MethodPost, sealingRecordPath(e.tender), sealingVerdict()).refused(t, http.StatusConflict, "RESPONSE_NOT_ALLOWED_IN_STATE")
			assert.Zero(t, sealingResponseCount(t, e.tender))
			assert.Equal(t, before, writes())
		})
	}
}

func TestRecordRouteChecksTheFieldsBeforeTheState(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	sealingSetState(t, e.tender, "assessing")
	missingDate := awardBody()
	delete(missingDate, "awarded_on")

	e.api.keyed(e.id, http.MethodPost, sealingRecordPath(e.tender), missingDate).refused(t, http.StatusUnprocessableEntity, "RESPONSE_FIELDS_INVALID")
	e.api.keyed(e.id, http.MethodPost, sealingRecordPath(e.tender), awardBody()).refused(t, http.StatusConflict, "RESPONSE_NOT_ALLOWED_IN_STATE")
	assert.Zero(t, sealingResponseCount(t, e.tender))
}

func TestRecordRouteStoresNoTextAsNothing(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	key := uuid.NewString()
	path := sealingRecordPath(e.tender)

	created := e.api.do(e.id, http.MethodPost, path, sealingVerdict(), "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Nil(t, created["counterparty_reason"])
	assert.Nil(t, created["notes"])
	assert.Zero(t, e.crypto.encrypts, "the encryption service is called only for a text")
	var protected *string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT protected FROM counterparty_response WHERE id = $1`, created["id"]).Scan(&protected))
	assert.Nil(t, protected)

	replayed := e.api.do(e.id, http.MethodPost, path, sealingVerdict(), "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, created["id"], replayed["id"])
	assert.Zero(t, e.crypto.decrypts, "nothing is decrypted, on the reply or on the replay")
}

func TestRecordRouteReplayOfRedactedTextsAnswersNull(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	key := uuid.NewString()
	path := sealingRecordPath(e.tender)
	created := e.api.do(e.id, http.MethodPost, path, awardBody(), "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	require.NotNil(t, created["counterparty_reason"])
	asReplica(t, "UPDATE counterparty_response SET protected = 'redacted' WHERE id = '"+created["id"].(string)+"'")
	e.crypto.decrypts = 0

	replayed := e.api.do(e.id, http.MethodPost, path, awardBody(), "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, created["id"], replayed["id"])
	assert.Nil(t, replayed["counterparty_reason"])
	assert.Nil(t, replayed["notes"])
	assert.Zero(t, e.crypto.decrypts, "a redacted text is not decrypted")
}

func TestRecordRouteReplayAfterLosingAccessIsNotFound(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
	require.NoError(t, err)
	key := uuid.NewString()
	path := sealingRecordPath(e.tender)
	e.api.do(e.id, http.MethodPost, path, sealingVerdict(), "Idempotency-Key", key).ok(t, http.StatusCreated)

	e.grants.level = access.LevelNone
	e.api.do(e.id, http.MethodPost, path, sealingVerdict(), "Idempotency-Key", key).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.Equal(t, 1, sealingResponseCount(t, e.tender))
}

func TestRecordRouteReplayAfterLosingTheRoleStillAnswers(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	working := uuid.New()
	stage := insertStage(t, e.id.TenantID, e.tender, "bid_preparation", false)
	_, err := admin(t).Exec(context.Background(), `INSERT INTO deliverable (id, tenant_id, tender_id, stage_id, deliverable_key, title, profile_version,
		eligibility, owning_department_id, contributing_department_ids) VALUES ($1, $2, $3, $4, 'offer', 'Offer', 'v1', 'generatable', $5, $6)`,
		uuid.New(), e.id.TenantID, e.tender, stage, working, []uuid.UUID{})
	require.NoError(t, err)
	key := uuid.NewString()
	path := sealingRecordPath(e.tender)
	created := e.api.do(e.id, http.MethodPost, path, sealingVerdict(), "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)

	member := identity.Identity{TenantID: e.id.TenantID, UserID: e.id.UserID, Departments: map[uuid.UUID]identity.Level{working: identity.LevelPreparator}}
	replayed := e.api.do(member, http.MethodPost, path, sealingVerdict(), "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	assert.Equal(t, created["id"], replayed["id"], "the stored response is answered to a caller still in a working department")

	outsider := identity.Identity{TenantID: e.id.TenantID, UserID: e.id.UserID, Departments: map[uuid.UUID]identity.Level{uuid.New(): identity.LevelPreparator}}
	e.api.do(outsider, http.MethodPost, path, sealingVerdict(), "Idempotency-Key", key).refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.Equal(t, 1, sealingResponseCount(t, e.tender))
}

func TestRecordRouteRefusesAKeyUsedForAnotherRequest(t *testing.T) {
	tests := []struct {
		name string
		path func(t *testing.T, e *sealingCorrection) string
		body func() map[string]any
	}{
		{"another body", func(_ *testing.T, e *sealingCorrection) string { return sealingRecordPath(e.tender) },
			func() map[string]any { b := sealingVerdict(); b["notes"] = "another"; return b }},
		{"another Tender", func(t *testing.T, e *sealingCorrection) string {
			elsewhere, _ := e.sibling(t)
			return sealingRecordPath(elsewhere)
		}, sealingVerdict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSealingCorrection(t, sealingCorrectionOpts{})
			key := uuid.NewString()
			e.api.do(e.id, http.MethodPost, sealingRecordPath(e.tender), sealingVerdict(), "Idempotency-Key", key).ok(t, http.StatusCreated)
			writes := tenderWrites(t, e.tender)
			before := writes()
			path := tt.path(t, e)

			e.api.do(e.id, http.MethodPost, path, tt.body(), "Idempotency-Key", key).refused(t, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED")
			assert.Equal(t, 1, sealingResponseCount(t, e.tender))
			assert.Equal(t, before, writes())
		})
	}
}

func TestRecordRouteAnswersAKeyThatAppearsBeforeTheWrite(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	award := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, award).Scan(&instance))
	e.engine.live[instance] = []string{"AwaitAward"}
	key := uuid.NewString()
	path := sealingRecordPath(e.tender)
	var rival map[string]any
	e.crypto.onEncrypt = func() {
		rival = e.api.do(e.id, http.MethodPost, path, awardBody(), "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
		e.engine.live[instance] = []string{"AwaitAward"}
	}

	got := e.api.do(e.id, http.MethodPost, path, awardBody(), "Idempotency-Key", key).ok(t, http.StatusCreated).JSON(t)
	require.NotNil(t, rival, "the same request committed between the replay check and the write")
	assert.Equal(t, rival["id"], got["id"], "the stored response is answered")
	assert.Equal(t, 1, sealingResponseCount(t, e.tender), "no second row")
	assert.Len(t, e.engine.calls, 1, "the replay posts no outside answer, though the receive task still waits")
}

func TestRecordRouteReplayOfAMissingResponseIsNotFound(t *testing.T) {
	tests := []struct {
		name   string
		result func(t *testing.T, e *sealingCorrection) uuid.UUID
	}{
		{"the stored response row is gone", func(*testing.T, *sealingCorrection) uuid.UUID { return uuid.New() }},
		{"the stored response belongs to another Tender", func(t *testing.T, e *sealingCorrection) uuid.UUID {
			_, elsewhere := e.sibling(t)
			return elsewhere
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newSealingCorrection(t, sealingCorrectionOpts{})
			key := uuid.NewString()
			path := sealingRecordPath(e.tender)
			e.api.do(e.id, http.MethodPost, path, sealingVerdict(), "Idempotency-Key", key).ok(t, http.StatusCreated)
			_, err := admin(t).Exec(context.Background(), `UPDATE idempotency_key SET result_id = $3 WHERE tenant_id = $1 AND idempotency_key = $2`,
				e.id.TenantID, key, tt.result(t, e))
			require.NoError(t, err)

			e.api.do(e.id, http.MethodPost, path, sealingVerdict(), "Idempotency-Key", key).refused(t, http.StatusNotFound, "RESPONSE_NOT_FOUND")
		})
	}
}

func TestRecordRouteRefusesAKeyHeldByAnotherRequest(t *testing.T) {
	keys := &sealingHeldKey{IdempotencyStore: pgidem.NewStore(), t: t}
	e := newSealingCorrection(t, sealingCorrectionOpts{keys: keys})
	writes := tenderWrites(t, e.tender)
	before := writes()

	keys.armed = true
	e.api.keyed(e.id, http.MethodPost, sealingRecordPath(e.tender), sealingVerdict()).refused(t, http.StatusConflict, "IDEMPOTENCY_KEY_IN_FLIGHT")
	assert.False(t, keys.armed, "the key was claimed while another row held it")
	assert.Zero(t, sealingResponseCount(t, e.tender))
	assert.Equal(t, before, writes())
}

// sealingListIDs is the ids of the items of a listed page.
func sealingListIDs(t *testing.T, r *apiResponse) []string {
	t.Helper()
	var ids []string
	for _, it := range r.Items(t) {
		ids = append(ids, it["id"].(string))
	}
	return ids
}

func TestResponseListRoute_EmptyKind_ListsUnfiltered(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	received := time.Now().UTC().Truncate(time.Second)
	verdict, _, err := e.record("verdict-"+uuid.NewString(), svcseal.ResponseInput{Kind: sealing.ResponseClientVerdict, ReceivedAt: received.Add(-time.Hour)})
	require.NoError(t, err)
	revised, _, err := e.record("revised-"+uuid.NewString(), svcseal.ResponseInput{Kind: sealing.ResponseRevisedOfferRequestKind, ReceivedAt: received})
	require.NoError(t, err)

	both := e.api.do(e.id, http.MethodGet, sealingRecordPath(e.tender)+"?kind=", nil).ok(t, http.StatusOK)
	assert.Equal(t, []string{revised.ID.String(), verdict.ID.String()}, sealingListIDs(t, both), "an empty kind filters nothing")
	both.lastPage(t)
	only := e.api.do(e.id, http.MethodGet, sealingRecordPath(e.tender)+"?kind=client_verdict", nil).ok(t, http.StatusOK)
	assert.Equal(t, []string{verdict.ID.String()}, sealingListIDs(t, only), "a named kind still filters")
}

func TestResponseListRoute_EqualReceivedAt_PagesByIDWithoutRepeat(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	received := time.Now().UTC().Truncate(time.Second)
	var want []string
	for i := range 2 {
		got, _, err := e.record("same-"+strconv.Itoa(i)+"-"+uuid.NewString(), svcseal.ResponseInput{Kind: sealing.ResponseClientVerdict, ReceivedAt: received})
		require.NoError(t, err)
		want = append(want, got.ID.String())
	}
	slices.Sort(want)
	slices.Reverse(want)

	first := e.api.do(e.id, http.MethodGet, sealingRecordPath(e.tender)+"?limit=1", nil).ok(t, http.StatusOK)
	require.NotEmpty(t, first.Next(t))
	second := e.api.do(e.id, http.MethodGet, sealingRecordPath(e.tender)+"?limit=1&cursor="+url.QueryEscape(first.Next(t)), nil).ok(t, http.StatusOK)
	second.lastPage(t)
	assert.Equal(t, want, append(sealingListIDs(t, first), sealingListIDs(t, second)...), "ties on received_at break by id, no response repeats or is skipped")
}

func TestResponseListRoute_RestrictedTender_AnswersByGrant(t *testing.T) {
	tests := []struct {
		name   string
		level  access.Level
		status int
		code   string
	}{
		{name: "a view grant", level: access.LevelView, status: http.StatusOK},
		{name: "no grant", level: access.LevelNone, status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			grants := &sealingGrants{level: access.LevelEdit}
			e := newSealingCorrection(t, sealingCorrectionOpts{grants: grants})
			first := e.recorded(t)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			grants.level = tt.level

			got := e.api.do(e.id, http.MethodGet, sealingRecordPath(e.tender), nil)
			if tt.code != "" {
				got.refused(t, tt.status, tt.code)
				assert.NotContains(t, string(got.Body), first.String(), "a refused read lists no response")
				return
			}
			assert.Equal(t, []string{first.String()}, sealingListIDs(t, got.ok(t, tt.status)))
		})
	}
}

func TestResponseListRoute_OtherTenant_AnswersTenderNotFound(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	first := e.recorded(t)
	tenant, _ := acceptedTender(t)
	other := identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}

	got := e.api.do(other, http.MethodGet, sealingRecordPath(e.tender), nil)
	got.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
	assert.NotContains(t, string(got.Body), first.String(), "the other tenant's response is not listed")
}

func TestResponseListRoute_TenantWithTwoTenders_ListsOnlyTheTendersResponses(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	first := e.recorded(t)
	elsewhereTender, elsewhere := e.sibling(t)

	own := e.api.do(e.id, http.MethodGet, sealingRecordPath(e.tender), nil).ok(t, http.StatusOK)
	assert.Equal(t, []string{first.String()}, sealingListIDs(t, own))
	sibling := e.api.do(e.id, http.MethodGet, sealingRecordPath(elsewhereTender), nil).ok(t, http.StatusOK)
	assert.Equal(t, []string{elsewhere.String()}, sealingListIDs(t, sibling), "each Tender lists its own response")
}

func TestResponseListRoute_ProtectedText_AnswersByWhatIsStored(t *testing.T) {
	tests := []struct {
		name     string
		sealed   string
		readsAs  []byte
		decrypts int
		status   int
		code     string
	}{
		{name: "an erased text reads as null without a decrypt", sealed: "redacted", decrypts: 0, status: http.StatusOK},
		{name: "a decrypted text that is not the text object", readsAs: []byte("not json"),
			decrypts: 1, status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			crypto := &sealingCrypto{sealed: tt.sealed}
			e := newSealingCorrection(t, sealingCorrectionOpts{crypto: crypto})
			got, _, err := e.record("text-"+uuid.NewString(), svcseal.ResponseInput{Kind: sealing.ResponseClientVerdict,
				Text: sealing.ResponseText{CounterpartyReason: new("a reason"), Notes: new("a note")}})
			require.NoError(t, err)
			crypto.decrypts, crypto.decryptAs = 0, tt.readsAs

			res := e.api.do(e.id, http.MethodGet, sealingRecordPath(e.tender), nil)
			assert.Equal(t, tt.decrypts, crypto.decrypts)
			if tt.code != "" {
				res.refused(t, tt.status, tt.code)
				return
			}
			items := res.ok(t, tt.status).Items(t)
			require.Len(t, items, 1)
			assert.Equal(t, got.ID.String(), items[0]["id"])
			assert.Nil(t, items[0]["counterparty_reason"])
			assert.Nil(t, items[0]["notes"])
		})
	}
}

func TestResponseListRoute_DecryptFails_Answers503WithNoList(t *testing.T) {
	crypto := &sealingCrypto{}
	e := newSealingCorrection(t, sealingCorrectionOpts{crypto: crypto})
	_, _, err := e.record("text-"+uuid.NewString(), svcseal.ResponseInput{Kind: sealing.ResponseClientVerdict,
		Text: sealing.ResponseText{Notes: new("a note")}})
	require.NoError(t, err)
	crypto.decrypts, crypto.decryptErr = 0, errcode.New(errcode.EncryptionUnavailable, "")

	res := e.api.do(e.id, http.MethodGet, sealingRecordPath(e.tender), nil)
	res.refused(t, http.StatusServiceUnavailable, "ENCRYPTION_UNAVAILABLE")
	assert.Equal(t, 1, crypto.decrypts, "the failing call was reached")
	assert.NotContains(t, res.JSON(t), "items", "no partial list")
}

func sealingGetPath(tender, response uuid.UUID) string {
	return sealingRecordPath(tender) + "/" + response.String()
}

func TestResponseGetRoute_RestrictedTender_AnswersByGrant(t *testing.T) {
	tests := []struct {
		name   string
		level  access.Level
		status int
		code   string
	}{
		{name: "a view grant", level: access.LevelView, status: http.StatusOK},
		{name: "no grant", level: access.LevelNone, status: http.StatusNotFound, code: "TENDER_NOT_FOUND"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			grants := &sealingGrants{level: access.LevelEdit}
			e := newSealingCorrection(t, sealingCorrectionOpts{grants: grants})
			first := e.recorded(t)
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			grants.level = tt.level

			got := e.api.do(e.id, http.MethodGet, sealingGetPath(e.tender, first), nil)
			if tt.code != "" {
				got.refused(t, tt.status, tt.code)
				assert.NotContains(t, got.JSON(t), "kind", "a refused read carries no response")
				return
			}
			assert.Equal(t, first.String(), got.ok(t, tt.status).JSON(t)["id"])
		})
	}
}

func TestResponseGetRoute_ResponseOfAnotherTender_AnswersResponseNotFound(t *testing.T) {
	e := newSealingCorrection(t, sealingCorrectionOpts{})
	e.recorded(t)
	elsewhereTender, elsewhere := e.sibling(t)

	e.api.do(e.id, http.MethodGet, sealingGetPath(e.tender, elsewhere), nil).refused(t, http.StatusNotFound, "RESPONSE_NOT_FOUND")
	got := e.api.do(e.id, http.MethodGet, sealingGetPath(elsewhereTender, elsewhere), nil).ok(t, http.StatusOK).JSON(t)
	assert.Equal(t, elsewhere.String(), got["id"], "the response reads under the Tender it belongs to")
}

func TestResponseGetRoute_ProtectedText_AnswersByWhatIsStored(t *testing.T) {
	tests := []struct {
		name       string
		text       sealing.ResponseText
		sealed     string
		readsAs    []byte
		decryptErr error
		decrypts   int
		status     int
		code       string
	}{
		{name: "no text stored", decrypts: 0, status: http.StatusOK},
		{name: "an erased text", text: sealing.ResponseText{CounterpartyReason: new("a reason"), Notes: new("a note")},
			sealed: "redacted", decrypts: 0, status: http.StatusOK},
		{name: "the encryption service is unavailable", text: sealing.ResponseText{Notes: new("a note")},
			decryptErr: errcode.New(errcode.EncryptionUnavailable, ""), decrypts: 1, status: http.StatusServiceUnavailable, code: "ENCRYPTION_UNAVAILABLE"},
		{name: "a decrypted text that is not the text object", text: sealing.ResponseText{Notes: new("a note")},
			readsAs: []byte("not json"), decrypts: 1, status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			crypto := &sealingCrypto{sealed: tt.sealed}
			e := newSealingCorrection(t, sealingCorrectionOpts{crypto: crypto})
			got, _, err := e.record("text-"+uuid.NewString(), svcseal.ResponseInput{Kind: sealing.ResponseClientVerdict, Text: tt.text})
			require.NoError(t, err)
			crypto.decrypts, crypto.decryptAs, crypto.decryptErr = 0, tt.readsAs, tt.decryptErr

			res := e.api.do(e.id, http.MethodGet, sealingGetPath(e.tender, got.ID), nil)
			assert.Equal(t, tt.decrypts, crypto.decrypts)
			if tt.code != "" {
				res.refused(t, tt.status, tt.code)
				assert.NotContains(t, res.JSON(t), "id", "no partial body")
				return
			}
			body := res.ok(t, tt.status).JSON(t)
			assert.Equal(t, got.ID.String(), body["id"])
			assert.Nil(t, body["counterparty_reason"])
			assert.Nil(t, body["notes"])
		})
	}
}

func TestResponseGetRoute_RestrictedTenderGrantBelowView_Answers404(t *testing.T) {
	for _, tc := range sealingBelowViewCases() {
		t.Run(tc.name, func(t *testing.T) {
			e := newSealingCorrection(t, sealingCorrectionOpts{})
			first := e.recorded(t)
			asReplica(t, "UPDATE tender SET restricted = true WHERE id = '"+e.tender.String()+"'")
			store := pglc.NewStore(tenantPool(t, postgres.RoleApp))
			e.lock.TenderAccess = svclc.NewGate(svclc.NewTenders(svclc.NewAccess(nil, &sealingRejectGrants{grant: tc.grant}, store), store, nil, nil, nil, nil))
			writes := tenderWrites(t, e.tender)
			before := writes()

			res := e.api.do(e.id, http.MethodGet, sealingGetPath(e.tender, first), nil)

			res.refused(t, http.StatusNotFound, "TENDER_NOT_FOUND")
			assert.NotContains(t, res.JSON(t), "kind", "a refused read carries no response")
			assert.Equal(t, 1, sealingResponseCount(t, e.tender), "the response is untouched")
			assert.Equal(t, before, writes(), "the refusal wrote no evidence entry or event")
		})
	}
}

// respRetryStore fails the first writes of the outside answer's result.
type respRetryStore struct {
	portseal.ResponseStore
	failing atomic.Int32
}

func (s *respRetryStore) SetWorkflowCompletion(ctx context.Context, tenantID, id uuid.UUID, completion string) (bool, error) {
	if s.failing.Add(-1) >= 0 {
		return false, errors.New("result store down")
	}
	return s.ResponseStore.SetWorkflowCompletion(ctx, tenantID, id, completion)
}

// respRetryFailures fails the first writes of the terminal-failure record.
type respRetryFailures struct {
	portlc.FailureRecorder
	failing atomic.Int32
}

func (r *respRetryFailures) Record(ctx context.Context, f portlc.TerminalFailure) error {
	if r.failing.Add(-1) >= 0 {
		return errors.New("failure store down")
	}
	return r.FailureRecorder.Record(ctx, f)
}

// respRetryEnv is a Tender in state submitted with a live award wait, answered by an engine that refuses, over the
// service with the dependencies mutate changes.
func respRetryEnv(t *testing.T, mutate func(d *svcseal.ResponseDeps)) *respEnv {
	t.Helper()
	tenant, tender := acceptedTender(t)
	bciFill(t, tender, "AED", "100.00", "0", "20.00", "30.00")
	for _, s := range []string{"active", "submitted"} {
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET state = $2::tender_state WHERE id = $1`, tender, s)
		require.NoError(t, err)
	}
	pool := tenantPool(t, postgres.RoleApp)
	ctrl := gomock.NewController(t)
	store := pglc.NewStore(pool)
	sysDepts := mocks.NewMockSystemDepartments(ctrl)
	sysDepts.EXPECT().Resolve(gomock.Any(), tenant).Return(access.SystemDepartments{TenderBD: uuid.New()}, nil).AnyTimes()
	grants := mocks.NewMockGrants(ctrl)
	grants.EXPECT().Check(gomock.Any(), tenant, gomock.Any(), gomock.Any(), gomock.Any()).Return(access.Grant{Level: access.LevelEdit}, nil).AnyTimes()
	tx := postgres.NewTransactor(pool)
	writes := write.NewRunner(tx, pgidem.NewStore())
	tenders := svclc.NewTenders(svclc.NewAccess(sysDepts, grants, store), store, pgevidence.NewLog(), postgres.NewOutbox(), writes, openCrypto{})
	prof, err := profile.Parse([]byte(respProfile))
	require.NoError(t, err)
	profiles := mocks.NewMockProfileSource(ctrl)
	profiles.EXPECT().Latest(gomock.Any(), tenant).Return(prof, nil).AnyTimes()
	e := &respEnv{engine: &respEngine{live: map[uuid.UUID][]string{}}, lock: &lockHook{TenderAccess: svclc.NewGate(tenders)}, tender: tender, ctx: asTenant(tenant),
		id: identity.Identity{TenantID: tenant, UserID: uuid.New(), Roles: []string{identity.RoleTenderAdmin}}}
	deps := svcseal.ResponseDeps{
		Tx: tx, Store: pgseal.NewStore(pool), Refs: pgseal.NewStore(pool), Tenders: e.lock, Moves: tenders, Reader: e.engine,
		Engine: e.engine, Profiles: profiles, Failures: svclc.NewRecorder(store, pgevidence.NewLog(), "counterparty_response"),
		Crypto: openCrypto{}, Evidence: pgevidence.NewLog(), Outbox: postgres.NewOutbox(), Writes: writes, Cited: pgdoc.NewStore(pool),
	}
	mutate(&deps)
	e.svc = svcseal.NewResponses(deps)
	award := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, award).Scan(&instance))
	e.engine.live[instance] = []string{"AwaitAward"}
	e.engine.err = &portlc.EngineError{Kind: portlc.EngineRefused, Code: "NOT_WAITING"}
	return e
}

func TestRecordStoringTheOutsideAnswerFailsOnce_RetriesInAFreshTransaction(t *testing.T) {
	var store *respRetryStore
	var failures *respRetryFailures
	tests := []struct {
		name  string
		setup func(d *svcseal.ResponseDeps)
	}{
		{"the write of the result fails once", func(d *svcseal.ResponseDeps) {
			store = &respRetryStore{ResponseStore: d.Store}
			store.failing.Store(1)
			d.Store = store
		}},
		{"the write of the terminal-failure record fails once", func(d *svcseal.ResponseDeps) {
			failures = &respRetryFailures{FailureRecorder: d.Failures}
			failures.failing.Store(1)
			d.Failures = failures
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metrics := mocks.NewMockMetrics(gomock.NewController(t)) // a counted failure fails the test
			e := respRetryEnv(t, func(d *svcseal.ResponseDeps) { tt.setup(d); d.Metrics = metrics })

			got, _, err := e.record("retry", respAward(true))

			require.NoError(t, err)
			require.NotNil(t, got.WorkflowCompletion, "the retry stored the result")
			assert.Equal(t, "failed", *got.WorkflowCompletion)
			var records int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM terminal_failure WHERE tender_id = $1 AND operation = 'response_receive_completion'`,
				e.tender).Scan(&records))
			assert.Equal(t, 1, records, "the replay record exists once")
		})
	}
}

func TestRecordStoringTheOutsideAnswerFailsTwice_AnswersCreatedLogsAndCounts(t *testing.T) {
	tests := []struct {
		name  string
		setup func(d *svcseal.ResponseDeps)
	}{
		{"the write of the result fails twice", func(d *svcseal.ResponseDeps) {
			store := &respRetryStore{ResponseStore: d.Store}
			store.failing.Store(2)
			d.Store = store
		}},
		{"the write of the terminal-failure record fails twice", func(d *svcseal.ResponseDeps) {
			failures := &respRetryFailures{FailureRecorder: d.Failures}
			failures.failing.Store(2)
			d.Failures = failures
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			metrics, logger := mocks.NewMockMetrics(ctrl), mocks.NewMockLogger(ctrl)
			metrics.EXPECT().ResponseResultStoreFailure().Times(1)
			var logged map[string]any
			logger.EXPECT().Error(gomock.Any(), gomock.Any()).Do(func(_ string, fields map[string]any) { logged = fields }).Times(1)
			e := respRetryEnv(t, func(d *svcseal.ResponseDeps) { tt.setup(d); d.Metrics, d.Log = metrics, logger })

			got, replayed, err := e.record("lost", respAward(true))

			require.NoError(t, err, "the recorded response stands and the caller gets 201")
			assert.False(t, replayed)
			assert.Nil(t, got.WorkflowCompletion, "no result was stored")
			var records int
			require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM terminal_failure WHERE tender_id = $1`, e.tender).Scan(&records))
			assert.Zero(t, records, "no replay record exists for the Tender Admin")
			assert.Equal(t, got.ID.String(), logged["response_id"])
			assert.Equal(t, "response_receive_completion", logged["operation"])
		})
	}
}

func TestResponseOutcomeEventsNameTheirRecipients(t *testing.T) {
	outcomes := []struct {
		name, event string
		favourable  bool
	}{{"a favourable award", "TenderWon", true}, {"an unfavourable award", "TenderLost", false}}

	for _, o := range outcomes {
		t.Run(o.name+" tells the working departments of an ordinary Tender", func(t *testing.T) {
			e := newRespEnv(t, "active", "submitted")
			department := workingDepartment(t, e.id.TenantID, e.tender)
			_, _, err := e.record("award", respAward(o.favourable))
			require.NoError(t, err)
			assert.Equal(t, []string{"department:" + department.String()}, recipientsOf(t, e.tender, o.event))
		})
		t.Run(o.name+" tells the grant holders of a restricted Tender but not the recorder", func(t *testing.T) {
			e := newRespEnv(t, "active", "submitted")
			workingDepartment(t, e.id.TenantID, e.tender)
			holder, viewer, expired := uuid.New(), uuid.New(), uuid.New()
			past := time.Now().Add(-time.Hour)
			e.acl.grants = map[uuid.UUID]lifecycle.AccessGrant{
				holder:      {UserID: holder, Level: access.LevelEdit},
				viewer:      {UserID: viewer, Level: access.LevelView},
				expired:     {UserID: expired, Level: access.LevelEdit, ExpiresAt: &past},
				e.id.UserID: {UserID: e.id.UserID, Level: access.LevelEdit},
			}
			_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
			require.NoError(t, err)
			_, _, err = e.record("award", respAward(o.favourable))
			require.NoError(t, err)
			assert.ElementsMatch(t, []string{"user:" + holder.String(), "user:" + viewer.String()}, recipientsOf(t, e.tender, o.event))
			_, systemLists := e.acl.personListers()
			assert.Equal(t, 1, systemLists, "the list is read once, as the system caller, before the transaction")
		})
	}

	t.Run("a grant list that cannot be read leaves a restricted Tender's event with no one named, and the response is recorded", func(t *testing.T) {
		e := newRespEnv(t, "active", "submitted")
		_, err := admin(t).Exec(context.Background(), `UPDATE tender SET restricted = true WHERE id = $1`, e.tender)
		require.NoError(t, err)
		e.acl.listErr = errors.New("tender ACL service down")
		_, _, err = e.record("award", respAward(true))
		require.NoError(t, err)
		assert.Equal(t, "won", tenderState(t, e.tender))
		assert.Equal(t, []string{}, recipientsOf(t, e.tender, "TenderWon"))
	})
}

func TestRecordConditionalAwardKeepsTheTenderSubmittedAndCallsNoEngine(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	award := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
	var instance uuid.UUID
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, award).Scan(&instance))
	e.engine.live[instance] = []string{"AwaitAward"}
	stageBefore := respStageState(t, award)
	condWire(t, e)

	got, _, err := e.record("conditional", condAward("Bank guarantee to be extended by 60 days."))
	require.NoError(t, err)
	assert.Equal(t, "submitted", tenderState(t, e.tender), "a conditional award leaves the Tender Submitted (§7.4.18 step 8)")
	assert.Equal(t, stageBefore, respStageState(t, award), "the post_bid_award Stage keeps its state")
	assert.Empty(t, e.engine.calls, "step 12 completes no receive task")
	require.NotNil(t, got.WorkflowCompletion)
	assert.Equal(t, "none", *got.WorkflowCompletion)
	assert.NotContains(t, outboxTypes(t, e.tender.String()), "TenderWon")
	var outcomes int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM tender_outcome WHERE tender_id = $1`, e.tender).Scan(&outcomes))
	assert.Zero(t, outcomes, "no outcome record is written")
	items := condItems(t, e.tender)
	require.Len(t, items, 1, "the award opens one post-bid item that records the condition (§2.13.6 item 10)")
	assert.Equal(t, "condition", items[0].kind)
	assert.Equal(t, e.id.UserID, items[0].by)
	assert.Equal(t, "Bank guarantee to be extended by 60 days.", items[0].text, "the item's text is the award's notes")
	types := entryTypes(t, e.tender)
	assert.Equal(t, []string{"PostBidItemRecorded", "CounterpartyResponseRecorded"}, types[len(types)-2:],
		"the item is recorded in the award's transaction")

	_, replayed, err := e.record("conditional", condAward("Bank guarantee to be extended by 60 days."))
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Len(t, condItems(t, e.tender), 1, "a replay opens no second item")

	later, _, err := e.record("unconditional", respAward(true))
	require.NoError(t, err, "a later award is a new response, not a correction")
	assert.Nil(t, later.SupersedesID)
	assert.Equal(t, "won", tenderState(t, e.tender), "the later unconditional award moves the Tender to Won")
	assert.Equal(t, "awarded", respStageState(t, award))
	assert.Equal(t, "completed", *later.WorkflowCompletion)
	require.Len(t, e.engine.calls, 1)
	assert.Equal(t, "AwaitAward", e.engine.calls[0].node)
}

func condAward(notes string) svcseal.ResponseInput {
	in := respAward(true)
	in.AwardKind = new("conditional_award")
	in.Text = sealing.ResponseText{Notes: &notes}
	return in
}

// condWire gives the response service the post-bid register that records a conditional award's condition.
func condWire(t *testing.T, e *respEnv) {
	t.Helper()
	e.svc.WithConditions(condRegister(t))
}

func condRegister(t *testing.T) *svcproc.PostBids {
	t.Helper()
	pool := tenantPool(t, postgres.RoleApp)
	tx := postgres.NewTransactor(pool)
	return svcproc.NewPostBids(svcproc.PostBidDeps{
		Tx: tx, Store: pgproc.NewPostBidStore(pool), Crypto: openCrypto{}, Evidence: pgevidence.NewLog(),
		Writes: write.NewRunner(tx, pgidem.NewStore()),
	})
}

type condItem struct {
	kind string
	by   uuid.UUID
	text string
}

func condItems(t *testing.T, tender uuid.UUID) []condItem {
	t.Helper()
	rows, err := admin(t).Query(context.Background(), `SELECT kind::text, recorded_by_subject_id, protected FROM post_bid_item
		WHERE tender_id = $1 ORDER BY id`, tender)
	require.NoError(t, err)
	defer rows.Close()
	var out []condItem
	for rows.Next() {
		var it condItem
		var protected string
		require.NoError(t, rows.Scan(&it.kind, &it.by, &protected))
		plain, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(protected, "vault:v1:"))
		require.NoError(t, err)
		it.text = string(plain)
		out = append(out, it)
	}
	require.NoError(t, rows.Err())
	return out
}

// condFailing fails the item's insert inside the award's transaction.
type condFailing struct {
	portseal.ConditionRecorder
	err error
}

func (c condFailing) RecordInTx(context.Context, evidence.Actor, string, uuid.UUID, uuid.UUID, uuid.UUID, string, *uuid.UUID, *uuid.UUID,
	*string, string, string) error {
	return c.err
}

func TestRecordConditionalAwardWithoutNotesIsRefused(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	condWire(t, e)
	for name, in := range map[string]svcseal.ResponseInput{
		"no notes":    func() svcseal.ResponseInput { in := condAward(""); in.Text = sealing.ResponseText{}; return in }(),
		"blank notes": condAward("   "),
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := e.record("cond-"+name, in)
			var ce *errcode.Error
			require.ErrorAs(t, err, &ce)
			assert.Equal(t, errcode.ValidationFailed, ce.Code)
			require.Len(t, ce.Fields, 1)
			assert.Equal(t, "notes", ce.Fields[0].Field, "the notes carry the condition")
		})
	}
	assert.Equal(t, "submitted", tenderState(t, e.tender))
	assert.Empty(t, condItems(t, e.tender))
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, e.tender).Scan(&n))
	assert.Zero(t, n)
}

func TestRecordConditionalAwardRollsBackWhenTheItemFails(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	fail := errors.New("the item's insert fails")
	e.svc.WithConditions(condFailing{ConditionRecorder: condRegister(t), err: fail})

	_, _, err := e.record("cond-fail", condAward("Signed performance bond within 14 days."))
	require.ErrorIs(t, err, fail)
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, e.tender).Scan(&n))
	assert.Zero(t, n, "the award and its condition commit together or not at all")
	assert.NotContains(t, entryTypes(t, e.tender), "CounterpartyResponseRecorded")

	_, replayed, err := e.record("cond-fail", condAward("Signed performance bond within 14 days."))
	require.ErrorIs(t, err, fail, "the key was released, so a retry runs again")
	assert.False(t, replayed)
}

func TestRecordConditionalAwardWithoutARegisterFails(t *testing.T) {
	e := newRespEnv(t, "active", "submitted")
	_, _, err := e.record("cond-none", condAward("Site visit before signing."))
	require.Error(t, err)
	var n int
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FROM counterparty_response WHERE tender_id = $1`, e.tender).Scan(&n))
	assert.Zero(t, n)
}

// answerFailed records a favourable award whose outside answer the engine refused with the code, and leaves the open
// terminal-failure record.
func answerFailed(t *testing.T, code string) (e *respEnv, response sealing.Response, instance uuid.UUID) {
	t.Helper()
	e = newRespEnv(t, "active", "submitted")
	award := insertStage(t, e.id.TenantID, e.tender, "post_bid_award", true)
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_instance_id FROM stage WHERE id = $1`, award).Scan(&instance))
	e.engine.live[instance] = []string{"AwaitAward"}
	e.engine.err = &portlc.EngineError{Kind: portlc.EngineUnavailable, Code: code}
	got, _, err := e.record("failed-"+code, respAward(true))
	require.NoError(t, err)
	require.Equal(t, "failed", *got.WorkflowCompletion)
	return e, got.Response, instance
}

func openAnswerFailure(t *testing.T, response uuid.UUID) (id uuid.UUID, code string) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT id, error_code FROM terminal_failure
		WHERE subject_id = $1 AND operation = 'response_receive_completion' AND resolved_at IS NULL`, response).Scan(&id, &code))
	return id, code
}

func answerFailures(t *testing.T, response uuid.UUID) (open, all int) {
	t.Helper()
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE resolved_at IS NULL), count(*) FROM terminal_failure
		WHERE subject_id = $1 AND operation = 'response_receive_completion'`, response).Scan(&open, &all))
	return open, all
}

func completionOf(t *testing.T, response uuid.UUID) string {
	t.Helper()
	var c string
	require.NoError(t, admin(t).QueryRow(context.Background(), `SELECT workflow_completion FROM counterparty_response WHERE id = $1`, response).Scan(&c))
	return c
}

func replayAnswer(t *testing.T, e *respEnv, failure uuid.UUID, key string) error {
	t.Helper()
	svc, _, _ := failureService(t, mocks.NewMockGrants(gomock.NewController(t)))
	svc.WithResponseAnswers(e.svc)
	_, _, err := svc.Replay(e.ctx, e.id, &write.Key{Value: key, Fingerprint: key}, failure, nil)
	return err
}

func TestReplayOfAFailedOutsideAnswerPostsItAgainWithTheSameKey(t *testing.T) {
	e, response, instance := answerFailed(t, "NOT_WAITING")
	failure, _ := openAnswerFailure(t, response.ID)
	e.engine.err = nil

	require.NoError(t, replayAnswer(t, e, failure, "replay-up"))

	assert.Equal(t, "completed", completionOf(t, response.ID), "the replay settles the answer (§7.4.18 step 13)")
	require.Len(t, e.engine.calls, 2)
	assert.Equal(t, e.engine.calls[0].key, e.engine.calls[1].key, "the same idempotency key")
	assert.Equal(t, "response-answer-"+response.ID.String(), e.engine.calls[1].key)
	assert.Equal(t, instance, e.engine.calls[1].instance)
	assert.Equal(t, "AwaitAward", e.engine.calls[1].node)
	assert.Equal(t, e.id.UserID, e.engine.calls[1].caller, "with the recorder's identity")
	open, all := answerFailures(t, response.ID)
	assert.Zero(t, open, "the record is resolved")
	assert.Equal(t, 1, all, "and a post that reaches the node writes no new record")
}

func TestReplayOfAFailedOutsideAnswerThatFailsAgainWritesANewRecordNotWaitingCanRetry(t *testing.T) {
	e, response, _ := answerFailed(t, "NOT_WAITING")
	failure, _ := openAnswerFailure(t, response.ID)

	require.NoError(t, replayAnswer(t, e, failure, "replay-still-down"))

	assert.Equal(t, "failed", completionOf(t, response.ID))
	open, all := answerFailures(t, response.ID)
	assert.Equal(t, 1, open, "a replay that fails again leaves a new open record (§7.1.30 step 6)")
	assert.Equal(t, 2, all)
	next, code := openAnswerFailure(t, response.ID)
	assert.Equal(t, "NOT_WAITING", code)
	assert.NotEqual(t, failure, next)

	e.engine.err = nil
	require.NoError(t, replayAnswer(t, e, next, "replay-up"))
	assert.Equal(t, "completed", completionOf(t, response.ID), "the new record replays the same way")
	open, _ = answerFailures(t, response.ID)
	assert.Zero(t, open)
}

func TestReplayOfAFailedOutsideAnswerEndsForGoodWhereTheEngineHoldsNoWait(t *testing.T) {
	e, response, _ := answerFailed(t, "WAIT_NOT_FOUND")
	failure, _ := openAnswerFailure(t, response.ID)

	require.NoError(t, replayAnswer(t, e, failure, "replay-no-wait"))

	assert.Equal(t, "none", completionOf(t, response.ID), "no later replay can reach a wait the engine does not hold")
	open, all := answerFailures(t, response.ID)
	assert.Zero(t, open)
	assert.Equal(t, 1, all, "and no new record is written")
}

func TestReplayOfAFailedOutsideAnswerFindsNoWaitLeft(t *testing.T) {
	e, response, instance := answerFailed(t, "NOT_WAITING")
	failure, _ := openAnswerFailure(t, response.ID)
	e.engine.err, e.engine.live[instance] = nil, nil
	calls := len(e.engine.calls)

	require.NoError(t, replayAnswer(t, e, failure, "replay-gone"))

	assert.Equal(t, "none", completionOf(t, response.ID), "no node of a live instance waits for it now (§7.4.18 step 13)")
	assert.Len(t, e.engine.calls, calls, "nothing is posted")
}

func TestReplayOfAnOutsideAnswerAlreadySettledPostsNothing(t *testing.T) {
	e, response, _ := answerFailed(t, "NOT_WAITING")
	first, _ := openAnswerFailure(t, response.ID)
	e.engine.err = nil
	require.NoError(t, replayAnswer(t, e, first, "replay-first"))
	again := insertFailure(t, postgres.NewTransactor(tenantPool(t, postgres.RoleApp)), pglc.NewStore(tenantPool(t, postgres.RoleApp)), e.id.TenantID, &e.tender,
		&response.ID, lifecycle.OpResponseReceive)
	calls := len(e.engine.calls)

	require.NoError(t, replayAnswer(t, e, again, "replay-second"))

	assert.Len(t, e.engine.calls, calls, "an answer that is no longer failed is not posted again")
	assert.Equal(t, "completed", completionOf(t, response.ID))
}

func TestWorkflowCompletionChangesFromNullOnceAndFromFailedToSettledOnce(t *testing.T) {
	e, response, _ := answerFailed(t, "NOT_WAITING")
	set := func(id uuid.UUID, to string) error {
		_, err := admin(t).Exec(context.Background(), `UPDATE counterparty_response SET workflow_completion = $2 WHERE id = $1`, id, to)
		return err
	}
	require.ErrorContains(t, set(response.ID, "failed"), "immutable table", "a failed answer stays failed in an update that changes nothing")
	require.NoError(t, set(response.ID, "none"), "a failed answer is settled by a replay")
	require.ErrorContains(t, set(response.ID, "completed"), "immutable table", "a settled answer never changes again")
	require.ErrorContains(t, set(response.ID, "failed"), "immutable table")

	other, _, err := e.record("other", svcseal.ResponseInput{Kind: sealing.ResponseClientVerdict})
	require.NoError(t, err)
	_, err = admin(t).Exec(context.Background(), `UPDATE counterparty_response SET workflow_completion = NULL WHERE id = $1`, other.ID)
	require.ErrorContains(t, err, "immutable table", "a recorded answer is never cleared")
}
